package instance

import (
	"context"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/wsapi-chat/wsapi-app/internal/config"
	"github.com/wsapi-chat/wsapi-app/internal/event"
	"github.com/wsapi-chat/wsapi-app/internal/publisher"
	"github.com/wsapi-chat/wsapi-app/internal/server/middleware"
	"github.com/wsapi-chat/wsapi-app/internal/whatsapp"
)

// Instance represents a single managed WhatsApp instance.
type Instance struct {
	ID      string
	Config  config.InstanceConfig
	Service *whatsapp.Service
	Dedup   *event.Dedup
	Logger  *slog.Logger

	// sink is where the event handler delivers. A config update swaps it while
	// events keep arriving, so load it per event instead of capturing it.
	sink atomic.Pointer[eventSink]

	// deleting marks a delete in progress. Guarded by Manager.mu; lookups
	// skip the instance so nothing uses a service that is being torn down.
	deleting bool

	// historySync downloads and dispatches history sync chunks for the
	// current Service. Replaced together with Service; nil before the first
	// service is built.
	historySync *historySyncWorker
}

// stopHistorySync stops the history sync worker, discarding queued chunks.
// The returned channel closes when the worker has exited.
func (i *Instance) stopHistorySync() <-chan struct{} {
	if i.historySync == nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	return i.historySync.stop()
}

// waitHistorySyncStop waits for a stopped worker to exit, for at most
// historySyncStopTimeout. A chunk already in the event handler is finished
// before the worker notices.
func waitHistorySyncStop(ctx context.Context, done <-chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, historySyncStopTimeout)
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// eventSink pairs a publisher with its event filters, so a config update
// replaces both in one step.
type eventSink struct {
	pub     publisher.Publisher
	filters []string
}

// newInstance returns an Instance that delivers to pub, without a service.
func newInstance(id string, cfg config.InstanceConfig, pub publisher.Publisher, logger *slog.Logger) *Instance {
	inst := &Instance{
		ID:     id,
		Config: cfg,
		Dedup:  event.NewDedup(2 * time.Hour),
		Logger: logger,
	}
	inst.setSink(pub, cfg.EventFilters)
	return inst
}

// Publisher returns the instance's current publisher, or nil if it has none.
func (i *Instance) Publisher() publisher.Publisher {
	if s := i.sink.Load(); s != nil {
		return s.pub
	}
	return nil
}

// setSink installs pub and filters and returns the publisher they replace, or
// nil. The caller closes the old one after the swap. An event that loaded it
// just before may still be published on it, which is safe because
// per-instance publishers use shared connections and closing one releases
// nothing.
func (i *Instance) setSink(pub publisher.Publisher, filters []string) publisher.Publisher {
	if old := i.sink.Swap(&eventSink{pub: pub, filters: filters}); old != nil {
		return old.pub
	}
	return nil
}

// deliver publishes evt on the current publisher, after applying the current
// event filters and the message dedup.
func (i *Instance) deliver(ctx context.Context, evt event.Event) {
	s := i.sink.Load()
	if s == nil || s.pub == nil {
		return
	}

	// System events (logged_in, logged_out, login_error,
	// initial_sync_finished) are always delivered.
	if len(s.filters) > 0 && !event.IsSystemEvent(evt.EventType) && !slices.Contains(s.filters, evt.EventType) {
		return
	}

	// Deduplicate message events by whatsmeow message ID to prevent
	// duplicate deliveries (e.g. unavailable message retry flow).
	if msg, ok := evt.Data.(event.MessageEvent); ok && i.Dedup != nil && i.Dedup.Contains(msg.ID) {
		i.Logger.Debug("duplicate message event discarded", "messageId", msg.ID)
		return
	}

	if err := s.pub.Publish(ctx, evt); err != nil {
		i.Logger.Error("failed to publish event", "type", evt.EventType, "error", err)
	}
}

// GetAPIKey returns the instance-level API key, satisfying the
// middleware.Instance interface.
func (i *Instance) GetAPIKey() string {
	return i.Config.APIKey
}

// HasService reports whether the instance has an initialised Service.
func (i *Instance) HasService() bool {
	return i.Service != nil
}

// IsPaired reports whether the instance has a paired WhatsApp device.
func (i *Instance) IsPaired() bool {
	return i.Service != nil && i.Service.IsLoggedIn()
}

// FromContext extracts the *Instance stored in the request context by the
// InstanceAuth middleware. Returns nil if not present.
func FromContext(ctx context.Context) *Instance {
	v, _ := ctx.Value(middleware.InstanceKey).(*Instance)
	return v
}
