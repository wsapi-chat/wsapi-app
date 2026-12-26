package instance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	waEvents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/wsapi-chat/wsapi-app/internal/config"
	"github.com/wsapi-chat/wsapi-app/internal/event"
	"github.com/wsapi-chat/wsapi-app/internal/publisher"
	"github.com/wsapi-chat/wsapi-app/internal/whatsapp"
)

// recordingPublisher keeps the type of every event it receives.
type recordingPublisher struct {
	webhookURL string

	mu     sync.Mutex
	events []string
	closed bool
}

func (p *recordingPublisher) Publish(_ context.Context, evt event.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, evt.EventType)
	return nil
}

func (p *recordingPublisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return nil
}

// recordingFactory mirrors publisher.Factory: with publishEvents=false it wraps
// the target in the real SystemEventsOnlyPublisher. It keeps every target it
// hands out, in order.
type recordingFactory struct {
	mu      sync.Mutex
	created []*recordingPublisher
}

func (f *recordingFactory) Create(id, webhookURL, _ string, publishEvents bool) publisher.Publisher {
	rp := &recordingPublisher{webhookURL: webhookURL}
	f.mu.Lock()
	f.created = append(f.created, rp)
	f.mu.Unlock()
	if !publishEvents {
		return publisher.NewSystemEventsOnlyPublisher(rp, slog.New(slog.DiscardHandler), id)
	}
	return rp
}

func (f *recordingFactory) Close() error { return nil }

const updateTestID = "ins_update"

// newUpdateTestManager returns a manager with one unpaired instance built the
// way the server builds it, so its real event handler is registered.
func newUpdateTestManager(t *testing.T, cfg config.InstanceConfig) (*Manager, *recordingFactory) {
	t.Helper()
	m, fact, _ := newUpdateTestManagerDB(t, cfg)
	return m, fact
}

// newUpdateTestManagerDB also returns the database behind the manager's stores.
func newUpdateTestManagerDB(t *testing.T, cfg config.InstanceConfig) (*Manager, *recordingFactory, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	logger := slog.New(slog.DiscardHandler)
	dsn := "file:" + filepath.Join(t.TempDir(), "test.db") + "?_pragma=foreign_keys(1)"

	container, err := whatsapp.OpenContainer(ctx, "sqlite", dsn, logger)
	if err != nil {
		t.Fatalf("open container: %v", err)
	}
	t.Cleanup(func() { _ = container.Close() })
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := whatsapp.MigrateCustomTables(db, "sqlite"); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	fact := &recordingFactory{}
	m := NewManager(whatsapp.NewInstanceStore(db, "sqlite"), container,
		whatsapp.NewChatStore(db, "sqlite"), whatsapp.NewContactStore(db, "sqlite"),
		whatsapp.NewHistorySyncStore(db, "sqlite"), &config.Config{InstanceMode: "multi"}, fact, logger, logger)
	t.Cleanup(m.Shutdown)

	inst, err := m.CreateInstance(ctx, updateTestID, cfg)
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if inst.Service == nil {
		t.Fatal("instance has no WhatsApp service")
	}
	return m, fact, db
}

// dispatch hands evt to the instance's registered handler, as whatsmeow does.
func dispatch(t *testing.T, m *Manager, evt any) {
	t.Helper()
	inst, ok := m.GetInstanceDirect(updateTestID)
	if !ok {
		t.Error("instance not found")
		return
	}
	inst.Service.Client().DangerousInternals().DispatchEvent(evt) //nolint:staticcheck // only way to emit an event offline
}

func updateConfig(t *testing.T, m *Manager, cfg config.InstanceConfig) {
	t.Helper()
	if err := m.UpdateInstanceConfig(context.Background(), updateTestID, cfg); err != nil {
		t.Fatalf("UpdateInstanceConfig: %v", err)
	}
}

// wantEvents checks what each created publisher received, in creation order.
func wantEvents(t *testing.T, f *recordingFactory, want ...[]string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) != len(want) {
		t.Fatalf("%d publishers created, want %d", len(f.created), len(want))
	}
	for i, p := range f.created {
		p.mu.Lock()
		if !slices.Equal(p.events, want[i]) {
			t.Errorf("publisher %d received %v, want %v", i, p.events, want[i])
		}
		if replaced := i < len(want)-1; p.closed != replaced {
			t.Errorf("publisher %d closed = %v, want %v", i, p.closed, replaced)
		}
		p.mu.Unlock()
	}
}

func textMessage(id string) *waEvents.Message {
	jid := types.NewJID("15550000001", types.DefaultUserServer)
	return &waEvents.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: jid, Sender: jid},
			ID:            id,
			Timestamp:     time.Unix(1700000000, 0),
		},
		Message: &waE2E.Message{Conversation: proto.String("hello")},
	}
}

