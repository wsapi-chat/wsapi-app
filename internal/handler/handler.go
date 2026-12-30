package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/wsapi-chat/wsapi-app/internal/httputil"
	"github.com/wsapi-chat/wsapi-app/internal/instance"
	"github.com/wsapi-chat/wsapi-app/internal/server/middleware"
	"github.com/wsapi-chat/wsapi-app/internal/validate"
	"github.com/wsapi-chat/wsapi-app/internal/whatsapp"
)

// statusClientClosedRequest is nginx's de-facto convention for "client gave
// up before we could respond." Not in net/http, but widely understood.
const statusClientClosedRequest = 499

// Handler provides shared helpers for all HTTP handlers.
type Handler struct {
	Logger *slog.Logger
	// MediaGate wraps the routes that carry media (base64 data, media URLs,
	// pictures): larger body cap plus a process-wide concurrency slot. Set before
	// RegisterRoutes; nil leaves those routes unwrapped.
	MediaGate func(http.Handler) http.Handler
}

// media returns the middleware for media routes, or a no-op when unset.
func (h *Handler) media() func(http.Handler) http.Handler {
	if h.MediaGate == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return h.MediaGate
}

// Instance extracts the resolved Instance from the request context.
// The RequireService middleware guarantees the instance and its Service are non-nil.
func (h *Handler) Instance(r *http.Request) *instance.Instance {
	return r.Context().Value(middleware.InstanceKey).(*instance.Instance)
}

// Decode reads and validates a JSON request body into target.
// Returns false and writes an error response if decoding or validation fails.
//
// The body is read whole and then unmarshalled: json.Decoder would grow its own
// buffer by doubling, holding up to twice a large base64 body. Base64 fields
// typed []byte are decoded straight from that buffer, without an intermediate
// string. A body over the route's cap (see middleware.BodyLimit) gets 413.
func (h *Handler) Decode(w http.ResponseWriter, r *http.Request, target any) bool {
	body, err := readBody(r)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			h.Error(w, middleware.BodyTooLargeDetail(maxErr.Limit), http.StatusRequestEntityTooLarge)
			return false
		}
		var storage *whatsapp.StorageError
		if errors.As(err, &storage) {
			h.ServiceError(w, err)
			return false
		}
		h.Error(w, fmt.Sprintf("invalid request body: %s", err), http.StatusBadRequest)
		return false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		h.Error(w, "invalid request body: EOF", http.StatusBadRequest)
		return false
	}
	if err := json.Unmarshal(body, target); err != nil {
		h.Error(w, fmt.Sprintf("invalid request body: %s", err), http.StatusBadRequest)
		return false
	}
	if err := validate.Struct(target); err != nil {
		h.Error(w, fmt.Sprintf("validation error: %s", err), http.StatusBadRequest)
		return false
	}
	return true
}

// spoolThreshold is the size above which a body of unknown length is staged
// on disk before being loaded into memory.
const spoolThreshold = 1 << 20

// readBody reads the whole request body into a buffer allocated once at its
// final size. With a Content-Length that is direct. Without one (chunked, as
// some reverse proxies forward requests) a growing buffer would hold up to
// twice the body while it doubles, so anything over spoolThreshold is first
// written to a temp file and then read back into an exact-size slice.
//
// A Content-Length over the route's cap is rejected before anything is
// allocated: the buffer is sized from the header, so trusting it would let a
// tiny request reserve gigabytes. With no cap, a large Content-Length takes the
// temp-file path, which only holds what actually arrives.
func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	limit := middleware.BodyLimitFrom(r.Context())
	n := r.ContentLength
	if limit > 0 && n > limit {
		return nil, &http.MaxBytesError{Limit: limit}
	}
	var buf bytes.Buffer
	if n > 0 && n < 1<<31 && (limit > 0 || n <= spoolThreshold) {
		buf.Grow(int(n) + bytes.MinRead)
		_, err := buf.ReadFrom(r.Body)
		return buf.Bytes(), err
	}

	if _, err := buf.ReadFrom(io.LimitReader(r.Body, spoolThreshold)); err != nil || buf.Len() < spoolThreshold {
		return buf.Bytes(), err
	}

	f, err := whatsapp.NewTempFile("wsapi-body-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(buf.Bytes()); err != nil {
		return nil, fmt.Errorf("failed to write temp file: %w", err)
	}
	if _, err := io.Copy(f, r.Body); err != nil {
		return nil, err // includes *http.MaxBytesError
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, fmt.Errorf("failed to size temp file: %w", err)
	}
	out := make([]byte, size)
	if _, err := f.ReadAt(out, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("failed to read temp file: %w", err)
	}
	return out, nil
}

