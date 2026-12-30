package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"go.mau.fi/whatsmeow"
)

func mediaServer(t *testing.T, size int, withLength bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if withLength {
			w.Header().Set("Content-Length", strconv.Itoa(size))
		} else {
			w.(http.Flusher).Flush() // force chunked: no Content-Length
		}
		_, _ = w.Write(make([]byte, size))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDownloadMediaFromURLEnforcesMaxSize(t *testing.T) {
	SetAllowPrivateMediaURLs(true)
	defer SetAllowPrivateMediaURLs(false)

	for _, withLength := range []bool{true, false} {
		srv := mediaServer(t, 2048, withLength)

		if _, err := DownloadMediaFromURL(context.Background(), srv.URL, 1024); !errors.Is(err, ErrTooLarge) {
			t.Errorf("contentLength=%v: 2048 bytes over a 1024 cap: err = %v, want ErrTooLarge", withLength, err)
		}
		data, err := DownloadMediaFromURL(context.Background(), srv.URL, 2048)
		if err != nil || len(data) != 2048 {
			t.Errorf("contentLength=%v: exactly at the cap: len=%d err=%v", withLength, len(data), err)
		}
	}
}

func TestURLDownloadLimit(t *testing.T) {
	cases := []struct{ max, want int64 }{
		{0, maxDownloadSize},
		{100 << 20, maxDownloadSize}, // MediaMaxFileSize above 50 MB: the 50 MB ceiling stays
		{10 << 20, 10 << 20},
	}
	for _, c := range cases {
		if got := urlDownloadLimit(c.max); got != c.want {
			t.Errorf("urlDownloadLimit(%d) = %d, want %d", c.max, got, c.want)
		}
	}
}

// pngHeader returns a valid PNG signature + IHDR declaring w x h, which is
// all DecodeConfig reads. The pixel data never exists.
func pngHeader(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewGray(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.White)
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	// IHDR: length at 8, type at 12, width/height at 16..23, CRC at 29.
	putU32 := func(off, v int) {
		b[off], b[off+1], b[off+2], b[off+3] = byte(v>>24), byte(v>>16), byte(v>>8), byte(v)
	}
	putU32(16, w)
	putU32(20, h)
	putU32(29, int(crc32.ChecksumIEEE(b[12:29]))) // IHDR CRC over type+data
	return b
}

func TestResizeImageRejectsHugeDimensions(t *testing.T) {
	// ~70 bytes of PNG declaring 100000 x 100000 (10 Gpx, ~40 GB decoded).
	_, err := ResizeImageIfNeeded(pngHeader(t, 100000, 100000))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

// The largest photo of a 50 MP phone camera is accepted; one more row is not.
func TestResizeImagePixelLimit(t *testing.T) {
	// The file has no pixel data, so the accepted one fails later, on decoding.
	if _, err := ResizeImageIfNeeded(pngHeader(t, 8192, 6144)); err == nil || errors.Is(err, ErrTooLarge) {
		t.Errorf("8192x6144: err = %v, want a decoding error", err)
	}
	if _, err := ResizeImageIfNeeded(pngHeader(t, 8192, 6145)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("8192x6145: err = %v, want ErrTooLarge", err)
	}
}

func TestResizeImageAllowsNormalImages(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1000, 500))); err != nil {
		t.Fatal(err)
	}
	out, err := ResizeImageIfNeeded(buf.Bytes())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != 640 || cfg.Height != 320 {
		t.Fatalf("resized to %dx%d, want 640x320", cfg.Width, cfg.Height)
	}
}

// chunkedDownloader writes the payload in small chunks like a network copy.
type chunkedDownloader struct {
	size    int
	written int
}

func (c *chunkedDownloader) DownloadToFile(_ context.Context, _ whatsmeow.DownloadableMessage, f *TempFile) error {
	chunk := make([]byte, 32*1024)
	for left := c.size; left > 0; left -= len(chunk) {
		if left < len(chunk) {
			chunk = chunk[:left]
		}
		n, err := f.Write(chunk)
		c.written += n
		if err != nil {
			return err
		}
	}
	return nil
}

func TestDownloadByID_StopsWritingAtCap(t *testing.T) {
	// The media ID claims 512 bytes but the server keeps sending: the write
	// must fail at the cap instead of landing a 4 MB file on disk.
	dl := &chunkedDownloader{size: 4 << 20}
	svc := &MediaService{dl: dl, maxFileSize: 64 << 10}
	_, err := svc.DownloadByID(context.Background(), encodeTestMediaID(512))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	if limit := 64<<10 + encryptionOverhead; dl.written > limit {
		t.Fatalf("%d bytes reached the disk, want at most %d", dl.written, limit)
	}
}

func TestDownloadCapAllowsEncryptionOverhead(t *testing.T) {
	// An encrypted file of a max-size plaintext is up to 26 bytes longer.
	svc := &MediaService{dl: &chunkedDownloader{size: 1024 + encryptionOverhead}, maxFileSize: 1024}
	_, err := svc.DownloadByID(context.Background(), encodeTestMediaID(1024))
	// The mock doesn't decrypt, so the file stays over the plaintext cap and the
	// post-download check rejects it — but not the write cap.
	if !errors.Is(err, ErrTooLarge) || bytes.Contains([]byte(err.Error()), []byte("download exceeds")) {
		t.Fatalf("err = %v, want the post-download size check", err)
	}
}

type recordingUploader struct {
	got []byte
}

func (r *recordingUploader) UploadReader(_ context.Context, plaintext io.Reader, _ io.ReadWriteSeeker, _ whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	b, err := io.ReadAll(plaintext)
	r.got = b
	return whatsmeow.UploadResponse{FileLength: uint64(len(b))}, err
}

func TestUploadMediaStreamsThroughReader(t *testing.T) {
	up := &recordingUploader{}
	data := []byte("media bytes")
	resp, err := uploadMedia(context.Background(), up, data, whatsmeow.MediaImage)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(up.got, data) || resp.FileLength != uint64(len(data)) {
		t.Fatalf("uploaded %q (len %d), want %q", up.got, resp.FileLength, data)
	}
}

// Compile-time check: the real client can be used for uploads.
var _ mediaUploader = (*whatsmeow.Client)(nil)
