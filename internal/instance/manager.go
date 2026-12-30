package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waTypes "go.mau.fi/whatsmeow/types"
	waEvents "go.mau.fi/whatsmeow/types/events"

	"github.com/wsapi-chat/wsapi-app/internal/config"
	"github.com/wsapi-chat/wsapi-app/internal/event"
	"github.com/wsapi-chat/wsapi-app/internal/publisher"
	"github.com/wsapi-chat/wsapi-app/internal/server/middleware"
	"github.com/wsapi-chat/wsapi-app/internal/whatsapp"
)

// Manager manages the lifecycle of WhatsApp instances. It keeps a thread-safe
// in-memory map of active instances backed by persistent storage.
type Manager struct {
	mu                 sync.RWMutex
	instances          map[string]*Instance
	store              *whatsapp.InstanceStore
	container          *sqlstore.Container
	chatStore          *whatsapp.ChatStore
	contactStore       *whatsapp.ContactStore
	historySyncStore   *whatsapp.HistorySyncStore
	cfg                *config.Config
	pubFact            publisher.PublisherFactory
	logger             *slog.Logger
	waLogger           *slog.Logger
	mediaDownloadSlots chan struct{}
	historySyncSlots   chan struct{}
}

// NewManager creates a new instance manager.
//
// The media-download and history sync semaphores are built here and shared by
// every instance, so their concurrency caps apply process-wide.
func NewManager(st *whatsapp.InstanceStore, container *sqlstore.Container, chatStore *whatsapp.ChatStore, contactStore *whatsapp.ContactStore, historySyncStore *whatsapp.HistorySyncStore, cfg *config.Config, pubFactory publisher.PublisherFactory, logger, waLogger *slog.Logger) *Manager {
	var mediaSlots chan struct{}
	if cfg.MediaMaxConcurrentDownloads > 0 {
		mediaSlots = make(chan struct{}, cfg.MediaMaxConcurrentDownloads)
	}
	var historySlots chan struct{}
	if cfg.HistorySyncConcurrency > 0 {
		historySlots = make(chan struct{}, cfg.HistorySyncConcurrency)
	}
	return &Manager{
		instances:          make(map[string]*Instance),
		store:              st,
		container:          container,
		chatStore:          chatStore,
		contactStore:       contactStore,
		historySyncStore:   historySyncStore,
		cfg:                cfg,
		pubFact:            pubFactory,
		logger:             logger,
		waLogger:           waLogger,
		mediaDownloadSlots: mediaSlots,
		historySyncSlots:   historySlots,
	}
}

// MediaSlots returns the process-wide media semaphore (nil = unlimited). The HTTP
// media gate takes slots from it for sends; /media/download takes them inside
// MediaService, so both kinds of work share one cap.
func (m *Manager) MediaSlots() chan struct{} {
	return m.mediaDownloadSlots
}

// GetInstance returns the instance with the given ID. It satisfies the
// middleware.InstanceResolver interface so the middleware can look up
// instances and validate their API keys.
func (m *Manager) GetInstance(id string) (middleware.Instance, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	inst, ok := m.lookup(id)
	if !ok {
		return nil, false
	}
	return inst, true
}

// lookup returns the instance unless a delete is in progress. Callers must
// hold m.mu.
func (m *Manager) lookup(id string) (*Instance, bool) {
	inst, ok := m.instances[id]
	if !ok || inst.deleting {
		return nil, false
	}
	return inst, true
}

// GetInstanceDirect returns the concrete *Instance (for use outside the
// middleware resolution path).
func (m *Manager) GetInstanceDirect(id string) (*Instance, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lookup(id)
}

// ListInstances returns a snapshot of all active instances.
func (m *Manager) ListInstances() []*Instance {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Instance, 0, len(m.instances))
	for _, inst := range m.instances {
		out = append(out, inst)
	}
	return out
}

// applyDefaults fills empty/nil fields in cfg from global defaults.
func (m *Manager) applyDefaults(cfg *config.InstanceConfig) {
	d := &m.cfg.InstanceDefaults
	if cfg.APIKey == "" {
		cfg.APIKey = d.APIKey
	}
	if cfg.WebhookURL == "" {
		cfg.WebhookURL = d.WebhookURL
	}
	if cfg.SigningSecret == "" {
		cfg.SigningSecret = d.SigningSecret
	}
	if len(cfg.EventFilters) == 0 {
		cfg.EventFilters = d.EventFilters
	}
	if cfg.HistorySync == nil {
		cfg.HistorySync = d.HistorySync
	}
	if cfg.PublishEvents == nil {
		cfg.PublishEvents = d.PublishEvents
	}
}

