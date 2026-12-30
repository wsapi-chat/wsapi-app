package middleware

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// readAll is a handler that reads the body and answers 413 on MaxBytesError and
// 400 on any other error, the way handler.Decode does.
func readAll(w http.ResponseWriter, r *http.Request) {
	_, err := io.ReadAll(r.Body)
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func newRouter(small int64, gate *MediaGate) http.Handler {
	r := chi.NewRouter()
	r.Use(BodyLimit(small))
	r.Post("/text", readAll)
	r.With(gate.Handler).Post("/image", readAll)
	return r
}

// post sends a body of n bytes; chunked hides the Content-Length so the cap
// is enforced while reading rather than up front.
func post(t *testing.T, h http.Handler, path string, n int, chunked bool) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(strings.Repeat("a", n)))
	if chunked {
		req.ContentLength = -1
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestBodyLimit(t *testing.T) {
	h := newRouter(100, &MediaGate{MaxBody: 1000})
	for _, chunked := range []bool{false, true} {
		cases := []struct {
			path string
			n    int
			want int
		}{
			{"/text", 100, 200},
			{"/text", 101, 413},
			{"/image", 1000, 200}, // media route: the gate's cap replaces the small one
			{"/image", 1001, 413},
		}
		for _, c := range cases {
			if got := post(t, h, c.path, c.n, chunked); got != c.want {
				t.Errorf("chunked=%v %s %d bytes: status %d, want %d", chunked, c.path, c.n, got, c.want)
			}
		}
	}
}

func TestBodyLimitZeroMeansUnlimited(t *testing.T) {
	h := newRouter(0, &MediaGate{})
	if got := post(t, h, "/text", 5<<20, true); got != 200 {
		t.Fatalf("status %d, want 200", got)
	}
}

func TestMediaGateEarly413WithoutSlot(t *testing.T) {
	// The only slot is taken: an oversized request must still be rejected at
	// once from its Content-Length, not queued.
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	h := newRouter(100, &MediaGate{MaxBody: 1000, Slots: slots})
	done := make(chan int, 1)
	go func() { done <- post(t, h, "/image", 5000, false) }()
	select {
	case code := <-done:
		if code != 413 {
			t.Fatalf("status %d, want 413", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("oversized request waited for a slot")
	}
}

func TestMediaGateCapsConcurrency(t *testing.T) {
	slots := make(chan struct{}, 2)
	var inFlight, peak atomic.Int32
	release := make(chan struct{})
	r := chi.NewRouter()
	r.With((&MediaGate{Slots: slots}).Handler).Post("/image", func(w http.ResponseWriter, _ *http.Request) {
		cur := inFlight.Add(1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		<-release
		inFlight.Add(-1)
	})

	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			post(t, r, "/image", 10, false)
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for inFlight.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let any extra request slip in if the cap were broken
	if got := inFlight.Load(); got != 2 {
		t.Errorf("in flight = %d, want 2", got)
	}
	close(release)
	wg.Wait()
	if p := peak.Load(); p > 2 {
		t.Fatalf("peak concurrency %d over the 2 slots", p)
	}
	if len(slots) != 0 {
		t.Fatalf("%d slots leaked", len(slots))
	}
}

func TestMediaGateClientGivesUpWhileWaiting(t *testing.T) {
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	called := false
	r := chi.NewRouter()
	r.With((&MediaGate{Slots: slots}).Handler).Post("/image", func(http.ResponseWriter, *http.Request) { called = true })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/image", strings.NewReader("{}")).WithContext(ctx)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 499 || called {
		t.Fatalf("status %d called=%v, want 499 without reaching the handler", rec.Code, called)
	}
	if len(slots) != 1 {
		t.Fatal("slot accounting changed by a cancelled waiter")
	}
}

func TestMediaGateExtendsDeadlinesThroughLogging(t *testing.T) {
	// A real server with a short ReadTimeout: the request waits longer than
	// that for a slot and must still be able to read its body afterwards.
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	gate := &MediaGate{Slots: slots, MaxBody: 1 << 20, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second}

	r := chi.NewRouter()
	r.Use(Logging(slog.New(slog.DiscardHandler)))
	r.Use(BodyLimit(100))
	r.With(gate.Handler).Post("/image", readAll)

	srv := httptest.NewUnstartedServer(r)
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()

	go func() {
		time.Sleep(600 * time.Millisecond) // past ReadTimeout
		<-slots
	}()

	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("start"))
		time.Sleep(700 * time.Millisecond) // body still arriving after the original deadline
		_, _ = pw.Write([]byte(strings.Repeat("b", 500)))
		_ = pw.Close()
	}()
	resp, err := http.Post(srv.URL+"/image", "application/json", pr)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
}

// With every slot taken for longer than MaxWait, a request gets a retryable
// 503 instead of queueing until the client gives up.
func TestMediaGateMaxWaitIs503(t *testing.T) {
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	called := false
	r := chi.NewRouter()
	r.With((&MediaGate{Slots: slots, MaxWait: 30 * time.Millisecond}).Handler).Post("/image", func(http.ResponseWriter, *http.Request) { called = true })

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/image", strings.NewReader("{}")))
	if rec.Code != http.StatusServiceUnavailable || called {
		t.Fatalf("status %d called=%v, want 503 without reaching the handler", rec.Code, called)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("503 without Retry-After")
	}
	if len(slots) != 1 {
		t.Fatal("slot accounting changed by a timed-out waiter")
	}
}

// The cap in force is visible to readers: BodyLimit's on normal routes,
// MediaGate's on media routes.
func TestBodyLimitFrom(t *testing.T) {
	var got int64
	capture := func(w http.ResponseWriter, r *http.Request) { got = BodyLimitFrom(r.Context()) }
	r := chi.NewRouter()
	r.Use(BodyLimit(64))
	r.Post("/text", capture)
	r.With((&MediaGate{MaxBody: 1024}).Handler).Post("/image", capture)

	for path, want := range map[string]int64{"/text": 64, "/image": 1024} {
		got = -1
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}")))
		if got != want {
			t.Errorf("%s: limit %d, want %d", path, got, want)
		}
	}
}

// The outcome of a slow request reaches the caller after the server's own read
// and write timeouts, with or without a cap on concurrency.
func TestMediaGateAnswersAfterServerWriteTimeout(t *testing.T) {
	for name, slots := range map[string]chan struct{}{"slots": make(chan struct{}, 1), "unlimited": nil} {
		t.Run(name, func(t *testing.T) {
			gate := &MediaGate{Slots: slots, MaxBody: 1 << 20, ReadTimeout: 200 * time.Millisecond, WriteTimeout: 5 * time.Second}
			r := chi.NewRouter()
			r.Use(Logging(slog.New(slog.DiscardHandler)))
			r.Use(BodyLimit(100))
			r.With(gate.Handler).Post("/image", func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				select {
				case <-time.After(500 * time.Millisecond):
					w.WriteHeader(http.StatusCreated)
				case <-r.Context().Done():
					t.Error("request canceled by a server timeout")
				}
			})
			srv := httptest.NewUnstartedServer(r)
			srv.Config.ReadTimeout = 200 * time.Millisecond
			srv.Config.WriteTimeout = 200 * time.Millisecond
			srv.Start()
			defer srv.Close()

			resp, err := http.Post(srv.URL+"/image", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatalf("no response: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("status %d, want 201", resp.StatusCode)
			}
		})
	}
}
