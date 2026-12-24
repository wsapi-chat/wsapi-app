package httputil

import (
	"fmt"
	"net/http"
	"net/url"
	"time"
)

var (
	proxyURL *url.URL
	// proxyTransport is shared by every client from NewClient. A transport owns
	// its idle connections, so one per client would leave them open when the
	// client is dropped.
	proxyTransport *http.Transport
)

// Init parses the proxy URL and stores it for use by NewClient.
// Call this once at startup. If rawURL is empty, no proxy is configured.
func Init(rawURL string) error {
	if rawURL == "" {
		proxyURL, proxyTransport = nil, nil
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid proxy URL: %w", err)
	}
	proxyURL = u
	proxyTransport = &http.Transport{
		Proxy: http.ProxyURL(u),
		// Plain HTTP requests all count as the same host, the proxy, and the
		// default of 2 idle connections per host is low for many instances.
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
	}
	return nil
}

// NewClient returns an http.Client with the given timeout. If a proxy was
// configured via Init, the client uses a shared transport that routes through it.
func NewClient(timeout time.Duration) *http.Client {
	c := &http.Client{Timeout: timeout}
	if proxyTransport != nil {
		c.Transport = proxyTransport
	}
	return c
}
