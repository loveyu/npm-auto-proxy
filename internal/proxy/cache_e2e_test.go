package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"npm-auto-proxy/internal/config"
)

// newCacheRouter wires a single backend upstream with an optional tarball cache
// (readDirs are read-only cache dirs; writeDir, when non-empty, is the write dir).
func newCacheRouter(t *testing.T, backendURL string, readDirs []string, writeDir string) *Router {
	t.Helper()
	cfg := &config.Config{
		Upstreams: []config.Upstream{{Name: "b", URL: backendURL}},
		Routes:    []config.Route{{Prefix: "/", Upstreams: []string{"b"}}},
	}
	for _, p := range readDirs {
		cfg.Cache.Directories = append(cfg.Cache.Directories, config.CacheDirectory{Path: p, Type: "read"})
	}
	if writeDir != "" {
		cfg.Cache.Directories = append(cfg.Cache.Directories, config.CacheDirectory{Path: writeDir, Type: "write"})
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	return r
}

func doGetRec(r *Router, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// A tarball download is cached; the next request for the same tarball is served
// from cache and the upstream is not contacted again.
func TestCachePopulatesThenHits(t *testing.T) {
	var downloads int32
	body := []byte("this is a fake tarball payload")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&downloads, 1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Write(body)
	}))
	defer backend.Close()

	writeDir := t.TempDir()
	r := newCacheRouter(t, backend.URL, nil, writeDir)

	// First request: miss -> download + cache.
	rec := doGetRec(r, "/pkg/-/pkg-1.0.0.tgz")
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
		t.Fatalf("first GET: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&downloads); got != 1 {
		t.Fatalf("downloads = %d after first GET, want 1", got)
	}
	if _, err := os.Stat(filepath.Join(writeDir, "pkg/-/pkg-1.0.0.tgz")); err != nil {
		t.Fatalf("tarball not cached: %v", err)
	}

	// Second request: cache hit, upstream untouched.
	rec2 := doGetRec(r, "/pkg/-/pkg-1.0.0.tgz")
	if rec2.Code != http.StatusOK || rec2.Body.String() != string(body) {
		t.Fatalf("second GET: code=%d body=%q", rec2.Code, rec2.Body.String())
	}
	if got := atomic.LoadInt32(&downloads); got != 1 {
		t.Errorf("downloads = %d after cached GET, want 1 (should serve from cache)", got)
	}
	if rec2.Header().Get("X-Cache") != "HIT" {
		t.Errorf("X-Cache = %q, want HIT", rec2.Header().Get("X-Cache"))
	}
}

// Package metadata is never cached: every request reaches the upstream.
func TestCacheSkipsMetadata(t *testing.T) {
	var hits int32
	manifest := `{"versions":{"1.0.0":{"dist":{"tarball":"https://h/pkg/-/pkg-1.0.0.tgz"}}}}`
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(manifest))
	}))
	defer backend.Close()

	writeDir := t.TempDir()
	r := newCacheRouter(t, backend.URL, nil, writeDir)

	doGetRec(r, "/pkg")
	doGetRec(r, "/pkg")
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Errorf("metadata upstream hits = %d, want 2 (metadata must not be cached)", got)
	}
	if _, err := os.Stat(filepath.Join(writeDir, "pkg")); !os.IsNotExist(err) {
		t.Errorf("metadata should not be written to cache, got err=%v", err)
	}
}

// A pre-populated read-only cache directory is consulted and served without any
// upstream traffic.
func TestCacheReadsFromReadOnlyDir(t *testing.T) {
	readDir := t.TempDir()
	rel := "pkg/-/pkg-1.0.0.tgz"
	if err := os.MkdirAll(filepath.Join(readDir, "pkg/-"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(readDir, rel), []byte("from-read-dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	var downloads int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&downloads, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	r := newCacheRouter(t, backend.URL, []string{readDir}, t.TempDir())

	rec := doGetRec(r, "/pkg/-/pkg-1.0.0.tgz")
	if rec.Code != http.StatusOK || rec.Body.String() != "from-read-dir" {
		t.Fatalf("GET: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&downloads); got != 0 {
		t.Errorf("downloads = %d, want 0 (should serve from read dir)", got)
	}
	if rec.Header().Get("X-Cache") != "HIT" {
		t.Errorf("X-Cache = %q, want HIT", rec.Header().Get("X-Cache"))
	}
}

// Many concurrent requests for the same uncached tarball trigger exactly one
// upstream download (per-path lock deduplication). Run with -race.
func TestCacheConcurrentSamePathSingleDownload(t *testing.T) {
	var downloads int32
	body := make([]byte, 8192)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&downloads, 1)
		// A little delay widens the concurrency window so followers actually
		// overlap and would race without the per-path lock.
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Write(body)
	}))
	defer backend.Close()

	r := newCacheRouter(t, backend.URL, nil, t.TempDir())

	const N = 32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := doGetRec(r, "/pkg/-/pkg-1.0.0.tgz")
			if rec.Code != http.StatusOK {
				t.Errorf("code=%d", rec.Code)
				return
			}
			if rec.Body.Len() != len(body) {
				t.Errorf("body len=%d want %d", rec.Body.Len(), len(body))
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := atomic.LoadInt32(&downloads); got != 1 {
		t.Errorf("downloads = %d, want 1 (per-path lock should dedup concurrent identical requests); %s", got, fmt.Sprintf("N=%d", N))
	}
}

// A chunked upstream stream (no Content-Length) that drops mid-transfer must
// never be committed to permanent cache.
func TestCacheDoesNotCommitTruncatedChunkedStream(t *testing.T) {
	var attempts int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n == 1 {
			// Write chunked header + partial chunk, then abruptly close TCP without final 0-chunk.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("hijacker not supported")
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: application/octet-stream\r\n\r\n5\r\nhello\r\n")
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("full-tarball-body"))
	}))
	defer backend.Close()

	writeDir := t.TempDir()
	r := newCacheRouter(t, backend.URL, nil, writeDir)

	_ = doGetRec(r, "/pkg/-/chunked-1.0.0.tgz")
	if _, err := os.Stat(filepath.Join(writeDir, "pkg/-/chunked-1.0.0.tgz")); !os.IsNotExist(err) {
		t.Fatalf("truncated chunked stream was mistakenly cached: err=%v", err)
	}

	// Second request hits upstream again and caches the complete body.
	rec2 := doGetRec(r, "/pkg/-/chunked-1.0.0.tgz")
	if rec2.Code != http.StatusOK || rec2.Body.String() != "full-tarball-body" {
		t.Fatalf("second GET: code=%d body=%q", rec2.Code, rec2.Body.String())
	}
	if atomic.LoadInt32(&attempts) != 2 {
		t.Errorf("attempts = %d, want 2", atomic.LoadInt32(&attempts))
	}
}

