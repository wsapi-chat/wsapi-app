package whatsapp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"go.mau.fi/whatsmeow/util/keys"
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
	client := unreachableClient(nil, nil)
	svc := &Service{client: client, gate: newConnGate(client)}

	connected := make(chan struct{})
	go func() {
		defer close(connected)
		// Unpaired, so the dial error comes back instead of being retried.
		if err := svc.Connect(); !errors.Is(err, errConnGateClosed) {
			t.Errorf("Connect() = %v, want %v", err, errConnGateClosed)
		}
	}()
	select {
	case <-dialing:
	case <-time.After(5 * time.Second):
		t.Fatal("the dial never started")
	}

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

// Every pairing flow must be able to dial on a client that was disconnected.
func TestPairingFlowsDialAfterDisconnect(t *testing.T) {
	flows := map[string]func(context.Context, *SessionService) error{
		"qr text":  func(ctx context.Context, s *SessionService) error { _, err := s.GenerateQRCode(ctx); return err },
		"qr image": func(ctx context.Context, s *SessionService) error { _, err := s.GenerateQRImage(ctx); return err },
		"pair code": func(ctx context.Context, s *SessionService) error {
			_, err := s.GeneratePairCode(ctx, "+15550000000")
			return err
		},
		"passkey": func(ctx context.Context, s *SessionService) error { _, err := s.RequestPasskey(ctx); return err },
	}
	for name, flow := range flows {
		t.Run(name, func(t *testing.T) {
			dialed := make(chan struct{}, 1)
			swapDefaultDial(t, func(context.Context) (net.Conn, error) {
				select {
				case dialed <- struct{}{}:
				default:
				}
				return nil, errors.New("network is down")
			})
			client := unreachableClient(nil, nil)
			client.Store.NoiseKey = keys.NewKeyPair() // the pair code request carries it
			gate := newConnGate(client)
			svc := &Service{client: client, gate: gate, Session: &SessionService{client: client, gate: gate, logger: slog.New(slog.DiscardHandler)}}
			svc.Disconnect()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- flow(ctx, svc.Session) }()

			select {
			case <-dialed:
			case <-time.After(2 * time.Second):
				t.Error("the flow did not dial: the gate is still closed")
			}
			cancel() // the QR flows wait for a code until then
			select {
			case err := <-done:
				if err == nil {
					t.Error("flow succeeded without a network")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the flow did not return")
			}
		})
	}
}

// Media transfers may outlive Disconnect: only the websocket is gated.
func TestGateLeavesMediaAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "media")
	}))
	defer srv.Close()

	client := unreachableClient(nil, nil)
	svc := &Service{client: client, gate: newConnGate(client)}
	svc.Disconnect()

	if err := client.BackgroundEventCtx.Err(); err != nil {
		t.Fatalf("BackgroundEventCtx = %v, want it alive", err)
	}
	got, err := client.DangerousInternals().DownloadMedia(context.Background(), srv.URL) //nolint:staticcheck // no public API for a plain URL
	if err != nil || string(got) != "media" {
		t.Fatalf("media download after Disconnect = %q, %v", got, err)
	}
}

// A QR request connects in a goroutine. If the instance is restarted before it
// runs, the replaced client must stay disconnected.
func TestDisconnectWinsOverPendingQRConnect(t *testing.T) {
	swapDefaultDial(t, func(context.Context) (net.Conn, error) {
		return nil, errors.New("network is down")
	})
	logger := slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // return as soon as the connect goroutine is launched

	generate := map[string]func(*SessionService) error{
		"text":  func(s *SessionService) error { _, err := s.GenerateQRCode(ctx); return err },
		"image": func(s *SessionService) error { _, err := s.GenerateQRImage(ctx); return err },
	}
	for name, gen := range generate {
		t.Run(name, func(t *testing.T) {
			var gates []*connGate
			for range 100 {
				client := unreachableClient(nil, nil)
				gate := newConnGate(client)
				svc := &Service{client: client, gate: gate, Session: &SessionService{client: client, gate: gate, logger: logger}}
				if err := gen(svc.Session); !errors.Is(err, context.Canceled) {
					t.Fatalf("generate QR = %v, want context.Canceled", err)
				}
				svc.Disconnect()
				gates = append(gates, gate)
			}
			time.Sleep(200 * time.Millisecond)
			reopened := 0
			for _, g := range gates {
				if g.current().Err() == nil {
					reopened++
				}
			}
			if reopened > 0 {
				t.Fatalf("%d of %d disconnected clients can dial again", reopened, len(gates))
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error { c.closed = true; return nil }

// The gate can close just as the dial completes. The connection has no owner
// then, so it must be closed and reported as a deliberate stop.
func TestGateClosedAsDialCompletes(t *testing.T) {
	gate := newConnGate(unreachableClient(nil, nil))
	body := &closeRecorder{Reader: strings.NewReader("")}
	transport := gatedTransport{gate: gate, base: roundTripFunc(func(*http.Request) (*http.Response, error) {
		gate.close()
		return &http.Response{StatusCode: http.StatusSwitchingProtocols, Body: body}, nil
	})}
	req, err := http.NewRequest(http.MethodGet, "https://wsapi-test.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req) //nolint:bodyclose // checked below
	if resp != nil || !errors.Is(err, errConnGateClosed) {
		t.Fatalf("RoundTrip = %v, %v, want %v", resp, err, errConnGateClosed)
	}
	if !body.closed {
		t.Fatal("the connection was left open")
	}
}
