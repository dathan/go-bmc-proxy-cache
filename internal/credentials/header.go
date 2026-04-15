package credentials

import "net/http"

const (
	HeaderUsername = "X-BMC-Username"
	HeaderPassword = "X-BMC-Password"
)

// FromHeaders extracts BMC credentials from request headers.
// Returns nil if either header is absent.
func FromHeaders(r *http.Request) *Credentials {
	u := r.Header.Get(HeaderUsername)
	p := r.Header.Get(HeaderPassword)
	if u == "" || p == "" {
		return nil
	}
	return &Credentials{Username: u, Password: p}
}
