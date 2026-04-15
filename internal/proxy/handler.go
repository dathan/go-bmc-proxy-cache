package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/sony/gobreaker"

	"github.com/dathan/go-bmc-proxy-cache/internal/cache"
	"github.com/dathan/go-bmc-proxy-cache/internal/metrics"
	"github.com/dathan/go-bmc-proxy-cache/internal/upstream"
)

var inflight singleflight.Group

// ServeHTTP is the main dispatch point: GET → read path, all others → write path.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bmcHost := r.Header.Get("X-BMC-Host")
	if bmcHost == "" {
		http.Error(w, "X-BMC-Host header is required", http.StatusBadRequest)
		return
	}

	if r.Method == http.MethodGet {
		s.handleGet(w, r, bmcHost)
	} else {
		s.handleWrite(w, r, bmcHost)
	}
}

// handleGet implements the read path with cache lookup, singleflight coalescing,
// and stale-on-error fallback.
func (s *Server) handleGet(w http.ResponseWriter, r *http.Request, bmcHost string) {
	normalizedPath := cache.NormalizePath(r.URL.Path)
	cc := parseCacheControl(r.Header.Get("Cache-Control"))
	effectiveTTL := s.effectiveTTL(cc)

	// Cache lookup (skip on no-cache).
	if !cc.noCache {
		if entry, ok := s.cache.GetFresh(bmcHost, normalizedPath); ok {
			metrics.CacheHitsTotal.WithLabelValues(bmcHost).Inc()
			writeEntry(w, entry, "HIT")
			metrics.RequestsTotal.WithLabelValues(r.Method, bmcHost, strconv.Itoa(entry.StatusCode)).Inc()
			return
		}
	}

	metrics.CacheMissesTotal.WithLabelValues(bmcHost).Inc()

	// Coalesce concurrent requests for the same key via singleflight.
	cacheKey := cache.BuildKey(bmcHost, normalizedPath)

	val, err, shared := inflight.Do(cacheKey, func() (any, error) {
		return s.fetchAndCache(r, bmcHost, normalizedPath, effectiveTTL, cc)
	})

	if shared {
		metrics.SingleflightSharedTotal.Inc()
	}

	if err != nil {
		// Upstream or circuit breaker error — try stale.
		if staleEntry, ok := s.cache.GetStale(bmcHost, normalizedPath); ok {
			wantStale := s.cfg.Cache.StaleOnError
			if sv := r.Header.Get("X-Stale-On-Error"); sv != "" {
				wantStale = sv == "true"
			}
			if wantStale && staleEntry.IsStaleWithin(s.cfg.Cache.MaxStaleAge) {
				metrics.CacheStaleServedTotal.WithLabelValues(bmcHost).Inc()
				writeEntry(w, staleEntry, "STALE")
				w.Header().Set("Warning", `110 - "Response is Stale"`)
				metrics.RequestsTotal.WithLabelValues(r.Method, bmcHost, strconv.Itoa(staleEntry.StatusCode)).Inc()
				return
			}
		}
		if err == gobreaker.ErrOpenState {
			w.Header().Set("X-Circuit-Breaker", "open")
			http.Error(w, "BMC unavailable (circuit breaker open)", http.StatusServiceUnavailable)
		} else {
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
		metrics.RequestsTotal.WithLabelValues(r.Method, bmcHost, "error").Inc()
		return
	}

	res := val.(*fetchResult)
	if res.entry != nil {
		writeEntry(w, res.entry, "MISS")
		metrics.RequestsTotal.WithLabelValues(r.Method, bmcHost, strconv.Itoa(res.status)).Inc()
	} else {
		// Non-200 upstream response — forwarded verbatim.
		metrics.RequestsTotal.WithLabelValues(r.Method, bmcHost, strconv.Itoa(res.status)).Inc()
	}
}

type fetchResult struct {
	entry  *cache.Entry
	status int
}

func (s *Server) fetchAndCache(r *http.Request, bmcHost, normalizedPath string, ttl time.Duration, cc cacheControlFlags) (any, error) {
	creds, err := s.creds.Resolve(r, bmcHost)
	if err != nil {
		return nil, fmt.Errorf("credentials: %w", err)
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Proxy.UpstreamTimeout)
	defer cancel()
	upstreamReq, err := upstream.BuildRequest(r.WithContext(ctx), bmcHost, creds)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	resp, err := s.cb.Execute(bmcHost, func() (any, error) {
		return s.client.Do(upstreamReq)
	})
	metrics.UpstreamDuration.WithLabelValues(bmcHost, r.Method).Observe(time.Since(start).Seconds())

	if err != nil {
		return nil, err
	}

	httpResp := resp.(*http.Response)
	defer httpResp.Body.Close()

	body, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading upstream response: %w", err)
	}

	if httpResp.StatusCode == http.StatusOK && !cc.noStore {
		entry := &cache.Entry{
			Body:       body,
			StatusCode: httpResp.StatusCode,
			Headers:    httpResp.Header.Clone(),
			CachedAt:   time.Now(),
			TTL:        ttl,
		}
		s.cache.Set(bmcHost, normalizedPath, entry)
		metrics.CacheEntries.Inc()
		return &fetchResult{entry: entry, status: httpResp.StatusCode}, nil
	}

	// Non-200 or no-store: write response directly (caller handles it).
	// We return a synthetic entry with the body but don't store it.
	entry := &cache.Entry{
		Body:       body,
		StatusCode: httpResp.StatusCode,
		Headers:    httpResp.Header.Clone(),
	}
	return &fetchResult{entry: entry, status: httpResp.StatusCode}, nil
}

