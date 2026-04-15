# go-bmc-proxy-cache — Design Document

## 1. Overview

`go-bmc-proxy-cache` is a high-concurrency caching reverse proxy for Baseboard Management Controllers (BMCs). It sits between polling clients (observability pipelines, monitoring systems) and a fleet of BMCs, absorbing read-heavy traffic via an in-memory cache while forwarding writes and invalidating stale cache subtrees when BMC state changes.

**Primary use case**: feed read-heavy observability pipelines (system health, sensor data, firmware versions, BIOS configuration) from cached BMC REST/JSON responses with configurable freshness semantics. Writes (firmware updates, BIOS changes, resets) correctly invalidate related cached GET data.

---

## 2. Goals

- **Proxy all HTTP methods** to the correct BMC, identified by a per-request `X-BMC-Host` header.
- **Cache `GET 200` responses** keyed by `(bmcHost, path)`; respect `Cache-Control` with a 5-minute default TTL.
- **Tree invalidation**: on any write method, invalidate all cached entries for the same BMC that share path ancestry with the write target.
- **Request coalescing**: collapse concurrent identical upstream requests into a single BMC call via `singleflight`.
- **Stale-on-error**: optionally serve stale cache entries when the upstream BMC is unreachable, configurable globally and per-request.
- **Credential resolution**: per-request BMC credentials via headers; fall back to a static credentials config file; optional HashiCorp Vault backend (disabled by default).
- **Circuit breaker per BMC**: fast-fail requests to unreachable BMCs; integrate with stale serving.
- **Proxy authentication**: require a proxy-level `Authorization` header from all callers.
- **TLS**: skip verification for upstream BMC connections (self-signed certificates are standard in BMC environments).
- **Observability**: expose Prometheus metrics.

## 3. Non-Goals (v1)

- Persistent cache (disk-backed, survive restarts).
- Response transformation or schema normalization.
- WebSocket or SSE proxying.
- Multi-node distributed cache replication.
- Rate limiting per client.

---

## 4. Architecture Overview

```
                           go-bmc-proxy-cache
┌──────────────────────────────────────────────────────────────────────┐
│                                                                      │
│  ┌─────────────────┐                                                 │
│  │  Auth Middleware │  ← validates proxy Authorization header        │
│  └────────┬────────┘                                                 │
│           │                                                          │
│  ┌────────▼────────────────────────────────────┐                    │
│  │              Request Handler                │                    │
│  │                                             │                    │
│  │  GET path:                Write path:        │                    │
│  │  1. Parse Cache-Control   1. Resolve creds  │                    │
│  │  2. Check cache           2. Check CB state │                    │
│  │  3. Singleflight.Do()     3. Forward to BMC │                    │
│  │     a. Check CB state     4. On 2xx:        │                    │
│  │     b. Forward to BMC        InvalidateTree │                    │
│  │     c. Store in cache                       │                    │
│  └────────┬────────────────────────────────────┘                    │
│           │                                                          │
│  ┌────────▼────────┐  ┌────────────────────┐  ┌──────────────────┐ │
│  │   Cache Layer   │  │  Credential Layer  │  │ Circuit Breaker  │ │
│  │                 │  │                    │  │                  │ │
│  │  maypok86/otter │  │  1. X-BMC-U/P hdrs │  │ sony/gobreaker   │ │
│  │  W-TinyLFU      │  │  2. credentials.   │  │ one CB per BMC   │ │
│  │  per-entry TTL  │  │     yaml file      │  │ Closed/Open/Half │ │
│  │  near-zero GC   │  │  3. Vault (opt.)   │  │ fast-fail + stale│ │
│  │  hostIndex      │  │                    │  │                  │ │
│  └─────────────────┘  └────────────────────┘  └──────────────────┘ │
│                                                          │           │
│           ┌──────────────────────────────────────────────┘          │
│  ┌────────▼────────┐                                                 │
│  │ Upstream Client │  TLS InsecureSkipVerify, per-host conn pool     │
│  └────────┬────────┘                                                 │
│           │                                                          │
│  /metrics ┤                                                          │
└───────────┼──────────────────────────────────────────────────────────┘
            │ HTTPS (TLS skip verify)
            ▼
     ┌─────────────┐
     │  BMC Fleet  │
     │  1000s hosts│
     └─────────────┘
```

