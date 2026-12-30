package whatsapp

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"

	_ "github.com/lib/pq"
	_ "modernc.org/sqlite"
)

// Service wraps a whatsmeow client and exposes domain-specific sub-services.
type Service struct {
	client    *whatsmeow.Client
	gate      *connGate
	container *sqlstore.Container
	logger    *slog.Logger

	Messages    *MessageService
	Groups      *GroupService
	Communities *CommunityService
	Contacts    *ContactService
	Chats       *ChatService
	Account     *UserMeService
	Users       *UserService
	Media       *MediaService
	Session     *SessionService
	Calls       *CallService
	Newsletters *NewsletterService
	Status      *StatusService
	HistorySync *HistorySyncService
}

// NewService creates a whatsmeow-backed Service. If deviceID is non-empty the
// existing device store is loaded; otherwise a new device is created.
//
// mediaDownloadSlots, when non-nil, is a process-wide channel shared by every
// Service to cap the number of concurrent /media/download operations (the
// HTTP media gate takes slots from the same channel for media sends). Pass nil
// to leave concurrency unbounded.
func NewService(ctx context.Context, container *sqlstore.Container, deviceID string, logger, waLogger *slog.Logger, chatStore *ChatStore, contactStore *ContactStore, historySyncStore *HistorySyncStore, maxMediaFileSize int64, mediaDownloadSlots chan struct{}, sendTimeout time.Duration) (*Service, error) {
	var deviceStore *store.Device

	if deviceID != "" {
		did, err := parseJID(deviceID)
		if err != nil {
			return nil, fmt.Errorf("parse device ID: %w", err)
		}
		deviceStore, err = container.GetDevice(ctx, did)
		if err != nil {
			logger.Warn("device not found, creating new", "deviceId", deviceID, "error", err)
			deviceStore = container.NewDevice()
		}
		if deviceStore == nil {
			logger.Warn("device store is nil, creating new", "deviceId", deviceID)
			deviceStore = container.NewDevice()
		}
	} else {
		deviceStore = container.NewDevice()
	}

	waClient := whatsmeow.NewClient(deviceStore, NewSlogAdapter(waLogger))
	waClient.EmitAppStateEventsOnFullSync = true

	gate := newConnGate(waClient)

	svc := &Service{
		client:    waClient,
		gate:      gate,
		container: container,
		logger:    logger,
	}

	svc.Messages = &MessageService{client: waClient, logger: logger, sendTimeout: sendTimeout}
	svc.Groups = &GroupService{client: waClient, logger: logger}
	svc.Communities = &CommunityService{client: waClient, logger: logger}
	svc.Contacts = &ContactService{client: waClient, logger: logger, contactStore: contactStore}
	svc.Chats = &ChatService{client: waClient, logger: logger, chatStore: chatStore, queryTimeout: sendTimeout, sendPeer: waClient.SendPeerMessage}
	svc.Account = &UserMeService{client: waClient, logger: logger}
	svc.Users = &UserService{client: waClient, logger: logger}
	svc.Media = &MediaService{dl: clientDownloader{client: waClient}, logger: logger, maxFileSize: maxMediaFileSize, slots: mediaDownloadSlots}
	svc.Session = &SessionService{client: waClient, gate: gate, logger: logger}
	// Passkey pairing state is tracked from the client's own event stream so
	// it works for QR and pair-code pairings alike.
	waClient.AddEventHandler(svc.Session.handlePasskeyEvent)
	svc.Calls = &CallService{client: waClient, logger: logger}
	svc.Newsletters = &NewsletterService{client: waClient, logger: logger}
	svc.Status = &StatusService{client: waClient, logger: logger}
	svc.HistorySync = &HistorySyncService{client: waClient, logger: logger, store: historySyncStore}

	return svc, nil
}

// MaxMediaFileSize is the per-file media size cap in bytes for sends and
// downloads (0 = no limit).
func (s *Service) MaxMediaFileSize() int64 {
	if s == nil || s.Media == nil {
		return 0
	}
	return s.Media.maxFileSize
}

// SetMaxParallelRetryReceipts caps the number of retry-receipt handlers that
// run concurrently on this client. n <= 0 means unlimited (the whatsmeow
// default). Must be called before Connect to avoid data races.
func (s *Service) SetMaxParallelRetryReceipts(n int) {
	s.client.SetMaxParallelRetryReceiptHandling(int64(n))
}

