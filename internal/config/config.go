// Package config loads BMC proxy configuration from conf/config.yaml.
// Priority (highest first): environment variables → conf/config.yaml → hard-coded defaults.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/spf13/viper"
)

// Config is the root configuration struct for the BMC caching proxy.
type Config struct {
	Server         ServerConfig
	Cache          CacheConfig
	Proxy          ProxyConfig
	Auth           AuthConfig
	Credentials    CredentialsConfig
	CircuitBreaker CircuitBreakerConfig
	Vault          VaultConfig
	Observability  ObservabilityConfig
}

type ServerConfig struct {
	Host                    string
	Port                    int
	GracefulShutdownTimeout time.Duration
	ReadTimeout             time.Duration
	WriteTimeout            time.Duration
}

type CacheConfig struct {
	MaxEntries   int
	DefaultTTL   time.Duration
	ReapInterval time.Duration
	StaleOnError bool
	MaxStaleAge  time.Duration
}

type ProxyConfig struct {
	UpstreamTimeout       time.Duration
	ResponseHeaderTimeout time.Duration
	MaxIdleConnsPerHost   int
	TLSSkipVerify         bool
}

type AuthConfig struct {
	Type   string
	Tokens []string
}

type CredentialsConfig struct {
	File string
}

type CircuitBreakerConfig struct {
	ConsecutiveFailures uint32
	OpenTimeout         time.Duration
	MaxRequestsHalfOpen uint32
}

type VaultConfig struct {
	Enabled      bool
	Addr         string
	Mount        string
	PathPrefix   string
	Token        string
	CredTTL      time.Duration
	StaleCredTTL time.Duration
}

type ObservabilityConfig struct {
	MetricsPath string
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// Load reads conf/config.yaml, layers .env overrides, then explicit env var overrides.
func Load() (*Config, error) {
	_ = godotenv.Load()

	v := viper.New()
	v.SetConfigName("config")
	v.SetConfigType("yaml")

	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		v.AddConfigPath(filepath.Join(exeDir, "..", "conf"))
		v.AddConfigPath(filepath.Join(exeDir, "conf"))
	}
	v.AddConfigPath("./conf")
	v.AddConfigPath(".")

	v.SetDefault("server.host", "0.0.0.0")
	v.SetDefault("server.port", 8080)
	v.SetDefault("server.graceful_shutdown_timeout", "30s")
	v.SetDefault("server.read_timeout", "10s")
	v.SetDefault("server.write_timeout", "70s")
	v.SetDefault("cache.max_entries", 50000)
	v.SetDefault("cache.default_ttl", "5m")
	v.SetDefault("cache.reap_interval", "1m")
	v.SetDefault("cache.stale_on_error", true)
	v.SetDefault("cache.max_stale_age", "1h")
	v.SetDefault("proxy.upstream_timeout", "60s")
	v.SetDefault("proxy.response_header_timeout", "30s")
	v.SetDefault("proxy.max_idle_conns_per_host", 10)
	v.SetDefault("proxy.tls_skip_verify", true)
	v.SetDefault("auth.type", "bearer")
	v.SetDefault("credentials.file", "conf/credentials.yaml")
	v.SetDefault("circuit_breaker.consecutive_failures", 5)
	v.SetDefault("circuit_breaker.open_timeout", "30s")
	v.SetDefault("circuit_breaker.max_requests_half_open", 1)
	v.SetDefault("vault.enabled", false)
	v.SetDefault("vault.mount", "secret")
	v.SetDefault("vault.path_prefix", "bmc")
	v.SetDefault("vault.cred_ttl", "15m")
	v.SetDefault("vault.stale_cred_ttl", "1h")
	v.SetDefault("observability.metrics_path", "/metrics")

	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, fmt.Errorf("reading config: %w", err)
		}
	}

	dur := func(key string) time.Duration {
		d, _ := time.ParseDuration(v.GetString(key))
		return d
	}

	tokens := v.GetStringSlice("auth.tokens")
	if env := os.Getenv("AUTH_TOKENS"); env != "" {
		tokens = strings.Split(env, ",")
	}
	var filtered []string
	for _, t := range tokens {
		if t = strings.TrimSpace(t); t != "" {
			filtered = append(filtered, t)
		}
	}

	return &Config{
		Server: ServerConfig{
			Host:                    envOr("SERVER_HOST", v.GetString("server.host")),
			Port:                    v.GetInt("server.port"),
			GracefulShutdownTimeout: dur("server.graceful_shutdown_timeout"),
			ReadTimeout:             dur("server.read_timeout"),
			WriteTimeout:            dur("server.write_timeout"),
		},
		Cache: CacheConfig{
			MaxEntries:   v.GetInt("cache.max_entries"),
			DefaultTTL:   dur("cache.default_ttl"),
			ReapInterval: dur("cache.reap_interval"),
			StaleOnError: v.GetBool("cache.stale_on_error"),
			MaxStaleAge:  dur("cache.max_stale_age"),
		},
		Proxy: ProxyConfig{
			UpstreamTimeout:       dur("proxy.upstream_timeout"),
			ResponseHeaderTimeout: dur("proxy.response_header_timeout"),
			MaxIdleConnsPerHost:   v.GetInt("proxy.max_idle_conns_per_host"),
			TLSSkipVerify:         v.GetBool("proxy.tls_skip_verify"),
		},
		Auth: AuthConfig{
			Type:   v.GetString("auth.type"),
			Tokens: filtered,
		},
		Credentials: CredentialsConfig{
			File: envOr("CREDENTIALS_FILE", v.GetString("credentials.file")),
		},
		CircuitBreaker: CircuitBreakerConfig{
			ConsecutiveFailures: uint32(v.GetInt("circuit_breaker.consecutive_failures")),
			OpenTimeout:         dur("circuit_breaker.open_timeout"),
			MaxRequestsHalfOpen: uint32(v.GetInt("circuit_breaker.max_requests_half_open")),
		},
		Vault: VaultConfig{
			Enabled:      v.GetBool("vault.enabled"),
			Addr:         envOr("VAULT_ADDR", v.GetString("vault.addr")),
			Mount:        v.GetString("vault.mount"),
			PathPrefix:   v.GetString("vault.path_prefix"),
			Token:        envOr("VAULT_TOKEN", v.GetString("vault.token")),
			CredTTL:      dur("vault.cred_ttl"),
			StaleCredTTL: dur("vault.stale_cred_ttl"),
		},
		Observability: ObservabilityConfig{
			MetricsPath: v.GetString("observability.metrics_path"),
		},
	}, nil
}
