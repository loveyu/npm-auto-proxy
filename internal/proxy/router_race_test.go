package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"npm-auto-proxy/internal/config"
)

func strat(first, grace string, retries int) config.StrategyConfig {
	return config.StrategyConfig{
		Head:     config.HeadConfig{FirstTimeout: first, Grace: grace, Retries: retries},
		Download: config.DownloadConfig{Timeout: "0s"},
	}
}

// backend returns headStatus for HEAD and getStatus+body for other methods.
func backend(headStatus, getStatus int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(headStatus)
			return
		}
		if getStatus != 0 {
			w.WriteHeader(getStatus)
		}
		if body != "" {
			_, _ = w.Write([]byte(body))
		}
	}))
}

func doGet(t *testing.T, r *Router, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// twoUpstreamRouter wires srvA as the most-preferred candidate (lower priority
// number) and srvB as the fallback.
func twoUpstreamRouter(srvA, srvB *httptest.Server, prioA, prioB int, s config.StrategyConfig) (*Router, error) {
	cfg := &config.Config{
		Strategy: s,
		Upstreams: []config.Upstream{
			{Name: "a", URL: srvA.URL, Priority: prioA},
			{Name: "b", URL: srvB.URL, Priority: prioB},
		},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"a", "b"}, StripPrefix: false}},
	}
	return NewRouter(cfg)
}

// The most-preferred upstream being unhealthy must skip to the next healthy one.
func TestRaceSkipsUnhealthy(t *testing.T) {
	srvA := backend(http.StatusNotFound, http.StatusOK, "A") // HEAD 404 (unhealthy)
	defer srvA.Close()
	srvB := backend(http.StatusOK, http.StatusOK, "B") // HEAD 200 (healthy)
	defer srvB.Close()

	r, err := twoUpstreamRouter(srvA, srvB, 1, 2, strat("200ms", "50ms", 0))
	if err != nil {
		t.Fatal(err)
	}
	code, body := doGet(t, r, "/pkg")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if body != "B" {
		t.Errorf("body = %q, want %q (unhealthy A must be skipped)", body, "B")
	}
}

// A download failure (>=400) from the most-preferred healthy upstream falls
// back to the next.
func TestDownloadFallback(t *testing.T) {
	srvA := backend(http.StatusOK, http.StatusInternalServerError, "") // healthy HEAD, 500 GET
	defer srvA.Close()
	srvB := backend(http.StatusOK, http.StatusOK, "B")
	defer srvB.Close()

	r, err := twoUpstreamRouter(srvA, srvB, 1, 2, strat("200ms", "50ms", 0))
	if err != nil {
		t.Fatal(err)
	}
	code, body := doGet(t, r, "/pkg")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if body != "B" {
		t.Errorf("body = %q, want %q (should fall back from failing A)", body, "B")
	}
}

// When all HEAD probes are unhealthy, the race exhausts retries and the request
// degrades to downloading from candidates by priority (most preferred first).
func TestHeadAllUnhealthyDegradesByPriority(t *testing.T) {
	srvA := backend(http.StatusNotFound, http.StatusOK, "A") // HEAD 404
	defer srvA.Close()
	srvB := backend(http.StatusNotFound, http.StatusOK, "B") // HEAD 404
	defer srvB.Close()

	r, err := twoUpstreamRouter(srvA, srvB, 1, 2, strat("40ms", "20ms", 1))
	if err != nil {
		t.Fatal(err)
	}
	code, body := doGet(t, r, "/pkg")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if body != "A" {
		t.Errorf("body = %q, want %q (degraded download should pick most-preferred)", body, "A")
	}
}

// With multiple healthy upstreams, the most-preferred one is downloaded.
func TestRacePicksMostPreferredHealthy(t *testing.T) {
	srvA := backend(http.StatusOK, http.StatusOK, "A")
	defer srvA.Close()
	srvB := backend(http.StatusOK, http.StatusOK, "B")
	defer srvB.Close()

	r, err := twoUpstreamRouter(srvA, srvB, 1, 2, strat("200ms", "50ms", 0))
	if err != nil {
		t.Fatal(err)
	}
	code, body := doGet(t, r, "/pkg")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if body != "A" {
		t.Errorf("body = %q, want %q (most-preferred healthy upstream)", body, "A")
	}
}

// Unanimous definitive 404 responses must not trigger headRetries amplification.
func TestHeadUnanimous404DoesNotRetry(t *testing.T) {
	var headHitsA, headHitsB int32
	mk404 := func(counter *int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				atomic.AddInt32(counter, 1)
			}
			w.WriteHeader(http.StatusNotFound)
		}))
	}
	srvA := mk404(&headHitsA)
	defer srvA.Close()
	srvB := mk404(&headHitsB)
	defer srvB.Close()

	r, err := twoUpstreamRouter(srvA, srvB, 1, 2, strat("200ms", "50ms", 2))
	if err != nil {
		t.Fatal(err)
	}
	code, _ := doGet(t, r, "/-/npm/v1/attestations/pkg@1.0.0")
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", code)
	}
	if a, b := atomic.LoadInt32(&headHitsA), atomic.LoadInt32(&headHitsB); a != 1 || b != 1 {
		t.Errorf("HEAD hits = (%d, %d), want (1, 1) with zero retries on definitive 404", a, b)
	}
}

// When all HEAD probes time out on the first round, headRetries still re-runs
// the race and succeeds on the next round.
func TestHeadTimeoutRetriesAndSucceeds(t *testing.T) {
	var round int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			if atomic.AddInt32(&round, 1) == 1 {
				select {
				case <-time.After(500 * time.Millisecond):
				case <-r.Context().Done():
				}
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("recovered"))
	}))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer srvB.Close()

	r, err := twoUpstreamRouter(srvA, srvB, 1, 2, strat("60ms", "20ms", 1))
	if err != nil {
		t.Fatal(err)
	}
	code, body := doGet(t, r, "/pkg")
	if code != http.StatusOK || body != "recovered" {
		t.Fatalf("got (%d, %q), want (200, recovered)", code, body)
	}
}

// Canceling the client context mid-race must stop immediately without running
// remaining retries or fallback downloads.
func TestHeadRaceStopsOnClientCancel(t *testing.T) {
	var getHits int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			atomic.AddInt32(&getHits, 1)
		}
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()

	r, err := twoUpstreamRouter(slow, slow, 1, 2, strat("1s", "200ms", 2))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	req := httptest.NewRequest(http.MethodGet, "/pkg", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if time.Since(start) > 500*time.Millisecond {
		t.Errorf("canceled request did not abort promptly: %v", time.Since(start))
	}
	if atomic.LoadInt32(&getHits) != 0 {
		t.Errorf("expected 0 GET fallback hits after cancel, got %d", atomic.LoadInt32(&getHits))
	}
}
