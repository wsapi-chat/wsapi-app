package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/wsapi-chat/wsapi-app/internal/config"
	"github.com/wsapi-chat/wsapi-app/internal/instance"
	"github.com/wsapi-chat/wsapi-app/internal/server/middleware"
	"github.com/wsapi-chat/wsapi-app/internal/validate"
	"github.com/wsapi-chat/wsapi-app/internal/whatsapp"
)

// newTestRouter wires the real routes in multi mode, with no instances.
func newTestRouter(t *testing.T) (*chi.Mux, *instance.Manager, *config.Config) {
	t.Helper()
	validate.Init()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.InstanceMode = "multi"
	cfg.Auth.AdminAPIKey = "admin-key"
	cfg.MediaMaxFileSize = "2MB"
	cfg.MaxRequestBodySize = "1KB"
	cfg.MediaMaxConcurrentDownloads = 1

	db, err := openDB("sqlite", filepath.Join(t.TempDir(), "wsapi.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := whatsapp.MigrateCustomTables(db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	mgr := instance.NewManager(whatsapp.NewInstanceStore(db, "sqlite"), nil, nil, nil, nil, cfg, nil, logger, logger)
	r := chi.NewMux()
	setupRoutes(r, cfg, mgr, logger)
	return r, mgr, cfg
}

func TestBodyLimitIsWired(t *testing.T) {
	r, _, _ := newTestRouter(t)
	for size, want := range map[int]int{1024: http.StatusNotFound, 1025: http.StatusRequestEntityTooLarge} {
		body := `{"webhookUrl":"https://example.com/` + strings.Repeat("a", size-37) + `"}`
		if len(body) != size {
			t.Fatalf("test body is %d bytes, want %d", len(body), size)
		}
		req := httptest.NewRequest(http.MethodPut, "/admin/instances/none/config", strings.NewReader(body))
		req.Header.Set("X-Api-Key", "admin-key")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%d bytes: status %d (%s), want %d", size, rec.Code, rec.Body, want)
		}
	}
}

type middlewareFunc = func(http.Handler) http.Handler

// Every route that carries media is behind the gate, and no other is.
func TestMediaGateIsWired(t *testing.T) {
	want := map[string]bool{
		"POST /messages/image": true, "POST /messages/video": true, "POST /messages/audio": true,
		"POST /messages/voice": true, "POST /messages/document": true, "POST /messages/sticker": true,
		"POST /status/image": true, "POST /status/video": true,
		"POST /groups/{id}/picture": true, "POST /communities/{id}/picture": true,
		"PUT /users/me/profile": true, "POST /newsletters/": true,
	}
	r, mgr, cfg := newTestRouter(t)
	// Requests only get as far as the pairing check here, so look for the gate
	// among each route's middleware instead.
	gateFunc := reflect.ValueOf((&middleware.MediaGate{}).Handler).Pointer()
	var gate middlewareFunc
	err := chi.Walk(r, func(method, route string, _ http.Handler, mws ...middlewareFunc) error {
		gated := false
		for _, mw := range mws {
			if reflect.ValueOf(mw).Pointer() == gateFunc {
				gated, gate = true, mw
			}
		}
		if name := method + " " + route; gated != want[name] {
			t.Errorf("%s: behind the media gate = %v, want %v", name, gated, want[name])
		} else {
			delete(want, name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range want {
		t.Errorf("%s: route not found (gate %s)", name, runtime.FuncForPC(gateFunc).Name())
	}
	if gate == nil {
		t.Fatal("no gated routes")
	}

	// The gate uses the media body cap and the slots of /media/download.
	call := func(contentLength int64) int {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond) // don't wait for a slot
		defer cancel()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}")).WithContext(ctx)
		req.ContentLength = contentLength
		rec := httptest.NewRecorder()
		gate(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(rec, req)
		return rec.Code
	}
	if got := call(2); got != http.StatusOK {
		t.Errorf("free slot: status %d, want 200", got)
	}
	mgr.MediaSlots() <- struct{}{}
	if got := call(cfg.MediaMaxRequestBodyBytes() + 1); got != http.StatusRequestEntityTooLarge {
		t.Errorf("body over the media cap: status %d, want 413", got)
	}
	if got := call(cfg.MediaMaxRequestBodyBytes()); got != 499 {
		t.Errorf("all download slots taken: status %d, want 499 (still waiting)", got)
	}
	if got, want := newMediaGate(cfg, mgr, slog.Default()).WriteTimeout, cfg.Server.WriteTimeoutDuration()+whatsapp.MediaUploadWindow; got != want {
		t.Errorf("write timeout %s, want %s: the outcome of a slow upload would not reach the caller", got, want)
	}
}
