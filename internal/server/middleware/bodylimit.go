package middleware

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

type bodyKey struct{}

// bodyLimitKey holds the body cap in force for the request: BodyLimit's,
// or MediaGate's on media routes.
type bodyLimitKey struct{}

// BodyLimitFrom returns the body cap in force for the request (0 = none).
// Readers use it to reject a Content-Length over the cap before allocating a
// buffer for it: MaxBytesReader only stops the read, not a buffer sized from
// the header.
func BodyLimitFrom(ctx context.Context) int64 {
	n, _ := ctx.Value(bodyLimitKey{}).(int64)
	return n
}

// BodyLimit caps every request body at limit bytes (0 = no cap). Reading past
// it fails with *http.MaxBytesError, which handlers answer with 413.
//
// The original body is kept in the context so MediaGate can swap in the larger
// media cap on the routes that take base64 or downloaded media. Register it
// after any middleware that replaces r.Body (e.g. request logging).
func BodyLimit(limit int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body == nil || r.Body == http.NoBody {
				next.ServeHTTP(w, r)
				return
			}
			orig := r.Body
			ctx := context.WithValue(r.Context(), bodyKey{}, orig)
			ctx = context.WithValue(ctx, bodyLimitKey{}, limit)
			r = r.WithContext(ctx)
			// No early Content-Length check here: on media routes MediaGate
			// replaces this cap, so the body is only judged when read.
			if limit > 0 {
				r.Body = http.MaxBytesReader(w, orig, limit)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// BodyTooLargeDetail is the 413 message for a body over limit bytes.
func BodyTooLargeDetail(limit int64) string {
	return fmt.Sprintf("request body too large: the limit for this endpoint is %d bytes", limit)
}

// MediaGate guards the routes that hold a whole media file in memory (sends
// with base64 data or a url, status posts, pictures).
//
//   - Body: replaces BodyLimit's cap with MaxBody, the base64 size of a
//     maximum media file plus room for the JSON around it.
//   - Concurrency: takes a slot from Slots, the process-wide semaphore also used
//     by /media/download, before the body is read, and holds it until the handler
//     returns. A request waits for its turn and gets 503 with Retry-After after
//     MaxWait. A client that goes away does not usually end the wait: net/http
//     only notices once the body has been read, which happens after the wait.
//     nil Slots = no cap; MaxWait 0 = no limit on the wait.
//
// Waiting eats into the server's read and write deadlines, which run from the
// start of the request, so they are set again to ReadTimeout and WriteTimeout
// once the wait is over. WriteTimeout can be longer than the server's, to give a
// slow upload to WhatsApp time to finish and be answered.
type MediaGate struct {
	Slots        chan struct{}
	MaxBody      int64
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	MaxWait      time.Duration
	Logger       *slog.Logger
}

// mediaSlotRetryAfter is the Retry-After (seconds) sent with a 503 when no
// media slot frees up within MaxWait.
const mediaSlotRetryAfter = "5"

// Handler is the chi middleware. A nil gate passes requests through.
func (g *MediaGate) Handler(next http.Handler) http.Handler {
	if g == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.MaxBody > 0 && r.ContentLength > g.MaxBody {
			jsonError(w, BodyTooLargeDetail(g.MaxBody), http.StatusRequestEntityTooLarge)
			return
		}
		if orig, ok := r.Context().Value(bodyKey{}).(io.ReadCloser); ok {
			r.Body = orig
		}
		if g.MaxBody > 0 && r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, g.MaxBody)
		}
		r = r.WithContext(context.WithValue(r.Context(), bodyLimitKey{}, g.MaxBody))

		if g.Slots != nil {
			var timeout <-chan time.Time
			if g.MaxWait > 0 {
				t := time.NewTimer(g.MaxWait)
				defer t.Stop()
				timeout = t.C
			}
			select {
			case g.Slots <- struct{}{}:
				defer func() { <-g.Slots }()
			case <-r.Context().Done():
				jsonError(w, "request canceled while waiting for a media slot", 499)
				return
			case <-timeout:
				w.Header().Set("Retry-After", mediaSlotRetryAfter)
				jsonError(w, "media slots are busy, retry later", http.StatusServiceUnavailable)
				return
			}
		}
		g.extendDeadlines(w)
		next.ServeHTTP(w, r)
	})
}

func (g *MediaGate) extendDeadlines(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	now := time.Now()
	var err error
	if g.ReadTimeout > 0 {
		err = errors.Join(err, rc.SetReadDeadline(now.Add(g.ReadTimeout)))
	}
	if g.WriteTimeout > 0 {
		err = errors.Join(err, rc.SetWriteDeadline(now.Add(g.WriteTimeout)))
	}
	if err != nil && g.Logger != nil {
		g.Logger.Debug("media gate: could not extend connection deadlines", "error", err)
	}
}