// publishEventsEnabled reports whether the instance should publish events.
// Unset (nil) means enabled, so instances that never set the flag — including
// every instance created before it existed — keep publishing.
func publishEventsEnabled(cfg *config.InstanceConfig) bool {
	return cfg.PublishEvents == nil || *cfg.PublishEvents
}

// logConfigResolution logs which fields use global defaults vs instance overrides.
func (m *Manager) logConfigResolution(action, id string, cfg *config.InstanceConfig) {
	d := &m.cfg.InstanceDefaults
	var defaultFields, instanceFields []string

	if cfg.WebhookURL == "" || cfg.WebhookURL == d.WebhookURL {
		if d.WebhookURL != "" {
			defaultFields = append(defaultFields, "webhookUrl")
		}
	} else {
		instanceFields = append(instanceFields, "webhookUrl")
	}
	if cfg.SigningSecret == "" || cfg.SigningSecret == d.SigningSecret {
		if d.SigningSecret != "" {
			defaultFields = append(defaultFields, "signingSecret")
		}
	} else {
		instanceFields = append(instanceFields, "signingSecret")
	}
	if len(cfg.EventFilters) == 0 {
		if len(d.EventFilters) > 0 {
			defaultFields = append(defaultFields, "eventFilters")
		}
	} else {
		instanceFields = append(instanceFields, "eventFilters")
	}
	if cfg.APIKey != "" && cfg.APIKey != d.APIKey {
		instanceFields = append(instanceFields, "apiKey")
	} else if d.APIKey != "" {
		defaultFields = append(defaultFields, "apiKey")
	}
	if cfg.HistorySync != nil {
		instanceFields = append(instanceFields, "historySync")
	} else if d.HistorySync != nil {
		defaultFields = append(defaultFields, "historySync")
	}

	if len(defaultFields) > 0 {
		m.logger.Debug(action+" using global defaults", "id", id, "fields", defaultFields)
	}
	if len(instanceFields) > 0 {
		m.logger.Debug(action+" using overrides", "id", id, "fields", instanceFields)
	}
}

// CreateInstance creates a new instance, persists it, and registers it in memory.
func (m *Manager) CreateInstance(ctx context.Context, id string, cfg config.InstanceConfig) (*Instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, exists := m.instances[id]; exists {
		// Deliberately not "already exists": a caller that treats that as
		// "adopt it" would claim an instance about to be dropped.
		if existing.deleting {
			return nil, fmt.Errorf("instance %s is being deleted", id)
		}
		return nil, fmt.Errorf("instance %s already exists", id)
	}

	m.logConfigResolution("instance create", id, &cfg)
	m.applyDefaults(&cfg)

	// Strip system events — they are always delivered and must not
	// appear in user-configured filter lists.
	cfg.EventFilters = event.StripSystemEvents(cfg.EventFilters)

	// Persist to store.
	rec := whatsapp.InstanceRecord{
		ID:            id,
		APIKey:        cfg.APIKey,
		WebhookURL:    cfg.WebhookURL,
		SigningSecret: cfg.SigningSecret,
		EventFilters:  cfg.EventFilters,
		HistorySync:   cfg.HistorySync,
		PublishEvents: cfg.PublishEvents,
	}
	if err := m.store.SaveInstance(ctx, rec); err != nil {
		return nil, fmt.Errorf("persist instance: %w", err)
	}

	inst := m.buildInstance(ctx, id, "", cfg)
	m.instances[id] = inst
	m.logger.Info("instance created", "id", id)
	return inst, nil
}

// Bounds for a delete once it has started. They replace the caller's deadline:
// see DeleteInstance.
const (
	deleteTimeout = 2 * time.Minute
	logoutTimeout = 30 * time.Second
)

// ErrDeleteInProgress means another delete of the same instance is still
// running. The caller should retry later: once that delete lands, a retry
// returns success.
var ErrDeleteInProgress = errors.New("instance is being deleted")

