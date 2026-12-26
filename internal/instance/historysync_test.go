package instance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	waTypes "go.mau.fi/whatsmeow/types"
	waEvents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/wsapi-chat/wsapi-app/internal/config"
)

// fakeHistoryClient tracks how many downloads run at once, per worker and
// across all workers sharing the same counter.
type fakeHistoryClient struct {
	delay    time.Duration
	allLive  *atomic.Int32
	allPeak  *atomic.Int32
	live     atomic.Int32
	peak     atomic.Int32
	failOn   uint64        // FileLength that returns an error
	block    chan struct{} // when set, downloads wait on it
	mu       sync.Mutex
	deleted  []string
	stallDel chan struct{} // when set, DeleteMedia signals it and hangs
	inflight chan struct{} // signalled when a download starts
}

func bumpPeak(peak *atomic.Int32, v int32) {
	for {
		p := peak.Load()
		if v <= p || peak.CompareAndSwap(p, v) {
			return
		}
	}
}

func (f *fakeHistoryClient) DownloadHistorySync(ctx context.Context, notif *waE2E.HistorySyncNotification, sync bool) (*waHistorySync.HistorySync, error) {
	if !sync {
		return nil, errors.New("storage must be synchronous")
	}
	bumpPeak(&f.peak, f.live.Add(1))
	defer f.live.Add(-1)
	if f.allLive != nil {
		bumpPeak(f.allPeak, f.allLive.Add(1))
		defer f.allLive.Add(-1)
	}
	if f.inflight != nil {
		f.inflight <- struct{}{}
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	time.Sleep(f.delay)
	if notif.GetFileLength() == f.failOn {
		return nil, errors.New("download failed")
	}
	return &waHistorySync.HistorySync{
		SyncType:   waHistorySync.HistorySync_RECENT.Enum(),
		ChunkOrder: proto.Uint32(uint32(notif.GetFileLength())),
	}, nil
}

func (f *fakeHistoryClient) DeleteMedia(ctx context.Context, _ whatsmeow.MediaType, directPath string, _ []byte, _ string) error {
	if f.stallDel != nil {
		f.stallDel <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, directPath)
	return nil
}

func notif(n uint64) *waE2E.HistorySyncNotification {
	return &waE2E.HistorySyncNotification{FileLength: proto.Uint64(n), DirectPath: proto.String(fmt.Sprint("/", n))}
}

// recorder collects dispatched chunk orders.
type recorder struct {
	mu    sync.Mutex
	order []uint32
	all   chan struct{}
	want  int
}

func newRecorder(want int) *recorder { return &recorder{want: want, all: make(chan struct{})} }

func (r *recorder) dispatch(e *waEvents.HistorySync) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = append(r.order, e.Data.GetChunkOrder())
	if len(r.order) == r.want {
		close(r.all)
	}
}

func (r *recorder) wait(t *testing.T) []uint32 {
	t.Helper()
	select {
	case <-r.all:
	case <-time.After(10 * time.Second):
		r.mu.Lock()
		defer r.mu.Unlock()
		t.Fatalf("timed out: dispatched %v", r.order)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]uint32(nil), r.order...)
}

