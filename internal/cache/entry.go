package cache

import (
	"net/http"
	"time"
)

// Entry holds a cached BMC response.
type Entry struct {
	Body       []byte
	StatusCode int
	Headers    http.Header
	CachedAt   time.Time
	TTL        time.Duration // application-level TTL (not the otter storage TTL)
}

// Age returns the time elapsed since this entry was cached.
func (e *Entry) Age() time.Duration {
	return time.Since(e.CachedAt)
}

// IsFresh returns true if the entry is within its application TTL.
func (e *Entry) IsFresh() bool {
	return e.Age() <= e.TTL
}

// IsStaleWithin returns true if the entry is expired but still within maxAge of its cache time.
// Used to decide whether to serve stale content on upstream error.
func (e *Entry) IsStaleWithin(maxAge time.Duration) bool {
	return time.Since(e.CachedAt) <= maxAge
}