// JSON writes a JSON response with the given status code.
func (h *Handler) JSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		h.Logger.Error("failed to encode JSON response", "error", err)
	}
}

// Created sends a 201 response with {"id": id}.
func (h *Handler) Created(w http.ResponseWriter, id string) {
	h.JSON(w, http.StatusCreated, map[string]string{"id": id})
}

// NoContent sends a 204 No Content response.
func (h *Handler) NoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

// ServiceError maps a service-layer error to the appropriate HTTP status code.
//
// Every branch logs. The response body used to be the only record that a
// request had failed, so if the write deadline expired before the handler
// replied (see ServerConfig.WriteTimeoutDuration) the failure left no trace.
func (h *Handler) ServiceError(w http.ResponseWriter, err error) {
	status := h.serviceStatus(err)

	// Debug only because the detail is uninformative ("context canceled") and
	// the request-logging middleware already records the 499 and its duration
	// at Info. A cancellation is not benign: the caller gave up at its own,
	// shorter timeout on a request we were still working on.
	level := slog.LevelWarn
	if status == statusClientClosedRequest {
		level = slog.LevelDebug
	}
	attrs := []any{"status", status, "error", err}
	var storage *whatsapp.StorageError
	if errors.As(err, &storage) {
		// The operator has to act on it, and the message leaves the cause out.
		level = slog.LevelError
		attrs = append(attrs, "cause", storage.Err)
	}
	h.log().Log(context.Background(), level, "request failed", attrs...)
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	}

	if status == statusClientClosedRequest {
		// Client disconnected before we could respond. The body likely
		// won't land, but we still emit a status so any intermediary
		// proxy doesn't see a hung connection.
		h.Error(w, "request canceled", status)
		return
	}
	h.Error(w, err.Error(), status)
}

// serviceStatus classifies a service-layer error. Split out from ServiceError so
// the mapping can be tested without an http.ResponseWriter.
func (h *Handler) serviceStatus(err error) int {
	var storage *whatsapp.StorageError
	switch {
	case errors.As(err, &storage):
		return http.StatusInternalServerError
	case errors.Is(err, httputil.ErrPrivateAddress), errors.Is(err, httputil.ErrUnsupportedScheme):
		// Rejected media URL: the caller's input, never retryable.
		return http.StatusBadRequest
	case errors.Is(err, whatsapp.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, whatsapp.ErrUpstream):
		return http.StatusBadGateway
	case errors.Is(err, whatsapp.ErrTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, whatsapp.ErrBusy):
		return http.StatusServiceUnavailable
	case errors.Is(err, whatsapp.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	case whatsapp.IsUpstreamTimeout(err):
		// WhatsApp didn't answer in time — either no ack for the message or a
		// stalled info query. Transient and retryable, so it must not land in
		// the default 400 branch: a 400 tells the caller their request was
		// malformed and stops well-behaved clients from retrying.
		return http.StatusGatewayTimeout
	case errors.Is(err, whatsapp.ErrPasskeyPending), errors.Is(err, whatsapp.ErrNoPasskeyPending),
		errors.Is(err, whatsapp.ErrPasskeyNotConnected):
		return http.StatusConflict
	case errors.Is(err, context.Canceled):
		return statusClientClosedRequest
	default:
		return http.StatusBadRequest
	}
}

// log returns the handler's logger, falling back to the default so a
// zero-value Handler (as used in some tests) doesn't panic.
func (h *Handler) log() *slog.Logger {
	if h.Logger == nil {
		return slog.Default()
	}
	return h.Logger
}

// Error sends a JSON error response.
func (h *Handler) Error(w http.ResponseWriter, detail string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": status,
		"detail": detail,
	})
}

// Health is the health-check handler.
func Health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