---

## 5. Request Lifecycle

### 5.1 GET (read path)

```
1.  Validate proxy Authorization header → 401 if missing/invalid
2.  Extract X-BMC-Host header → 400 if missing
3.  Parse Cache-Control header → derive effectiveTTL and bypass flags
4.  cache_key = bmcHost + "|" + normalizePath(requestPath)

5.  If no-cache flag NOT set:
    a. Look up cache_key in otter cache
    b. Entry found AND not expired → return cached response
       Headers: X-Cache: HIT, X-Cache-Age: <seconds>

6.  singleflight.Do(cache_key, func() {
        a. Resolve BMC credentials (X-BMC-U/P headers → credentials file → Vault)
        b. Check circuit breaker for bmcHost → if Open:
              - stale entry exists within max_stale_age: return STALE response
              - otherwise: return 503 with X-Circuit-Breaker: open
        c. Forward GET to BMC (upstream client, TLS InsecureSkipVerify)
        d. Record result in circuit breaker (success/failure)
        e. On 200:
           - If no-store NOT set: store in otter cache with effectiveTTL
           - Add path to hostIndex for bmcHost
           - Return response with X-Cache: MISS
        f. On non-200 or timeout:
           - Check stale-on-error (X-Stale-On-Error header overrides global config)
           - stale allowed AND stale entry within max_stale_age:
             return stale entry, X-Cache: STALE, Warning: 110 "Response is Stale"
           - otherwise: return upstream error verbatim
    })
```

### 5.2 Write path (POST / PUT / PATCH / DELETE)

```
1.  Validate proxy Authorization header
2.  Extract X-BMC-Host header
3.  Resolve BMC credentials (headers → credentials file → Vault)
4.  Check circuit breaker for bmcHost → if Open: return 503
5.  Forward request to BMC verbatim (method, path, body, content-type)
6.  Record result in circuit breaker
7.  On 2xx response:
    a.  InvalidateTree(bmcHost, requestPath)
    b.  Return upstream response verbatim
8.  On error: return upstream error as-is
    (no cache invalidation — write did not succeed)
```

### 5.3 Cache-Control semantics

| Header value           | Effective behavior                                          |
|------------------------|-------------------------------------------------------------|
| _(absent)_             | Serve from cache; default TTL = 5 min                       |
| `max-age=N`            | Serve from cache only if Age ≤ N seconds; else re-fetch     |
| `no-cache`             | Bypass cache lookup; re-fetch upstream; store result        |
| `no-store`             | Bypass cache lookup; re-fetch upstream; do NOT store result |

`s-maxage` is ignored. Everything is treated as public (BMC data is not user-personalized).

---

## 6. Cache Design

### 6.1 Library: maypok86/otter

