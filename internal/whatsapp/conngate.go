package whatsapp

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"go.mau.fi/whatsmeow"
)

// errConnGateClosed is what a dial fails with after Service.Disconnect.
var errConnGateClosed = errors.New("whatsapp service is disconnected")

// connGate makes Service.Disconnect final for whatsmeow's background reconnect
// loop.
//
// client.Disconnect alone cannot guarantee that. It sets an "expected
// disconnect" mark that the loop checks while it waits, but every connect
// attempt clears the mark. A Disconnect that lands just before an attempt
// starts is forgotten, and the loop goes on with nobody left to stop it. The
// first attempt has no delay, so a Disconnect right after Connect hits this
// often.
//
// While the gate is closed the client cannot dial, a dial in progress is
// cancelled, and the first failed attempt ends the loop. The gate sits on the
// client, so it also covers connections opened by the pairing flows and
// whatsmeow's own reconnect after pairing.
//
// It covers the dial only. A Disconnect that arrives during the noise handshake
// that follows still waits for it, up to whatsmeow's 20s timeout.
//
// Cancelling the context given to ConnectContext would stop the loop too, but
// whatsmeow hands that same context to the message handlers still running, and
// those could then fail to store a group sender key.
//
// Media requests use a separate HTTP client and are not gated.
type connGate struct {
	mu     sync.Mutex
	ctx    context.Context // cancelled while the gate is closed
	cancel context.CancelFunc
}

// newConnGate installs an open gate on client. It must be called before the
// client connects. Calling the client's SetProxy, SetWebsocketHTTPClient or
// SetPreLoginHTTPClient, or setting AutoReconnectHook, afterwards removes it.
func newConnGate(client *whatsmeow.Client) *connGate {
	g := &connGate{}
	g.ctx, g.cancel = context.WithCancel(context.Background())

	// Same transport whatsmeow uses by default.
	transport := gatedTransport{gate: g, base: http.DefaultTransport.(*http.Transport).Clone()}
	client.SetWebsocketHTTPClient(&http.Client{Transport: transport})
	client.SetPreLoginHTTPClient(&http.Client{Transport: transport})
	client.AutoReconnectHook = func(error) bool { return g.current().Err() == nil }
	return g
}

func (g *connGate) current() context.Context {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ctx
}

// open lets the client dial again after a close.
func (g *connGate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ctx.Err() != nil {
		g.ctx, g.cancel = context.WithCancel(context.Background())
	}
}

// close cancels a dial in progress and blocks new ones until open is called.
// Established connections and running handlers are not affected.
func (g *connGate) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancel()
}

type gatedTransport struct {
	gate *connGate
	base http.RoundTripper
}

func (t gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	gateCtx := t.gate.current()
	if gateCtx.Err() != nil {
		return nil, errConnGateClosed
	}
	// The gate only cancels the dial: once it is over, the connection is
	// closed through whatsmeow.
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(gateCtx, cancel)
	defer stop()
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if gateCtx.Err() != nil {
		// Closed meanwhile. Fail with our own error whatever the outcome, so
		// the log shows a deliberate stop and not a network problem.
		if err == nil {
			_ = resp.Body.Close()
		}
		return nil, errConnGateClosed
	}
	return resp, err
}