// handleWrite forwards mutating requests and invalidates the cache tree on success.
func (s *Server) handleWrite(w http.ResponseWriter, r *http.Request, bmcHost string) {
	creds, err := s.creds.Resolve(r, bmcHost)
	if err != nil {
		http.Error(w, "credentials: "+err.Error(), http.StatusServiceUnavailable)
		metrics.RequestsTotal.WithLabelValues(r.Method, bmcHost, "cred_error").Inc()
		return
	}

	if s.cb.IsOpen(bmcHost) {
		w.Header().Set("X-Circuit-Breaker", "open")
		http.Error(w, "BMC unavailable (circuit breaker open)", http.StatusServiceUnavailable)
		metrics.RequestsTotal.WithLabelValues(r.Method, bmcHost, "cb_open").Inc()
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Proxy.UpstreamTimeout)
	defer cancel()
	upstreamReq, err := upstream.BuildRequest(r.WithContext(ctx), bmcHost, creds)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	start := time.Now()
	resp, err := s.cb.Execute(bmcHost, func() (any, error) {
		return s.client.Do(upstreamReq)
	})
	metrics.UpstreamDuration.WithLabelValues(bmcHost, r.Method).Observe(time.Since(start).Seconds())

	if err != nil {
		if err == gobreaker.ErrOpenState {
			w.Header().Set("X-Circuit-Breaker", "open")
			http.Error(w, "BMC unavailable (circuit breaker open)", http.StatusServiceUnavailable)
		} else {
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
		metrics.RequestsTotal.WithLabelValues(r.Method, bmcHost, "error").Inc()
		return
	}

	httpResp := resp.(*http.Response)
	defer httpResp.Body.Close()

	// On success: invalidate the cache tree before responding to the client.
	if httpResp.StatusCode >= 200 && httpResp.StatusCode < 300 {
		n := s.cache.InvalidateTree(bmcHost, r.URL.Path)
		if n > 0 {
			metrics.CacheInvalidationsTotal.WithLabelValues(bmcHost, r.Method).Add(float64(n))
			metrics.CacheEntries.Sub(float64(n))
		}
	}

	// Forward the upstream response verbatim.
	for k, vv := range httpResp.Header {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(httpResp.StatusCode)
	_, _ = io.Copy(w, httpResp.Body)

	metrics.RequestsTotal.WithLabelValues(r.Method, bmcHost, strconv.Itoa(httpResp.StatusCode)).Inc()
}

// writeEntry writes a cache entry to the response with the given X-Cache value.
func writeEntry(w http.ResponseWriter, entry *cache.Entry, cacheStatus string) {
	for k, vv := range entry.Headers {
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("X-Cache", cacheStatus)
	w.Header().Set("X-Cache-Age", strconv.FormatInt(int64(entry.Age().Seconds()), 10))
	w.WriteHeader(entry.StatusCode)
	_, _ = w.Write(entry.Body)
}

// cacheControlFlags holds the parsed directives we care about.
type cacheControlFlags struct {
	noCache bool
	noStore bool
	maxAge  time.Duration // 0 means use server default
}

func parseCacheControl(header string) cacheControlFlags {
	var f cacheControlFlags
	for _, part := range strings.Split(header, ",") {
		dir := strings.TrimSpace(strings.ToLower(part))
		switch {
		case dir == "no-cache":
			f.noCache = true
		case dir == "no-store":
			f.noStore = true
		case strings.HasPrefix(dir, "max-age="):
			if sec, err := strconv.Atoi(strings.TrimPrefix(dir, "max-age=")); err == nil {
				f.maxAge = time.Duration(sec) * time.Second
			}
		}
	}
	return f
}

func (s *Server) effectiveTTL(cc cacheControlFlags) time.Duration {
	if cc.maxAge > 0 {
		return cc.maxAge
	}
	return s.cfg.Cache.DefaultTTL
}