func TestHistorySyncNotificationDetection(t *testing.T) {
	hs := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		HistorySyncNotification: &waE2E.HistorySyncNotification{FileLength: proto.Uint64(7)},
	}}
	fromMe := waTypes.MessageInfo{MessageSource: waTypes.MessageSource{IsFromMe: true}}

	cases := []struct {
		name string
		msg  *waEvents.Message
		want bool
	}{
		{"from me", &waEvents.Message{Info: fromMe, RawMessage: hs}, true},
		{"device sent wrapper", &waEvents.Message{Info: fromMe, RawMessage: &waE2E.Message{
			DeviceSentMessage: &waE2E.DeviceSentMessage{Message: hs},
		}}, true},
		{"not from me", &waEvents.Message{RawMessage: hs}, false},
		{"plain text", &waEvents.Message{Info: fromMe, RawMessage: &waE2E.Message{Conversation: proto.String("hi")}}, false},
		{"nil raw", &waEvents.Message{Info: fromMe}, false},
	}
	for _, c := range cases {
		if got := historySyncNotification(c.msg) != nil; got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// Chunks of one instance run one at a time and in arrival order, and the
// shared slots cap how many run across instances.
func TestHistorySyncWorkerSerialAndBounded(t *testing.T) {
	for _, slotsN := range []int{1, 2} {
		var allLive, allPeak atomic.Int32
		slots := make(chan struct{}, slotsN)
		const instances, chunks = 4, 6

		var clients []*fakeHistoryClient
		var recs []*recorder
		for i := 0; i < instances; i++ {
			c := &fakeHistoryClient{delay: 5 * time.Millisecond, allLive: &allLive, allPeak: &allPeak}
			r := newRecorder(chunks)
			w := startHistorySyncWorker(context.Background(), c, r.dispatch, slots, slog.New(slog.DiscardHandler))
			t.Cleanup(func() { <-w.stop() })
			for n := uint64(1); n <= chunks; n++ {
				w.enqueue(notif(n))
			}
			clients = append(clients, c)
			recs = append(recs, r)
		}

		for i, r := range recs {
			got := r.wait(t)
			for j, v := range got {
				if v != uint32(j+1) {
					t.Fatalf("slots=%d instance %d: order %v", slotsN, i, got)
				}
			}
			if p := clients[i].peak.Load(); p != 1 {
				t.Errorf("slots=%d instance %d: %d chunks in flight at once", slotsN, i, p)
			}
		}
		if p := allPeak.Load(); p > int32(slotsN) {
			t.Errorf("slots=%d: %d chunks in flight across instances", slotsN, p)
		}
	}
}

// Enqueueing never waits for the chunk being processed: the whatsmeow
// event handler calls it inline with live messages.
func TestHistorySyncEnqueueDoesNotBlock(t *testing.T) {
	c := &fakeHistoryClient{block: make(chan struct{}), inflight: make(chan struct{}, 3)}
	r := newRecorder(3)
	w := startHistorySyncWorker(context.Background(), c, r.dispatch, make(chan struct{}, 1), slog.New(slog.DiscardHandler))
	t.Cleanup(func() { <-w.stop() })

	w.enqueue(notif(1))
	<-c.inflight // first chunk is now stuck downloading

	done := make(chan struct{})
	go func() {
		w.enqueue(notif(2))
		w.enqueue(notif(3))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("enqueue blocked behind a running chunk")
	}
	if n := w.queueLen(); n != 2 {
		t.Fatalf("queue length %d, want 2", n)
	}
	close(c.block)
	r.wait(t)
}

// A failed download or a panicking handler skips that chunk only. As in
// whatsmeow, the server copy is deleted only after a clean dispatch.
func TestHistorySyncWorkerSurvivesErrorsAndPanics(t *testing.T) {
	c := &fakeHistoryClient{failOn: 2}
	var mu sync.Mutex
	var got []uint32
	finished := make(chan struct{})
	dispatch := func(e *waEvents.HistorySync) {
		order := e.Data.GetChunkOrder()
		mu.Lock()
		got = append(got, order)
		mu.Unlock()
		if order == 3 {
			panic("broken chunk")
		}
		if order == 4 {
			close(finished)
		}
	}
	w := startHistorySyncWorker(context.Background(), c, dispatch, nil, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { <-w.stop() })
	for n := uint64(1); n <= 4; n++ {
		w.enqueue(notif(n))
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("worker stopped after an error or panic")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 || got[0] != 1 || got[1] != 3 || got[2] != 4 {
		t.Fatalf("dispatched %v, want [1 3 4]", got)
	}
	<-w.stop() // DeleteMedia for chunk 4 runs after its dispatch
	c.mu.Lock()
	defer c.mu.Unlock()
	if fmt.Sprint(c.deleted) != "[/1 /4]" {
		t.Fatalf("deleted %v, want [/1 /4]", c.deleted)
	}
}

// stop discards the queue, cancels the chunk in flight, releases its slot
// and ends the goroutine.
func TestHistorySyncWorkerStop(t *testing.T) {
	c := &fakeHistoryClient{block: make(chan struct{}), inflight: make(chan struct{}, 1)}
	r := newRecorder(1)
	slots := make(chan struct{}, 1)
	w := startHistorySyncWorker(context.Background(), c, r.dispatch, slots, slog.New(slog.DiscardHandler))
	w.enqueue(notif(1))
	<-c.inflight
	w.enqueue(notif(2))

	select {
	case <-w.stop():
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not exit")
	}
	if n := w.queueLen(); n != 0 {
		t.Fatalf("queue not discarded: %d", n)
	}
	if len(slots) != 0 {
		t.Fatal("slot not released")
	}
	w.enqueue(notif(3))
	if n := w.queueLen(); n != 0 {
		t.Fatal("enqueue accepted after stop")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.order) != 0 {
		t.Fatalf("dispatched after stop: %v", r.order)
	}
}

// Deleting an instance ends its history sync worker.
func TestDeleteInstanceStopsHistorySync(t *testing.T) {
	m, _ := newDeleteTestManager(t)
	c := &fakeHistoryClient{block: make(chan struct{}), inflight: make(chan struct{}, 1)}
	w := startHistorySyncWorker(context.Background(), c, newRecorder(1).dispatch, nil, slog.New(slog.DiscardHandler))
	m.instances["ins_hs"] = &Instance{ID: "ins_hs", Logger: m.logger, historySync: w}
	w.enqueue(notif(1))
	<-c.inflight
	w.enqueue(notif(2))

	if err := m.DeleteInstance(context.Background(), "ins_hs"); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	select {
	case <-w.done:
	default:
		t.Fatal("worker still running after delete")
	}
}

// A stalled download times out, gives the shared slot back and lets the
// next chunk run: with CONCURRENCY=1 a hang would otherwise block every
// instance.
func TestHistorySyncStalledDownloadTimesOut(t *testing.T) {
	stalled := &fakeHistoryClient{block: make(chan struct{})} // never released
	slots := make(chan struct{}, 1)
	w1 := newHistorySyncWorker(context.Background(), stalled, newRecorder(1).dispatch, slots, slog.New(slog.DiscardHandler), 50*time.Millisecond, time.Second)
	t.Cleanup(func() { <-w1.stop() })

	other := &fakeHistoryClient{}
	r := newRecorder(1)
	w2 := startHistorySyncWorker(context.Background(), other, r.dispatch, slots, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { <-w2.stop() })

	w1.enqueue(notif(1))
	w2.enqueue(notif(2))
	if got := r.wait(t); len(got) != 1 || got[0] != 2 {
		t.Fatalf("dispatched %v, want [2]", got)
	}
}

// Restart, logout and shutdown end the worker of the client they replace, and
// the rebuilt service gets a new one.
func TestReplacingServiceStopsHistorySync(t *testing.T) {
	cases := []struct {
		name    string
		run     func(*Manager) error
		rebuilt bool
	}{
		{"restart", func(m *Manager) error { return m.RestartInstance(context.Background(), updateTestID) }, true},
		{"logout", func(m *Manager) error { m.HandleLogout(context.Background(), updateTestID); return nil }, true},
		{"shutdown", func(m *Manager) error { m.Shutdown(); return nil }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := newUpdateTestManager(t, config.InstanceConfig{})
			inst, _ := m.GetInstanceDirect(updateTestID)
			<-inst.stopHistorySync()
			c := &fakeHistoryClient{block: make(chan struct{}), inflight: make(chan struct{}, 1)}
			old := startHistorySyncWorker(context.Background(), c, newRecorder(1).dispatch, nil, slog.New(slog.DiscardHandler))
			inst.historySync = old
			old.enqueue(notif(1))
			<-c.inflight

			if err := tc.run(m); err != nil {
				t.Fatal(err)
			}
			select {
			case <-old.done:
			case <-time.After(5 * time.Second):
				t.Fatal("the replaced worker is still running")
			}
			if !tc.rebuilt {
				return
			}
			inst, ok := m.GetInstanceDirect(updateTestID)
			if !ok || inst.historySync == nil || inst.historySync == old || inst.historySync.ctx.Err() != nil {
				t.Fatal("the rebuilt service has no running history sync worker")
			}
		})
	}
}

// While the server copy of a chunk is being deleted, other instances can run,
// but the next chunk of the same instance still waits.
func TestHistorySyncSlotIsFreeDuringDelete(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	slots := make(chan struct{}, 1)
	slow := &fakeHistoryClient{stallDel: make(chan struct{}), inflight: make(chan struct{}, 2)}
	w1 := startHistorySyncWorker(context.Background(), slow, newRecorder(2).dispatch, slots, logger)
	t.Cleanup(func() { <-w1.stop() })
	w1.enqueue(notif(1))
	w1.enqueue(notif(2))
	<-slow.stallDel // chunk 1 is dispatched and its delete hangs
	<-slow.inflight

	r := newRecorder(1)
	w2 := startHistorySyncWorker(context.Background(), &fakeHistoryClient{}, r.dispatch, slots, logger)
	t.Cleanup(func() { <-w2.stop() })
	w2.enqueue(notif(3))
	r.wait(t)

	if len(slow.inflight) != 0 {
		t.Fatal("the next chunk of the same instance started before the delete ended")
	}
}