// DeleteInstance removes an instance from memory and persistent storage.
//
// The delete runs on its own deadline, not the caller's. Once teardown has
// started, giving up halfway is the worst outcome: the publisher is closed and
// the device may be gone, but the row and the map entry survive, so the
// instance still looks alive and nothing retries the delete. A caller that
// times out (it may give up after a few seconds, and a WhatsApp logout can
// take longer) has stopped listening; the delete still has to finish.
func (m *Manager) DeleteInstance(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimeout)
	defer cancel()

	m.mu.Lock()
	inst, present := m.instances[id]
	if present && inst.deleting {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrDeleteInProgress, id)
	}
	if present {
		inst.deleting = true
	}
	m.mu.Unlock()

	// Teardown and the store delete run unlocked. The WhatsApp logout is a
	// network call and the device delete cascades over the account's history,
	// so holding the manager lock across them blocks every other instance on
	// this node for that whole time.
	err := m.teardownAndDelete(ctx, id, inst, present)

	m.mu.Lock()
	if err != nil {
		// Leave the entry in place: it is the handle the next attempt needs.
		if present {
			inst.deleting = false
		}
		m.mu.Unlock()
		return err
	}
	delete(m.instances, id)
	m.mu.Unlock()

	m.logger.Info("instance deleted", "id", id)
	return nil
}

// deviceService is the part of *whatsapp.Service unlinkDevice needs.
type deviceService interface {
	IsLoggedIn() bool
	Disconnect()
	DeleteDevice()
}

// unlinkDevice logs the device out of WhatsApp if it is logged in, and leaves
// the service disconnected for good. It reports whether it was logged in.
func unlinkDevice(ctx context.Context, svc deviceService, logout func(context.Context) error, logger *slog.Logger) bool {
	if !svc.IsLoggedIn() {
		svc.DeleteDevice()
		return false
	}
	// Bounded separately so a stalled logout still leaves time for the store
	// delete that follows.
	ctx, cancel := context.WithTimeout(ctx, logoutTimeout)
	defer cancel()
	if err := logout(ctx); err != nil {
		logger.Warn("logout before delete failed, forcing disconnect", "error", err)
		svc.DeleteDevice()
		return true
	}
	// A successful logout only disconnects the client. If the connection
	// dropped meanwhile, whatsmeow may already be reconnecting, and with the
	// device gone that loop would fail forever.
	svc.Disconnect()
	return true
}

// teardownAndDelete releases the instance's runtime resources and removes its
// row. It must run without m.mu held.
func (m *Manager) teardownAndDelete(ctx context.Context, id string, inst *Instance, present bool) error {
	// A missing map entry is not a reason to stop. The store row may still be
	// there, and this call is the only thing that can clear it.
	if present {
		// Stop history sync first so no chunk writes to stores being deleted.
		waitHistorySyncStop(ctx, inst.stopHistorySync())

		// Log out from WhatsApp to unlink the device, then clean up.
		wasLoggedIn := false
		if inst.Service != nil {
			wasLoggedIn = unlinkDevice(ctx, inst.Service, inst.Service.Session.Logout, inst.Logger)
		}

		// client.Logout() does not emit a LoggedOut event, so publish
		// explicitly before closing the publisher.
		pub := inst.Publisher()
		if wasLoggedIn && pub != nil {
			logoutEvt := event.NewEvent(id, event.TypeLoggedOut, event.SessionLoggedOutEvent{
				Reason: "instance_deleted",
			})
			if err := pub.Publish(ctx, logoutEvt); err != nil {
				inst.Logger.Error("failed to publish logout event", "error", err)
			}
		}
		if pub != nil {
			_ = pub.Close()
		}
		if inst.Dedup != nil {
			inst.Dedup.Close()
		}
	}

	// Store first, map second. The map entry is the only handle on this
	// instance, so dropping it before the row is gone strands the row: every
	// later delete returns at the map lookup and never reaches the store.
	if err := m.store.DeleteInstance(ctx, id); err != nil && !errors.Is(err, whatsapp.ErrInstanceNotFound) {
		return fmt.Errorf("delete instance from store: %w", err)
	}
	return nil
}

