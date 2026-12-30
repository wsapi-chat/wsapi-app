package whatsapp

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/util/cbcutil"

	"github.com/wsapi-chat/wsapi-app/internal/event"
)

// These tests run the real whatsmeow client against a simulated network.

// newMediaClient returns an unpaired client with two known media hosts,
// a.example and b.example, whose media traffic goes through rt.
func newMediaClient(t *testing.T, rt roundTripFunc) *whatsmeow.Client {
	t.Helper()
	client := whatsmeow.NewClient(&store.Device{}, nil)
	client.SetMediaHTTPClient(&http.Client{Transport: rt})
	// The hosts normally come from the WhatsApp connection, and the cache is
	// not exported.
	cache := reflect.ValueOf(client).Elem().FieldByName("mediaConnCache")
	*(**whatsmeow.MediaConn)(unsafe.Pointer(cache.UnsafeAddr())) = &whatsmeow.MediaConn{
		TTL: 24 * 3600, FetchedAt: time.Now(),
		Hosts: []whatsmeow.MediaConnHost{{Hostname: "a.example"}, {Hostname: "b.example"}},
	}
	return client
}

func respond(status int, body io.Reader) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body)}
}

// encryptedMedia returns a file, its encrypted form and its media ID.
func encryptedMedia(t *testing.T) (plain, enc []byte, mediaID string) {
	t.Helper()
	plain = make([]byte, 100_000)
	_, _ = rand.New(rand.NewSource(1)).Read(plain)
	key := bytes.Repeat([]byte{7}, 32)
	keys, err := hkdf.Key(sha256.New, key, nil, string(whatsmeow.MediaDocument), 112)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	hash, encHash, size, _, err := cbcutil.EncryptStream(keys[16:48], keys[:16], keys[48:80], bytes.NewReader(plain), &buf)
	if err != nil {
		t.Fatal(err)
	}
	mediaID, err = event.EncodeMediaID(event.MediaDownloadInfo{
		MediaType: "document", MimeType: "application/pdf", DirectPath: "/v/file?x=1",
		MediaKey: key, FileLength: size, FileSHA256: hash, FileEncSHA256: encHash,
	})
	if err != nil {
		t.Fatal(err)
	}
	return plain, buf.Bytes(), mediaID
}

func TestDownloadMovesToNextHost(t *testing.T) {
	plain, enc, mediaID := encryptedMedia(t)
	netErr := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}

	for name, firstHost := range map[string]func() (*http.Response, error){
		"unreachable": func() (*http.Response, error) { return nil, netErr },
		"unavailable": func() (*http.Response, error) { return respond(http.StatusServiceUnavailable, http.NoBody), nil },
		"server error": func() (*http.Response, error) {
			return respond(http.StatusInternalServerError, http.NoBody), nil
		},
		"cut short": func() (*http.Response, error) {
			return respond(http.StatusOK, io.MultiReader(bytes.NewReader(enc[:5000]), errReader{io.ErrUnexpectedEOF})), nil
		},
		"cut short by the network": func() (*http.Response, error) {
			return respond(http.StatusOK, io.MultiReader(bytes.NewReader(enc[:5000]), errReader{netErr})), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { // skips over the waits between retries
				client := newMediaClient(t, func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "a.example" {
						return firstHost()
					}
					if got := r.URL.Query().Get("mms-type"); got != "document" {
						t.Errorf("mms-type = %q", got)
					}
					return respond(http.StatusOK, bytes.NewReader(enc)), nil
				})
				svc := &MediaService{dl: clientDownloader{client}, maxFileSize: 1 << 20}
				res, err := svc.DownloadByID(t.Context(), mediaID)
				if err != nil {
					t.Fatalf("download failed: %v", err)
				}
				defer func() { _ = res.Body.Close() }()
				got, err := io.ReadAll(res.Body)
				if err != nil || !bytes.Equal(got, plain) || res.Size != int64(len(plain)) {
					t.Fatalf("got %d bytes (size %d, err %v), want the original %d", len(got), res.Size, err, len(plain))
				}
			})
		})
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestDownloadAllHostsDown(t *testing.T) {
	_, _, mediaID := encryptedMedia(t)
	synctest.Test(t, func(t *testing.T) {
		client := newMediaClient(t, func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
		})
		_, err := (&MediaService{dl: clientDownloader{client}}).DownloadByID(t.Context(), mediaID)
		if err == nil || !strings.Contains(err.Error(), errMediaHostUnreachable.Error()) {
			t.Fatalf("err = %v, want %q", err, errMediaHostUnreachable)
		}
	})
}

