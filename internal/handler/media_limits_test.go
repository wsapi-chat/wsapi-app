package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/wsapi-chat/wsapi-app/internal/config"
	"github.com/wsapi-chat/wsapi-app/internal/instance"
	"github.com/wsapi-chat/wsapi-app/internal/server/middleware"
	"github.com/wsapi-chat/wsapi-app/internal/whatsapp"
)

func TestDecodeBodyOverLimitIs413(t *testing.T) {
	h := &MessageHandler{}
	r := chi.NewRouter()
	r.Use(middleware.BodyLimit(64))
	r.Post("/messages/text", func(w http.ResponseWriter, r *http.Request) {
		var req SendTextRequest
		if h.Decode(w, r, &req) {
			w.WriteHeader(http.StatusOK)
		}
	})

	body := `{"to":"5491100000000","text":"` + strings.Repeat("x", 100) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/messages/text", strings.NewReader(body))
	req.ContentLength = -1 // force the read-time cap rather than the Content-Length check
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", rec.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if d, _ := resp["detail"].(string); !strings.Contains(d, "request body too large") || !strings.Contains(d, "64 bytes") {
		t.Fatalf("detail = %q", d)
	}
}

func TestDecodeEmptyAndTrailing(t *testing.T) {
	h := &Handler{}
	for body, want := range map[string]bool{
		``:                 false,
		`   `:              false,
		`{"to":"1"}`:       true,
		"{\"to\":\"1\"}\n": true,
		`{"to":"1"} extra`: false,
		`{"to":"1"}{}`:     false,
	} {
		var req struct {
			To string `json:"to"`
		}
		rec := httptest.NewRecorder()
		ok := h.Decode(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), &req)
		if ok != want {
			t.Errorf("Decode(%q) = %v (status %d), want %v", body, ok, rec.Code, want)
		}
	}
}

func TestMediaDataDecodesBase64(t *testing.T) {
	payload := []byte("\x00\x01binary\xff")
	body := `{"to":"5491100000000","data":"` + base64.StdEncoding.EncodeToString(payload) + `"}`
	var req SendMediaRequest
	h := &Handler{}
	rec := httptest.NewRecorder()
	if !h.Decode(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), &req) {
		t.Fatalf("decode failed: %s", rec.Body.String())
	}
	data, err := req.resolveData(context.Background(), 0)
	if err != nil || string(data) != string(payload) {
		t.Fatalf("resolveData = %q, %v; want %q", data, err, payload)
	}
	if req.Data != nil {
		t.Fatal("request still pins the media bytes after resolveData")
	}
}

