package publisher

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/wsapi-chat/wsapi-app/internal/event"
	"github.com/wsapi-chat/wsapi-app/internal/httputil"
)

// A config update or a restart replaces the instance's publisher. With a proxy
// configured, each replacement must reuse the open connection, not leave
// another one behind.
func TestWebhookPublishersShareProxyConnections(t *testing.T) {
	var conns, requests atomic.Int32
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	proxy.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	proxy.Start()
	t.Cleanup(proxy.Close)
	if err := httputil.Init(proxy.URL); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = httputil.Init("") })

	const n = 10
	for range n {
		p := NewWebhookPublisher("ins", "http://hooks.example.com/hook", "", testLogger())
		if err := p.Publish(context.Background(), event.NewEvent("ins", event.TypeMessage, event.MessageEvent{ID: "m"})); err != nil {
			t.Fatalf("Publish: %v", err)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}

	if got := requests.Load(); got != n {
		t.Fatalf("proxy received %d requests, want %d", got, n)
	}
	if got := conns.Load(); got != 1 {
		t.Errorf("%d connections opened, want 1", got)
	}
}