// A file that arrives whole but with a wrong MAC is an error of the file: it is
// reported as such, without asking the next host.
func TestDownloadInvalidHMACIsFinal(t *testing.T) {
	_, enc, _ := encryptedMedia(t)
	enc[len(enc)-1] ^= 1
	encHash := sha256.Sum256(enc)
	mediaID, err := event.EncodeMediaID(event.MediaDownloadInfo{
		MediaType: "document", DirectPath: "/v/file?x=1", MediaKey: bytes.Repeat([]byte{7}, 32),
		FileLength: 100_000, FileSHA256: make([]byte, 32), FileEncSHA256: encHash[:],
	})
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	client := newMediaClient(t, func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return respond(http.StatusOK, bytes.NewReader(enc)), nil
	})
	_, err = (&MediaService{dl: clientDownloader{client}}).DownloadByID(t.Context(), mediaID)
	if err == nil || !strings.Contains(err.Error(), whatsmeow.ErrInvalidMediaHMAC.Error()) {
		t.Fatalf("err = %v, want %q", err, whatsmeow.ErrInvalidMediaHMAC)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
}

// A disk failure is reported at once as the server's, instead of being retried
// as if the network had failed.
func TestDownloadStorageFailure(t *testing.T) {
	_, enc, _ := encryptedMedia(t)
	var requests atomic.Int32
	client := newMediaClient(t, func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return respond(http.StatusOK, bytes.NewReader(enc)), nil
	})
	f := readOnlyTempFile(t)
	msg := buildDownloadableMessage(event.MediaDownloadInfo{MediaType: "document", DirectPath: "/v", MediaKey: make([]byte, 32), FileEncSHA256: make([]byte, 32)})
	err := clientDownloader{client}.DownloadToFile(t.Context(), msg, f)
	var storage *StorageError
	if !errors.As(err, &storage) {
		t.Fatalf("err = %v, want a StorageError", err)
	}
	if n := requests.Load(); n > 1 {
		t.Fatalf("%d requests, want no retries", n)
	}
}

// readOnlyTempFile returns a TempFile that can't be written to.
func readOnlyTempFile(t *testing.T) *TempFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return &TempFile{f: f}
}

func TestStorageErrorHidesCause(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	_, _, mediaID := encryptedMedia(t)
	client := newMediaClient(t, func(*http.Request) (*http.Response, error) {
		return nil, errors.New("unexpected request")
	})
	_, downloadErr := (&MediaService{dl: clientDownloader{client}}).DownloadByID(t.Context(), mediaID)
	_, uploadErr := (&MessageService{client: client}).SendImage(t.Context(), "5491100000000", []byte("x"), "image/png", MediaSendOptions{})
	_, writeErr := readOnlyTempFile(t).Write([]byte("x"))
	for name, err := range map[string]error{"download": downloadErr, "upload": uploadErr, "write": writeErr} {
		var storage *StorageError
		if !errors.As(err, &storage) {
			t.Errorf("%s: err = %v, want a StorageError", name, err)
			continue
		}
		if strings.Contains(err.Error(), string(filepath.Separator)) {
			t.Errorf("%s: %q names a server path", name, err)
		}
		var netErr net.Error
		if errors.As(err, &netErr) {
			t.Errorf("%s: whatsmeow would take the error for a network one", name)
		}
	}
}