// UpdateInstanceConfig persists a new configuration for an existing instance
// and then replaces its publisher and event filters. Events that arrive
// afterwards use the new ones; no restart is needed. If persisting fails, the
// instance keeps running with its previous configuration.
func (m *Manager) UpdateInstanceConfig(ctx context.Context, id string, cfg config.InstanceConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, ok := m.lookup(id)
	if !ok {
		return fmt.Errorf("instance %s not found", id)
	}

	m.logConfigResolution("instance update", id, &cfg)
	m.applyDefaults(&cfg)

	// Strip system events — they are always delivered and must not
	// appear in user-configured filter lists.
	cfg.EventFilters = event.StripSystemEvents(cfg.EventFilters)

	// Persist first, so a failed update changes nothing.
	rec := whatsapp.InstanceRecord{
		ID:            id,
		APIKey:        cfg.APIKey,
		WebhookURL:    cfg.WebhookURL,
		SigningSecret: cfg.SigningSecret,
		EventFilters:  cfg.EventFilters,
		HistorySync:   cfg.HistorySync,
		PublishEvents: cfg.PublishEvents,
	}
	if err := m.store.SaveInstance(ctx, rec); err != nil {
		return fmt.Errorf("persist instance update: %w", err)
	}

	inst.Config = cfg
	pub := m.pubFact.Create(id, cfg.WebhookURL, cfg.SigningSecret, publishEventsEnabled(&cfg))
	// Swap before closing, so the event handler never picks up a publisher
	// that is already closed.
	if old := inst.setSink(pub, cfg.EventFilters); old != nil {
		_ = old.Close()
	}

	m.logger.Info("instance config updated", "id", id)
	return nil
}

// SingleInstanceID is the fixed instance ID used in single-instance mode.
const SingleInstanceID = "default"

// EnsureSingleInstance provisions or refreshes the "default" instance for
// single-instance mode. It uses whatsmeow's GetFirstDevice to resolve the
// device session directly, bypassing the wsapi store entirely.
func (m *Manager) EnsureSingleInstance(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Use whatsmeow's GetFirstDevice — returns existing device or creates new.
	device, err := m.container.GetFirstDevice(ctx)
	if err != nil {
		return fmt.Errorf("get first device: %w", err)
	}

	var deviceID string
	if device.ID != nil {
		deviceID = device.ID.String()
	}

	// Build config entirely from current InstanceDefaults.
	cfg := m.cfg.InstanceDefaults
	cfg.EventFilters = event.StripSystemEvents(cfg.EventFilters)

	inst := m.buildInstance(ctx, SingleInstanceID, deviceID, cfg)
	m.instances[SingleInstanceID] = inst

	m.logger.Info("single instance ready", "id", SingleInstanceID)
	return nil
}

// RestoreInstances loads all persisted instance records and re-creates their
// in-memory representation. Intended to be called once at startup.
func (m *Manager) RestoreInstances(ctx context.Context) error {
	records, err := m.store.ListInstances(ctx)
	if err != nil {
		return fmt.Errorf("list instances from store: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	for _, rec := range records {
		cfg := config.InstanceConfig{
			APIKey:        rec.APIKey,
			WebhookURL:    rec.WebhookURL,
			SigningSecret: rec.SigningSecret,
			EventFilters:  rec.EventFilters,
			HistorySync:   rec.HistorySync,
			PublishEvents: rec.PublishEvents,
		}

		m.applyDefaults(&cfg)

		inst := m.buildInstance(ctx, rec.ID, rec.DeviceID, cfg)
		m.instances[rec.ID] = inst
		m.logger.Info("instance restored", "id", rec.ID)
	}

	m.logger.Info("instance restore complete", "count", len(records))
	return nil
}

// RestartInstance tears down and re-creates an instance's runtime resources
// (publisher, future WhatsApp service) without changing its persisted config.
func (m *Manager) RestartInstance(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, ok := m.lookup(id)
	if !ok {
		return fmt.Errorf("instance %s not found", id)
	}

	// Close old resources.
	inst.stopHistorySync()
	if inst.Service != nil {
		inst.Service.Disconnect()
	}
	if pub := inst.Publisher(); pub != nil {
		_ = pub.Close()
	}
	if inst.Dedup != nil {
		inst.Dedup.Close()
	}

	// Rebuild with same config — use existing device JID if available.
	deviceID := ""
	if inst.Service != nil {
		deviceID = inst.Service.GetDeviceJID()
	}
	rebuilt := m.buildInstance(ctx, id, deviceID, inst.Config)
	m.instances[id] = rebuilt

	m.logger.Info("instance restarted", "id", id)
	return nil
}

// HandleLogout persists the logout state for an instance, publishes a
// logged_out event, and rebuilds the WhatsApp service with a fresh device
// store. This must be called when the user logs out via the API, because
// client.Logout() does not emit a LoggedOut event. The rebuild mirrors what
// the *waEvents.LoggedOut handler does, so a subsequent re-pair starts from
// a clean *whatsmeow.Client and avoids "invalid use of deleted device".
func (m *Manager) HandleLogout(ctx context.Context, id string) {
	if m.store != nil {
		if err := m.store.UpdateDeviceState(ctx, id, "", false); err != nil {
			m.logger.Error("failed to persist API logout state", "id", id, "error", err)
		}
	}

	m.mu.RLock()
	inst, ok := m.lookup(id)
	m.mu.RUnlock()
	var pub publisher.Publisher
	if ok {
		pub = inst.Publisher()
	}
	if pub != nil {
		logoutEvt := event.NewEvent(id, event.TypeLoggedOut, event.SessionLoggedOutEvent{
			Reason: "api_logout",
		})
		if err := pub.Publish(ctx, logoutEvt); err != nil {
			m.logger.Error("failed to publish logout event", "id", id, "error", err)
		}
	}

	m.rebuildInstanceService(id)
}

// Shutdown gracefully closes all active instances and their resources.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for id, inst := range m.instances {
		inst.stopHistorySync()
		if inst.Service != nil {
			inst.Service.Disconnect()
		}
		if pub := inst.Publisher(); pub != nil {
			_ = pub.Close()
		}
		if inst.Dedup != nil {
			inst.Dedup.Close()
		}
		m.logger.Info("instance shut down", "id", id)
	}

	m.instances = make(map[string]*Instance)
	m.logger.Info("all instances shut down")
}

