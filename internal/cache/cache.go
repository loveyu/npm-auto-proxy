// Package cache implements an optional on-disk cache for downloaded tarballs.
//
// Only compressed package artifacts (tarballs: .tgz/.tar.gz/.zip/...) are cached;
// package metadata is never cached. The cache is keyed by request path and is
// permanent (no TTL, eviction, or size limit). Reads consult every configured
// directory in order; writes go to the single write directory.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"net/http"
	"os"
	stdpath "path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// tarballSuffixes are the response path suffixes eligible for caching. A path
// matching any of these is treated as a downloadable compressed artifact; the
// package-metadata path shapes never carry these suffixes, so metadata is
// excluded by construction.
var tarballSuffixes = []string{
	".tgz", ".tar.gz", ".tar", ".gz", ".zip",
	".tar.bz2", ".tar.xz", ".bz2", ".xz",
}

// Cache is the runtime tarball cache. readDirs are searched in order on every
// lookup; writeDir (possibly "") is the only directory new tarballs are stored
// to. A write directory is also implicitly a read directory (it must appear in
// readDirs when configured).
type Cache struct {
	readDirs []string
	writeDir string
	tmpDir   string // writeDir + "/.tmp"; "" when there is no write dir
	debug    bool

	fmu     sync.Mutex              // guards flights
	flights map[string]*flightEntry // per-path download-serialization state
}

// flightEntry is the per-cache-key dedup state: a 1-slot semaphore serializing
// concurrent downloads of the same path (while allowing waiters to cancel on
// context expiry), plus a reference count so the entry is removed from the
// flights map once the last interested goroutine releases it.
type flightEntry struct {
	sem  chan struct{}
	refs int
}

// Hit holds an opened cached tarball file ready to stream to the client.
// Separating open from streaming lets callers release the per-path lock before
// copying bytes over the network so concurrent followers stream in parallel.
type Hit struct {
	file  *os.File
	size  int64
	path  string
	debug bool
}

// Serve streams the cached file to w and closes the file handle.
func (h *Hit) Serve(w http.ResponseWriter, req *http.Request) {
	defer h.file.Close()
	if h.debug {
		log.Printf("[debug] cache HIT %s -> %s", req.URL.Path, h.path)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(h.size, 10))
	w.Header().Set("X-Cache", "HIT")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, h.file); err != nil {
		// Headers are already committed; the client gets a truncated body.
		// Nothing else to do but log.
		log.Printf("cache serve %s: write interrupted: %v", req.URL.Path, err)
	}
}

// New builds a cache. readDirs are the directories consulted for reads (in
// order); writeDir is the single directory tarballs are written to ("" disables
// writing). The write directory and its .tmp staging area are created if
// missing; stale staging files from a previous crashed run are removed. Missing
// read directories are tolerated (skipped at lookup time).
func New(readDirs []string, writeDir string, debug bool) (*Cache, error) {
	c := &Cache{
		readDirs: readDirs,
		writeDir: writeDir,
		debug:    debug,
	}
	if writeDir != "" {
		if err := os.MkdirAll(writeDir, 0o755); err != nil {
			return nil, err
		}
		c.tmpDir = filepath.Join(writeDir, ".tmp")
		if err := os.MkdirAll(c.tmpDir, 0o755); err != nil {
			return nil, err
		}
		c.cleanupStaleTmp()
	}
	return c, nil
}

// cleanupStaleTmp removes any files left in the staging directory by a previous
// process that died mid-download. They are never served (reads use request paths,
// not the random staging names) but would otherwise accumulate.
func (c *Cache) cleanupStaleTmp() {
	entries, err := os.ReadDir(c.tmpDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		_ = os.Remove(filepath.Join(c.tmpDir, e.Name()))
	}
}

// OpenHit looks up the requested tarball across all read directories and, on a
// hit, returns an opened Hit ready to stream. The caller must invoke Hit.Serve
// (or close it via Serve). Returns (nil, false) on miss or ineligible requests.
func (c *Cache) OpenHit(req *http.Request) (*Hit, bool) {
	if c == nil {
		return nil, false
	}
	rel, ok := c.key(req)
	if !ok {
		return nil, false
	}
	for _, dir := range c.readDirs {
		full, ok := joinUnderRoot(dir, rel)
		if !ok {
			continue
		}
		f, err := os.Open(full)
		if err != nil {
			continue
		}
		fi, err := f.Stat()
		if err != nil || fi.IsDir() || fi.Size() == 0 {
			_ = f.Close()
			continue
		}
		return &Hit{file: f, size: fi.Size(), path: full, debug: c.debug}, true
	}
	c.debugf("cache miss %s", req.URL.Path)
	return nil, false
}

// ServeHit serves the requested tarball from cache if it is present in any read
// directory. It returns true when a response was written (cache hit, fully
// bypassing upstream) and false when nothing was found (caller proceeds to
// upstream). Only GET requests for tarball-shaped paths are considered.
func (c *Cache) ServeHit(w http.ResponseWriter, req *http.Request) bool {
	hit, ok := c.OpenHit(req)
	if !ok {
		return false
	}
	hit.Serve(w, req)
	return true
}