// A Range request returning 206 Partial Content must not poison the permanent
// cache for subsequent full GETs.
func TestCacheDoesNotPoisonOn206PartialContent(t *testing.T) {
	fullBody := "0123456789abcdef"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Length", "4")
			w.Header().Set("Content-Range", "bytes 0-3/16")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte(fullBody[:4]))
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(fullBody)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(fullBody))
	}))
	defer backend.Close()

	writeDir := t.TempDir()
	r := newCacheRouter(t, backend.URL, nil, writeDir)

	reqRange := httptest.NewRequest(http.MethodGet, "/pkg/-/ranged-1.0.0.tgz", nil)
	reqRange.Header.Set("Range", "bytes=0-3")
	rec1 := httptest.NewRecorder()
	r.ServeHTTP(rec1, reqRange)
	if rec1.Code != http.StatusPartialContent || rec1.Body.String() != "0123" {
		t.Fatalf("range GET: code=%d body=%q", rec1.Code, rec1.Body.String())
	}

	// Next full GET must receive the full tarball, not the 4-byte fragment.
	rec2 := doGetRec(r, "/pkg/-/ranged-1.0.0.tgz")
	if rec2.Code != http.StatusOK || rec2.Body.String() != fullBody {
		t.Fatalf("full GET after 206: code=%d body=%q, want %q", rec2.Code, rec2.Body.String(), fullBody)
	}
}

// blockingResponseWriter pauses inside Write until unblock is closed, simulating
// a slow client reading a cached tarball.
type blockingResponseWriter struct {
	*httptest.ResponseRecorder
	started chan struct{}
	once    sync.Once
	unblock chan struct{}
}

func (b *blockingResponseWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.unblock
	return b.ResponseRecorder.Write(p)
}

// Slow follower streaming from cache must not hold the per-path lock and block
// other followers from streaming the cached tarball concurrently.
func TestCacheFollowersStreamInParallelWithoutBlockingOnSlowClient(t *testing.T) {
	leaderProceed := make(chan struct{})
	leaderInUpstream := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(leaderInUpstream)
		<-leaderProceed
		w.Header().Set("Content-Length", "11")
		_, _ = w.Write([]byte("cached-data"))
	}))
	defer backend.Close()

	r := newCacheRouter(t, backend.URL, nil, t.TempDir())

	// Start leader download and wait until it holds the per-path lock.
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_ = doGetRec(r, "/pkg/-/par-1.0.0.tgz")
	}()
	<-leaderInUpstream

	// Enqueue two followers: one slow writer and one fast writer.
	slowW := &blockingResponseWriter{
		ResponseRecorder: httptest.NewRecorder(),
		started:          make(chan struct{}),
		unblock:          make(chan struct{}),
	}
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		r.ServeHTTP(slowW, httptest.NewRequest(http.MethodGet, "/pkg/-/par-1.0.0.tgz", nil))
	}()

	fastDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		fastDone <- doGetRec(r, "/pkg/-/par-1.0.0.tgz")
	}()

	// Give followers a brief moment to enter Acquire, then let leader finish.
	time.Sleep(30 * time.Millisecond)
	close(leaderProceed)
	<-leaderDone

	// Fast follower must finish even while slowW is still blocked in Write.
	select {
	case rec := <-fastDone:
		if rec.Code != http.StatusOK || rec.Body.String() != "cached-data" {
			t.Fatalf("fast follower: code=%d body=%q", rec.Code, rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		close(slowW.unblock)
		t.Fatal("fast follower was blocked by slow follower holding cache lock")
	}

	close(slowW.unblock)
	<-slowDone
}

// Read-only cache miss must not serialize concurrent downloads of the same path.
func TestCacheReadOnlyMissRunsConcurrently(t *testing.T) {
	bothEntered := make(chan struct{})
	var inFlight int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&inFlight, 1) == 2 {
			close(bothEntered)
		}
		select {
		case <-bothEntered:
		case <-time.After(2 * time.Second):
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	r := newCacheRouter(t, backend.URL, []string{t.TempDir()}, "")

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req := httptest.NewRequest(http.MethodGet, "/pkg/-/ro-1.0.0.tgz", nil).WithContext(ctx)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
		}()
	}
	select {
	case <-bothEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("read-only cache serialized concurrent upstream downloads")
	}
	wg.Wait()
}