// buildInstance creates an Instance struct from a config, including the
// WhatsApp service and event handler. deviceID may be empty for new instances.
// Must be called with m.mu held (or during init before the manager is shared).
func (m *Manager) buildInstance(ctx context.Context, id, deviceID string, cfg config.InstanceConfig) *Instance {
	instLogger := m.logger.With("instanceId", id)
	pub := m.pubFact.Create(id, cfg.WebhookURL, cfg.SigningSecret, publishEventsEnabled(&cfg))
	inst := newInstance(id, cfg, pub, instLogger)

	if err := m.initService(ctx, inst, deviceID); err != nil {
		instLogger.Error("failed to create whatsapp service", "error", err)
	}

	return inst
}

// initService creates a new WhatsApp service for the given instance and
// registers the event handler. deviceID may be empty for new/unlinked instances.
// On success the instance's Service field is replaced with the new service.
func (m *Manager) initService(ctx context.Context, inst *Instance, deviceID string) error {
	id := inst.ID
	instLogger := inst.Logger
	cfg := inst.Config

	waInstLogger := m.waLogger.With("instanceId", id)
	svc, err := whatsapp.NewService(ctx, m.container, deviceID, instLogger, waInstLogger, m.chatStore, m.contactStore, m.historySyncStore, m.cfg.MediaMaxFileSizeBytes(), m.mediaDownloadSlots, m.cfg.Whatsmeow.SendTimeoutDuration())
	if err != nil {
		return fmt.Errorf("create whatsapp service: %w", err)
	}
	svc.SetPairClient(m.cfg.Whatsmeow.PairClientType, m.cfg.Whatsmeow.PairClientOS)
	// Read at pairing time, so a settings change before pairing is honoured.
	svc.LimitHistoryUnless(func() bool {
		return inst.Config.HistorySync != nil && *inst.Config.HistorySync
	})
	if n := m.cfg.Whatsmeow.MaxParallelRetryReceipts; n > 0 {
		svc.SetMaxParallelRetryReceipts(n)
	}
	inst.Service = svc

	// History sync chunks are downloaded by our own worker, one at a time
	// with synchronous storage; see historySyncWorker.
	svc.Client().ManualHistorySyncDownload = true

	// Register the event handler that tracks chats and projects/publishes events.
	pctx := &event.ProjectorContext{Client: svc.Client(), InstanceID: id, Logger: instLogger}
	chatStore := m.chatStore
	contactStore := m.contactStore
	historySyncStore := m.historySyncStore
	waClient := svc.Client()
	var appStateRecoveryLock sync.Mutex
	appStateFullSyncAttempted := make(map[appstate.WAPatchName]time.Time) // in-memory, resets on restart
	appStateRecoveryAttempted := make(map[appstate.WAPatchName]time.Time) // in-memory, 48h cooldown
	initialSyncPublished := &sync.Once{}
	historySyncEnabled := cfg.HistorySync != nil && *cfg.HistorySync
	var histWorker *historySyncWorker
	handler := func(evt interface{}) {
		// Only queue here: downloading would block live messages.
		if msg, ok := evt.(*waEvents.Message); ok {
			if notif := historySyncNotification(msg); notif != nil {
				histWorker.enqueue(notif)
			}
		}

		// Track chats from incoming events before projecting.
		// ourJID is resolved dynamically since it's nil until pairing completes.
		if ourJID := svc.GetDeviceJID(); ourJID != "" {
			switch e := evt.(type) {
			case *waEvents.HistorySync:
				// Chunk sizes drive memory use (whatsmeow inflates each one fully);
				// logged so an OOM during pairing can be traced to its payload.
				instLogger.Info("history sync chunk received",
					"syncType", e.Data.GetSyncType().String(),
					"chunkOrder", e.Data.GetChunkOrder(),
					"progress", e.Data.GetProgress(),
					"compressedBytes", e.Notification.GetFileLength(),
					"conversations", len(e.Data.GetConversations()),
					"historySyncEnabled", historySyncEnabled,
				)
				if e.Data.SyncType != nil {
					syncType := *e.Data.SyncType
					if syncType == waHistorySync.HistorySync_INITIAL_BOOTSTRAP ||
						syncType == waHistorySync.HistorySync_FULL ||
						syncType == waHistorySync.HistorySync_RECENT {
						for _, conv := range e.Data.Conversations {
							if conv == nil {
								continue
							}
							chatJID, parseErr := waTypes.ParseJID(conv.GetID())
							if parseErr != nil {
								continue
							}
							// Resolve LIDs to phone-based JIDs to avoid duplicates.
							// Skip status broadcast and unresolvable LIDs.
							chatJID = resolveLID(chatJID, waClient)
							if chatJID.Server == waTypes.HiddenUserServer || skipChat(chatJID) {
								continue
							}
							rec := whatsapp.ChatRecord{
								OurJID:  ourJID,
								ChatJID: chatJID.String(),
								IsGroup: chatJID.Server == waTypes.GroupServer,
							}
							if ts := conv.GetConversationTimestamp(); ts > 0 {
								rec.LastActivity = time.Unix(int64(ts), 0)
							}
							_ = chatStore.Upsert(context.Background(), rec)
						}

						// Cache projected messages when history sync is enabled.
						if historySyncEnabled {
							cacheHistorySyncMessages(waClient, e, ourJID, historySyncStore, pctx, instLogger)

							// RECENT with progress >= 100 is the last message-carrying
							// history sync during initial pairing. Publish initial_sync_finished
							// once all messages have been cached so consumers can flush.
							if syncType == waHistorySync.HistorySync_RECENT && e.Data.GetProgress() >= 100 {
								initialSyncPublished.Do(func() {
									syncEvt := event.NewEvent(id, event.TypeInitialSyncFinished, event.InitialSyncFinishedEvent{})
									inst.deliver(context.Background(), syncEvt)
								})
							}
						}
					}
				}
			case *waEvents.Message:
				chatJID := resolveLID(e.Info.Chat, waClient)
				if chatJID.Server == waTypes.HiddenUserServer || skipChat(chatJID) {
					break
				}
				rec := whatsapp.ChatRecord{
					OurJID:       ourJID,
					ChatJID:      chatJID.String(),
					IsGroup:      chatJID.Server == waTypes.GroupServer,
					LastActivity: e.Info.Timestamp,
				}
				_ = chatStore.Upsert(context.Background(), rec)
			case *waEvents.DeleteChat:
				delJID := resolveLID(e.JID, waClient)
				if delJID.Server == waTypes.HiddenUserServer {
					break
				}
				_ = chatStore.Delete(context.Background(), ourJID, delJID.String())
			case *waEvents.Contact:
				if e.Action != nil {
					contactJID := resolveLID(e.JID, waClient)
					if contactJID.Server == waTypes.HiddenUserServer {
						break
					}
					rec := whatsapp.ContactRecord{
						OurJID:             ourJID,
						ContactJID:         contactJID.String(),
						FirstName:          e.Action.GetFirstName(),
						FullName:           e.Action.GetFullName(),
						InPhoneAddressBook: e.Action.GetSaveOnPrimaryAddressbook(),
					}
					if lidStr := e.Action.GetLidJID(); lidStr != "" {
						rec.ContactLID = lidStr
					}
					_ = contactStore.Upsert(context.Background(), rec)
				}
			}
		}

		// Track device state changes (login/logout).
		switch e := evt.(type) {
		case *waEvents.PairSuccess:
			// Reset the initial sync flag so a new pairing can fire the event again.
			initialSyncPublished = &sync.Once{}
			if m.store != nil {
				deviceJID := e.ID.String()
				if err := m.store.UpdateDeviceState(context.Background(), id, deviceJID, true); err != nil {
					instLogger.Error("failed to persist login state", "error", err)
				}
			}
		case *waEvents.LoggedOut:
			instLogger.Info("device logged out", "reason", e.Reason.String())
			if m.store != nil {
				if err := m.store.UpdateDeviceState(context.Background(), id, "", false); err != nil {
					instLogger.Error("failed to persist logout state", "error", err)
				}
			}
			// Publish logged_out directly rather than relying on the projector
			// pipeline below. During a 401-on-connect the handler queue may
			// shut down before Part 3 completes; publishing here guarantees
			// delivery. The return skips Part 3 to prevent double publish.
			logoutEvt := event.NewEvent(id, event.TypeLoggedOut, event.SessionLoggedOutEvent{
				Reason: e.Reason.String(),
			})
			inst.deliver(context.Background(), logoutEvt)
			// Rebuild the service with a fresh device store so re-pairing
			// works without FK constraint violations. This runs async because
			// we are inside the old client's event handler goroutine.
			go m.rebuildInstanceService(id)
			return
		case *waEvents.AppStateSyncComplete:
			// Any successful sync (recovery or regular) clears the
			// cooldowns that were set during escalation, so the next
			// failure gets a fresh full-sync → recovery cycle.
			appStateRecoveryLock.Lock()
			delete(appStateFullSyncAttempted, e.Name)
			delete(appStateRecoveryAttempted, e.Name)
			appStateRecoveryLock.Unlock()
			instLogger.Info("app state sync completed",
				"name", string(e.Name), "version", e.Version, "recovery", e.Recovery)
		case *waEvents.AppStateSyncError:
			appStateRecoveryLock.Lock()
			lastRecovery := appStateRecoveryAttempted[e.Name]
			lastFullSync := appStateFullSyncAttempted[e.Name]

			if !lastRecovery.IsZero() && time.Since(lastRecovery) < 48*time.Hour {
				instLogger.Debug("app state sync failed, recovery already attempted",
					"name", string(e.Name), "error", e.Error,
					"last_recovery", lastRecovery, "last_full_sync", lastFullSync)
				appStateRecoveryLock.Unlock()
			} else if !e.FullSync {
				if !lastFullSync.IsZero() {
					instLogger.Debug("app state sync failed, full sync already attempted",
						"name", string(e.Name), "error", e.Error, "last_full_sync", lastFullSync)
					appStateRecoveryLock.Unlock()
				} else {
					appStateFullSyncAttempted[e.Name] = time.Now()
					appStateRecoveryLock.Unlock()
					instLogger.Info("app state partial sync failed, trying full sync",
						"name", string(e.Name), "error", e.Error)
					go func() {
						if err := waClient.FetchAppState(context.Background(), e.Name, true, false); err != nil {
							instLogger.Error("full app state sync failed", "name", string(e.Name), "error", err)
						} else {
							instLogger.Info("full app state sync succeeded", "name", string(e.Name))
						}
					}()
				}
			} else {
				appStateRecoveryAttempted[e.Name] = time.Now()
				appStateRecoveryLock.Unlock()
				instLogger.Info("app state full sync failed, requesting peer recovery",
					"name", string(e.Name), "error", e.Error)
				go recoverAppState(waClient, e.Name, instLogger)
			}
		}

		// Project and publish.
		projected, ok := event.Project(evt, pctx)
		if !ok {
			return
		}

		// A config update can replace the filters and the publisher while this
		// handler keeps running, so deliver reads them per event.
		inst.deliver(context.Background(), projected)
	}
	histWorker = startHistorySyncWorker(waClient.BackgroundEventCtx, waClient, func(e *waEvents.HistorySync) { handler(e) }, m.historySyncSlots, instLogger)
	inst.historySync = histWorker
	svc.AddEventHandler(handler)

	// Auto-connect if the device has been paired.
	if deviceID != "" {
		if err := svc.Connect(); err != nil {
			instLogger.Error("failed to connect whatsapp", "error", err)
		}
	}

	return nil
}

