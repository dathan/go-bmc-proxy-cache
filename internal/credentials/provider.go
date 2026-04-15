// Package credentials resolves BMC username/password from multiple sources.
// Resolution order: request headers → credentials file → Vault (if enabled).
package credentials

import (
	"fmt"
	"net/http"

	"github.com/dathan/go-bmc-proxy-cache/internal/config"
)

// Credentials holds a resolved BMC username and password.
type Credentials struct {
	Username string
	Password string
}

// Provider resolves BMC credentials for a given host.
type Provider struct {
	file  *FileProvider
	vault *VaultProvider // nil when vault.enabled = false
}

// New builds a Provider from the given config.
func New(cfg *config.Config) (*Provider, error) {
	fp, err := NewFileProvider(cfg.Credentials.File)
	if err != nil {
		return nil, fmt.Errorf("credentials file: %w", err)
	}

	p := &Provider{file: fp}

	if cfg.Vault.Enabled {
		p.vault = NewVaultProvider(cfg.Vault)
	}

	return p, nil
}

// Resolve returns credentials for bmcHost using the priority chain:
//  1. X-BMC-Username / X-BMC-Password request headers
//  2. Credentials file (glob-matched on host)
//  3. Vault KV (if enabled)
func (p *Provider) Resolve(r *http.Request, bmcHost string) (*Credentials, error) {
	// 1. Request headers
	if creds := FromHeaders(r); creds != nil {
		return creds, nil
	}

	// 2. Credentials file
	if creds := p.file.Lookup(bmcHost); creds != nil {
		return creds, nil
	}

	// 3. Vault
	if p.vault != nil {
		creds, err := p.vault.Lookup(bmcHost)
		if err != nil {
			return nil, fmt.Errorf("vault lookup for %s: %w", bmcHost, err)
		}
		if creds != nil {
			return creds, nil
		}
	}

	return nil, fmt.Errorf("no credentials found for BMC host %q", bmcHost)
}
