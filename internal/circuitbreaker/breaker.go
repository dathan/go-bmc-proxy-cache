// Package circuitbreaker maintains one sony/gobreaker per BMC host,
// lazily initialized on first use.
package circuitbreaker

import (
	"sync"
	"time"

	"github.com/sony/gobreaker"

	"github.com/dathan/go-bmc-proxy-cache/internal/config"
	"github.com/dathan/go-bmc-proxy-cache/internal/metrics"
)

// Registry holds per-BMC circuit breakers.
type Registry struct {
	cfg      config.CircuitBreakerConfig
	breakers sync.Map // bmcHost → *gobreaker.CircuitBreaker
}

// New creates a Registry.
func New(cfg config.CircuitBreakerConfig) *Registry {
	return &Registry{cfg: cfg}
}

// Execute runs fn through the circuit breaker for bmcHost.
// Returns gobreaker.ErrOpenState when the breaker is open.
func (r *Registry) Execute(bmcHost string, fn func() (any, error)) (any, error) {
	cb := r.getOrCreate(bmcHost)
	return cb.Execute(fn)
}

// State returns the current state string ("closed", "half-open", "open") for bmcHost.
func (r *Registry) State(bmcHost string) string {
	cb := r.getOrCreate(bmcHost)
	switch cb.State() {
	case gobreaker.StateOpen:
		return "open"
	case gobreaker.StateHalfOpen:
		return "half-open"
	default:
		return "closed"
	}
}

// IsOpen returns true when the breaker is in the Open state (fast-fail).
func (r *Registry) IsOpen(bmcHost string) bool {
	return r.State(bmcHost) == "open"
}

func (r *Registry) getOrCreate(bmcHost string) *gobreaker.CircuitBreaker {
	if v, ok := r.breakers.Load(bmcHost); ok {
		return v.(*gobreaker.CircuitBreaker)
	}

	host := bmcHost // capture for closures
	cfg := r.cfg

	cb := gobreaker.NewCircuitBreaker(gobreaker.Settings{
		Name:        host,
		MaxRequests: cfg.MaxRequestsHalfOpen,
		Timeout:     cfg.OpenTimeout,
		Interval:    0, // don't reset counts on a fixed interval; use consecutive failures
		ReadyToTrip: func(counts gobreaker.Counts) bool {
			return counts.ConsecutiveFailures >= cfg.ConsecutiveFailures
		},
		OnStateChange: func(name string, from, to gobreaker.State) {
			fromStr := stateString(from)
			toStr := stateString(to)

			// Clear old state gauges, set new one.
			for _, s := range []string{"closed", "half-open", "open"} {
				metrics.CircuitBreakerState.WithLabelValues(name, s).Set(0)
			}
			metrics.CircuitBreakerState.WithLabelValues(name, toStr).Set(1)
			_ = fromStr

			if to == gobreaker.StateOpen {
				metrics.CircuitBreakerTripsTotal.WithLabelValues(name).Inc()
			}
		},
		IsSuccessful: func(err error) bool {
			return err == nil
		},
	})

	// Initialise metric: closed = 1.
	metrics.CircuitBreakerState.WithLabelValues(host, "closed").Set(1)
	metrics.CircuitBreakerState.WithLabelValues(host, "half-open").Set(0)
	metrics.CircuitBreakerState.WithLabelValues(host, "open").Set(0)

	// Store only if not already present (handles concurrent first-use).
	actual, _ := r.breakers.LoadOrStore(host, cb)
	return actual.(*gobreaker.CircuitBreaker)
}

func stateString(s gobreaker.State) string {
	switch s {
	case gobreaker.StateOpen:
		return "open"
	case gobreaker.StateHalfOpen:
		return "half-open"
	default:
		return "closed"
	}
}

// OpenTimeout exposes the configured open timeout for use by callers
// that need to know how long to wait before retrying.
func (r *Registry) OpenTimeout() time.Duration {
	return r.cfg.OpenTimeout
}