// Acquire waits for exclusive download ownership of a cacheable request path so
// at most one upstream fetch runs at a time per path. It returns (nil, true)
// when caching/writing is disabled or the request is not cacheable (proceed
// without locking), (release, true) once ownership is acquired (caller MUST call
// release exactly once), or (nil, false) if ctx was canceled while waiting.
func (c *Cache) Acquire(ctx context.Context, req *http.Request) (func(), bool) {
	if c == nil || c.writeDir == "" {
		return nil, true
	}
	key, ok := c.key(req)
	if !ok {
		return nil, true
	}
	if ctx.Err() != nil {
		return nil, false
	}
	c.fmu.Lock()
	if c.flights == nil {
		c.flights = make(map[string]*flightEntry)
	}
	e, ok := c.flights[key]
	if !ok {
		e = &flightEntry{sem: make(chan struct{}, 1)}
		c.flights[key] = e
	}
	e.refs++
	c.fmu.Unlock()

	select {
	case e.sem <- struct{}{}:
		return func() {
			<-e.sem
			c.releaseFlight(key, e)
		}, true
	case <-ctx.Done():
		c.releaseFlight(key, e)
		return nil, false
	}
}

func (c *Cache) releaseFlight(key string, e *flightEntry) {
	c.fmu.Lock()
	e.refs--
	if e.refs == 0 && c.flights[key] == e {
		delete(c.flights, key)
	}
	c.fmu.Unlock()
}

// Capture wraps w so that bytes written for a tarball download are teed into a
// staging file and committed to the cache once the download fully succeeds. It
// returns the writer to forward to and a finalize closure; calling finalize(true)
// commits the captured bytes, finalize(false) discards them. When caching is
// disabled, the path is not a cachable tarball, or there is no write directory,
// it returns the original w and a nil closure (zero overhead).
//
// The wrapper preserves Upstream.Forward's "false => zero bytes written"
// contract: if the caller never writes, nothing is staged, and finalize(false)
// is a no-op.
func (c *Cache) Capture(w http.ResponseWriter, req *http.Request) (http.ResponseWriter, func(ok bool)) {
	if c == nil || c.writeDir == "" {
		return w, nil
	}
	rel, ok := c.key(req)
	if !ok {
		return w, nil
	}
	tw := &teeResponseWriter{ResponseWriter: w, c: c, rel: rel}
	return tw, tw.finalize
}

// key derives the cache-relative path for a request and reports whether the
// request is eligible for caching (GET + tarball-shaped path + no path
// traversal). The relative path mirrors the request path (with a query hash
// appended when a query string is present, so query-signed tarballs do not
// collide).
func (c *Cache) key(req *http.Request) (string, bool) {
	if req.Method != http.MethodGet {
		return "", false
	}
	if !isCachablePath(req.URL.Path) {
		return "", false
	}
	return cacheRelPath(req.URL.Path, req.URL.RawQuery)
}

// isCachablePath reports whether path ends with a known compressed-artifact
// suffix.
func isCachablePath(path string) bool {
	low := strings.ToLower(path)
	for _, suf := range tarballSuffixes {
		if strings.HasSuffix(low, suf) {
			return true
		}
	}
	return false
}

// cacheRelPath converts a request path (plus optional query) into a normalized
// slash-separated path safe to join under a cache directory root. It rejects
// backslashes (Windows traversal), NUL bytes, any ".." segment, and the internal
// ".tmp" staging prefix, and normalizes redundant slashes and "." segments so
// equivalent paths share the same cache file and per-path dedup key.
func cacheRelPath(urlPath, rawQuery string) (string, bool) {
	if strings.ContainsAny(urlPath, "\\\x00") {
		return "", false
	}
	p := urlPath
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", false
		}
	}
	p = strings.TrimPrefix(stdpath.Clean(p), "/")
	if p == "" || p == "." || p == ".tmp" || strings.HasPrefix(p, ".tmp/") {
		return "", false
	}
	if rawQuery != "" {
		sum := sha256.Sum256([]byte(rawQuery))
		p = p + "_" + hex.EncodeToString(sum[:8])
	}
	return p, true
}

// joinUnderRoot joins a normalized relative key onto root and verifies the
// resulting path stays strictly inside root across all platforms.
func joinUnderRoot(root, rel string) (string, bool) {
	full := filepath.Join(root, filepath.FromSlash(rel))
	check, err := filepath.Rel(root, full)
	if err != nil || check == "." || check == ".." ||
		strings.HasPrefix(check, ".."+string(os.PathSeparator)) ||
		filepath.IsAbs(check) {
		return "", false
	}
	return full, true
}

func (c *Cache) debugf(format string, args ...any) {
	if c.debug {
		log.Printf("[debug] "+format, args...)
	}
}