// rebuildInstanceService replaces the WhatsApp service on an existing instance
// with a fresh device store. Called after a server-side logout so re-pairing
// starts clean without FK constraint violations from stale device data.
func (m *Manager) rebuildInstanceService(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	inst, ok := m.lookup(id)
	if !ok {
		return
	}

	// Disconnect the old client before replacing.
	inst.stopHistorySync()
	if inst.Service != nil {
		inst.Service.Disconnect()
	}

	if err := m.initService(context.Background(), inst, ""); err != nil {
		inst.Logger.Error("failed to rebuild service after logout", "error", err)
	} else {
		inst.Logger.Info("service rebuilt after server-side logout")
	}
}

// isBroadcast returns true if the JID is a broadcast JID (status broadcast
// or broadcast list), which should not be tracked as a chat.
func skipChat(jid waTypes.JID) bool {
	return jid.Server == waTypes.BroadcastServer || jid.User == "0"
}

// historyCacheTTL is how long a cached chunk stays available to flush. It runs
// from the moment each chunk is cached, and chunks are cached one at a time and
// in turns with other instances, so it has to outlast the whole sync: the first
// chunks must still be there when initial_sync_finished is published.
const historyCacheTTL = 24 * time.Hour

// cacheHistorySyncMessages projects and caches history sync messages into the
// wsapi_history_sync_messages table for later flushing via the API.
func cacheHistorySyncMessages(client *whatsmeow.Client, e *waEvents.HistorySync, ourJID string, store *whatsapp.HistorySyncStore, pctx *event.ProjectorContext, logger *slog.Logger) {
	expireAt := time.Now().Add(historyCacheTTL)

	for _, conv := range e.Data.Conversations {
		if conv == nil {
			continue
		}

		chatJID, err := waTypes.ParseJID(conv.GetID())
		if err != nil {
			continue
		}

		chatJID = resolveLID(chatJID, client)
		if chatJID.Server == waTypes.HiddenUserServer || skipChat(chatJID) {
			continue
		}

		convMessages := conv.GetMessages()
		if len(convMessages) == 0 {
			continue
		}

		var messages []event.MessageEvent
		for _, msg := range convMessages {
			waMsg, err := client.ParseWebMessage(chatJID, msg.GetMessage())
			if err != nil {
				continue
			}

			_, data, publish := event.ProjectMessage(waMsg, pctx)
			if !publish {
				continue
			}

			msgEvt, ok := data.(event.MessageEvent)
			if !ok || msgEvt.Type == "unknown" {
				continue
			}

			messages = append(messages, msgEvt)
		}

		if len(messages) == 0 {
			continue
		}

		jsonBytes, err := json.Marshal(messages)
		if err != nil {
			logger.Error("history sync cache: marshal messages", "chatJid", chatJID.String(), "error", err)
			continue
		}

		if err := store.Insert(context.Background(), ourJID, chatJID.String(), string(jsonBytes), expireAt); err != nil {
			logger.Error("history sync cache: insert", "chatJid", chatJID.String(), "error", err)
		}
	}
}

