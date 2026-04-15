package credentials

import (
	"fmt"

	"github.com/dathan/go-bmc-proxy-cache/internal/config"
)

// VaultProvider resolves credentials from HashiCorp Vault KV.
// This is a stub implementation — Vault is disabled by default.
type VaultProvider struct {
	cfg config.VaultConfig
}

// NewVaultProvider creates a VaultProvider. Called only when vault.enabled = true.
func NewVaultProvider(cfg config.VaultConfig) *VaultProvider {
	return &VaultProvider{cfg: cfg}
}

// Lookup fetches credentials from Vault KV at {mount}/{path_prefix}/{bmcHost}.
// Returns (nil, nil) when the secret does not exist.
func (v *VaultProvider) Lookup(bmcHost string) (*Credentials, error) {
	// Vault integration is a v1 stub. Enable via vault.enabled = true and
	// implement full Vault API client here (hashicorp/vault/api).
	return nil, fmt.Errorf("vault is enabled but not yet implemented; set vault.enabled=false and use credentials file")
}