func pairError() *waEvents.PairError {
	return &waEvents.PairError{
		ID:    types.NewJID("15550000000", types.DefaultUserServer),
		Error: errors.New("test"),
	}
}

func TestUpdateConfigEnablesPublishing(t *testing.T) {
	off, on := false, true
	m, fact := newUpdateTestManager(t, config.InstanceConfig{PublishEvents: &off})
	dispatch(t, m, textMessage("m1"))

	updateConfig(t, m, config.InstanceConfig{PublishEvents: &on})
	dispatch(t, m, textMessage("m2"))

	wantEvents(t, fact, nil, []string{event.TypeMessage})
}

// Disabling must stop data events at once, while system events keep flowing
// through the new publisher.
func TestUpdateConfigDisablesPublishing(t *testing.T) {
	on, off := true, false
	m, fact := newUpdateTestManager(t, config.InstanceConfig{PublishEvents: &on})
	dispatch(t, m, textMessage("m1"))

	updateConfig(t, m, config.InstanceConfig{PublishEvents: &off})
	dispatch(t, m, textMessage("m2"))
	dispatch(t, m, pairError())

	wantEvents(t, fact, []string{event.TypeMessage}, []string{event.TypeLoginError})
}

func TestUpdateConfigChangesWebhook(t *testing.T) {
	m, fact := newUpdateTestManager(t, config.InstanceConfig{WebhookURL: "https://old.example.com/hook"})
	dispatch(t, m, textMessage("m1"))

	updateConfig(t, m, config.InstanceConfig{WebhookURL: "https://new.example.com/hook"})
	dispatch(t, m, textMessage("m2"))
	// Dedup state outlives the update: a repeated message is still dropped.
	dispatch(t, m, textMessage("m1"))
	// logged_out is published on its own path, outside the projector.
	dispatch(t, m, &waEvents.LoggedOut{})

	wantEvents(t, fact, []string{event.TypeMessage}, []string{event.TypeMessage, event.TypeLoggedOut})
	if got := fact.created[1].webhookURL; got != "https://new.example.com/hook" {
		t.Errorf("webhook URL = %q", got)
	}
}

func TestUpdateConfigChangesEventFilters(t *testing.T) {
	m, fact := newUpdateTestManager(t, config.InstanceConfig{EventFilters: []string{event.TypeMessage}})
	dispatch(t, m, textMessage("m1"))

	updateConfig(t, m, config.InstanceConfig{EventFilters: []string{event.TypeChatPresence}})
	dispatch(t, m, textMessage("m2"))
	dispatch(t, m, pairError())

	updateConfig(t, m, config.InstanceConfig{})
	dispatch(t, m, textMessage("m3"))

	wantEvents(t, fact, []string{event.TypeMessage}, []string{event.TypeLoginError}, []string{event.TypeMessage})
}

// A failed save must leave the instance as it was: the caller gets an error, and
// the stored configuration is still the previous one.
func TestUpdateConfigSaveFailureChangesNothing(t *testing.T) {
	m, fact := newUpdateTestManager(t, config.InstanceConfig{APIKey: "old-key", WebhookURL: "https://old.example.com/hook"})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // makes the save fail
	err := m.UpdateInstanceConfig(ctx, updateTestID, config.InstanceConfig{
		APIKey:       "new-key",
		WebhookURL:   "https://new.example.com/hook",
		EventFilters: []string{event.TypeChatPresence},
	})
	if err == nil {
		t.Fatal("expected the save failure to surface")
	}

	inst, _ := m.GetInstanceDirect(updateTestID)
	if inst.Config.APIKey != "old-key" || inst.Config.WebhookURL != "https://old.example.com/hook" || len(inst.Config.EventFilters) != 0 {
		t.Errorf("config changed to %+v", inst.Config)
	}
	// Still delivered, by the original publisher, which is still open.
	dispatch(t, m, textMessage("m1"))
	wantEvents(t, fact, []string{event.TypeMessage})
}

// Updates race with events arriving on the WhatsApp client's goroutine. Every
// event must land on some publisher. Meant to run with -race.
func TestUpdateConfigConcurrentWithEvents(t *testing.T) {
	m, fact := newUpdateTestManager(t, config.InstanceConfig{})

	const n = 200
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range n {
			dispatch(t, m, textMessage(fmt.Sprintf("m%d", i)))
		}
	})
	wg.Go(func() {
		for range 50 {
			if err := m.UpdateInstanceConfig(context.Background(), updateTestID, config.InstanceConfig{}); err != nil {
				t.Errorf("UpdateInstanceConfig: %v", err)
			}
		}
	})
	wg.Wait()

	total := 0
	for _, p := range fact.created {
		total += len(p.events)
	}
	if total != n {
		t.Fatalf("%d events delivered, want %d", total, n)
	}
}
