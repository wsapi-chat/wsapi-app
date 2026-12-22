package whatsapp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
			svc := &Service{client: client, gate: newConnGate(client)}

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
	svc := &Service{client: client, gate: newConnGate(client)}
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
	svc := &Service{client: client, gate: newConnGate(client)}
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
	svc := &Service{client: client, gate: newConnGate(client)}
	t.Cleanup(client.Disconnect)

	if err := svc.Connect(); err == nil {
		t.Fatal("Connect() = nil, want the dial error: nothing retries an unpaired device")
	}
}

// swapDefaultDial makes every client created during the test dial through dial.
func swapDefaultDial(t *testing.T, dial func(ctx context.Context) (net.Conn, error)) {
	t.Helper()
	orig := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
	}
	t.Cleanup(func() { http.DefaultTransport = orig })
}

// A Disconnect that lands before the reconnect loop starts used to be
// forgotten: the loop's first attempt has no delay and clears whatsmeow's
// expected-disconnect mark. It is a race, hence the many clients.
func TestDisconnectRightAfterConnectStopsBackgroundRetry(t *testing.T) {
	var dials atomic.Int32
	swapDefaultDial(t, func(context.Context) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("network is down")
	})
	paired := waTypes.NewJID("15550000000", waTypes.DefaultUserServer)

	connects := map[string]func(*Service) error{
		"service": (*Service).Connect,
		// The pairing flows connect through SessionService, and that client
		// stays in use once it is paired.
		"session": func(s *Service) error {
			s.client.InitialAutoReconnect = true
			return s.Session.Connect()
		},
	}
	for name, connect := range connects {
		t.Run(name, func(t *testing.T) {
			for range 100 {
				client := unreachableClient(&paired, nil)
				gate := newConnGate(client)
				svc := &Service{client: client, gate: gate, Session: &SessionService{client: client, gate: gate}}
				if err := connect(svc); err != nil {
					t.Fatalf("connect = %v, want nil", err)
				}
				svc.Disconnect()
			}

			// Second attempts are due 2s after the first ones.
			time.Sleep(500 * time.Millisecond)
			before := dials.Load()
			time.Sleep(3 * time.Second)
			if after := dials.Load(); after != before {
				t.Fatalf("%d dials after every client was disconnected, want 0", after-before)
			}
		})
	}
}

func TestDisconnectCancelsDialInProgress(t *testing.T) {
	dialing := make(chan struct{}, 1)
	swapDefaultDial(t, func(ctx context.Context) (net.Conn, error) {
		dialing <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	paired := waTypes.NewJID("15550000000", waTypes.DefaultUserServer)
	client := unreachableClient(&paired, nil)
	svc := &Service{client: client, gate: newConnGate(client)}

	connected := make(chan struct{})
	go func() {
		defer close(connected)
		_ = svc.Connect()
	}()
	<-dialing

	disconnected := make(chan struct{})
	go func() {
		defer close(disconnected)
		svc.Disconnect()
	}()
	for _, ch := range []chan struct{}{connected, disconnected} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("Disconnect waited for the dial in progress")
		}
	}
}

func TestConnectWorksAgainAfterDisconnect(t *testing.T) {
	var dials atomic.Int32
	swapDefaultDial(t, func(context.Context) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("network is down")
	})
	client := unreachableClient(nil, nil)
	gate := newConnGate(client)
	svc := &Service{client: client, gate: gate, Session: &SessionService{client: client, gate: gate}}

	for i, connect := range []func() error{svc.Connect, svc.Session.Connect} {
		svc.Disconnect()
		if err := client.Connect(); !errors.Is(err, errConnGateClosed) {
			t.Fatalf("dial after Disconnect = %v, want %v", err, errConnGateClosed)
		}
		if err := connect(); err == nil || errors.Is(err, errConnGateClosed) {
			t.Fatalf("reconnect = %v, want the network error", err)
		}
		if got := dials.Load(); got != int32(i+1) {
			t.Fatalf("dials = %d, want %d", got, i+1)
		}
	}
}

// Closing the gate must not cut an open connection: whatsmeow closes it, after
// telling the server.
func TestGateLeavesOpenConnectionAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close() //nolint:errcheck
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = rw.Flush()
		line, _ := rw.ReadString('\n')
		_, _ = rw.WriteString(line)
		_ = rw.Flush()
	}))
	defer srv.Close()

	gate := newConnGate(unreachableClient(nil, nil))
	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	client := &http.Client{Transport: gatedTransport{gate: gate, base: &http.Transport{}}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	gate.close()
	time.Sleep(50 * time.Millisecond)

	conn := resp.Body.(io.ReadWriteCloser)
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		t.Fatalf("write after close: %v", err)
	}
	if got, err := bufio.NewReader(conn).ReadString('\n'); err != nil || got != "ping\n" {
		t.Fatalf("read after close = %q, %v", got, err)
	}
}
