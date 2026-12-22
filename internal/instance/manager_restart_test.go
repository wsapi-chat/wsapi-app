package instance

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/types"

	"github.com/wsapi-chat/wsapi-app/internal/config"
	"github.com/wsapi-chat/wsapi-app/internal/publisher"
	"github.com/wsapi-chat/wsapi-app/internal/whatsapp"
)

// reconnectLoops counts the goroutines running whatsmeow's reconnect loop.
func reconnectLoops() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Count(string(buf[:n]), "whatsmeow.(*Client).autoReconnect(")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// Restarting a paired instance twice at once while WhatsApp is unreachable
// disconnects a client that has just started retrying. No replaced client may
// keep retrying, not even after Shutdown.
func TestConcurrentRestartsLeaveNoReconnectLoops(t *testing.T) {
	var dials atomic.Int32
	orig := http.DefaultTransport
	http.DefaultTransport = &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("network is down")
		},
	}
	t.Cleanup(func() { http.DefaultTransport = orig })

	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dsn := "file:" + filepath.Join(t.TempDir(), "test.db") + "?_pragma=foreign_keys(1)"

	container, err := whatsapp.OpenContainer(ctx, "sqlite", dsn, logger)
	if err != nil {
		t.Fatalf("open container: %v", err)
	}
	t.Cleanup(func() { _ = container.Close() })
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := whatsapp.MigrateCustomTables(db, "sqlite"); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	jid := types.NewJID("15550000000", types.DefaultUserServer)
	jid.Device = 1
	device := container.NewDevice()
	device.ID = &jid
	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte{1},
		AccountSignature:    make([]byte, 64),
		AccountSignatureKey: make([]byte, 32),
		DeviceSignature:     make([]byte, 64),
	}
	if err := device.Save(ctx); err != nil {
		t.Fatalf("save device: %v", err)
	}

	cfg := &config.Config{InstanceMode: "multi", EventsPublishVia: "none"}
	pubFactory := publisher.NewFactory(cfg, logger)
	t.Cleanup(func() { _ = pubFactory.Close() })
	m := NewManager(whatsapp.NewInstanceStore(db, "sqlite"), container,
		whatsapp.NewChatStore(db, "sqlite"), whatsapp.NewContactStore(db, "sqlite"),
		whatsapp.NewHistorySyncStore(db, "sqlite"), cfg, pubFactory, logger, logger)

	const id = "ins_restart"
	m.mu.Lock()
	m.instances[id] = m.buildInstance(ctx, id, jid.String(), config.InstanceConfig{})
	m.mu.Unlock()

	for range 100 {
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				if err := m.RestartInstance(ctx, id); err != nil {
					t.Errorf("restart: %v", err)
				}
			})
		}
		wg.Wait()
	}
	if got := dials.Load(); got < 200 {
		t.Fatalf("dials = %d, want at least one per restart: the instance is not connecting", got)
	}
	// The live instance is retrying, which also proves the counter works.
	for deadline := time.Now().Add(5 * time.Second); reconnectLoops() == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the live instance is not retrying")
		}
		time.Sleep(10 * time.Millisecond)
	}
	m.Shutdown()

	// Second attempts are due 2s after the first ones.
	time.Sleep(500 * time.Millisecond)
	if n := reconnectLoops(); n != 0 {
		t.Errorf("%d reconnect loops alive after Shutdown, want 0", n)
	}
	before := dials.Load()
	time.Sleep(4 * time.Second)
	if after := dials.Load(); after != before {
		t.Fatalf("%d dials after Shutdown, want 0", after-before)
	}
}

type fakeDevice struct {
	loggedIn bool
	calls    []string
}

func (f *fakeDevice) IsLoggedIn() bool { return f.loggedIn }
func (f *fakeDevice) Disconnect()      { f.calls = append(f.calls, "disconnect") }
func (f *fakeDevice) DeleteDevice()    { f.calls = append(f.calls, "delete") }

// Every way out of a delete must leave the service disconnected, including a
// successful logout. DeleteDevice disconnects by itself.
func TestUnlinkDeviceAlwaysDisconnects(t *testing.T) {
	cases := []struct {
		name      string
		loggedIn  bool
		logoutErr error
		want      []string
	}{
		{"logout succeeds", true, nil, []string{"logout", "disconnect"}},
		{"logout fails", true, errors.New("timeout"), []string{"logout", "delete"}},
		{"not logged in", false, nil, []string{"delete"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dev := &fakeDevice{loggedIn: tc.loggedIn}
			logout := func(context.Context) error {
				dev.calls = append(dev.calls, "logout")
				return tc.logoutErr
			}
			if got := unlinkDevice(context.Background(), dev, logout, slog.New(slog.DiscardHandler)); got != tc.loggedIn {
				t.Errorf("unlinkDevice = %v, want %v", got, tc.loggedIn)
			}
			if !slices.Equal(dev.calls, tc.want) {
				t.Errorf("calls = %v, want %v", dev.calls, tc.want)
			}
		})
	}
}
