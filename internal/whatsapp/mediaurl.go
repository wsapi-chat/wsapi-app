package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/wsapi-chat/wsapi-app/internal/httputil"
)

// maxDownloadSize is the hard ceiling for media fetched from a URL, whatever
// MediaMaxFileSize says: the file is held in memory until it's uploaded.
const maxDownloadSize int64 = 50 * 1024 * 1024 // 50 MB

// allowPrivateMediaURLs lets media URLs reach loopback/private/link-local
// addresses. Off by default so API callers can't use media sends to reach
// services on the server's own network.
var allowPrivateMediaURLs atomic.Bool

// SetAllowPrivateMediaURLs sets whether media URL downloads may reach
// non-public addresses (WSAPI_MEDIA_ALLOW_PRIVATE_URLS).
func SetAllowPrivateMediaURLs(allow bool) {
	allowPrivateMediaURLs.Store(allow)
}

// DownloadMediaFromURL downloads media from a URL with size limits and
// browser-like headers to avoid 406 responses from some servers.
//
// The size limit is maxSize (MediaMaxFileSize) capped at 50 MB; 0 means just
// the 50 MB cap. A larger file fails with ErrTooLarge.
func DownloadMediaFromURL(ctx context.Context, rawURL string, maxSize int64) ([]byte, error) {
	return downloadMediaFromURL(ctx, rawURL, urlDownloadLimit(maxSize), httputil.NewPublicClient(30*time.Second, allowPrivateMediaURLs.Load()))
}

// urlDownloadLimit is the effective size cap for a media URL download.
func urlDownloadLimit(maxSize int64) int64 {
	if maxSize > 0 && maxSize < maxDownloadSize {
		return maxSize
	}
	return maxDownloadSize
}

func downloadMediaFromURL(ctx context.Context, rawURL string, limit int64, client *http.Client) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, httputil.ErrUnsupportedScheme
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := client.Do(req)
	if err != nil {
		// Bare sentinels so the caller gets a clean 400 without dial details.
		if errors.Is(err, httputil.ErrPrivateAddress) {
			return nil, httputil.ErrPrivateAddress
		}
		if errors.Is(err, httputil.ErrUnsupportedScheme) {
			return nil, httputil.ErrUnsupportedScheme
		}
		return nil, fmt.Errorf("failed to download from URL: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	// Status first: an error page is not the media and its size is irrelevant.
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download from URL: status code %d", resp.StatusCode)
	}

	if resp.ContentLength > limit {
		return nil, fmt.Errorf("%w: media at url is %d bytes, the limit is %d bytes", ErrTooLarge, resp.ContentLength, limit)
	}

	var buf bytes.Buffer
	if resp.ContentLength > 0 {
		buf.Grow(int(resp.ContentLength) + bytes.MinRead)
	}
	if _, err := buf.ReadFrom(&io.LimitedReader{R: resp.Body, N: limit + 1}); err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	if int64(buf.Len()) > limit {
		return nil, fmt.Errorf("%w: media at url exceeds the limit of %d bytes", ErrTooLarge, limit)
	}
	return buf.Bytes(), nil
}
