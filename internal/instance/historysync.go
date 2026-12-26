package instance

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	waEvents "go.mau.fi/whatsmeow/types/events"
)

// historySyncChunkTimeout bounds one chunk's download and synchronous
// storage. The media HTTP client has no timeout of its own, and the slot is
// shared: without a bound, one stalled download would hold up history sync
// for every instance in the process. Generous because storage of a large chunk
// writes one row per message secret.
const historySyncChunkTimeout = 10 * time.Minute

// historySyncDeleteTimeout bounds the DeleteMedia call after a chunk.
const historySyncDeleteTimeout = 30 * time.Second

// historySyncStopTimeout bounds how long a delete waits for the worker to
// exit, so a slow chunk still leaves time for the logout and store delete.
const historySyncStopTimeout = 30 * time.Second

// historySyncClient is the part of *whatsmeow.Client the worker needs.
type historySyncClient interface {
	DownloadHistorySync(ctx context.Context, notif *waE2E.HistorySyncNotification, synchronousStorage bool) (*waHistorySync.HistorySync, error)
	DeleteMedia(ctx context.Context, appInfo whatsmeow.MediaType, directPath string, encFileHash []byte, encHandle string) error
}

// historySyncWorker replaces whatsmeow's automatic history sync download.
//
// whatsmeow downloads chunks one at a time but stores each one with
// `go doStorage(...)`: unbounded, and every pending goroutine pins its whole
// parsed HistorySync. Storage is slow (one statement per message secret), so
// during a big sync they pile up and can exhaust the process's memory.
//
// With Client.ManualHistorySyncDownload set, the event handler only queues
// the notification, not the chunk it points to; this worker downloads, stores
// synchronously and dispatches one chunk at a time, in order. slots caps
// how many chunks are in flight across all instances.
type historySyncWorker struct {
	client   historySyncClient
	dispatch func(*waEvents.HistorySync)
	slots    chan struct{} // shared by all instances; nil means unlimited
	logger   *slog.Logger

	chunkTimeout  time.Duration
	deleteTimeout time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	wake   chan struct{}

	mu      sync.Mutex
	queue   []*waE2E.HistorySyncNotification
	stopped bool
}

// startHistorySyncWorker starts the worker goroutine. Call stop to end it.
// parent is the client's BackgroundEventCtx, the context whatsmeow's own
// loop uses.
func startHistorySyncWorker(parent context.Context, client historySyncClient, dispatch func(*waEvents.HistorySync), slots chan struct{}, logger *slog.Logger) *historySyncWorker {
	return newHistorySyncWorker(parent, client, dispatch, slots, logger, historySyncChunkTimeout, historySyncDeleteTimeout)
}

func newHistorySyncWorker(parent context.Context, client historySyncClient, dispatch func(*waEvents.HistorySync), slots chan struct{}, logger *slog.Logger, chunkTimeout, deleteTimeout time.Duration) *historySyncWorker {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	w := &historySyncWorker{
		client:        client,
		dispatch:      dispatch,
		slots:         slots,
		logger:        logger,
		chunkTimeout:  chunkTimeout,
		deleteTimeout: deleteTimeout,
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
		wake:          make(chan struct{}, 1),
	}
	go w.run()
	return w
}

// historySyncNotification returns the history sync notification carried by
// msg, or nil. Same condition whatsmeow uses to start its own download
// (processProtocolParts + handleProtocolMessage): a protocol message from
// our own account, possibly wrapped in a DeviceSentMessage.
func historySyncNotification(msg *waEvents.Message) *waE2E.HistorySyncNotification {
	if msg == nil || !msg.Info.IsFromMe {
		return nil
	}
	raw := msg.RawMessage
	if inner := raw.GetDeviceSentMessage().GetMessage(); inner != nil {
		raw = inner
	}
	return raw.GetProtocolMessage().GetHistorySyncNotification()
}

// enqueue adds a notification to the queue. It never blocks, so it is safe
// to call from the whatsmeow event handler. It is a no-op after stop.
func (w *historySyncWorker) enqueue(notif *waE2E.HistorySyncNotification) {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	w.queue = append(w.queue, notif)
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// stop discards the queue and cancels the chunk in flight. It does not wait:
// the returned channel closes once the worker goroutine has exited.
func (w *historySyncWorker) stop() <-chan struct{} {
	w.mu.Lock()
	dropped := len(w.queue)
	w.queue = nil
	alreadyStopped := w.stopped
	w.stopped = true
	w.mu.Unlock()
	w.cancel()
	if dropped > 0 && !alreadyStopped {
		w.logger.Warn("history sync queue discarded", "dropped", dropped)
	}
	return w.done
}

func (w *historySyncWorker) queueLen() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.queue)
}

