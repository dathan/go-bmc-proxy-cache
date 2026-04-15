//go:build integration

// Package main_test contains integration tests for the Makefile dev-environment
// lifecycle targets: setup, dev-start, and dev-stop.
//
// Run with:
//
//	make test-integration
//	# or directly:
//	go test -v -count=1 -tags integration -timeout 120s ./test/
package main_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// projectRoot returns the repository root, derived from this file's location.
func projectRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	// file = .../test/makefile_test.go → root is one directory up
	return filepath.Dir(filepath.Dir(file))
}

// runMake executes `make <target>` from the project root with a deadline.
// Returns combined stdout+stderr and any error.
func runMake(t *testing.T, target string, timeout time.Duration) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "make", target)
	cmd.Dir = projectRoot(t)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return string(out), fmt.Errorf("make %s timed out after %v", target, timeout)
	}
	return string(out), err
}

// get performs an HTTP GET and returns the status code.
// For HTTPS it skips TLS verification (the mock BMC uses a self-signed cert).
func get(url string) (int, error) {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test only
		},
	}
	resp, err := client.Get(url)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// getWithHeaders performs an HTTP GET with extra headers, returns status + body prefix.
func getWithHeaders(url string, headers map[string]string) (int, string, error) {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test only
		},
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	buf := make([]byte, 8192)
	n, _ := resp.Body.Read(buf)
	return resp.StatusCode, string(buf[:n]), nil
}