// recoverAppState sends a peer recovery request for the given app state
// collection. whatsmeow's BuildAppStateRecoveryRequest builds a
// PeerDataOperationRequestMessage asking the primary device for a fresh
// unencrypted snapshot of the collection, bypassing the corrupted patch chain.
// The response is handled automatically by whatsmeow (handleAppStateRecovery)
// and emits AppStateSyncComplete{Recovery: true} on success.
func recoverAppState(client *whatsmeow.Client, name appstate.WAPatchName, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	msg := whatsmeow.BuildAppStateRecoveryRequest(name)
	resp, err := client.SendPeerMessage(ctx, msg)
	if err != nil {
		logger.Error("failed to send app state recovery request", "name", string(name), "error", err)
		return
	}
	logger.Info("app state recovery request sent to primary device",
		"name", string(name), "message_id", resp.ID, "message_ts", resp.Timestamp)
}

// resolveLID converts a LID-based JID to a phone-based JID using the device's
// LID mapping store. If the JID is not a LID or resolution fails, the original
// JID is returned unchanged.
func resolveLID(jid waTypes.JID, client *whatsmeow.Client) waTypes.JID {
	if jid.Server != waTypes.HiddenUserServer {
		return jid
	}
	pn, err := client.Store.GetAltJID(context.Background(), jid)
	if err != nil || pn.User == "" {
		return jid
	}
	return pn
}
