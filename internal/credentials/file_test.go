package credentials_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dathan/go-bmc-proxy-cache/internal/credentials"
)

func writeCredFile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("writing temp credentials file: %v", err)
	}
	return path
}

func TestFileProviderExactMatch(t *testing.T) {
	path := writeCredFile(t, `
credentials:
  - host: "bmc1.example.com"
    username: "admin"
    password: "secret"
`)
	fp, err := credentials.NewFileProvider(path)
	if err != nil {
		t.Fatalf("NewFileProvider: %v", err)
	}

	creds := fp.Lookup("bmc1.example.com")
	if creds == nil {
		t.Fatal("expected credentials for exact match, got nil")
	}
	if creds.Username != "admin" || creds.Password != "secret" {
		t.Errorf("got (%q, %q), want (admin, secret)", creds.Username, creds.Password)
	}
}

func TestFileProviderGlobMatch(t *testing.T) {
	path := writeCredFile(t, `
credentials:
  - host: "bmc-rack*.example.com"
    username: "rackadmin"
    password: "rackpass"
`)
	fp, err := credentials.NewFileProvider(path)
	if err != nil {
		t.Fatalf("NewFileProvider: %v", err)
	}

	tests := []struct {
		host    string
		wantHit bool
	}{
		{"bmc-rack01.example.com", true},
		{"bmc-rack99.example.com", true},
		{"bmc-other.example.com", false},
	}
	for _, tc := range tests {
		creds := fp.Lookup(tc.host)
		if tc.wantHit && creds == nil {
			t.Errorf("Lookup(%q): expected match, got nil", tc.host)
		}
		if !tc.wantHit && creds != nil {
			t.Errorf("Lookup(%q): expected no match, got %+v", tc.host, creds)
		}
	}
}

func TestFileProviderFirstMatchWins(t *testing.T) {
	path := writeCredFile(t, `
credentials:
  - host: "bmc1.example.com"
    username: "specific"
    password: "specific-pass"
  - host: "*.example.com"
    username: "wildcard"
    password: "wildcard-pass"
`)
	fp, err := credentials.NewFileProvider(path)
	if err != nil {
		t.Fatalf("NewFileProvider: %v", err)
	}

	creds := fp.Lookup("bmc1.example.com")
	if creds == nil {
		t.Fatal("expected credentials, got nil")
	}
	if creds.Username != "specific" {
		t.Errorf("expected first match to win: got %q, want %q", creds.Username, "specific")
	}
}

func TestFileProviderNoMatch(t *testing.T) {
	path := writeCredFile(t, `
credentials:
  - host: "bmc1.example.com"
    username: "admin"
    password: "secret"
`)
	fp, err := credentials.NewFileProvider(path)
	if err != nil {
		t.Fatalf("NewFileProvider: %v", err)
	}

	creds := fp.Lookup("unknown.host")
	if creds != nil {
		t.Errorf("expected nil for unmatched host, got %+v", creds)
	}
}

func TestFileProviderMissingFile(t *testing.T) {
	fp, err := credentials.NewFileProvider("/nonexistent/path/credentials.yaml")
	if err != nil {
		t.Fatalf("NewFileProvider with missing file should not error: %v", err)
	}
	if fp == nil {
		t.Fatal("expected non-nil provider even when file is missing")
	}
	creds := fp.Lookup("bmc1.example.com")
	if creds != nil {
		t.Errorf("expected nil from provider with missing file, got %+v", creds)
	}
}

func TestFileProviderCaseInsensitiveHost(t *testing.T) {
	path := writeCredFile(t, `
credentials:
  - host: "BMC1.EXAMPLE.COM"
    username: "admin"
    password: "secret"
`)
	fp, err := credentials.NewFileProvider(path)
	if err != nil {
		t.Fatalf("NewFileProvider: %v", err)
	}

	// Both the stored host pattern and the lookup key are lowercased, so this
	// should match regardless of case.
	creds := fp.Lookup("bmc1.example.com")
	if creds == nil {
		t.Error("expected case-insensitive match")
	}
}

func TestFileProviderEmptyFile(t *testing.T) {
	path := writeCredFile(t, `credentials: []`)
	fp, err := credentials.NewFileProvider(path)
	if err != nil {
		t.Fatalf("NewFileProvider: %v", err)
	}
	if fp.Lookup("anything") != nil {
		t.Error("expected nil from empty credentials list")
	}
}
