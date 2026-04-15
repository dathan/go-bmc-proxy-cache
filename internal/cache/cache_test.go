package cache_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/dathan/go-bmc-proxy-cache/internal/cache"
)

// newTestCache builds a small cache suitable for unit tests.
func newTestCache(t *testing.T) *cache.Cache {
	t.Helper()
	c, err := cache.New(100, 5*time.Minute)
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

func makeEntry(body string, ttl time.Duration) *cache.Entry {
	return &cache.Entry{
		Body:       []byte(body),
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": {"application/json"}},
		CachedAt:   time.Now(),
		TTL:        ttl,
	}
}

// ---------------------------------------------------------------------------
// Key tests
// ---------------------------------------------------------------------------

func TestBuildKey(t *testing.T) {
	tests := []struct {
		bmcHost string
		path    string
		want    string
	}{
		{"bmc1.example.com", "/redfish/v1/Systems", "bmc1.example.com|/redfish/v1/systems"},
		{"BMC2", "/Redfish/V1/Systems/", "bmc2|/redfish/v1/systems"},
		{"bmc3", "/", "bmc3|/"},
		{"bmc3", "", "bmc3|/"},
	}
	for _, tc := range tests {
		got := cache.BuildKey(tc.bmcHost, tc.path)
		if got != tc.want {
			t.Errorf("BuildKey(%q, %q) = %q, want %q", tc.bmcHost, tc.path, got, tc.want)
		}
	}
}

func TestSplitKey(t *testing.T) {
	tests := []struct {
		key      string
		wantHost string
		wantPath string
	}{
		{"bmc1|/redfish/v1/systems", "bmc1", "/redfish/v1/systems"},
		{"host", "host", "/"},
		{"bmc1|/", "bmc1", "/"},
	}
	for _, tc := range tests {
		h, p := cache.SplitKey(tc.key)
		if h != tc.wantHost || p != tc.wantPath {
			t.Errorf("SplitKey(%q) = (%q, %q), want (%q, %q)", tc.key, h, p, tc.wantHost, tc.wantPath)
		}
	}
}

func TestNormalizePath(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"/redfish/v1/Systems", "/redfish/v1/systems"},
		{"/Redfish/V1/Systems/", "/redfish/v1/systems"},
		{"/redfish/v1/systems?foo=bar", "/redfish/v1/systems"},
		{"/redfish/v1/systems#anchor", "/redfish/v1/systems"},
		{"/redfish/../v1/systems", "/v1/systems"},
		{"", "/"},
	}
	for _, tc := range tests {
		got := cache.NormalizePath(tc.input)
		if got != tc.want {
			t.Errorf("NormalizePath(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Entry freshness tests
// ---------------------------------------------------------------------------

func TestEntryIsFresh(t *testing.T) {
	e := &cache.Entry{
		CachedAt: time.Now().Add(-10 * time.Second),
		TTL:      30 * time.Second,
	}
	if !e.IsFresh() {
		t.Error("expected entry to be fresh within TTL")
	}
}

func TestEntryIsStale(t *testing.T) {
	e := &cache.Entry{
		CachedAt: time.Now().Add(-60 * time.Second),
		TTL:      30 * time.Second,
	}
	if e.IsFresh() {
		t.Error("expected entry to be stale past TTL")
	}
}

func TestEntryIsStaleWithin(t *testing.T) {
	e := &cache.Entry{
		CachedAt: time.Now().Add(-90 * time.Second),
		TTL:      30 * time.Second,
	}
	if !e.IsStaleWithin(5 * time.Minute) {
		t.Error("expected stale entry to be within maxStaleAge")
	}
	if e.IsStaleWithin(60 * time.Second) {
		t.Error("expected stale entry to be outside maxStaleAge")
	}
}

// ---------------------------------------------------------------------------
// Cache get/set tests
// ---------------------------------------------------------------------------

func TestSetAndGetFresh(t *testing.T) {
	c := newTestCache(t)
	entry := makeEntry(`{"PowerState":"On"}`, 5*time.Minute)

	c.Set("bmc1", "/redfish/v1/systems", entry)

	got, ok := c.GetFresh("bmc1", "/redfish/v1/systems")
	if !ok {
		t.Fatal("GetFresh: expected hit after Set")
	}
	if string(got.Body) != `{"PowerState":"On"}` {
		t.Errorf("GetFresh body = %q, want %q", got.Body, `{"PowerState":"On"}`)
	}
}

func TestGetFreshMiss(t *testing.T) {
	c := newTestCache(t)
	_, ok := c.GetFresh("bmc1", "/redfish/v1/systems")
	if ok {
		t.Error("GetFresh: expected miss for uncached key")
	}
}

func TestGetFreshExpired(t *testing.T) {
	c := newTestCache(t)
	entry := &cache.Entry{
		Body:       []byte(`{"PowerState":"On"}`),
		StatusCode: http.StatusOK,
		Headers:    http.Header{},
		CachedAt:   time.Now().Add(-10 * time.Second),
		TTL:        1 * time.Second, // already expired
	}
	c.Set("bmc1", "/redfish/v1/systems", entry)

	_, ok := c.GetFresh("bmc1", "/redfish/v1/systems")
	if ok {
		t.Error("GetFresh: expected miss for expired entry")
	}
}

func TestGetStaleReturnsExpiredEntry(t *testing.T) {
	c := newTestCache(t)
	entry := &cache.Entry{
		Body:       []byte(`{"PowerState":"On"}`),
		StatusCode: http.StatusOK,
		Headers:    http.Header{},
		CachedAt:   time.Now().Add(-10 * time.Second),
		TTL:        1 * time.Second, // expired
	}
	c.Set("bmc1", "/redfish/v1/systems", entry)

	got, ok := c.GetStale("bmc1", "/redfish/v1/systems")
	if !ok {
		t.Fatal("GetStale: expected hit for stale entry still within maxStaleAge")
	}
	if string(got.Body) != `{"PowerState":"On"}` {
		t.Errorf("GetStale body = %q", got.Body)
	}
}

func TestSetOverwritesExisting(t *testing.T) {
	c := newTestCache(t)
	c.Set("bmc1", "/redfish/v1/systems", makeEntry(`{"PowerState":"On"}`, 5*time.Minute))
	c.Set("bmc1", "/redfish/v1/systems", makeEntry(`{"PowerState":"Off"}`, 5*time.Minute))

	got, ok := c.GetFresh("bmc1", "/redfish/v1/systems")
	if !ok {
		t.Fatal("GetFresh: expected hit after overwrite")
	}
	if string(got.Body) != `{"PowerState":"Off"}` {
		t.Errorf("GetFresh body after overwrite = %q, want %q", got.Body, `{"PowerState":"Off"}`)
	}
}

func TestIsolationBetweenHosts(t *testing.T) {
	c := newTestCache(t)
	c.Set("bmc1", "/redfish/v1/systems", makeEntry(`bmc1-data`, 5*time.Minute))
	c.Set("bmc2", "/redfish/v1/systems", makeEntry(`bmc2-data`, 5*time.Minute))

	got1, _ := c.GetFresh("bmc1", "/redfish/v1/systems")
	got2, _ := c.GetFresh("bmc2", "/redfish/v1/systems")
	if string(got1.Body) == string(got2.Body) {
		t.Error("different BMC hosts should have isolated cache entries")
	}
}

// ---------------------------------------------------------------------------
// InvalidateTree tests
// ---------------------------------------------------------------------------

// TestInvalidateTreeEvictsDescendants documents the invalidation algorithm's
// conservative scope: writing to any path in /redfish/v1/... evicts ALL cached
// paths that share a common ancestor (/redfish, /redfish/v1, etc.), which in
// practice means the entire BMC cache is flushed on any write.
func TestInvalidateTreeEvictsDescendants(t *testing.T) {
	c := newTestCache(t)
	ttl := 5 * time.Minute

	// Populate several paths under /redfish/v1.
	c.Set("bmc1", "/redfish/v1/systems", makeEntry(`systems`, ttl))
	c.Set("bmc1", "/redfish/v1/systems/1", makeEntry(`system1`, ttl))
	c.Set("bmc1", "/redfish/v1/systems/1/processors", makeEntry(`processors`, ttl))
	// Chassis shares /redfish and /redfish/v1 as ancestors with Systems.
	c.Set("bmc1", "/redfish/v1/chassis", makeEntry(`chassis`, ttl))

	// A POST to /redfish/v1/Systems/1/Actions/ComputerSystem.Reset has ancestors:
	// /redfish, /redfish/v1, /redfish/v1/systems, /redfish/v1/systems/1, …
	// The algorithm evicts any cached path that is a descendant of ANY ancestor,
	// so /redfish/v1/chassis (under /redfish/) is also evicted.
	n := c.InvalidateTree("bmc1", "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset")
	if n == 0 {
		t.Error("InvalidateTree: expected at least one entry evicted")
	}

	// All paths in the Systems subtree must be gone.
	if _, ok := c.GetFresh("bmc1", "/redfish/v1/systems"); ok {
		t.Error("expected /redfish/v1/systems to be evicted")
	}
	if _, ok := c.GetFresh("bmc1", "/redfish/v1/systems/1"); ok {
		t.Error("expected /redfish/v1/systems/1 to be evicted")
	}
	if _, ok := c.GetFresh("bmc1", "/redfish/v1/systems/1/processors"); ok {
		t.Error("expected /redfish/v1/systems/1/processors to be evicted")
	}
	// Chassis is also evicted because it shares the /redfish and /redfish/v1 ancestors.
	if _, ok := c.GetFresh("bmc1", "/redfish/v1/chassis"); ok {
		t.Error("expected /redfish/v1/chassis to be evicted (shares /redfish/v1 ancestor)")
	}
}

func TestInvalidateTreeDoesNotCrossHosts(t *testing.T) {
	c := newTestCache(t)
	ttl := 5 * time.Minute

	c.Set("bmc1", "/redfish/v1/systems", makeEntry(`bmc1`, ttl))
	c.Set("bmc2", "/redfish/v1/systems", makeEntry(`bmc2`, ttl))

	c.InvalidateTree("bmc1", "/redfish/v1/systems")

	if _, ok := c.GetFresh("bmc1", "/redfish/v1/systems"); ok {
		t.Error("expected bmc1 entry to be evicted")
	}
	if _, ok := c.GetFresh("bmc2", "/redfish/v1/systems"); !ok {
		t.Error("expected bmc2 entry to remain (different host)")
	}
}

func TestInvalidateTreeReturnsCount(t *testing.T) {
	c := newTestCache(t)
	ttl := 5 * time.Minute
	c.Set("bmc1", "/redfish/v1/systems", makeEntry(`s`, ttl))
	c.Set("bmc1", "/redfish/v1/systems/1", makeEntry(`s1`, ttl))

	n := c.InvalidateTree("bmc1", "/redfish/v1/systems/1")
	if n < 2 {
		t.Errorf("InvalidateTree count = %d, want >= 2", n)
	}
}

func TestInvalidateTreeEmptyCache(t *testing.T) {
	c := newTestCache(t)
	n := c.InvalidateTree("bmc1", "/redfish/v1/systems")
	if n != 0 {
		t.Errorf("InvalidateTree on empty cache = %d, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// ancestorPaths / pathMatchesTree (via exported package helpers)
// These are tested indirectly through InvalidateTree above, but we exercise
// edge cases of NormalizePath that feed the invalidation logic.
// ---------------------------------------------------------------------------

func TestNormalizePathEdgeCases(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"/", "/"},
		{".", "/"},
		{"/redfish/v1/systems/../chassis", "/redfish/v1/chassis"},
	}
	for _, tc := range tests {
		got := cache.NormalizePath(tc.input)
		if got != tc.want {
			t.Errorf("NormalizePath(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}