// SetPairClient configures the pair client type and OS used during pairing.
// This sets both the session-level fields (for phone code pairing) and the
// global store.DeviceProps (for QR pairing) to keep them consistent.
func (s *Service) SetPairClient(clientType, clientOS string) {
	s.Session.pairClientType = clientType
	s.Session.pairClientOS = clientOS

	// Set global DeviceProps for QR pairing.
	info := s.Session.resolvePairClient()
	store.SetOSInfo(clientOS, store.GetWAVersion())
	store.DeviceProps.PlatformType = info.platformType.Enum()
}

// Client returns the underlying whatsmeow client.
func (s *Service) Client() *whatsmeow.Client {
	return s.client
}

// Connect establishes the WhatsApp connection.
//
// For a paired device, a first attempt that fails with a retryable error
// (network, DNS, 5xx) keeps retrying in the background, as an established
// connection does after a drop, and Connect returns nil. Without this, an
// instance whose first attempt fails at startup stays disconnected until it
// is restarted. Unpaired devices get the error back so the caller can report it.
func (s *Service) Connect() error {
	s.configureInitialReconnect()
	s.gate.open()
	return s.client.Connect()
}

// configureInitialReconnect enables whatsmeow's background retry of a failed
// first connection only when the device is paired. whatsmeow's reconnect loop
// exits at once without a device ID, so enabling it for an unpaired device
// would swallow the connect error and leave nothing retrying.
func (s *Service) configureInitialReconnect() {
	s.client.InitialAutoReconnect = s.client.Store.ID != nil
}

// Disconnect tears down the WhatsApp connection and stops any background
// reconnect loop, which would otherwise outlive a restarted or deleted
// instance. It must do so even when there is no live connection. The gate is
// closed first so that client.Disconnect does not wait for a dial in progress.
func (s *Service) Disconnect() {
	s.gate.close()
	s.client.Disconnect()
}

// IsConnected reports whether the client is connected.
func (s *Service) IsConnected() bool {
	return s.client.IsConnected()
}

// IsLoggedIn reports whether the client has a paired device.
func (s *Service) IsLoggedIn() bool {
	if s.client.Store.ID == nil {
		return false
	}
	return s.client.IsLoggedIn()
}

// GetDeviceJID returns the device JID string, or empty if not paired.
func (s *Service) GetDeviceJID() string {
	if s.client.Store.ID == nil {
		return ""
	}
	return s.client.Store.ID.String()
}

// AddEventHandler registers an event handler on the underlying whatsmeow client.
func (s *Service) AddEventHandler(handler whatsmeow.EventHandler) {
	s.client.AddEventHandler(handler)
}

// RemoveEventHandlers removes all event handlers.
func (s *Service) RemoveEventHandlers() {
	s.client.RemoveEventHandlers()
}

// DeleteDevice disconnects and removes the device from the store.
func (s *Service) DeleteDevice() {
	s.Disconnect()
	_ = s.client.Store.Delete(context.Background())
}

// OpenContainer initializes a whatsmeow sqlstore container.
func OpenContainer(ctx context.Context, driver, dsn string, logger *slog.Logger) (*sqlstore.Container, error) {
	if driver == "sqlite" {
		dsn = applySQLitePragmas(dsn)
	}

	container, err := sqlstore.New(ctx, driver, dsn, NewSlogAdapter(logger))
	if err != nil {
		return nil, fmt.Errorf("open whatsmeow store: %w", err)
	}
	return container, nil
}

// applySQLitePragmas appends required SQLite pragmas to the DSN if missing.
// WAL mode and busy_timeout are essential because whatsmeow and WSAPI use
// separate connection pools against the same database file.
func applySQLitePragmas(dsn string) string {
	if !strings.Contains(dsn, "foreign_keys") {
		dsn = appendPragma(dsn, "_pragma=foreign_keys(1)")
	}
	if !strings.Contains(dsn, "journal_mode") {
		dsn = appendPragma(dsn, "_pragma=journal_mode(WAL)")
	}
	if !strings.Contains(dsn, "busy_timeout") {
		dsn = appendPragma(dsn, "_pragma=busy_timeout(5000)")
	}
	return dsn
}

func appendPragma(dsn, pragma string) string {
	if strings.Contains(dsn, "?") {
		return dsn + "&" + pragma
	}
	return dsn + "?" + pragma
}
