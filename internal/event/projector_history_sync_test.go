package event

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	waEvents "go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func historySync(syncType waHistorySync.HistorySync_HistorySyncType, convs ...*waHistorySync.Conversation) *waEvents.HistorySync {
	return &waEvents.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType:      syncType.Enum(),
		Conversations: convs,
	}}
}

func TestProjectHistorySync_OnDemandEndOfHistory(t *testing.T) {
	evt := historySync(waHistorySync.HistorySync_ON_DEMAND,
		&waHistorySync.Conversation{ID: proto.String("15550000002@s.whatsapp.net")})

	eventType, data, publish := ProjectHistorySync(evt, ownContext())
	if !publish {
		t.Fatal("end of history must be published so the caller stops paginating")
	}
	if eventType != TypeMessageHistorySync {
		t.Errorf("eventType = %q", eventType)
	}
	hs, ok := data.(HistorySyncEvent)
	if !ok {
		t.Fatalf("data is %T", data)
	}
	if hs.ChatID != "15550000002@s.whatsapp.net" {
		t.Errorf("chatId = %q", hs.ChatID)
	}

	// The wire format must carry an explicit empty array, not omit the field or send null.
	raw, err := json.Marshal(hs)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(raw), `{"chatId":"15550000002@s.whatsapp.net","messages":[]}`; got != want {
		t.Errorf("json = %s, want %s", got, want)
	}
}

func TestProjectHistorySync_OnDemandNoConversations(t *testing.T) {
	_, data, publish := ProjectHistorySync(historySync(waHistorySync.HistorySync_ON_DEMAND), ownContext())
	if !publish {
		t.Fatal("an empty on-demand answer must still be published")
	}
	hs := data.(HistorySyncEvent)
	if hs.ChatID != "" || hs.Messages == nil || len(hs.Messages) != 0 {
		t.Errorf("got %+v, want empty chatId and empty non-nil messages", hs)
	}
}

// The phone sent messages, but none can be published. This is not the end of
// history, so no empty event may be published.
func TestProjectHistorySync_OnDemandAllMessagesUnprojectable(t *testing.T) {
	for name, chat := range map[string]string{
		"unparsable message": "15550000002@s.whatsapp.net",
		"unparsable chat ID": "1:2:3@s.whatsapp.net",
	} {
		evt := historySync(waHistorySync.HistorySync_ON_DEMAND, &waHistorySync.Conversation{
			ID:       proto.String(chat),
			Messages: []*waHistorySync.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{}}},
		})
		if _, _, publish := ProjectHistorySync(evt, ownContext()); publish {
			t.Errorf("%s: reported as end of history", name)
		}
	}
}

func TestProjectHistorySync_IgnoresOtherSyncTypes(t *testing.T) {
	for _, st := range []waHistorySync.HistorySync_HistorySyncType{
		waHistorySync.HistorySync_INITIAL_BOOTSTRAP,
		waHistorySync.HistorySync_RECENT,
		waHistorySync.HistorySync_FULL,
	} {
		evt := historySync(st, &waHistorySync.Conversation{ID: proto.String("15550000002@s.whatsapp.net")})
		if _, _, publish := ProjectHistorySync(evt, ownContext()); publish {
			t.Errorf("%s with no messages must not be published", st)
		}
	}
}

// An empty answer is the end of history unless the phone says it can still send
// older messages.
func TestProjectHistorySync_OnDemandEmptyByTransferType(t *testing.T) {
	const chat = "15550000002@s.whatsapp.net"
	tests := []struct {
		transferType waHistorySync.Conversation_EndOfHistoryTransferType
		publish      bool
	}{
		{waHistorySync.Conversation_COMPLETE_BUT_MORE_MESSAGES_REMAIN_ON_PRIMARY, false},
		{waHistorySync.Conversation_COMPLETE_AND_NO_MORE_MESSAGE_REMAIN_ON_PRIMARY, true},
		{waHistorySync.Conversation_COMPLETE_ON_DEMAND_SYNC_BUT_MORE_MSG_REMAIN_ON_PRIMARY, false},
		{waHistorySync.Conversation_COMPLETE_ON_DEMAND_SYNC_WITH_MORE_MSG_ON_PRIMARY_BUT_NO_ACCESS, true},
	}
	for _, tt := range tests {
		t.Run(tt.transferType.String(), func(t *testing.T) {
			var logs bytes.Buffer
			pctx := ownContext()
			pctx.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			_, _, publish := ProjectHistorySync(historySync(waHistorySync.HistorySync_ON_DEMAND, &waHistorySync.Conversation{
				ID:                       proto.String(chat),
				EndOfHistoryTransferType: tt.transferType.Enum(),
			}), pctx)
			if publish != tt.publish {
				t.Errorf("publish = %v, want %v", publish, tt.publish)
			}
			if logged := strings.Contains(logs.String(), tt.transferType.String()); logged == tt.publish {
				t.Errorf("logged = %v, want %v: %s", logged, !tt.publish, logs.String())
			}
			if strings.Contains(logs.String(), "15550000002") {
				t.Errorf("the log has the chat's phone number: %s", logs.String())
			}
		})
	}
}