func (w *historySyncWorker) next() (*waE2E.HistorySyncNotification, bool) {
	for {
		w.mu.Lock()
		if w.stopped {
			w.mu.Unlock()
			return nil, false
		}
		if len(w.queue) > 0 {
			n := w.queue[0]
			w.queue[0] = nil
			w.queue = w.queue[1:]
			if len(w.queue) == 0 {
				w.queue = nil
			}
			w.mu.Unlock()
			return n, true
		}
		w.mu.Unlock()
		select {
		case <-w.wake:
		case <-w.ctx.Done():
			return nil, false
		}
	}
}

func (w *historySyncWorker) run() {
	defer close(w.done)
	for {
		notif, ok := w.next()
		if !ok {
			return
		}
		w.process(notif)
	}
}

// process mirrors one iteration of whatsmeow's handleHistorySyncNotificationLoop
// (message.go), with synchronous storage and a shared slot.
func (w *historySyncWorker) process(notif *waE2E.HistorySyncNotification) {
	// A malformed chunk must not kill the worker.
	defer func() {
		if r := recover(); r != nil {
			w.logger.Error("history sync chunk panicked", "panic", r, "stack", string(debug.Stack()))
		}
	}()

	if !w.processChunk(notif) {
		return
	}

	// The chunk is out of memory by now, so this runs without the slot: a slow
	// server must not hold up the other instances.
	ctx, cancel := context.WithTimeout(w.ctx, w.deleteTimeout)
	defer cancel()
	if err := w.client.DeleteMedia(ctx, whatsmeow.MediaHistory, notif.GetDirectPath(), notif.GetFileEncSHA256(), notif.GetEncHandle()); err != nil {
		w.logger.Warn("failed to delete history sync media from server", "error", err)
	}
}

// processChunk downloads, stores and dispatches one chunk while holding a
// shared slot. It reports whether the chunk was dispatched.
func (w *historySyncWorker) processChunk(notif *waE2E.HistorySyncNotification) bool {
	compressed := notif.GetFileLength()
	if inline := notif.GetInitialHistBootstrapInlinePayload(); inline != nil {
		compressed = uint64(len(inline))
	}

	waitStart := time.Now()
	if w.slots != nil {
		select {
		case w.slots <- struct{}{}:
		case <-w.ctx.Done():
			return false
		}
		defer func() { <-w.slots }()
	}
	semWait := time.Since(waitStart)

	dlStart := time.Now()
	dlCtx, dlCancel := context.WithTimeout(w.ctx, w.chunkTimeout)
	blob, err := w.client.DownloadHistorySync(dlCtx, notif, true)
	timedOut := errors.Is(dlCtx.Err(), context.DeadlineExceeded)
	dlCancel()
	dlDur := time.Since(dlStart)
	if err != nil {
		if w.ctx.Err() != nil {
			return false
		}
		w.logger.Error("history sync chunk download failed",
			"error", err,
			"timedOut", timedOut,
			"compressedBytes", compressed,
			"downloadStoreMs", dlDur.Milliseconds(),
			"queueLen", w.queueLen(),
		)
		return false
	}
	// The instance was torn down while downloading: leave its stores alone.
	if w.ctx.Err() != nil {
		return false
	}
	// Storage is best effort in whatsmeow (errors are only logged), so a
	// deadline hit during storage still returns the blob: dispatch it, but
	// say that some secrets/mappings may be missing.
	if timedOut {
		w.logger.Warn("history sync chunk storage timed out",
			"compressedBytes", compressed,
			"downloadStoreMs", dlDur.Milliseconds(),
		)
	}

	hStart := time.Now()
	w.dispatch(&waEvents.HistorySync{Data: blob, Notification: notif})
	hDur := time.Since(hStart)

	alloc, inuse := heapStats()
	w.logger.Info("history sync chunk processed",
		"syncType", blob.GetSyncType().String(),
		"chunkOrder", blob.GetChunkOrder(),
		"progress", blob.GetProgress(),
		"conversations", len(blob.GetConversations()),
		"compressedBytes", compressed,
		"semaphoreWaitMs", semWait.Milliseconds(),
		"downloadStoreMs", dlDur.Milliseconds(),
		"handlerMs", hDur.Milliseconds(),
		"queueLen", w.queueLen(),
		"heapAllocBytes", alloc,
		"heapInuseBytes", inuse,
	)
	return true
}

// heapStats returns the equivalents of MemStats.HeapAlloc and HeapInuse
// without the stop-the-world of runtime.ReadMemStats.
func heapStats() (alloc, inuse uint64) {
	s := []metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/unused:bytes"},
	}
	metrics.Read(s)
	if s[0].Value.Kind() == metrics.KindUint64 {
		alloc = s[0].Value.Uint64()
	}
	inuse = alloc
	if s[1].Value.Kind() == metrics.KindUint64 {
		inuse += s[1].Value.Uint64()
	}
	return alloc, inuse
}