// Every kind of send uploads from a file rather than from memory, and that file
// is already unlinked, so a killed process leaves nothing behind.
func TestSendsUploadFromUnlinkedFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	data := []byte("media bytes")

	uploads := 0
	client := newMediaClient(t, func(r *http.Request) (*http.Response, error) {
		uploads++
		if r.GetBody != nil { // set by net/http for in-memory bodies only
			t.Error("the encrypted file is held in memory")
		}
		if n, err := io.Copy(io.Discard, r.Body); err != nil || n != r.ContentLength {
			t.Errorf("read %d of %d bytes: %v", n, r.ContentLength, err)
		}
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Errorf("temp files visible during the upload: %v (err %v)", left, err)
		}
		return respond(http.StatusOK, strings.NewReader(`{"url":"https://a.example/f","direct_path":"/f"}`)), nil
	})
	messages := &MessageService{client: client}
	statuses := &StatusService{client: client}

	// Every send fails after the upload, because the client isn't paired.
	ctx := t.Context()
	_, _ = messages.SendImage(ctx, "5491100000000", data, "image/png", MediaSendOptions{})
	_, _ = messages.SendVideo(ctx, "5491100000000", data, "video/mp4", MediaSendOptions{})
	_, _ = messages.SendDocument(ctx, "5491100000000", data, "a.pdf", MediaSendOptions{})
	_, _ = statuses.PostImageStatus(ctx, data, "image/png", "")
	_, _ = statuses.PostVideoStatus(ctx, data, "video/mp4", "")
	if uploads != 5 {
		t.Fatalf("%d uploads, want 5", uploads)
	}
}

func TestUploadStalled(t *testing.T) {
	for name, readBody := range map[string]bool{"no byte taken": false, "no answer": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := newMediaClient(t, func(r *http.Request) (*http.Response, error) {
					if readBody {
						_, _ = io.Copy(io.Discard, r.Body)
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				})
				start := time.Now()
				_, err := (&MessageService{client: client}).SendImage(t.Context(), "5491100000000", []byte("x"), "image/png", MediaSendOptions{})
				if !errors.Is(err, ErrTimeout) {
					t.Fatalf("err = %v, want ErrTimeout", err)
				}
				if took := time.Since(start); took != uploadStallTimeout {
					t.Fatalf("gave up after %s, want %s", took, uploadStallTimeout)
				}
			})
		})
	}
}

// 100 MB at 1 Mbps: far slower than any fixed limit that would free a hung
// upload in reasonable time, but it never stops moving.
func TestUploadSlowButHealthy(t *testing.T) {
	const size = 100 << 20
	const bytesPerSecond = 1_000_000 / 8
	synctest.Test(t, func(t *testing.T) {
		client := newMediaClient(t, func(r *http.Request) (*http.Response, error) {
			for {
				n, err := io.CopyN(io.Discard, r.Body, 1<<20)
				select {
				case <-time.After(time.Duration(n) * time.Second / bytesPerSecond):
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				if err == io.EOF {
					return respond(http.StatusOK, strings.NewReader(`{}`)), nil
				}
			}
		})
		start := time.Now()
		if _, err := uploadMedia(t.Context(), client, make([]byte, size), whatsmeow.MediaDocument); err != nil {
			t.Fatalf("upload cut after %s: %v", time.Since(start), err)
		}
		if took := time.Since(start); took < 10*time.Minute || took > MediaUploadWindow {
			t.Fatalf("took %s, want it within the %s the connection is kept for", took, MediaUploadWindow)
		}
	})
}

// A caller that goes away is not reported as a stalled upload.
func TestUploadCanceledByCaller(t *testing.T) {
	client := newMediaClient(t, func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := uploadMedia(ctx, client, []byte("x"), whatsmeow.MediaImage)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
