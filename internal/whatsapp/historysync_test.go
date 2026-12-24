package whatsapp

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"

	"github.com/wsapi-chat/wsapi-app/internal/event"
	"github.com/wsapi-chat/wsapi-app/internal/publisher"
)

type publisherFunc func(event.Event)

func (f publisherFunc) Publish(_ context.Context, evt event.Event) error { f(evt); return nil }
func (f publisherFunc) Close() error                                     { return nil }

// A config update during a flush replaces the publisher; the events still to be
// sent must go to the new one.
func TestFlushHistoryFollowsPublisherChange(t *testing.T) {
	ctx := context.Background()
	jid := types.NewJID("15550000000", types.DefaultUserServer)
	s := newTestHistoryStore(t)
	for _, chat := range []string{"15550000001@s.whatsapp.net", "15550000002@s.whatsapp.net"} {
		if err := s.Insert(ctx, jid.String(), chat, `[{"id":"1"}]`, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	svc := &HistorySyncService{
		client: whatsmeow.NewClient(&store.Device{ID: &jid}, nil),
		logger: slog.New(slog.DiscardHandler),
		store:  s,
	}

	var oldEvents, newEvents int
	var current publisher.Publisher
	replacement := publisherFunc(func(event.Event) { newEvents++ })
	current = publisherFunc(func(event.Event) {
		oldEvents++
		current = replacement
	})
	svc.FlushHistory(ctx, func() publisher.Publisher { return current }, "ins")

	if oldEvents != 1 || newEvents != 1 {
		t.Fatalf("old publisher got %d events and new one %d, want 1 and 1", oldEvents, newEvents)
	}
}