func TestMediaDataInvalidBase64Is400(t *testing.T) {
	var req SendMediaRequest
	h := &Handler{}
	rec := httptest.NewRecorder()
	ok := h.Decode(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"to":"1","data":"not base64!"}`)), &req)
	if ok || rec.Code != http.StatusBadRequest {
		t.Fatalf("ok=%v status=%d, want 400", ok, rec.Code)
	}
}

func TestResolveDataEnforcesMaxFileSize(t *testing.T) {
	m := MediaData{Data: make([]byte, 1025)}
	_, err := m.resolveData(context.Background(), 1024)
	if !errors.Is(err, whatsapp.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	if got := (&Handler{}).serviceStatus(err); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", got)
	}

	m = MediaData{Data: make([]byte, 1024)}
	if _, err := m.resolveData(context.Background(), 1024); err != nil {
		t.Fatalf("file exactly at the limit: %v", err)
	}
}

func TestResolveDataBothOrNeither(t *testing.T) {
	if _, err := (&MediaData{Data: []byte("x"), URL: "https://example.com/a.jpg"}).resolveData(context.Background(), 0); err == nil {
		t.Error("data and url together: want error")
	}
	if _, err := (&MediaData{}).resolveData(context.Background(), 0); err == nil {
		t.Error("neither data nor url: want error")
	}
}

func TestMediaRoutesUseGate(t *testing.T) {
	gated := map[string]bool{}
	gate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gated[r.Method+" "+r.URL.Path] = true
			w.WriteHeader(http.StatusTeapot) // stop before the handler (no instance in context)
		})
	}
	r := chi.NewRouter()
	for _, h := range []interface {
		RegisterRoutes(chi.Router)
	}{
		&MessageHandler{Handler: Handler{MediaGate: gate}},
		&StatusHandler{Handler: Handler{MediaGate: gate}},
		&GroupHandler{Handler: Handler{MediaGate: gate}},
		&CommunityHandler{Handler: Handler{MediaGate: gate}},
		&UserHandler{Handler: Handler{MediaGate: gate}},
		&NewsletterHandler{Handler: Handler{MediaGate: gate}},
	} {
		h.RegisterRoutes(r)
	}
	for _, route := range []string{
		"POST /messages/image", "POST /messages/video", "POST /messages/audio", "POST /messages/voice",
		"POST /messages/document", "POST /messages/sticker", "POST /status/image", "POST /status/video",
		"POST /groups/g1/picture", "POST /communities/c1/picture", "PUT /users/me/profile", "POST /newsletters/",
	} {
		method, path, _ := strings.Cut(route, " ")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{}")))
		if !gated[route] {
			t.Errorf("%s is not behind the media gate (status %d)", route, rec.Code)
		}
	}
}

func TestReadBodyChunkedLarge(t *testing.T) {
	// Over spoolThreshold and without Content-Length: goes through the temp
	// file and must come back byte-identical.
	want := strings.Repeat("0123456789", (spoolThreshold*3)/10+7)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(want))
	req.ContentLength = -1
	got, err := readBody(req)
	if err != nil || string(got) != want {
		t.Fatalf("len %d err %v, want len %d", len(got), err, len(want))
	}
}

func TestReadBodyChunkedOverCapIs413(t *testing.T) {
	r := chi.NewRouter()
	r.Use(middleware.BodyLimit(spoolThreshold + 10))
	r.Post("/", func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		if (&Handler{}).Decode(w, r, &v) {
			w.WriteHeader(http.StatusOK)
		}
	})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("a", spoolThreshold*2)))
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", rec.Code)
	}
}

// A Content-Length over the route's cap is refused before a buffer is sized
// from it: the header alone must not reserve memory.
func TestDecodeHugeContentLengthAllocatesNothing(t *testing.T) {
	for _, limit := range []int64{1 << 20, 0} {
		h := &MessageHandler{}
		r := chi.NewRouter()
		r.Use(middleware.BodyLimit(limit))
		r.Post("/messages/text", func(w http.ResponseWriter, r *http.Request) {
			var req SendTextRequest
			if h.Decode(w, r, &req) {
				w.WriteHeader(http.StatusOK)
			}
		})

		req := httptest.NewRequest(http.MethodPost, "/messages/text", strings.NewReader(`{"to":"5491100000000","text":"hi"}`))
		req.ContentLength = 1 << 30 // claims 1 GiB, sends 40 bytes
		rec := httptest.NewRecorder()

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		r.ServeHTTP(rec, req)
		runtime.ReadMemStats(&after)

		if limit > 0 && rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("limit %d: status %d, want 413", limit, rec.Code)
		}
		if delta := after.TotalAlloc - before.TotalAlloc; delta > 8<<20 {
			t.Errorf("limit %d: allocated %d MB for a 40-byte body", limit, delta>>20)
		}
	}
}

// No media slot in time is retryable: 503 with Retry-After.
func TestServiceErrorBusyIsRetryable(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Handler{}).ServiceError(rec, fmt.Errorf("%w: no media slot", whatsapp.ErrBusy))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("status %d, Retry-After %q; want 503 and 5", rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestSubmitPasskeyOverBodyLimitIs413(t *testing.T) {
	h := &SessionHandler{}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), middleware.InstanceKey, &instance.Instance{})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	r.Use(middleware.BodyLimit(1024))
	r.Post("/session/passkey", h.SubmitPasskey)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/session/passkey", strings.NewReader(strings.Repeat("a", 2048))))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", rec.Code)
	}
}

// The server's own storage failing is a 500 that doesn't name server paths; the
// log does.
func TestStorageFailureIs500(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("TMPDIR", missing)
	var logs bytes.Buffer
	h := &Handler{Logger: slog.New(slog.NewTextHandler(&logs, nil))}

	// Without Content-Length, a body this size goes through a temp file.
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`"`+strings.Repeat("a", spoolThreshold)+`"`))
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	var v string
	if h.Decode(rec, req, &v) || rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), missing) {
		t.Errorf("the response names a server path: %s", rec.Body)
	}
	if !strings.Contains(logs.String(), missing) || !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("the log doesn't have the cause as an error: %s", &logs)
	}
}

// A file of exactly the maximum size fits in the body cap even if the client
// escapes slashes, as PHP does by default.
func TestMaxSizeFileWithEscapedSlashesFits(t *testing.T) {
	const maxSize = 4 << 20
	cfg := &config.Config{MediaMaxFileSize: strconv.Itoa(maxSize)}
	data := make([]byte, maxSize)
	_, _ = rand.New(rand.NewSource(1)).Read(data)
	encoded := strings.ReplaceAll(base64.StdEncoding.EncodeToString(data), "/", `\/`)
	// Leave out the room meant for the other fields.
	caption := strings.Repeat("a", 1<<20-100)
	body := `{"to":"5491100000000","caption":"` + caption + `","data":"` + encoded + `"}`

	var req SendMediaRequest
	ok := false
	gate := &middleware.MediaGate{MaxBody: cfg.MediaMaxRequestBodyBytes()}
	rec := httptest.NewRecorder()
	gate.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok = (&Handler{}).Decode(w, r, &req)
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	if !ok || !bytes.Equal(req.Data, data) {
		t.Fatalf("status %d: %.200s", rec.Code, rec.Body)
	}
}
