package httpserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	"npm-auto-proxy/internal/config"
	"npm-auto-proxy/internal/proxy"
)

// TestStartShutdownNoRace verifies that invoking Start and Shutdown concurrently
// from separate goroutines does not race on the underlying http.Server pointer.
func TestStartShutdownNoRace(t *testing.T) {
	cfg := &config.Config{
		HTTP:      config.HTTPConfig{Addr: "127.0.0.1:0"},
		Upstreams: []config.Upstream{{Name: "a", URL: "http://127.0.0.1:1"}},
		Routes:    []config.Route{{Prefix: "/", Upstreams: []string{"a"}}},
	}
	r, err := proxy.NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	srv := New(cfg, r)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Start()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil && err != http.ErrServerClosed {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Start: %v", err)
	}
}
