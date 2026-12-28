package whatsapp

import (
	"context"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	waTypes "go.mau.fi/whatsmeow/types"
)

func TestHistoryAnchorRequestCarriesTimestamp(t *testing.T) {
	chat := waTypes.NewJID("15550000001", waTypes.DefaultUserServer)
	ts := time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC)

	msg := (&whatsmeow.Client{}).BuildHistorySyncRequest(historyAnchor(chat, chat, false, "3EB0ABC", ts), 50)
	req := msg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()

	if got := req.GetOldestMsgTimestampMS(); got != ts.Unix() {
		t.Errorf("OldestMsgTimestampMS = %d, want %d (unix seconds)", got, ts.Unix())
	}
	if req.GetOldestMsgID() != "3EB0ABC" || req.GetChatJID() != chat.String() || req.GetOnDemandMsgCount() != 50 {
		t.Errorf("unexpected request: %+v", req)
	}
}

// Without a timestamp the request is what it was before the field existed.
func TestHistoryAnchorWithoutTimestamp(t *testing.T) {
	chat := waTypes.NewJID("15550000001", waTypes.DefaultUserServer)

	msg := (&whatsmeow.Client{}).BuildHistorySyncRequest(historyAnchor(chat, chat, true, "3EB0ABC", time.Time{}), 10)
	req := msg.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()

	if got := req.GetOldestMsgTimestampMS(); got != (time.Time{}).Unix() {
		t.Errorf("OldestMsgTimestampMS = %d, want zero time", got)
	}
	if !req.GetOldestMsgFromMe() {
		t.Error("OldestMsgFromMe = false, want true")
	}
}

func TestHistoryAnchorGroup(t *testing.T) {
	group := waTypes.NewJID("120363000000000000", waTypes.GroupServer)
	sender := waTypes.NewJID("123456789012345", waTypes.HiddenUserServer)

	info := historyAnchor(group, sender, false, "ID", time.Time{})
	if !info.IsGroup || info.Sender != sender {
		t.Errorf("group anchor = %+v", info.MessageSource)
	}
}

func TestIsOwnUser(t *testing.T) {
	pn := waTypes.NewJID("15550000001", waTypes.DefaultUserServer)
	pn.Device = 12
	lid := waTypes.NewJID("123456789012345", waTypes.HiddenUserServer)

	tests := []struct {
		name   string
		jid    waTypes.JID
		ownPN  *waTypes.JID
		ownLID waTypes.JID
		want   bool
	}{
		{"own phone number", FormatRecipient("15550000001"), &pn, lid, true},
		{"own LID", FormatRecipient("123456789012345@lid"), &pn, lid, true},
		{"other phone number", FormatRecipient("15550000009"), &pn, lid, false},
		{"other LID", FormatRecipient("999999999999999@lid"), &pn, lid, false},
		// A LID never matches the phone number, even with the same digits.
		{"LID with own number's digits", FormatRecipient("15550000001@lid"), &pn, lid, false},
		{"LID unknown", FormatRecipient("123456789012345@lid"), &pn, waTypes.EmptyJID, false},
		{"not paired", FormatRecipient("15550000001"), nil, waTypes.EmptyJID, false},
	}
	for _, tt := range tests {
		if got := isOwnUser(tt.jid, tt.ownPN, tt.ownLID); got != tt.want {
			t.Errorf("%s: isOwnUser(%s) = %v, want %v", tt.name, tt.jid, got, tt.want)
		}
	}
}

// The request sent to the phone carries the caller's timestamp, and the anchor
// is recognized as own by the paired account's number and LID.
func TestRequestMessagesSendsAnchor(t *testing.T) {
	pn := waTypes.NewJID("15550000001", waTypes.DefaultUserServer)
	client := whatsmeow.NewClient(&store.Device{
		ID:  &pn,
		LID: waTypes.NewJID("123456789012345", waTypes.HiddenUserServer),
	}, nil)
	var sent *waE2E.Message
	chats := &ChatService{client: client, sendPeer: func(_ context.Context, msg *waE2E.Message) (whatsmeow.SendResponse, error) {
		sent = msg
		return whatsmeow.SendResponse{}, nil
	}}
	ts := time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC)

	for sender, fromMe := range map[string]bool{
		"15550000001":         true,
		"123456789012345@lid": true,
		"999999999999999@lid": false,
	} {
		if err := chats.RequestMessages(context.Background(), "120363000000000000@g.us", "3EB0ABC", sender, ts, 20); err != nil {
			t.Fatal(err)
		}
		req := sent.GetProtocolMessage().GetPeerDataOperationRequestMessage().GetHistorySyncOnDemandRequest()
		if got := req.GetOldestMsgTimestampMS(); got != ts.Unix() {
			t.Errorf("%s: OldestMsgTimestampMS = %d, want %d", sender, got, ts.Unix())
		}
		if got := req.GetOldestMsgFromMe(); got != fromMe {
			t.Errorf("%s: OldestMsgFromMe = %v, want %v", sender, got, fromMe)
		}
		if req.GetOldestMsgID() != "3EB0ABC" || req.GetChatJID() != "120363000000000000@g.us" || req.GetOnDemandMsgCount() != 20 {
			t.Errorf("%s: unexpected request: %+v", sender, req)
		}
	}
}
