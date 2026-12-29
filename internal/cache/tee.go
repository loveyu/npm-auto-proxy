package cache

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// teeResponseWriter forwards response bytes to the real client while teeing them
// into a staging file. The staging file is created lazily on the first Write and
// promoted to its final cache location only by finalize(true) once the full body
// has streamed successfully. This keeps Upstream.Forward's "false => zero bytes
// written" contract intact: if the caller returns false without writing, nothing
// is staged and finalize(false) is a cheap no-op.
type teeResponseWriter struct {
	http.ResponseWriter // real client writer; Header delegates here
	c                   *Cache
	rel                 string // cache-relative target path
	f                   *os.File
	tmp                 string // staging path under c.tmpDir
	status              int    // HTTP status passed to WriteHeader (0 => 200)
	written             int64
	writeErr            error
	teeFailed           bool // stop staging after a disk write error
}

func (t *teeResponseWriter) WriteHeader(code int) {
	if t.status == 0 {
		t.status = code
	}
	t.ResponseWriter.WriteHeader(code)
}

func (t *teeResponseWriter) Write(p []byte) (int, error) {
	n, err := t.ResponseWriter.Write(p)
	if n > 0 {
		t.written += int64(n)
		// Tee the bytes that actually went to the client into the staging file,
		// skipping non-200, encoded, or JSON responses so they never touch disk.
		if err == nil && !t.teeFailed && t.cacheableResponse() {
			if t.f == nil {
				if err := t.createStaging(); err != nil {
					t.teeFailed = true // cannot stage; keep serving the client
				}
			}
			if t.f != nil {
				if _, werr := t.f.Write(p[:n]); werr != nil {
					t.teeFailed = true
					// Close before removing so Windows does not reject deletion of an open handle.
					_ = t.f.Close()
					t.f = nil
					t.abort()
					// Serving continues; we just won't cache this response.
				}
			}
		}
	}
	if err != nil {
		t.writeErr = err // client disconnect / write error -> do not commit a partial file
	}
	return n, err
}

// Flush transparently supports http.Flusher if the underlying writer does.
func (t *teeResponseWriter) Flush() {
	if fl, ok := t.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

// createStaging opens a fresh temp file in the write directory's .tmp area.
func (t *teeResponseWriter) createStaging() error {
	f, err := os.CreateTemp(t.c.tmpDir, "cap-*")
	if err != nil {
		return err
	}
	t.f = f
	t.tmp = f.Name()
	return nil
}

// finalize commits the staged bytes on success or discards them on failure. It
// is a no-op when nothing was staged.
func (t *teeResponseWriter) finalize(ok bool) {
	if t.f == nil {
		t.abort()
		return // nothing was written/staged
	}
	closeErr := t.f.Close()
	t.f = nil
	if !ok || closeErr != nil || t.writeErr != nil || t.teeFailed || t.written == 0 || !t.cacheableResponse() || t.truncated() {
		t.abort()
		return
	}
	final, safe := joinUnderRoot(t.c.writeDir, t.rel)
	if !safe {
		t.abort()
		return
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		log.Printf("cache store %s: mkdir: %v", t.rel, err)
		t.abort()
		return
	}
	if err := os.Rename(t.tmp, final); err != nil {
		log.Printf("cache store %s: rename: %v", t.rel, err)
		t.abort()
		return
	}
	t.tmp = ""
	t.c.debugf("cache STORE %s (%d bytes)", t.rel, t.written)
}

// cacheableResponse reports whether the response status and headers represent a
// full, unencoded binary tarball eligible for permanent caching. It rejects
// non-200 responses (such as 206 Partial Content), transport-encoded bodies
// (Content-Encoding), and JSON metadata (e.g. a package legitimately named
// "foo.zip").
func (t *teeResponseWriter) cacheableResponse() bool {
	status := t.status
	if status == 0 {
		status = http.StatusOK
	}
	if status != http.StatusOK {
		return false
	}
	if t.ResponseWriter.Header().Get("Content-Encoding") != "" {
		return false
	}
	ct := strings.ToLower(t.ResponseWriter.Header().Get("Content-Type"))
	if strings.Contains(ct, "json") {
		return false
	}
	return true
}

// truncated reports whether fewer bytes than declared were received. The upstream
// Content-Length header (copied into the response before WriteHeader) is the
// declared length; if it is absent (chunked transfer) the length is unknown and
// truncation cannot be detected, so this returns false. This guards against
// caching a tarball whose upstream stream was cut mid-download — Forward still
// returns true in that case because the status was already committed.
func (t *teeResponseWriter) truncated() bool {
	vals := t.ResponseWriter.Header().Values("Content-Length")
	if len(vals) == 0 {
		return false
	}
	if len(vals) > 1 {
		return true // ambiguous multi-valued Content-Length: refuse to cache
	}
	cl := strings.TrimSpace(vals[0])
	if cl == "" {
		return false
	}
	want, err := strconv.ParseInt(cl, 10, 64)
	if err != nil || want < 0 {
		return true // malformed Content-Length: fail closed
	}
	return t.written != want
}

// abort removes the staging file (ignore error; best-effort cleanup).
func (t *teeResponseWriter) abort() {
	if t.tmp != "" {
		os.Remove(t.tmp)
		t.tmp = ""
	}
}
