package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func decodeRequestMessages(t *testing.T, body string) (RequestMessagesRequest, int) {
	t.Helper()
	h := &ChatHandler{}
	var req RequestMessagesRequest
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/chats/x/messages", strings.NewReader(body))
	if !h.Decode(w, r, &req) {
		return req, w.Code
	}
	return req, http.StatusOK
}

func TestRequestMessagesTimestamp(t *testing.T) {
	req, code := decodeRequestMessages(t, `{"lastMessageId":"3EB0","lastMessageSenderId":"15550000001","lastMessageTimestamp":"2026-12-01T09:05:00-03:00"}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	want := time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)
	if !req.LastMessageTimestamp.Equal(want) {
		t.Errorf("LastMessageTimestamp = %v, want %v", req.LastMessageTimestamp, want)
	}
}

func TestRequestMessagesWithoutTimestamp(t *testing.T) {
	req, code := decodeRequestMessages(t, `{"lastMessageId":"3EB0","lastMessageSenderId":"15550000001","count":20}`)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if !req.LastMessageTimestamp.IsZero() {
		t.Errorf("LastMessageTimestamp = %v, want zero", req.LastMessageTimestamp)
	}
}

func TestRequestMessagesRejectsBadInput(t *testing.T) {
	for _, body := range []string{
		`{"lastMessageId":"3EB0","lastMessageSenderId":"15550000001","lastMessageTimestamp":"yesterday"}`,
		`{"lastMessageId":"3EB0","lastMessageSenderId":"15550000001","lastMessageTimestamp":1796126722}`,
		`{"lastMessageSenderId":"15550000001"}`,
		`{"lastMessageId":"3EB0","lastMessageSenderId":"15550000001","count":501}`,
	} {
		// Bad bodies are rejected before the handler touches the instance.
		h := &ChatHandler{}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/chats/x/messages", strings.NewReader(body))
		h.RequestMessages(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", body, w.Code)
		}
	}
}

func TestRequestMessagesTimestampOmittedWhenZero(t *testing.T) {
	b, err := json.Marshal(RequestMessagesRequest{LastMessageID: "a", LastMessageSenderID: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "lastMessageTimestamp") {
		t.Errorf("zero timestamp serialized: %s", b)
	}
}

type recordedHistoryRequest struct {
	chatID, id, sender string
	ts                 time.Time
	count              int
}

func (r *recordedHistoryRequest) RequestMessages(_ context.Context, chatID, id, sender string, ts time.Time, count int) error {
	*r = recordedHistoryRequest{chatID, id, sender, ts, count}
	return nil
}

func TestRequestMessagesPassesAnchorToService(t *testing.T) {
	const chat = "15550000002@s.whatsapp.net"
	ts := time.Date(2026, 12, 1, 12, 5, 0, 0, time.UTC)
	req := RequestMessagesRequest{LastMessageID: "3EB0", LastMessageSenderID: "15550000001", LastMessageTimestamp: ts}

	for count, want := range map[int]int{0: 50, 20: 20} {
		req.Count = count
		var got recordedHistoryRequest
		if err := requestMessages(context.Background(), &got, chat, req); err != nil {
			t.Fatal(err)
		}
		if got != (recordedHistoryRequest{chat, "3EB0", "15550000001", ts, want}) {
			t.Errorf("count %d: service got %+v", count, got)
		}
	}
}