**Selected**: [`github.com/maypok86/otter`](https://github.com/maypok86/otter) v2 (2.6k stars, actively maintained, released Dec 2025).

**Why otter over alternatives**:

| Candidate | Stars | Per-entry TTL | Eviction | GC pressure | Verdict |
|-----------|-------|--------------|----------|-------------|---------|
| `maypok86/otter` | 2.6k | Yes | W-TinyLFU | Near-zero | **Selected** |
| `elastic/go-freelru` | 262 | No | Exact LRU | Zero | No TTL — eliminated |
| `Yiling-J/theine-go` | 366 | Yes | W-TinyLFU | Low | Good but far fewer stars |
| `allegro/bigcache` | ~7k | No per-entry | FIFO | Near-zero | No per-entry TTL — eliminated |
| `dgraph-io/ristretto` | ~5k | Yes | TinyLFU | Low | Less active, otter benchmarks faster |

**W-TinyLFU vs LRU**: For BMC polling, access patterns are Zipfian — a small set of critical paths (sensor readings, system health) are requested far more than others. W-TinyLFU's frequency-aware eviction yields materially better hit ratios than pure LRU under this pattern.

**GC impact**: otter stores values in a contiguous array with minimal pointer chasing. At 50,000 entries with `[]byte` bodies, the GC scan cost is bounded. Unlike `map[string]interface{}` designs, otter's internals do not introduce pointer-rich structures that balloon GC pause time.

**No eviction callbacks**: otter v2 does not expose eviction callbacks. The `hostIndex` is maintained via background reaper reconciliation (see §6.4).

**Initialization**:

```go
cache, err := otter.MustBuilder[string, *CacheEntry](cfg.Cache.MaxEntries).
    Build()
```

Per-entry TTL is set at write time via `cache.SetWithTTL(key, entry, ttl)`.

### 6.2 Key Schema

```
cache_key = bmcHost + "|" + normalizePath(requestPath)
```

`normalizePath`: lowercase, `path.Clean()`, strip trailing slash, drop query string and fragment. BMC REST paths are deterministic and do not use query parameters for resource identity.

Keys are plaintext strings — debuggable and collision-free without hashing.

### 6.3 Entry Structure

```go
type CacheEntry struct {
    Body       []byte
    StatusCode int
    Headers    http.Header
    CachedAt   time.Time
    TTL        time.Duration
}

func (e *CacheEntry) Age() time.Duration {
    return time.Since(e.CachedAt)
}

func (e *CacheEntry) IsStaleWithin(maxAge time.Duration) bool {
    return time.Since(e.CachedAt) <= maxAge
}
```

TTL expiry is handled natively by otter. `CacheEntry` retains `CachedAt` and `TTL` solely to compute `Age` and stale-serving eligibility — expired entries returned by `cache.Get()` are impossible since otter evicts them internally.

### 6.4 Tree Invalidation

**Problem**: A `POST` to `/redfish/v1/Systems/1/Actions/ComputerSystem.Reset` modifies state reflected in `/redfish/v1/Systems/1`, `/redfish/v1/Systems/1/Bios`, `/redfish/v1/Systems/1/Memory`, and any subtree path. The write path is often _deeper_ than the GET paths it invalidates.

**Secondary index**: A `hostIndex` tracks all actively-cached paths per BMC host:

```go
type hostIndex struct {
    mu    sync.RWMutex
    paths map[string]map[string]struct{} // bmcHost → set<normalizedPath>
}
```

Updated on every `cache.SetWithTTL()` call. Since otter has no eviction callbacks, the index is reconciled by the background reaper (see §6.5).

**Invalidation algorithm**:

```
InvalidateTree(bmcHost, writePath):
    1. Build all ancestor prefix paths from "/" to writePath:
          /redfish
          /redfish/v1
          /redfish/v1/Systems
          /redfish/v1/Systems/1
          /redfish/v1/Systems/1/Actions
          /redfish/v1/Systems/1/Actions/ComputerSystem.Reset

    2. hostIndex.mu.Lock()

    3. For each cachedPath in hostIndex.paths[bmcHost]:
          if strings.HasPrefix(cachedPath, anyAncestorPath + "/")
          OR cachedPath == anyAncestorPath:
              cache.Delete(buildKey(bmcHost, cachedPath))
              remove cachedPath from hostIndex.paths[bmcHost]

    4. hostIndex.mu.Unlock()
```

**Effect**: a write under `/redfish/v1/Systems/1/` evicts all cached entries for that BMC under `/redfish/v1/Systems/1/`. `O(k)` where `k` = cached path count per BMC (dozens at steady state — negligible).

### 6.5 Background Reaper

A single goroutine runs every `cache.reap_interval` (default: 1 minute):

```
For each bmcHost in hostIndex.paths:
    collect ghost_paths = []
    For each path in hostIndex.paths[bmcHost]:
        key = buildKey(bmcHost, path)
        if _, ok := cache.Get(key); !ok:
            ghost_paths.append(path)

    hostIndex.mu.Lock()
    For each path in ghost_paths:
        // Re-check: a concurrent Set() may have re-populated this key
        if _, ok := cache.Get(key); !ok:
            hostIndex.paths[bmcHost].remove(path)
    hostIndex.mu.Unlock()
```

This reconciles hostIndex entries that were silently evicted by otter's capacity-pressure evictions (W-TinyLFU), keeping the secondary index bounded. Ghost entries accumulate for at most one `reap_interval` — during that window, `InvalidateTree` may call `cache.Delete()` on already-evicted keys, which is a safe no-op.

### 6.6 Request Coalescing (Singleflight)

With 100s of QPS polling the same BMC paths, many goroutines will simultaneously hit a cache miss for the same key. Without coalescing, each independently calls the BMC.

```go
var inflight singleflight.Group

result, err, shared := inflight.Do(cacheKey, func() (any, error) {
    return doUpstreamGet(ctx, bmcHost, path, creds)
})
// shared == true: this goroutine waited on another's in-flight call
```

The group is server-scoped. All goroutines racing for the same key wait on one upstream request; the result is shared and cached once. `shared` increments `bmcproxy_singleflight_shared_total`.

---

## 7. Circuit Breaker

### 7.1 Library: sony/gobreaker

One `gobreaker.CircuitBreaker` per BMC host, lazily initialized in a `sync.Map[bmcHost → *gobreaker.CircuitBreaker]`.

States: **Closed** (normal), **Open** (failing — fast-fail all requests), **HalfOpen** (probing — allow one trial request through).

### 7.2 Configuration

```yaml
circuit_breaker:
  consecutive_failures: 5       # failures in Closed state before tripping to Open
  open_timeout: 30s             # how long to stay Open before moving to HalfOpen
  max_requests_half_open: 1     # trial requests allowed in HalfOpen state
```

### 7.3 Behavior

**Closed → Open**: after `consecutive_failures` consecutive upstream errors (timeout, connection refused, non-2xx). Firmware uploads and long operations reset the consecutive counter on success.

**Open state** (fast-fail):
- GET requests: if a stale entry exists within `cache.max_stale_age` → return `STALE` response immediately. Otherwise → `503 Service Unavailable` with `X-Circuit-Breaker: open`.
- Write requests: always return 503. Writes must not be silently dropped.

**Open → HalfOpen**: after `open_timeout`, one probe request is allowed. If it succeeds → Closed. If it fails → back to Open.

**Interaction with singleflight**: the circuit breaker check occurs _inside_ the `singleflight.Do()` closure. This means only one goroutine checks the breaker and does the probe during HalfOpen — all waiters share the probe result.

---

## 8. Credential Resolution

Resolution order for BMC credentials (first match wins):

```
X-BMC-Username + X-BMC-Password request headers
        │
        ▼ (if either header absent)
credentials.yaml file lookup by bmcHost (or pattern match)
        │
        ▼ (if vault.enabled = true and no file match)
Vault KV at {vault.mount}/{vault.path_prefix}/{bmcHost}
        │           keys: "username", "password"
        ▼ (no match anywhere)
503 Service Unavailable: cannot resolve BMC credentials
```

### 8.1 Credentials File

A dedicated file separate from the main config to allow tighter file permissions (mode `0600`):

```yaml
# conf/credentials.yaml
credentials:
  - host: "bmc-rack1-*.internal"   # glob pattern, matched in order
    username: "admin"
    password: "s3cr3t"
  - host: "192.168.1.*"
    username: "root"
    password: "changeme"
  - host: "*"                       # catch-all default
    username: "default-user"
    password: "default-pass"
```

Host matching uses `path.Match()` (glob). Entries are evaluated top-to-bottom; first match wins. The file is loaded at startup and can be reloaded via `SIGHUP`.

### 8.2 Vault Backend (Optional)

Enabled via `vault.enabled: true`. When enabled, it sits after the credentials file in the resolution chain. Vault is disabled by default to keep the operational footprint minimal.

Resolved Vault credentials are cached locally in a `sync.Map` for `vault.cred_ttl` (default: 15 min) to avoid per-request Vault roundtrips. Stale cached credentials are served for up to `vault.stale_cred_ttl` (default: 1 hour) on Vault unavailability.

### 8.3 Security

`X-BMC-Username`, `X-BMC-Password`, `Authorization` (proxy auth), `X-BMC-Host`, and `X-Stale-On-Error` are stripped from the request before it is forwarded upstream. No internal routing information reaches the BMC.

---

## 9. Upstream Client

```go
transport := &http.Transport{
    TLSClientConfig: &tls.Config{
        InsecureSkipVerify: true, // BMC certs are self-signed by design
    },
    MaxIdleConnsPerHost:   cfg.Proxy.MaxIdleConnsPerHost,    // default: 10
    MaxIdleConns:          0,                                // no global cap
    IdleConnTimeout:       90 * time.Second,
    TLSHandshakeTimeout:   10 * time.Second,
    ResponseHeaderTimeout: cfg.Proxy.ResponseHeaderTimeout,  // default: 30s
    DialContext: (&net.Dialer{
        Timeout:   5 * time.Second,
        KeepAlive: 30 * time.Second,
    }).DialContext,
}
```

`MaxIdleConns=0` removes the global connection cap — correct when each BMC is a distinct host and connections are expected to be idle most of the time. `MaxIdleConnsPerHost=10` bounds memory per BMC.

**Request forwarding rules**:
- Strip hop-by-hop headers: `Connection`, `Keep-Alive`, `Proxy-Authenticate`, `Proxy-Authorization`, `TE`, `Trailers`, `Transfer-Encoding`, `Upgrade`.
- Strip all internal proxy headers (see §8.3).
- Set `Host` to the target BMC hostname.
- Set `X-Forwarded-For` with the original client IP.
- Forward original method, path, query string, and body unchanged.

**Timeouts**: `context.WithTimeout(ctx, cfg.Proxy.UpstreamTimeout)` (default: 60s) wraps the upstream call. `server.write_timeout` must exceed `upstream_timeout`.

---

## 10. Proxy Authentication

All proxy callers must include:

```
Authorization: Bearer <token>
```

Tokens are validated with `crypto/subtle.ConstantTimeCompare`. Multiple tokens are supported for rotation — add the new token, roll clients, remove the old token:

```yaml
auth:
  type: bearer
  tokens:
    - "token-a"
    - "token-b"
```

On failure: `401 Unauthorized`. No `WWW-Authenticate` response header (avoids browser dialogs; does not leak auth scheme to unauthenticated callers).

---

## 11. HTTP API Reference

### Request headers consumed by proxy

| Header              | Required | Description                                                  |
|---------------------|----------|--------------------------------------------------------------|
| `Authorization`     | Yes      | Proxy authentication (Bearer token)                          |
| `X-BMC-Host`        | Yes      | Hostname or IP of the target BMC                             |
| `X-BMC-Username`    | No       | BMC credential override; bypasses file and Vault lookup      |
| `X-BMC-Password`    | No       | BMC credential override; bypasses file and Vault lookup      |
| `Cache-Control`     | No       | `no-cache`, `no-store`, `max-age=N`                          |
| `X-Stale-On-Error`  | No       | `true` or `false`; overrides `cache.stale_on_error` config   |

All headers above are stripped before the request is forwarded to the BMC.

### Response headers added by proxy

| Header                  | Description                                                   |
|-------------------------|---------------------------------------------------------------|
| `X-Cache`               | `HIT`, `MISS`, or `STALE`                                     |
| `X-Cache-Age`           | Integer seconds since the entry was cached                    |
| `X-BMC-Host`            | Echo of the resolved BMC target (for client-side debugging)   |
| `X-Circuit-Breaker`     | `open` when a request is fast-failed by the circuit breaker   |
| `Warning: 110`          | RFC 7234 stale warning, present only on `STALE` responses     |

---

## 12. Package Layout

```
go-bmc-proxy-cache/
├── cmd/go-bmc-proxy-cache/
│   └── main.go                       # config load, dependency wiring, server start
│
├── conf/
│   ├── config.yaml                   # server, cache, proxy, auth, vault, cb config
│   └── credentials.yaml              # BMC host → username/password (mode 0600)
│
└── internal/
    ├── proxy/
    │   ├── server.go                 # http.Server, graceful shutdown, /metrics route
    │   ├── handler.go                # GET path vs. write path dispatch
    │   └── middleware.go             # proxy auth, request-id injection, structured logging
    │
    ├── cache/
    │   ├── cache.go                  # otter wrapper: Get, Set, Delete, reaper goroutine
    │   ├── entry.go                  # CacheEntry type, Age, IsStaleWithin
    │   ├── key.go                    # buildKey, normalizePath
    │   └── invalidation.go           # InvalidateTree, hostIndex, reaper reconciliation
    │
    ├── circuitbreaker/
    │   └── breaker.go                # per-BMC gobreaker registry, Execute wrapper
    │
    ├── upstream/
    │   ├── client.go                 # http.Transport factory, TLS config
    │   └── request.go                # build forwarded request, strip headers
    │
    ├── credentials/
    │   ├── provider.go               # Credentials interface, resolution chain
    │   ├── header.go                 # extract X-BMC-Username/Password from request
    │   ├── file.go                   # credentials.yaml loader, glob matching, SIGHUP reload
    │   └── vault.go                  # Vault KV lookup, local cred cache (used if vault.enabled)
    │
    ├── config/
    │   └── config.go                 # Viper-based config struct, env var bindings
    │
    └── metrics/
        └── metrics.go                # Prometheus metric definitions and registration
```

---

## 13. Configuration

### conf/config.yaml

```yaml
server:
  host: "0.0.0.0"
  port: 8080
  graceful_shutdown_timeout: 30s
  read_timeout: 10s
  write_timeout: 70s              # must exceed proxy.upstream_timeout

cache:
  max_entries: 50000              # capacity threshold; otter evicts via W-TinyLFU
  default_ttl: 5m                 # applied when no Cache-Control max-age is present
  reap_interval: 1m               # hostIndex reconciliation + stale-entry accounting
  stale_on_error: true            # global default; overridden per-request by X-Stale-On-Error
  max_stale_age: 1h               # stale entries older than this are never served

proxy:
  upstream_timeout: 60s
  response_header_timeout: 30s
  max_idle_conns_per_host: 10
  tls_skip_verify: true           # expected: BMC certs are self-signed

auth:
  type: bearer
  tokens:
    - ""                          # set via AUTH_TOKEN_0 env var

credentials:
  file: "conf/credentials.yaml"   # path to BMC credentials file

circuit_breaker:
  consecutive_failures: 5
  open_timeout: 30s
  max_requests_half_open: 1

vault:
  enabled: false                  # disabled by default
  addr: "https://vault.internal:8200"
  mount: "secret"
  path_prefix: "bmc"              # lookup path: secret/bmc/{bmcHost}
  token: ""                       # set via VAULT_TOKEN env var
  cred_ttl: 15m
  stale_cred_ttl: 1h

observability:
  metrics_path: "/metrics"
```

### conf/credentials.yaml (mode 0600)

```yaml
credentials:
  - host: "bmc-rack1-*.internal"
    username: "admin"
    password: ""                  # set via environment or secrets manager at deploy time
  - host: "*"
    username: "default-user"
    password: ""
```

---

## 14. Prometheus Metrics

| Metric name                           | Type      | Labels                                | Description                                         |
|---------------------------------------|-----------|---------------------------------------|-----------------------------------------------------|
| `bmcproxy_requests_total`             | Counter   | `method`, `bmc_host`, `status`        | All requests handled                                |
| `bmcproxy_cache_hits_total`           | Counter   | `bmc_host`                            | Cache lookups returning a valid non-expired entry   |
| `bmcproxy_cache_misses_total`         | Counter   | `bmc_host`                            | Cache lookups with no valid entry                   |
| `bmcproxy_cache_stale_served_total`   | Counter   | `bmc_host`                            | Stale entries served due to upstream error or CB    |
| `bmcproxy_cache_invalidations_total`  | Counter   | `bmc_host`, `method`                  | Entries evicted by tree invalidation                |
| `bmcproxy_upstream_duration_seconds`  | Histogram | `bmc_host`, `method`                  | Upstream request latency                            |
| `bmcproxy_cache_entries`              | Gauge     | —                                     | Current number of entries in the cache              |
| `bmcproxy_singleflight_shared_total`  | Counter   | —                                     | Requests that shared an in-flight upstream call     |
| `bmcproxy_circuit_breaker_state`      | Gauge     | `bmc_host`, `state` (closed/open/half)| Current state of each BMC's circuit breaker         |
| `bmcproxy_circuit_breaker_trips_total`| Counter   | `bmc_host`                            | Number of times a breaker transitioned to Open      |
| `bmcproxy_vault_lookups_total`        | Counter   | `result` (`hit`,`miss`,`error`)       | Vault credential resolution outcomes (if enabled)   |

---

## 15. Concurrency Model

The server handles each HTTP request in its own goroutine (standard `net/http`). Safety per layer:

| Layer | Mechanism |
|-------|-----------|
| **Cache (otter)** | Internally thread-safe; sharded internally by otter |
| **hostIndex** | `sync.RWMutex`; write locked only during `Set`, `InvalidateTree`, and reaper reconciliation |
| **Singleflight** | `golang.org/x/sync/singleflight`; no external locking required |
| **Circuit breaker** | `sony/gobreaker` is internally thread-safe; registry uses `sync.Map` |
| **Credential file** | Loaded into immutable slice at startup; pointer swap on SIGHUP reload via `atomic.Pointer` |
| **Credential cache (Vault)** | `sync.Map` with timestamp-gated refresh |
| **Upstream transport** | `http.Transport` is goroutine-safe and shared |

No global lock spans multiple layers. Lock ordering (where layers touch each other): `hostIndex.mu` is never held while calling `cache.*` methods that could block — otter's internal sharding means cache operations do not contend with each other or with external mutexes.

---

## 16. Open Questions / Future Work

| Item | Notes |
|------|-------|
| **Cache warming** | On startup, replay a seed list of paths to pre-populate before first traffic |
| **Distributed cache** | Redis-backed L2 for multi-instance horizontal scaling |
| **Per-BMC TTL overrides** | Config mapping `host_pattern → ttl` for BMCs with faster-changing data |
| **Mutual TLS upstream** | For environments with valid BMC certs; `tls_skip_verify` made per-host |
| **Redfish EventService** | SSE/streaming subscription proxy; fundamentally different from req/resp |
| **RBAC on proxy auth** | Per-caller access control over which BMC hosts are reachable |
| **Write caching** | Cache idempotent `PUT` responses; requires ETag/If-Match handling |
| **Firmware upload timeout** | Long-running writes (firmware) need a separate, much larger timeout config |
