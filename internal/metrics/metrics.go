// Package metrics registers all Prometheus metrics for the BMC proxy.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	RequestsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bmcproxy_requests_total",
		Help: "Total requests handled by method, bmc_host, and HTTP status.",
	}, []string{"method", "bmc_host", "status"})

	CacheHitsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bmcproxy_cache_hits_total",
		Help: "Cache lookups returning a valid non-expired entry.",
	}, []string{"bmc_host"})

	CacheMissesTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bmcproxy_cache_misses_total",
		Help: "Cache lookups with no valid entry.",
	}, []string{"bmc_host"})

	CacheStaleServedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bmcproxy_cache_stale_served_total",
		Help: "Stale entries served due to upstream error or open circuit breaker.",
	}, []string{"bmc_host"})

	CacheInvalidationsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bmcproxy_cache_invalidations_total",
		Help: "Entries evicted by tree invalidation.",
	}, []string{"bmc_host", "method"})

	UpstreamDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "bmcproxy_upstream_duration_seconds",
		Help:    "Upstream BMC request latency.",
		Buckets: prometheus.DefBuckets,
	}, []string{"bmc_host", "method"})

	CacheEntries = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "bmcproxy_cache_entries",
		Help: "Current number of entries in the cache.",
	})

	SingleflightSharedTotal = promauto.NewCounter(prometheus.CounterOpts{
		Name: "bmcproxy_singleflight_shared_total",
		Help: "Requests that shared an in-flight upstream call.",
	})

	CircuitBreakerState = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "bmcproxy_circuit_breaker_state",
		Help: "Current state of each BMC circuit breaker (1=active, 0=inactive).",
	}, []string{"bmc_host", "state"})

	CircuitBreakerTripsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bmcproxy_circuit_breaker_trips_total",
		Help: "Number of times a circuit breaker transitioned to Open.",
	}, []string{"bmc_host"})

	VaultLookupsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "bmcproxy_vault_lookups_total",
		Help: "Vault credential resolution outcomes.",
	}, []string{"result"}) // result: hit, miss, error
)
