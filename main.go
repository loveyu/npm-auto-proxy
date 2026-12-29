package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"npm-auto-proxy/internal/config"
	"npm-auto-proxy/internal/httpserver"
	"npm-auto-proxy/internal/proxy"
)

const (
	maxConfigBytes        = 4 << 20 // 4 MiB safety limit for download-config
	downloadConfigTimeout = 30 * time.Second
)

var version = "dev"

func main() {
	loadEnv(".env")

	if len(os.Args) < 2 {
		os.Args = append(os.Args, "start")
	}

	switch os.Args[1] {
	case "start":
		runStart()
	case "check":
		runCheck()
	case "help", "--help":
		runHelp()
	case "download-config":
		runDownloadConfig()
	case "version", "--version", "-v":
		fmt.Println("npm-auto-proxy", version)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\nUse 'help' for usage.\n", os.Args[1])
		os.Exit(1)
	}
}

func runStart() {
	cfgPath := config.ConfigPath()
	debug := config.IsDebug()

	log.Printf("npm-auto-proxy %s starting...", version)
	log.Printf("config: %s", cfgPath)
	if debug {
		log.Printf("debug logging enabled (per-request logs on)")
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	router, err := proxy.NewRouter(cfg)
	if err != nil {
		log.Fatalf("build router: %v", err)
	}

	srv := httpserver.New(cfg, router)
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start()
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(quit)

	select {
	case err := <-errCh:
		if err != nil {
			log.Fatalf("http server: %v", err)
		}
	case <-quit:
		log.Println("shutting down...")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("shutdown: %v", err)
		}
		if err := <-errCh; err != nil {
			log.Printf("http server: %v", err)
		}
	}
}

func runCheck() {
	cfgPath := config.ConfigPath()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	failed, err := checkUpstreams(cfg, 10*time.Second)
	if err != nil {
		log.Fatalf("check upstreams: %v", err)
	}
	if failed > 0 {
		os.Exit(1)
	}
}

// checkUpstreams probes every configured upstream without initializing the
// router or disk cache, so running "check" alongside a live "start" process
// performs no disk writes and never deletes in-flight cache staging files.
func checkUpstreams(cfg *config.Config, timeout time.Duration) (int, error) {
	upstreams := make([]*proxy.Upstream, 0, len(cfg.Upstreams))
	for i := range cfg.Upstreams {
		u, err := proxy.NewUpstream(&cfg.Upstreams[i], cfg.DownloadTimeoutDur(), cfg.ResponseHeaderTimeoutDur(), false, "")
		if err != nil {
			return 0, fmt.Errorf("upstream %q: %w", cfg.Upstreams[i].Name, err)
		}
		upstreams = append(upstreams, u)
	}
	sort.Slice(upstreams, func(i, j int) bool { return upstreams[i].Name() < upstreams[j].Name() })

	var failed int
	for _, u := range upstreams {
		safeBase := u.BaseURL().Redacted()
		if err := u.Check(timeout); err != nil {
			log.Printf("[FAIL] upstream %q (%s): %v", u.Name(), safeBase, err)
			failed++
			continue
		}
		log.Printf("[ OK ] upstream %q (%s)", u.Name(), safeBase)
	}
	return failed, nil
}

func runHelp() {
	fmt.Print(`npm-auto-proxy - High-concurrency HTTP path-forwarding proxy for npm registries

Usage:
  npm-auto-proxy [command]

Commands:
  start            Start the proxy service (default)
  check            Check connectivity to each configured upstream (exit 0 on success, 1 on failure)
  help             Show this help message
  download-config  Download remote config from REMOTE_CONFIG_URL
  version          Show version

Environment Variables:
  DEBUG             Enable debug logging
  REMOTE_CONFIG_URL URL for downloading config (used by download-config)
  CONFIG_PATH       Config file path (default: config.yaml)

Routing:
  Incoming paths are matched against route prefixes (longest-prefix first) and
  forwarded to the matching upstream's registry URL. Each upstream may optionally
  route through an HTTP or SOCKS5 proxy.

Cache:
  Optionally cache downloaded tarballs (.tgz/.tar.gz/.zip/...) to disk via the
  cache.directories config (metadata is never cached). Hits are served directly,
  bypassing upstream; concurrent identical requests are de-duplicated per path.

`)
}

func runDownloadConfig() {
	rawURL := config.RemoteConfigURL()
	if rawURL == "" {
		log.Fatal("REMOTE_CONFIG_URL is not set")
	}

	cfgPath := config.ConfigPath()
	safeURL := sanitizeURL(rawURL)
	log.Printf("downloading config from %s to %s", safeURL, cfgPath)

	n, err := downloadConfig(rawURL, cfgPath)
	if err != nil {
		log.Fatalf("download config: %v", err)
	}

	log.Printf("config saved to %s (%d bytes)", cfgPath, n)
}

func downloadConfig(rawURL, cfgPath string) (int, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return 0, fmt.Errorf("invalid REMOTE_CONFIG_URL (must be http/https)")
	}

	client := &http.Client{Timeout: downloadConfigTimeout}
	resp, err := client.Get(rawURL)
	if err != nil {
		return 0, sanitizeURLError(err, sanitizeURL(rawURL))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d from %s", resp.StatusCode, sanitizeURL(rawURL))
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxConfigBytes+1))
	if err != nil {
		return 0, fmt.Errorf("read config: %w", err)
	}
	if len(data) > maxConfigBytes {
		return 0, fmt.Errorf("remote config exceeds %d byte limit", maxConfigBytes)
	}

	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("create temp config: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("close temp config: %w", err)
	}

	// Validate the downloaded YAML before replacing the active config file.
	if _, err := config.Load(tmpPath); err != nil {
		return 0, fmt.Errorf("validate downloaded config: %w", err)
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		return 0, fmt.Errorf("replace config: %w", err)
	}
	cleanup = false
	return len(data), nil
}

// sanitizeURL strips userinfo and query parameters so credentials/tokens do not
// leak into logs or error messages.
func sanitizeURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func sanitizeURLError(err error, safeURL string) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s %s: %w", ue.Op, safeURL, ue.Err)
	}
	return err
}

// loadEnv reads KEY=VALUE pairs from a .env file. Existing env vars (including
// explicitly empty ones) are not overwritten. Lines starting with # and empty
// lines are skipped; UTF-8 BOM and matching surrounding quotes are stripped.
func loadEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return // .env file is optional
	}
	defer f.Close()

	s := bufio.NewScanner(f)
	firstLine := true
	for s.Scan() {
		text := s.Text()
		if firstLine {
			text = strings.TrimPrefix(text, "\uFEFF")
			firstLine = false
		}
		line := strings.TrimSpace(text)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') ||
			(value[0] == '\'' && value[len(value)-1] == '\'')) {
			value = value[1 : len(value)-1]
		}
		os.Setenv(key, value)
	}
	if err := s.Err(); err != nil {
		log.Printf("load %s: %v", path, err)
	}
}
