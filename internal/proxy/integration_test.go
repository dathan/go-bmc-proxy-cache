package proxy_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dathan/go-bmc-proxy-cache/internal/cache"
	"github.com/dathan/go-bmc-proxy-cache/internal/circuitbreaker"
	"github.com/dathan/go-bmc-proxy-cache/internal/config"
	"github.com/dathan/go-bmc-proxy-cache/internal/credentials"
	"github.com/dathan/go-bmc-proxy-cache/internal/proxy"
	"github.com/dathan/go-bmc-proxy-cache/internal/upstream"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// writeTempCredsFile creates a temporary credentials.yaml that matches all hosts.
func writeTempCredsFile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.yaml")
	content := `credentials:
  - host: "*"
    username: "testuser"
    password: "testpass"
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("writeTempCredsFile: %v", err)
	}
	return path
}

// testCfg returns a *config.Config suitable for integration tests.
// credsFile should be a path to a temporary credentials YAML file.
func testCfg(credsFile string) *config.Config {
	return &config.Config{
		Server: config.ServerConfig{
			Host:                    "127.0.0.1",
			Port:                    0,
			GracefulShutdownTimeout: 5 * time.Second,
			ReadTimeout:             10 * time.Second,
			WriteTimeout:            10 * time.Second,
		},
		Cache: config.CacheConfig{
			MaxEntries:   100,
			DefaultTTL:   5 * time.Minute,
			StaleOnError: true,
			MaxStaleAge:  1 * time.Hour,
		},
		Proxy: config.ProxyConfig{
			UpstreamTimeout:       5 * time.Second,
			ResponseHeaderTimeout: 5 * time.Second,
			MaxIdleConnsPerHost:   2,
			TLSSkipVerify:         true,
		},
		Auth: config.AuthConfig{
			Type:   "bearer",
			Tokens: []string{"test-token"},
		},
		Credentials: config.CredentialsConfig{
			File: credsFile,
		},
		CircuitBreaker: config.CircuitBreakerConfig{
			ConsecutiveFailures: 3,
			OpenTimeout:         200 * time.Millisecond,
			MaxRequestsHalfOpen: 1,
		},
		Vault:         config.VaultConfig{Enabled: false},
		Observability: config.ObservabilityConfig{MetricsPath: "/metrics"},
	}
}

// mockBMC is a controllable fake Redfish BMC server for testing.
type mockBMC struct {
	callCount atomic.Int32
	fail      atomic.Bool // when true, handler returns 503
	// systemsData is the JSON served at /redfish/v1/Systems (swapped after reset).
	systemsData atomic.Pointer[[]byte]

	server *httptest.Server
}

func newMockBMC(t *testing.T) *mockBMC {
	t.Helper()
	m := &mockBMC{}

	initial := mustReadTestdata(t, "systems_initial.json")
	m.systemsData.Store(&initial)

	mux := http.NewServeMux()
	mux.HandleFunc("/redfish/v1/Systems", m.handleSystems)
	mux.HandleFunc("/redfish/v1/Systems/1/Processors", m.handleProcessors)
	mux.HandleFunc("/redfish/v1/Systems/1/Actions/ComputerSystem.Reset", m.handleReset)

	m.server = httptest.NewTLSServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

// host returns the host:port (without scheme) of the mock BMC.
func (m *mockBMC) host() string {
	return strings.TrimPrefix(m.server.URL, "https://")
}

func (m *mockBMC) handleSystems(w http.ResponseWriter, _ *http.Request) {
	m.callCount.Add(1)
	if m.fail.Load() {
		http.Error(w, "simulated failure", http.StatusServiceUnavailable)
		return
	}
	data := *m.systemsData.Load()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (m *mockBMC) handleProcessors(w http.ResponseWriter, _ *http.Request) {
	m.callCount.Add(1)
	if m.fail.Load() {
		http.Error(w, "simulated failure", http.StatusServiceUnavailable)
		return
	}
	data := mustReadTestdata(nil, "processors.json")
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// handleReset simulates a ComputerSystem.Reset action: switches systems data to "updated".
func (m *mockBMC) handleReset(w http.ResponseWriter, r *http.Request) {
	m.callCount.Add(1)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	updated := mustReadTestdata(nil, "systems_updated.json")
	m.systemsData.Store(&updated)

	result := mustReadTestdata(nil, "reset_action.json")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(result)
}

// mustReadTestdata reads a file from the testdata directory.
// t may be nil when called from within an http.Handler (no test context).
func mustReadTestdata(t *testing.T, name string) []byte {
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		if t != nil {
			t.Fatalf("reading testdata/%s: %v", name, err)
		}
		panic("reading testdata/" + name + ": " + err.Error())
	}
	return data
}

// testEnv wires up a mock BMC and a proxy server for one test.
type testEnv struct {
	bmc         *mockBMC
	proxyServer *httptest.Server
	proxyCache  *cache.Cache
}

// newTestEnv creates a mock BMC and a fully wired proxy, returning both.
// cfg may be nil; if so, testCfg defaults are used.
func newTestEnv(t *testing.T, cfg *config.Config) *testEnv {
	t.Helper()

	bmc := newMockBMC(t)

	if cfg == nil {
		cfg = testCfg(writeTempCredsFile(t))
	}

	c, err := cache.New(cfg.Cache.MaxEntries, cfg.Cache.MaxStaleAge)
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	t.Cleanup(c.Close)

	creds, err := credentials.New(cfg)
	if err != nil {
		t.Fatalf("credentials.New: %v", err)
	}

	cb := circuitbreaker.New(cfg.CircuitBreaker)
	client := upstream.NewClient(cfg.Proxy)
	srv := proxy.New(cfg, c, creds, cb, client)

	ps := httptest.NewServer(srv.Handler())
	t.Cleanup(ps.Close)

	return &testEnv{bmc: bmc, proxyServer: ps, proxyCache: c}
}

// do sends an HTTP request to the proxy, setting X-BMC-Host and (optionally)
// the Authorization header.
func (e *testEnv) do(t *testing.T, method, path, token string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, e.proxyServer.URL+path, body)
	if err != nil {
		t.Fatalf("creating request: %v", err)
	}
	req.Header.Set("X-BMC-Host", e.bmc.host())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// bodyString reads and closes the response body.
func bodyString(t *testing.T, r *http.Response) string {
	t.Helper()
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// Integration tests
// ---------------------------------------------------------------------------

// TestCacheMissAndHit verifies the basic cache lifecycle:
// first request is a MISS (served from upstream), second is a HIT (served from cache).
func TestCacheMissAndHit(t *testing.T) {
	env := newTestEnv(t, nil)
	const path = "/redfish/v1/Systems"

	// First request: cache miss → upstream call.
	r1 := env.do(t, http.MethodGet, path, "test-token", nil)
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("first GET status = %d, want 200", r1.StatusCode)
	}
	if got := r1.Header.Get("X-Cache"); got != "MISS" {
		t.Errorf("first GET X-Cache = %q, want MISS", got)
	}
	bodyString(t, r1)

	upstreamCallsAfterFirst := env.bmc.callCount.Load()
	if upstreamCallsAfterFirst == 0 {
		t.Error("expected upstream to be called on cache miss")
	}

	// Second request: same path → cache hit, no upstream call.
	r2 := env.do(t, http.MethodGet, path, "test-token", nil)
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("second GET status = %d, want 200", r2.StatusCode)
	}
	if got := r2.Header.Get("X-Cache"); got != "HIT" {
		t.Errorf("second GET X-Cache = %q, want HIT", got)
	}
	bodyString(t, r2)

	if env.bmc.callCount.Load() != upstreamCallsAfterFirst {
		t.Error("expected no additional upstream calls on cache hit")
	}
}

// TestWriteInvalidatesTree is the central cache-invalidation scenario:
//  1. GET /redfish/v1/Systems → cached (PowerState: On)
//  2. GET /redfish/v1/Systems → served from cache (HIT)
//  3. POST reset action → invalidates the Systems subtree
//  4. GET /redfish/v1/Systems → cache miss, fetched fresh (PowerState: Off)
func TestWriteInvalidatesTree(t *testing.T) {
	env := newTestEnv(t, nil)
	const systemsPath = "/redfish/v1/Systems"
	const resetPath = "/redfish/v1/Systems/1/Actions/ComputerSystem.Reset"

	// Step 1: prime the cache.
	r1 := env.do(t, http.MethodGet, systemsPath, "test-token", nil)
	if r1.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("step 1: expected MISS, got %q", r1.Header.Get("X-Cache"))
	}
	body1 := bodyString(t, r1)
	if !strings.Contains(body1, `"PowerState": "On"`) {
		t.Errorf("step 1: expected PowerState On in body, got %q", body1)
	}

	// Step 2: confirm cache hit.
	r2 := env.do(t, http.MethodGet, systemsPath, "test-token", nil)
	if r2.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("step 2: expected HIT, got %q", r2.Header.Get("X-Cache"))
	}
	bodyString(t, r2)

	// Step 3: POST reset — mock BMC switches to "updated" data; proxy invalidates tree.
	callsBefore := env.bmc.callCount.Load()
	resetBody := strings.NewReader(`{"ResetType":"GracefulShutdown"}`)
	r3 := env.do(t, http.MethodPost, resetPath, "test-token", resetBody)
	if r3.StatusCode != http.StatusOK {
		t.Fatalf("step 3: POST reset status = %d, want 200", r3.StatusCode)
	}
	bodyString(t, r3)
	if env.bmc.callCount.Load() <= callsBefore {
		t.Error("step 3: expected POST to hit upstream")
	}

	// Step 4: GET Systems again — must be a MISS (invalidated) and return updated data.
	r4 := env.do(t, http.MethodGet, systemsPath, "test-token", nil)
	if r4.StatusCode != http.StatusOK {
		t.Fatalf("step 4: GET status = %d, want 200", r4.StatusCode)
	}
	if got := r4.Header.Get("X-Cache"); got != "MISS" {
		t.Errorf("step 4: expected MISS after invalidation, got %q (cache was not invalidated)", got)
	}
	body4 := bodyString(t, r4)
	if !strings.Contains(body4, `"PowerState": "Off"`) {
		t.Errorf("step 4: expected PowerState Off after reset, got %q", body4)
	}
}

// TestNoCacheBypassHitsUpstream verifies that Cache-Control: no-cache skips the cache lookup
// and always fetches from the upstream.
func TestNoCacheBypassHitsUpstream(t *testing.T) {
	env := newTestEnv(t, nil)
	const path = "/redfish/v1/Systems"

	// Prime the cache with a normal GET.
	r1 := env.do(t, http.MethodGet, path, "test-token", nil)
	if r1.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("priming GET: expected MISS, got %q", r1.Header.Get("X-Cache"))
	}
	bodyString(t, r1)
	callsAfterPrime := env.bmc.callCount.Load()

	// Now send a no-cache request — must bypass cache and hit upstream.
	req, err := http.NewRequest(http.MethodGet, env.proxyServer.URL+path, nil)
	if err != nil {
		t.Fatalf("creating request: %v", err)
	}
	req.Header.Set("X-BMC-Host", env.bmc.host())
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("no-cache GET: %v", err)
	}
	bodyString(t, resp)

	if resp.Header.Get("X-Cache") != "MISS" {
		t.Errorf("no-cache GET X-Cache = %q, want MISS", resp.Header.Get("X-Cache"))
	}
	if env.bmc.callCount.Load() <= callsAfterPrime {
		t.Error("no-cache GET should have called the upstream again")
	}
}

// TestStaleOnError verifies that when the upstream is unavailable, the proxy
// serves a stale (expired) cached entry and sets X-Cache: STALE.
func TestStaleOnError(t *testing.T) {
	credsFile := writeTempCredsFile(t)
	cfg := testCfg(credsFile)
	cfg.Cache.StaleOnError = true
	cfg.Cache.MaxStaleAge = 1 * time.Hour

	env := newTestEnv(t, cfg)
	const path = "/redfish/v1/Systems"

	// Inject a stale entry directly into the cache (expired TTL, but within MaxStaleAge).
	staleEntry := &cache.Entry{
		Body:       mustReadTestdata(t, "systems_initial.json"),
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": {"application/json"}},
		CachedAt:   time.Now().Add(-10 * time.Minute), // cached 10 minutes ago
		TTL:        1 * time.Second,                   // 1s TTL → expired
	}
	normalizedPath := cache.NormalizePath(path)
	env.proxyCache.Set(env.bmc.host(), normalizedPath, staleEntry)

	// Close the mock BMC so upstream calls fail.
	env.bmc.server.Close()

	// GET should return the stale entry.
	req, err := http.NewRequest(http.MethodGet, env.proxyServer.URL+path, nil)
	if err != nil {
		t.Fatalf("creating request: %v", err)
	}
	req.Header.Set("X-BMC-Host", env.bmc.host())
	req.Header.Set("Authorization", "Bearer test-token")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET after BMC close: %v", err)
	}
	body := bodyString(t, resp)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("stale response status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Cache"); got != "STALE" {
		t.Errorf("stale response X-Cache = %q, want STALE", got)
	}
	if !strings.Contains(body, "PowerState") {
		t.Errorf("stale response body should contain cached data, got %q", body)
	}
}

// TestAuthRequired verifies that requests without a valid Bearer token are rejected with 401.
func TestAuthRequired(t *testing.T) {
	env := newTestEnv(t, nil)
	const path = "/redfish/v1/Systems"

	tests := []struct {
		name  string
		token string
	}{
		{"no token", ""},
		{"wrong token", "bad-token"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := env.do(t, http.MethodGet, path, tc.token, nil)
			defer r.Body.Close()
			if r.StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", r.StatusCode)
			}
		})
	}

	// Valid token must succeed.
	r := env.do(t, http.MethodGet, path, "test-token", nil)
	bodyString(t, r)
	if r.StatusCode != http.StatusOK {
		t.Errorf("valid token status = %d, want 200", r.StatusCode)
	}
}

// TestMissingBMCHostHeader verifies that requests without X-BMC-Host get a 400.
func TestMissingBMCHostHeader(t *testing.T) {
	env := newTestEnv(t, nil)

	req, err := http.NewRequest(http.MethodGet, env.proxyServer.URL+"/redfish/v1/Systems", nil)
	if err != nil {
		t.Fatalf("creating request: %v", err)
	}
	// Deliberately omit X-BMC-Host.
	req.Header.Set("Authorization", "Bearer test-token")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET without X-BMC-Host: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
}

// TestCircuitBreakerTrips verifies that after N consecutive upstream failures
// the circuit breaker opens and subsequent requests get 503 without hitting the BMC.
func TestCircuitBreakerTrips(t *testing.T) {
	credsFile := writeTempCredsFile(t)
	cfg := testCfg(credsFile)
	cfg.CircuitBreaker.ConsecutiveFailures = 3
	cfg.CircuitBreaker.OpenTimeout = 200 * time.Millisecond
	cfg.Cache.StaleOnError = false // no stale serving — makes CB 503 visible
	env := newTestEnv(t, cfg)

	const path = "/redfish/v1/Systems"

	// Close the mock BMC so all upstream calls fail with a transport error.
	env.bmc.server.Close()

	// Fire N requests to trip the circuit breaker.
	for i := 0; i < int(cfg.CircuitBreaker.ConsecutiveFailures); i++ {
		r := env.do(t, http.MethodGet, path, "test-token", nil)
		bodyString(t, r)
		// Each of these should be a 502 (upstream error).
		if r.StatusCode != http.StatusBadGateway && r.StatusCode != http.StatusServiceUnavailable {
			t.Logf("request %d: status %d", i+1, r.StatusCode)
		}
	}

	// The next request should hit the open circuit breaker.
	r := env.do(t, http.MethodGet, path, "test-token", nil)
	body := bodyString(t, r)

	if r.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("after CB trip: status = %d, want 503; body=%q", r.StatusCode, body)
	}
	if r.Header.Get("X-Circuit-Breaker") != "open" {
		t.Errorf("expected X-Circuit-Breaker: open, got %q", r.Header.Get("X-Circuit-Breaker"))
	}
}

// TestDifferentPathsAreCachedIndependently verifies that /Systems and
// /Systems/1/Processors are cached under distinct keys.
func TestDifferentPathsAreCachedIndependently(t *testing.T) {
	env := newTestEnv(t, nil)

	r1 := env.do(t, http.MethodGet, "/redfish/v1/Systems", "test-token", nil)
	if r1.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("systems first GET: expected MISS")
	}
	bodyString(t, r1)

	r2 := env.do(t, http.MethodGet, "/redfish/v1/Systems/1/Processors", "test-token", nil)
	if r2.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("processors first GET: expected MISS (different path)")
	}
	bodyString(t, r2)

	// Both should now be cached independently.
	r3 := env.do(t, http.MethodGet, "/redfish/v1/Systems", "test-token", nil)
	if r3.Header.Get("X-Cache") != "HIT" {
		t.Errorf("systems second GET: expected HIT, got %q", r3.Header.Get("X-Cache"))
	}
	bodyString(t, r3)

	r4 := env.do(t, http.MethodGet, "/redfish/v1/Systems/1/Processors", "test-token", nil)
	if r4.Header.Get("X-Cache") != "HIT" {
		t.Errorf("processors second GET: expected HIT, got %q", r4.Header.Get("X-Cache"))
	}
	bodyString(t, r4)
}

// TestInvalidationDoesNotCrossHosts verifies that a write to one BMC host
// does not evict cached entries belonging to a different BMC host.
// The invalidation algorithm is host-scoped: only entries keyed by the same
// bmcHost are examined.
func TestInvalidationDoesNotCrossHosts(t *testing.T) {
	// Build two independent proxy+BMC pairs sharing the same cache.
	credsFile := writeTempCredsFile(t)
	cfg := testCfg(credsFile)

	// Shared cache instance — both "hosts" write into it.
	sharedCache, err := cache.New(cfg.Cache.MaxEntries, cfg.Cache.MaxStaleAge)
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	t.Cleanup(sharedCache.Close)

	bmc1 := newMockBMC(t)
	bmc2 := newMockBMC(t)

	creds, err := credentials.New(cfg)
	if err != nil {
		t.Fatalf("credentials.New: %v", err)
	}
	cb := circuitbreaker.New(cfg.CircuitBreaker)
	client := upstream.NewClient(cfg.Proxy)

	srv := proxy.New(cfg, sharedCache, creds, cb, client)
	ps := httptest.NewServer(srv.Handler())
	t.Cleanup(ps.Close)

	doFor := func(bmcHost, path, token string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, ps.URL+path, nil)
		req.Header.Set("X-BMC-Host", bmcHost)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s → %s: %v", bmcHost, path, err)
		}
		return resp
	}

	const path = "/redfish/v1/Systems"

	// Prime both BMC hosts.
	r1 := doFor(bmc1.host(), path, "test-token")
	bodyString(t, r1)
	if r1.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("bmc1 prime: expected MISS")
	}

	r2 := doFor(bmc2.host(), path, "test-token")
	bodyString(t, r2)
	if r2.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("bmc2 prime: expected MISS")
	}

	// Both should now be cached.
	r3 := doFor(bmc1.host(), path, "test-token")
	bodyString(t, r3)
	if r3.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("bmc1 second GET: expected HIT, got %q", r3.Header.Get("X-Cache"))
	}

	// Invalidate the Systems tree on bmc1 via a POST.
	postReq, _ := http.NewRequest(
		http.MethodPost,
		ps.URL+"/redfish/v1/Systems/1/Actions/ComputerSystem.Reset",
		strings.NewReader(`{"ResetType":"GracefulShutdown"}`),
	)
	postReq.Header.Set("X-BMC-Host", bmc1.host())
	postReq.Header.Set("Authorization", "Bearer test-token")
	postReq.Header.Set("Content-Type", "application/json")
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatalf("POST reset: %v", err)
	}
	bodyString(t, postResp)

	// bmc1's entry should now be a MISS (evicted).
	r4 := doFor(bmc1.host(), path, "test-token")
	bodyString(t, r4)
	if got := r4.Header.Get("X-Cache"); got != "MISS" {
		t.Errorf("bmc1 after invalidation: X-Cache = %q, want MISS", got)
	}

	// bmc2's entry must remain a HIT — it was not touched.
	r5 := doFor(bmc2.host(), path, "test-token")
	bodyString(t, r5)
	if got := r5.Header.Get("X-Cache"); got != "HIT" {
		t.Errorf("bmc2 after bmc1 invalidation: X-Cache = %q, want HIT (different host must be unaffected)", got)
	}
}

// TestResponseBodyMatchesUpstream verifies that cached and fresh responses
// return the same JSON body content as the upstream.
func TestResponseBodyMatchesUpstream(t *testing.T) {
	env := newTestEnv(t, nil)
	const path = "/redfish/v1/Systems/1/Processors"

	expected := mustReadTestdata(t, "processors.json")

	// First request (MISS) — body comes directly from upstream.
	r1 := env.do(t, http.MethodGet, path, "test-token", nil)
	body1 := bodyString(t, r1)
	if !jsonEqual(body1, string(expected)) {
		t.Errorf("MISS response body mismatch:\ngot:  %q\nwant: %q", body1, expected)
	}

	// Second request (HIT) — body comes from cache.
	r2 := env.do(t, http.MethodGet, path, "test-token", nil)
	body2 := bodyString(t, r2)
	if !jsonEqual(body2, string(expected)) {
		t.Errorf("HIT response body mismatch:\ngot:  %q\nwant: %q", body2, expected)
	}
}

// jsonEqual compares two JSON strings for structural equality
// (ignoring insignificant whitespace differences).
func jsonEqual(a, b string) bool {
	var ja, jb any
	if err := json.Unmarshal([]byte(a), &ja); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(b), &jb); err != nil {
		return false
	}
	ab, _ := json.Marshal(ja)
	bb, _ := json.Marshal(jb)
	return string(ab) == string(bb)
}
