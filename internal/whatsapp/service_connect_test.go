package whatsapp

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	waTypes "go.mau.fi/whatsmeow/types"
	waEvents "go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func TestInitialReconnectOnlyForPairedDevice(t *testing.T) {
	paired := waTypes.NewJID("15550000000", waTypes.DefaultUserServer)

	cases := []struct {
		name string
		id   *waTypes.JID
		want bool
	}{
		{name: "unpaired device returns connect errors", id: nil, want: false},
		{name: "paired device retries in background", id: &paired, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := whatsmeow.NewClient(&store.Device{ID: tc.id}, nil)
			client.InitialAutoReconnect = !tc.want // start from the opposite value
			svc := &Service{client: client}

			svc.configureInitialReconnect()

			if got := client.InitialAutoReconnect; got != tc.want {
				t.Fatalf("InitialAutoReconnect = %v, want %v", got, tc.want)
			}
			if !client.EnableAutoReconnect {
				t.Fatal("EnableAutoReconnect must stay on: the background retry depends on it")
			}
		})
	}
}

// retryCounter is a whatsmeow logger that counts failed background reconnect
// attempts. whatsmeow's own AutoReconnectErrors field is written without
// synchronisation, so reading it from a test races.
type retryCounter struct{ failed *atomic.Int32 }

func (r retryCounter) Errorf(msg string, args ...any) {
	if strings.HasPrefix(fmt.Sprintf(msg, args...), "Error reconnecting after autoreconnect sleep") {
		r.failed.Add(1)
	}
}
func (retryCounter) Warnf(string, ...any)      {}
func (retryCounter) Infof(string, ...any)      {}
func (retryCounter) Debugf(string, ...any)     {}
func (r retryCounter) Sub(string) waLog.Logger { return r }

// unreachableClient returns a client whose websocket dial always fails with a
// DNS error (.invalid never resolves), as when the server starts without
// network or DNS.
func unreachableClient(id *waTypes.JID, log waLog.Logger) *whatsmeow.Client {
	client := whatsmeow.NewClient(&store.Device{ID: id}, log)
	client.MessengerConfig = &whatsmeow.MessengerConfig{
		WebsocketURL: "wss://wsapi-test.invalid/ws/chat",
		BaseURL:      "https://wsapi-test.invalid",
	}
	return client
}

func TestConnectPairedDeviceKeepsRetryingAfterFailedFirstAttempt(t *testing.T) {
	paired := waTypes.NewJID("15550000000", waTypes.DefaultUserServer)
	var failed atomic.Int32
	client := unreachableClient(&paired, retryCounter{failed: &failed})
	disconnected := make(chan struct{}, 1)
	client.AddEventHandler(func(evt any) {
		if _, ok := evt.(*waEvents.Disconnected); ok {
			select {
			case disconnected <- struct{}{}:
			default:
			}
		}
	})
	svc := &Service{client: client}
	t.Cleanup(client.Disconnect)

	if err := svc.Connect(); err != nil {
		t.Fatalf("Connect() = %v, want nil: the failure must be retried in the background", err)
	}

	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("no Disconnected event after the failed first attempt")
	}

	// The first background attempt runs immediately; the second after 2s.
	deadline := time.Now().Add(10 * time.Second)
	for failed.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("failed background reconnect attempts = %d, want >= 2", failed.Load())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if client.IsConnected() {
		t.Fatal("client reports connected to an unreachable host")
	}
}

func TestDisconnectStopsBackgroundRetry(t *testing.T) {
	paired := waTypes.NewJID("15550000000", waTypes.DefaultUserServer)
	var failed atomic.Int32
	client := unreachableClient(&paired, retryCounter{failed: &failed})
	svc := &Service{client: client}
	t.Cleanup(client.Disconnect)

	if err := svc.Connect(); err != nil {
		t.Fatalf("Connect() = %v, want nil", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for failed.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("the background retry never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Never connected, so this only works if Disconnect does not depend on a
	// live connection. The next attempt was due 2s after the first.
	svc.Disconnect()
	before := failed.Load()
	time.Sleep(3 * time.Second)
	if after := failed.Load(); after != before {
		t.Fatalf("failed attempts went from %d to %d after Disconnect, want no more retries", before, after)
	}
}

func TestConnectUnpairedDeviceReturnsError(t *testing.T) {
	client := unreachableClient(nil, nil)
	svc := &Service{client: client}
	t.Cleanup(client.Disconnect)

	if err := svc.Connect(); err == nil {
		t.Fatal("Connect() = nil, want the dial error: nothing retries an unpaired device")
	}
}
