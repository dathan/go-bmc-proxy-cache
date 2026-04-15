package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/dathan/go-bmc-proxy-cache/internal/cache"
	"github.com/dathan/go-bmc-proxy-cache/internal/circuitbreaker"
	"github.com/dathan/go-bmc-proxy-cache/internal/config"
	"github.com/dathan/go-bmc-proxy-cache/internal/credentials"
	"github.com/dathan/go-bmc-proxy-cache/internal/proxy"
	"github.com/dathan/go-bmc-proxy-cache/internal/upstream"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	cfg, err := config.Load()
	if err != nil {
		slog.Error("loading config", "err", err)
		os.Exit(1)
	}

	c, err := cache.New(cfg.Cache.MaxEntries, cfg.Cache.MaxStaleAge)
	if err != nil {
		slog.Error("initializing cache", "err", err)
		os.Exit(1)
	}
	defer c.Close()

	creds, err := credentials.New(cfg)
	if err != nil {
		slog.Error("initializing credentials", "err", err)
		os.Exit(1)
	}

	cb := circuitbreaker.New(cfg.CircuitBreaker)
	client := upstream.NewClient(cfg.Proxy)
	srv := proxy.New(cfg, c, creds, cb, client)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
		slog.Info("server starting", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server error", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down")
	if err := srv.Shutdown(context.Background()); err != nil {
		slog.Error("shutdown error", "err", err)
	}
}
