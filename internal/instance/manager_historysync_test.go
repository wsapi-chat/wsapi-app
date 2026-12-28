package instance

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	waEvents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/wsapi-chat/wsapi-app/internal/config"
	"github.com/wsapi-chat/wsapi-app/internal/event"
)

// blockingSecrets holds the storage of every history sync chunk until release
// is closed, and tracks how many chunks are waiting at once.
type blockingSecrets struct {
	store.MsgSecretStore
	release chan struct{}
	pending atomic.Int32
	peak    atomic.Int32
}

func (s *blockingSecrets) PutMessageSecrets(ctx context.Context, _ []store.MessageSecretInsert) error {
	n := s.pending.Add(1)
	defer s.pending.Add(-1)
	for p := s.peak.Load(); n > p && !s.peak.CompareAndSwap(p, n); p = s.peak.Load() {
	}
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return nil
}

// receiveHistoryChunk delivers a RECENT chunk with one message.
func receiveHistoryChunk(t *testing.T, inst *Instance, order, progress uint32) {
	t.Helper()
	const chat = "15550000001@s.whatsapp.net"
	id := fmt.Sprintf("H%d", order)
	receiveHistorySync(t, inst, id, &waHistorySync.HistorySync{
		SyncType:   waHistorySync.HistorySync_RECENT.Enum(),
		ChunkOrder: proto.Uint32(order),
		Progress:   proto.Uint32(progress),
		Conversations: []*waHistorySync.Conversation{{
			ID: proto.String(chat),
			Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{
				Key:              &waCommon.MessageKey{RemoteJID: proto.String(chat), ID: proto.String(id), FromMe: proto.Bool(false)},
				Message:          &waE2E.Message{Conversation: proto.String("hello")},
				MessageTimestamp: proto.Uint64(1700000000),
				MessageSecret:    make([]byte, 32),
			}}},
		}},
	})
}

// receiveHistorySync hands the instance a history sync notification the way
// whatsmeow does: the protocol handler first, then the event handlers. The
// chunk travels inline, so nothing is downloaded.
func receiveHistorySync(t *testing.T, inst *Instance, id string, chunk *waHistorySync.HistorySync) {
	t.Helper()
	raw, err := proto.Marshal(chunk)
	if err != nil {
		t.Fatalf("marshal chunk: %v", err)
	}
	var payload bytes.Buffer
	zw := zlib.NewWriter(&payload)
	_, _ = zw.Write(raw)
	if err := zw.Close(); err != nil {
		t.Fatalf("compress chunk: %v", err)
	}

	msg := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type:                    waE2E.ProtocolMessage_HISTORY_SYNC_NOTIFICATION.Enum(),
		HistorySyncNotification: &waE2E.HistorySyncNotification{InitialHistBootstrapInlinePayload: payload.Bytes()},
	}}
	own := inst.Service.Client().Store.ID.ToNonAD()
	info := types.MessageInfo{
		MessageSource: types.MessageSource{Chat: own, Sender: own, IsFromMe: true},
		ID:            "N" + id,
	}
	internals := inst.Service.Client().DangerousInternals() //nolint:staticcheck // only way to receive a message offline
	internals.ProcessProtocolParts(context.Background(), &info, msg)
	internals.DispatchEvent((&waEvents.Message{Info: info, RawMessage: msg}).UnwrapRaw())
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (p *recordingPublisher) received() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.events)
}

// pairTestDevice makes the instance look paired, without connecting it.
func pairTestDevice(t *testing.T, inst *Instance) *store.Device {
	t.Helper()
	device := inst.Service.Client().Store
	jid := types.NewJID("15550000000", types.DefaultUserServer)
	jid.Device = 1
	device.ID = &jid
	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte{1},
		AccountSignature:    make([]byte, 64),
		AccountSignatureKey: make([]byte, 32),
		DeviceSignature:     make([]byte, 64),
	}
	if err := device.Save(context.Background()); err != nil {
		t.Fatalf("save device: %v", err)
	}
	return device
}

