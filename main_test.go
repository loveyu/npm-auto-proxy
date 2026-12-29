package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"npm-auto-proxy/internal/config"
)

// TestCheckUpstreamsDoesNotTouchCacheTmp ensures the read-only check command
// never initializes the cache or removes in-flight .tmp staging files belonging
// to a concurrently running start process, and checks all configured upstreams.
func TestCheckUpstreamsDoesNotTouchCacheTmp(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failSrv.Close()

	cacheDir := t.TempDir()
	tmpDir := filepath.Join(cacheDir, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	activeTmp := filepath.Join(tmpDir, "cap-inflight")
	if err := os.WriteFile(activeTmp, []byte("in-flight"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Cache: config.CacheConfig{
			Directories: []config.CacheDirectory{{Path: cacheDir, Type: "write"}},
		},
		Upstreams: []config.Upstream{
			{Name: "a", URL: okSrv.URL},
			// Not referenced by any route; checkUpstreams must still probe it.
			{Name: "b", URL: failSrv.URL},
		},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"a"}}},
	}

	failed, err := checkUpstreams(cfg, 2*time.Second)
	if err != nil {
		t.Fatalf("checkUpstreams: %v", err)
	}
	if failed != 1 {
		t.Fatalf("failed = %d, want 1", failed)
	}
	if _, err := os.Stat(activeTmp); err != nil {
		t.Fatalf("in-flight staging file was deleted by check: %v", err)
	}
}

func TestDownloadConfigAtomicAndValidated(t *testing.T) {
	validYAML := "upstreams:\n  - name: a\n    url: https://example.com\nroutes:\n  - prefix: /\n    upstream: a\n"
	invalidYAML := "<html>login page</html>"

	mode := "valid"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode {
		case "valid":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(validYAML))
		case "invalid":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(invalidYAML))
		case "oversized":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(make([]byte, maxConfigBytes+16))
		case "error":
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")

	// Valid download saves atomically with 0600 permissions.
	n, err := downloadConfig(srv.URL+"/cfg?token=secret", cfgPath)
	if err != nil {
		t.Fatalf("downloadConfig valid: %v", err)
	}
	if n != len(validYAML) {
		t.Errorf("bytes = %d, want %d", n, len(validYAML))
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("mode = %o, want 0600", fi.Mode().Perm())
		}
	}

	// Invalid YAML must fail without overwriting the existing good config.
	mode = "invalid"
	if _, err := downloadConfig(srv.URL+"/cfg", cfgPath); err == nil {
		t.Fatal("expected validation error for HTML body")
	}
	got, _ := os.ReadFile(cfgPath)
	if string(got) != validYAML {
		t.Errorf("existing config was overwritten on invalid download")
	}

	// Oversized response must be rejected without touching existing config.
	mode = "oversized"
	if _, err := downloadConfig(srv.URL+"/cfg", cfgPath); err == nil {
		t.Fatal("expected size limit error")
	}

	// Error message must not leak URL credentials or query token.
	mode = "error"
	_, err = downloadConfig(strings.Replace(srv.URL, "http://", "http://alice:supersecret@", 1)+"/cfg?token=topsecret", cfgPath)
	if err == nil {
		t.Fatal("expected HTTP error")
	}
	if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "topsecret") {
		t.Errorf("error leaked credentials/token: %v", err)
	}
}

func TestLoadEnvBOMQuotesAndExplicitEmpty(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	content := "\uFEFF" +
		"# comment\n" +
		"TEST_NAP_A = \"quoted value\"\n" +
		"TEST_NAP_B='single'\n" +
		"TEST_NAP_EMPTY=should-not-override\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TEST_NAP_EMPTY", "")
	// Ensure A and B are unset before loadEnv, and cleaned up after test.
	os.Unsetenv("TEST_NAP_A")
	os.Unsetenv("TEST_NAP_B")
	t.Cleanup(func() {
		os.Unsetenv("TEST_NAP_A")
		os.Unsetenv("TEST_NAP_B")
	})

	loadEnv(envPath)

	if got := os.Getenv("TEST_NAP_A"); got != "quoted value" {
		t.Errorf("TEST_NAP_A = %q, want %q", got, "quoted value")
	}
	if got := os.Getenv("TEST_NAP_B"); got != "single" {
		t.Errorf("TEST_NAP_B = %q, want %q", got, "single")
	}
	if got := os.Getenv("TEST_NAP_EMPTY"); got != "" {
		t.Errorf("TEST_NAP_EMPTY = %q, want empty (explicit env var must not be overwritten)", got)
	}
}