// waitForHTTP polls url until it returns HTTP 200 or timeout elapses.
func waitForHTTP(url string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if code, err := get(url); err == nil && code == http.StatusOK {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

// waitForPortClosed polls until no TCP connection can be made to addr.
func waitForPortClosed(addr string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := (&net.Dialer{Timeout: 300 * time.Millisecond}).Dial("tcp", addr)
		if err != nil {
			return true
		}
		conn.Close()
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

// pidFileAlive returns true if the PID file exists and the named process is running.
// It uses kill(pid, 0) — the POSIX no-op signal — which returns nil when the
// process exists and we have permission to signal it.
func pidFileAlive(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

// readPID reads the integer from a PID file, returns 0 on error.
func readPID(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}

// ---------------------------------------------------------------------------
// Constants matching the Makefile
// ---------------------------------------------------------------------------

const (
	proxyAddr   = "127.0.0.1:8080"
	mockBMCAddr = "127.0.0.1:8443"
	proxyPID    = "/tmp/.bmc-proxy.pid"
	mockPID     = "/tmp/.bmc-mock.pid"
	devCreds    = "/tmp/.bmc-dev-credentials.yaml"

	proxyMetricsURL = "http://127.0.0.1:8080/metrics"
	mockBMCRootURL  = "https://127.0.0.1:8443/redfish/v1/"
	proxySystemsURL = "http://127.0.0.1:8080/redfish/v1/Systems"
)

// ---------------------------------------------------------------------------
// TestSetupIsIdempotent
// ---------------------------------------------------------------------------

// TestSetupIsIdempotent verifies that `make setup` can be run multiple times
// without error and produces the same observable state each time.
func TestSetupIsIdempotent(t *testing.T) {
	root := projectRoot(t)
	credsPath := filepath.Join(root, "conf", "credentials.yaml")

	// ── First run ──────────────────────────────────────────────────────────
	t.Log("running make setup (first time)...")
	out1, err := runMake(t, "setup", 90*time.Second)
	if err != nil {
		t.Fatalf("first make setup failed:\n%s\nerr: %v", out1, err)
	}
	t.Logf("first run output:\n%s", out1)

	// golangci-lint must be available after setup.
	if _, err := exec.LookPath("golangci-lint"); err != nil {
		t.Error("golangci-lint not found in PATH after make setup")
	}

	// conf/credentials.yaml must exist.
	if _, err := os.Stat(credsPath); os.IsNotExist(err) {
		t.Error("conf/credentials.yaml does not exist after first make setup")
	}

	// Capture content and mtime for idempotency comparison.
	creds1, err := os.ReadFile(credsPath)
	if err != nil {
		t.Fatalf("reading credentials.yaml: %v", err)
	}
	info1, _ := os.Stat(credsPath)

	// ── Second run ─────────────────────────────────────────────────────────
	t.Log("running make setup (second time — idempotency check)...")
	out2, err := runMake(t, "setup", 90*time.Second)
	if err != nil {
		t.Fatalf("second make setup failed:\n%s\nerr: %v", out2, err)
	}
	t.Logf("second run output:\n%s", out2)

	// No error indicators in output.
	if strings.Contains(out2, "Error") || strings.Contains(out2, "FAILED") {
		t.Errorf("second make setup output contains error indicators:\n%s", out2)
	}

	// credentials.yaml content must be unchanged between runs.
	creds2, err := os.ReadFile(credsPath)
	if err != nil {
		t.Fatalf("reading credentials.yaml after second run: %v", err)
	}
	if string(creds1) != string(creds2) {
		t.Errorf("credentials.yaml was modified by second setup run\nbefore: %q\nafter:  %q",
			creds1, creds2)
	}

	// mtime must be unchanged (file must not be re-created).
	info2, _ := os.Stat(credsPath)
	if info2.ModTime().After(info1.ModTime()) {
		t.Error("credentials.yaml mtime changed on second setup — file should not be re-created")
	}

	// Output must acknowledge the file already exists.
	if !strings.Contains(out2, "already exists") {
		t.Errorf("expected second run to report 'already exists', got:\n%s", out2)
	}
}

// ---------------------------------------------------------------------------
// TestSetupCreatesCredentials
// ---------------------------------------------------------------------------

// TestSetupCreatesCredentials removes conf/credentials.yaml, then verifies that
// `make setup` recreates it with valid YAML content.
func TestSetupCreatesCredentials(t *testing.T) {
	root := projectRoot(t)
	credsPath := filepath.Join(root, "conf", "credentials.yaml")

	// Preserve the original file and restore it when the test ends.
	orig, readErr := os.ReadFile(credsPath)
	t.Cleanup(func() {
		if readErr == nil {
			_ = os.WriteFile(credsPath, orig, 0600)
		} else {
			_ = os.Remove(credsPath)
		}
	})

	// Remove the file so that setup must recreate it.
	if err := os.Remove(credsPath); err != nil && !os.IsNotExist(err) {
		t.Fatalf("removing credentials.yaml: %v", err)
	}

	out, err := runMake(t, "setup", 90*time.Second)
	if err != nil {
		t.Fatalf("make setup failed:\n%s\nerr: %v", out, err)
	}

	// File must now exist.
	data, err := os.ReadFile(credsPath)
	if err != nil {
		t.Fatalf("credentials.yaml not created by setup: %v", err)
	}

	// File must contain a valid credentials block.
	if !strings.Contains(string(data), "credentials:") {
		t.Errorf("created credentials.yaml missing 'credentials:' key:\n%s", data)
	}

	// Output must NOT say "already exists" (because it had been removed).
	if strings.Contains(out, "already exists") {
		t.Errorf("setup reported 'already exists' after file was removed:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// TestDevStart
// ---------------------------------------------------------------------------

// TestDevStart verifies that `make dev-start` brings up both the proxy and the
// mock BMC, and that requests flow through the full stack.
func TestDevStart(t *testing.T) {
	// Ensure clean state — stop any stale processes from a previous run.
	t.Log("ensuring clean state before dev-start...")
	_, _ = runMake(t, "dev-stop", 15*time.Second)

	// Always stop when the test finishes (pass or fail).
	t.Cleanup(func() {
		t.Log("cleanup: running make dev-stop...")
		out, err := runMake(t, "dev-stop", 15*time.Second)
		if err != nil {
			t.Logf("dev-stop during cleanup (non-fatal): %v\n%s", err, out)
		}
	})

	// ── Run dev-start ──────────────────────────────────────────────────────
	t.Log("running make dev-start...")
	out, err := runMake(t, "dev-start", 60*time.Second)
	t.Logf("dev-start output:\n%s", out)
	if err != nil {
		t.Fatalf("make dev-start failed: %v", err)
	}

	// ── PID files must exist ───────────────────────────────────────────────
	if _, statErr := os.Stat(proxyPID); os.IsNotExist(statErr) {
		t.Errorf("proxy PID file %s does not exist after dev-start", proxyPID)
	}
	if _, statErr := os.Stat(mockPID); os.IsNotExist(statErr) {
		t.Errorf("mock BMC PID file %s does not exist after dev-start", mockPID)
	}

	// ── PID files must reference live processes ────────────────────────────
	if !pidFileAlive(proxyPID) {
		t.Errorf("proxy PID file exists but process is not running (pid=%d)", readPID(proxyPID))
	}
	if !pidFileAlive(mockPID) {
		t.Errorf("mock BMC PID file exists but process is not running (pid=%d)", readPID(mockPID))
	}

	// ── Dev credentials file must exist with correct content ───────────────
	devCredsData, credsErr := os.ReadFile(devCreds)
	if credsErr != nil {
		t.Errorf("dev credentials file %s not found: %v", devCreds, credsErr)
	} else if !strings.Contains(string(devCredsData), "credentials:") {
		t.Errorf("dev credentials file has unexpected content:\n%s", devCredsData)
	}

	// ── Proxy must serve /metrics ──────────────────────────────────────────
	t.Log("verifying proxy /metrics endpoint...")
	code, err := get(proxyMetricsURL)
	if err != nil {
		t.Fatalf("GET %s: %v", proxyMetricsURL, err)
	}
	if code != http.StatusOK {
		t.Errorf("GET /metrics = %d, want 200", code)
	}

	// ── Mock BMC must serve over TLS ───────────────────────────────────────
	t.Log("verifying mock BMC TLS endpoint...")
	code, err = get(mockBMCRootURL)
	if err != nil {
		t.Fatalf("GET %s: %v", mockBMCRootURL, err)
	}
	if code != http.StatusOK {
		t.Errorf("GET mock BMC /redfish/v1/ = %d, want 200", code)
	}

	// ── Proxied request must return Redfish data (cache MISS) ──────────────
	t.Log("verifying end-to-end proxied request (cache MISS)...")
	code, body, err := getWithHeaders(proxySystemsURL, map[string]string{
		"Authorization": "Bearer dev-token",
		"X-BMC-Host":   mockBMCAddr,
	})
	if err != nil {
		t.Fatalf("proxied GET /redfish/v1/Systems: %v", err)
	}
	if code != http.StatusOK {
		t.Errorf("proxied GET /redfish/v1/Systems = %d, want 200; body: %s", code, body)
	}
	if !strings.Contains(body, "PowerState") {
		t.Errorf("expected 'PowerState' in proxied response body, got:\n%s", body)
	}

	// ── Second proxied request must be served from cache (HIT) ────────────
	t.Log("verifying cache HIT on second identical request...")
	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodGet, proxySystemsURL, nil)
	if err != nil {
		t.Fatalf("creating second request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("X-BMC-Host", mockBMCAddr)

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("second proxied GET: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("second GET status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Cache"); got != "HIT" {
		t.Errorf("second request X-Cache = %q, want HIT (response should be cached)", got)
	}
}

// ---------------------------------------------------------------------------
// TestDevStop
// ---------------------------------------------------------------------------

// TestDevStop verifies that `make dev-stop` tears down both services and removes
// all dev-environment state files.
func TestDevStop(t *testing.T) {
	// Ensure the environment is running — if not, start it now so we can test stopping.
	if !pidFileAlive(proxyPID) || !pidFileAlive(mockPID) {
		t.Log("dev environment not running — starting it before stop test...")
		out, err := runMake(t, "dev-start", 60*time.Second)
		if err != nil {
			t.Fatalf("could not start dev environment: %v\n%s", err, out)
		}
		if !waitForHTTP(proxyMetricsURL, 10*time.Second) {
			t.Fatal("proxy did not become reachable after dev-start")
		}
	}

	// Record the PIDs before stopping — used to confirm they exited.
	proxyPIDVal := readPID(proxyPID)
	mockPIDVal := readPID(mockPID)
	t.Logf("about to stop: proxy pid=%d  mock pid=%d", proxyPIDVal, mockPIDVal)

	// ── Run dev-stop ───────────────────────────────────────────────────────
	t.Log("running make dev-stop...")
	out, err := runMake(t, "dev-stop", 15*time.Second)
	t.Logf("dev-stop output:\n%s", out)
	if err != nil {
		t.Fatalf("make dev-stop failed: %v", err)
	}

	// ── Output must confirm both services were stopped ─────────────────────
	if !strings.Contains(out, "Proxy stopped") {
		t.Errorf("expected 'Proxy stopped' in output:\n%s", out)
	}
	if !strings.Contains(out, "Mock BMC stopped") {
		t.Errorf("expected 'Mock BMC stopped' in output:\n%s", out)
	}
	if !strings.Contains(out, "Dev environment stopped") {
		t.Errorf("expected 'Dev environment stopped' in output:\n%s", out)
	}

	// ── PID files must be removed ─────────────────────────────────────────
	if _, statErr := os.Stat(proxyPID); !os.IsNotExist(statErr) {
		t.Errorf("proxy PID file %s still exists after dev-stop", proxyPID)
	}
	if _, statErr := os.Stat(mockPID); !os.IsNotExist(statErr) {
		t.Errorf("mock BMC PID file %s still exists after dev-stop", mockPID)
	}

	// ── Dev credentials file must be removed ──────────────────────────────
	if _, statErr := os.Stat(devCreds); !os.IsNotExist(statErr) {
		t.Errorf("dev credentials file %s still exists after dev-stop", devCreds)
	}

	// ── Previously recorded processes must no longer be alive ─────────────
	if proxyPIDVal > 0 && syscall.Kill(proxyPIDVal, 0) == nil {
		t.Errorf("proxy process (pid=%d) is still running after dev-stop", proxyPIDVal)
	}
	if mockPIDVal > 0 && syscall.Kill(mockPIDVal, 0) == nil {
		t.Errorf("mock BMC process (pid=%d) is still running after dev-stop", mockPIDVal)
	}

	// ── Network ports must no longer be accepting connections ─────────────
	t.Log("waiting for TCP ports to be released...")
	if !waitForPortClosed(proxyAddr, 5*time.Second) {
		t.Errorf("proxy port %s still accepting connections after dev-stop", proxyAddr)
	}
	if !waitForPortClosed(mockBMCAddr, 5*time.Second) {
		t.Errorf("mock BMC port %s still accepting connections after dev-stop", mockBMCAddr)
	}
}
