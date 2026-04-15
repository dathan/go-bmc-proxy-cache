package upstream

import (
	"fmt"
	"net"
	"net/http"

	"github.com/dathan/go-bmc-proxy-cache/internal/credentials"
)

// hopByHopHeaders are stripped before forwarding (RFC 7230 §6.1).
var hopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"TE", "Trailers", "Transfer-Encoding", "Upgrade",
}

// internalHeaders are proxy-specific headers stripped before forwarding.
var internalHeaders = []string{
	"Authorization",
	"X-BMC-Host",
	credentials.HeaderUsername,
	credentials.HeaderPassword,
	"X-Stale-On-Error",
}

// BuildRequest constructs the forwarded request to the target BMC.
// The BMC scheme is https; host is taken from bmcHost.
func BuildRequest(r *http.Request, bmcHost string, creds *credentials.Credentials) (*http.Request, error) {
	target := fmt.Sprintf("https://%s%s", bmcHost, r.URL.RequestURI())
	fwd, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
	if err != nil {
		return nil, fmt.Errorf("building upstream request: %w", err)
	}

	// Copy headers from inbound request.
	for k, vv := range r.Header {
		fwd.Header[k] = vv
	}

	// Strip hop-by-hop and internal headers.
	for _, h := range hopByHopHeaders {
		fwd.Header.Del(h)
	}
	for _, h := range internalHeaders {
		fwd.Header.Del(h)
	}

	// Set Host to the BMC target.
	fwd.Host = bmcHost

	// Set BMC basic auth credentials.
	fwd.SetBasicAuth(creds.Username, creds.Password)

	// Append client IP to X-Forwarded-For.
	if clientIP, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if prior := fwd.Header.Get("X-Forwarded-For"); prior != "" {
			fwd.Header.Set("X-Forwarded-For", prior+", "+clientIP)
		} else {
			fwd.Header.Set("X-Forwarded-For", clientIP)
		}
	}

	return fwd, nil
}