// However many chunks arrive while storage is slow, only one is held in memory.
// Meanwhile live messages are delivered and configuration updates apply, also
// to what the queued chunks publish later.
func TestHistorySyncHoldsOneChunkInMemory(t *testing.T) {
	ctx := context.Background()
	on := true
	m, fact, db := newUpdateTestManagerDB(t, config.InstanceConfig{HistorySync: &on})
	inst, _ := m.GetInstanceDirect(updateTestID)

	device := pairTestDevice(t, inst)
	jid := *device.ID
	secrets := &blockingSecrets{MsgSecretStore: device.MsgSecrets, release: make(chan struct{})}
	device.MsgSecrets = secrets

	const chunks = 5
	for n := uint32(1); n <= chunks; n++ {
		receiveHistoryChunk(t, inst, n, n*100/chunks)
	}
	waitFor(t, "the first chunk to reach storage", func() bool { return secrets.pending.Load() > 0 })
	time.Sleep(200 * time.Millisecond) // time for the other chunks to pile up, if they could
	if p := secrets.peak.Load(); p != 1 {
		t.Fatalf("%d chunks held in memory waiting for storage, want 1", p)
	}

	dispatch(t, m, textMessage("m1"))
	updateConfig(t, m, config.InstanceConfig{HistorySync: &on})
	dispatch(t, m, textMessage("m2"))

	close(secrets.release)
	oldPub, newPub := fact.created[0], fact.created[1]
	waitFor(t, "initial_sync_finished", func() bool {
		return slices.Contains(newPub.received(), event.TypeInitialSyncFinished)
	})

	// Every chunk was cached before initial_sync_finished.
	rows, err := m.historySyncStore.GetMessages(ctx, jid.String(), "15550000001@s.whatsapp.net")
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(rows) != chunks {
		t.Errorf("%d chunks cached, want %d", len(rows), chunks)
	}
	// The first chunk has to survive a sync that takes hours.
	var expireAt time.Time
	if err := db.QueryRowContext(ctx, `SELECT expire_at FROM wsapi_history_sync_messages ORDER BY id LIMIT 1`).Scan(&expireAt); err != nil {
		t.Fatalf("read expiry: %v", err)
	}
	if left := time.Until(expireAt); left < 23*time.Hour || left > 24*time.Hour {
		t.Errorf("the first chunk expires in %s, want 24h", left)
	}
	inst.Service.HistorySync.FlushHistory(ctx, inst.Publisher, inst.ID)

	if got, want := oldPub.received(), []string{event.TypeMessage}; !slices.Equal(got, want) {
		t.Errorf("before the update: received %v, want %v", got, want)
	}
	want := []string{event.TypeMessage, event.TypeInitialSyncFinished, event.TypeMessageHistorySync}
	if got := newPub.received(); !slices.Equal(got, want) {
		t.Errorf("after the update: received %v, want %v", got, want)
	}
}

// The empty answer to an on-demand request goes through the worker and is
// published, so the caller learns that the chat has no older history.
func TestHistorySyncPublishesEndOfHistory(t *testing.T) {
	m, fact, _ := newUpdateTestManagerDB(t, config.InstanceConfig{})
	inst, _ := m.GetInstanceDirect(updateTestID)
	pairTestDevice(t, inst)

	receiveHistorySync(t, inst, "END", &waHistorySync.HistorySync{
		SyncType:      waHistorySync.HistorySync_ON_DEMAND.Enum(),
		Conversations: []*waHistorySync.Conversation{{ID: proto.String("15550000001@s.whatsapp.net")}},
	})

	pub := fact.created[0]
	waitFor(t, "message_history_sync", func() bool { return len(pub.received()) > 0 })
	if got, want := pub.received(), []string{event.TypeMessageHistorySync}; !slices.Equal(got, want) {
		t.Errorf("received %v, want %v", got, want)
	}
}
