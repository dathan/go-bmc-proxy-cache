// Package proxy wires the HTTP server, middleware, and handler together.
package proxy

import (
	"context"
	"fmt"
	"net/http"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/dathan/go-bmc-proxy-cache/internal/cache"
	"github.com/dathan/go-bmc-proxy-cache/internal/circuitbreaker"
	"github.com/dathan/go-bmc-proxy-cache/internal/config"
	"github.com/dathan/go-bmc-proxy-cache/internal/credentials"
)

// Server is the BMC caching proxy HTTP server.
type Server struct {
	cfg    *config.Config
	cache  *cache.Cache
	creds  *credentials.Provider
	cb     *circuitbreaker.Registry
	client *http.Client
	http   *http.Server
}

// New constructs a Server with all dependencies injected.
func New(
	cfg *config.Config,
	c *cache.Cache,
	creds *credentials.Provider,
	cb *circuitbreaker.Registry,
	client *http.Client,
) *Server {
	s := &Server{
		cfg:   cfg,
		cache: c,
		creds: creds,
		cb:    cb,
		client: client,
	}

	mux := http.NewServeMux()
	mux.Handle(cfg.Observability.MetricsPath, promhttp.Handler())

	// All other paths → proxy handler, wrapped in auth + logging middleware.
	mux.Handle("/", loggingMiddleware(s.authMiddleware(s)))

	s.http = &http.Server{
		Addr:         fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port),
		Handler:      mux,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
	}
	return s
}

// Handler returns the underlying http.Handler for use in tests (e.g. httptest.NewServer).
func (s *Server) Handler() http.Handler {
	return s.http.Handler
}

// ListenAndServe starts the HTTP server. It blocks until the server is stopped.
func (s *Server) ListenAndServe() error {
	return s.http.ListenAndServe()
}

// Shutdown gracefully stops the server, waiting up to the configured timeout.
func (s *Server) Shutdown(ctx context.Context) error {
	shutCtx, cancel := context.WithTimeout(ctx, s.cfg.Server.GracefulShutdownTimeout)
	defer cancel()
	return s.http.Shutdown(shutCtx)
}
