// Package upstream manages the HTTP client used to forward requests to BMCs.
package upstream

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"

	"github.com/dathan/go-bmc-proxy-cache/internal/config"
)

// NewClient returns an *http.Client configured for BMC upstream calls.
// TLS verification is skipped because BMC certificates are typically self-signed.
func NewClient(cfg config.ProxyConfig) *http.Client {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: cfg.TLSSkipVerify, //nolint:gosec // BMC certs are self-signed by design
		},
		MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
		MaxIdleConns:          0, // no global cap; each BMC is a distinct host
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	return &http.Client{
		Transport: transport,
		// No global Timeout here — callers wrap the context with a deadline instead,
		// so per-request timeouts are enforced via ctx cancellation.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			// Follow redirects transparently (BMCs occasionally redirect on auth).
			return nil
		},
	}
}
