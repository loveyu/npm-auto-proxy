package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"npm-auto-proxy/internal/config"
)

func TestJoinPath(t *testing.T) {
	cases := []struct {
		base, rest, want string
	}{
		{"", "/lodash", "/lodash"},
		{"/", "/lodash", "/lodash"},
		{"/v1", "/lodash", "/v1/lodash"},
		{"/v1/", "/lodash", "/v1/lodash"},
		{"/v1", "lodash", "/v1/lodash"},
		{"/v1", "/", "/v1"},
		{"", "/", "/"},
	}
	for _, c := range cases {
		if got := joinPath(c.base, c.rest); got != c.want {
			t.Errorf("joinPath(%q,%q) = %q, want %q", c.base, c.rest, got, c.want)
		}
	}
}

func TestSingleCandidateForwardAndStripPrefix(t *testing.T) {
	var seen []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{{Name: "b", URL: backend.URL}},
		// Routes already longest-prefix-first.
		Routes: []config.Route{
			{Prefix: "/npmjs/", Upstreams: []string{"b"}, StripPrefix: true},
			{Prefix: "/", Upstreams: []string{"b"}, StripPrefix: false},
		},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/npmjs/lodash", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(seen) != 1 || seen[0] != "/lodash" {
		t.Errorf("backend path = %v, want [/lodash]", seen)
	}

	seen = nil
	req = httptest.NewRequest(http.MethodGet, "/express", nil)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if len(seen) != 1 || seen[0] != "/express" {
		t.Errorf("backend path = %v, want [/express]", seen)
	}
}

func TestNewRouterBadProxyScheme(t *testing.T) {
	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name:  "b",
			URL:   "https://example.com",
			Proxy: config.ProxyConfig{Enabled: true, URL: "ftp://host:21"},
		}},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"b"}}},
	}
	if _, err := NewRouter(cfg); err == nil {
		t.Fatal("expected error for unsupported proxy scheme, got nil")
	}
}

// TestGetRelaysDefinitive4xxWhenAllUpstreamsFail covers the npm attestations
// case: a package version with no provenance gets a unanimous 404 from every
// upstream. That is a definitive answer the client must see as 404, not a
// gateway 502 (which npm/pnpm treat as a hard install error).
func TestGetRelaysDefinitive4xxWhenAllUpstreamsFail(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"File not found"}`))
	}))
	defer backend.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{
			{Name: "a", URL: backend.URL, Priority: 1},
			{Name: "b", URL: backend.URL, Priority: 2},
		},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"a", "b"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/-/npm/v1/attestations/@scope/pkg@1.0.0", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want relayed 404; body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "File not found") {
		t.Errorf("body = %q, want the relayed upstream body", rec.Body.String())
	}
}

// TestGetReturns502OnlyForTransportErrors ensures a synthetic 502 is still used
// when every candidate is genuinely unreachable (no definitive status at all),
// so the 404-relay path doesn't mask real outages.
func TestGetReturns502OnlyForTransportErrors(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	dead.Close() // port now refuses connections -> transport error, status 0

	cfg := &config.Config{
		Upstreams: []config.Upstream{
			{Name: "a", URL: dead.URL, Priority: 1},
			{Name: "b", URL: dead.URL, Priority: 2},
		},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"a", "b"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/-/npm/v1/attestations/x@1.0.0", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for all-unreachable upstreams", rec.Code)
	}
}

func TestIsCompletedCancel(t *testing.T) {
	cases := []struct {
		name          string
		err           error
		written       int64
		contentLength int64
		want          bool
	}{
		{"all bytes written and canceled", context.Canceled, 100, 100, true},
		{"wrapped cancel after completion", fmt.Errorf("read: %w", context.Canceled), 100, 100, true},
		{"empty body canceled", context.Canceled, 0, 0, true},
		{"truncated before cancel", context.Canceled, 50, 100, false},
		{"unknown content length", context.Canceled, 100, -1, false},
		{"non-cancel error after completion", io.ErrUnexpectedEOF, 100, 100, false},
		{"deadline exceeded is not client cancel", context.DeadlineExceeded, 100, 100, false},
	}
	for _, c := range cases {
		if got := isCompletedCancel(c.err, c.written, c.contentLength); got != c.want {
			t.Errorf("%s: isCompletedCancel(%v, %d, %d) = %v, want %v",
				c.name, c.err, c.written, c.contentLength, got, c.want)
		}
	}
}

// Non-GET requests (POST/PUT) must relay real upstream 4xx/5xx status and body
// verbatim rather than turning them into synthetic 502s.
func TestNonGetRelaysDefinitive4xx(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("WWW-Authenticate", `Bearer realm="npm"`)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"auth required","got":"` + string(body) + `"}`))
	}))
	defer backend.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{
			{Name: "a", URL: backend.URL, Priority: 1},
			{Name: "b", URL: backend.URL, Priority: 2},
		},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"a", "b"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPut, "/pkg", strings.NewReader("payload"))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("WWW-Authenticate") == "" {
		t.Error("missing WWW-Authenticate header on relayed 401")
	}
	if !strings.Contains(rec.Body.String(), "payload") {
		t.Errorf("body = %q, expected request body echoed back", rec.Body.String())
	}
}

// Single-candidate GET returning 404 must contact upstream exactly once (no
// redundant second Relay request).
func TestSingleCandidateGet404FetchesOnce(t *testing.T) {
	var hits int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}))
	defer backend.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{{Name: "a", URL: backend.URL}},
		Routes:    []config.Route{{Prefix: "/", Upstreams: []string{"a"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("upstream hits = %d, want 1", got)
	}
}

// Encoded scoped package paths (/@scope%2fpkg) and query strings must be
// preserved through both HEAD probes and GET forwarding.
func TestPreservesRawPathAndHeadQuery(t *testing.T) {
	var mu sync.Mutex
	var headRawURI, getRawURI string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.Method == http.MethodHead {
			headRawURI = r.RequestURI
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		getRawURI = r.RequestURI
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{
			{Name: "a", URL: backend.URL, Priority: 1},
			{Name: "b", URL: backend.URL, Priority: 2},
		},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"a", "b"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/@scope%2fpkg?write=true", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	mu.Lock()
	gotHead, gotGet := headRawURI, getRawURI
	mu.Unlock()
	if gotHead != "/@scope%2fpkg?write=true" {
		t.Errorf("HEAD RequestURI = %q, want /@scope%%2fpkg?write=true", gotHead)
	}
	if gotGet != "/@scope%2fpkg?write=true" {
		t.Errorf("GET RequestURI = %q, want /@scope%%2fpkg?write=true", gotGet)
	}
}

// applyResolve must only override dialing for the upstream's own host, so 302
// redirects to an external CDN/host still dial that redirect host normally.
func TestResolveOnlyPinsUpstreamHostNotRedirectTarget(t *testing.T) {
	// Bind CDN on a distinct loopback IP (127.0.0.2) when supported so a buggy
	// resolve rewriting every dial to 127.0.0.1 would fail with ECONNREFUSED.
	ln, err := net.Listen("tcp4", "127.0.0.2:0")
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
	}
	cdn := &httptest.Server{
		Listener: ln,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("from-cdn"))
		})},
	}
	cdn.Start()
	defer cdn.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cdn.URL+"/tarball.tgz", http.StatusFound)
	}))
	defer origin.Close()

	originURL, _ := url.Parse(origin.URL)
	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name:    "origin",
			URL:     "http://origin.local:" + originURL.Port(),
			Resolve: "127.0.0.1",
		}},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"origin"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/pkg/-/pkg-1.0.0.tgz", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "from-cdn" {
		t.Fatalf("status=%d body=%q, want 200 from-cdn", rec.Code, rec.Body.String())
	}
}

// When both resolve and an HTTP proxy are configured on an upstream, the HTTP
// proxy takes precedence and must not have its own address rewritten by resolve.
func TestHTTPProxyTakesPrecedenceOverResolve(t *testing.T) {
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("via-http-proxy"))
	}))
	defer proxyServer.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name:    "proxied",
			URL:     "http://nonexistent.invalid",
			Resolve: "192.0.2.1", // RFC 5737 unreachable IP; must be ignored when proxy is enabled
			Proxy: config.ProxyConfig{
				Enabled: true,
				URL:     proxyServer.URL,
			},
		}},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"proxied"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/pkg", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "via-http-proxy" {
		t.Fatalf("status=%d body=%q, want 200 via-http-proxy", rec.Code, rec.Body.String())
	}
}

// Hop-by-hop headers (including custom headers declared in Connection) must be
// stripped from upstream responses.
func TestStripsResponseHopByHopHeaders(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "keep-alive, X-Custom-Hop")
		w.Header().Set("Keep-Alive", "timeout=5")
		w.Header().Set("X-Custom-Hop", "drop-me")
		w.Header().Set("X-Keep-Me", "yes")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{{Name: "a", URL: backend.URL}},
		Routes:    []config.Route{{Prefix: "/", Upstreams: []string{"a"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Header().Get("X-Custom-Hop") != "" || rec.Header().Get("Keep-Alive") != "" || rec.Header().Get("Connection") != "" {
		t.Errorf("hop-by-hop headers leaked: %v", rec.Header())
	}
	if rec.Header().Get("X-Keep-Me") != "yes" {
		t.Errorf("X-Keep-Me = %q, want yes", rec.Header().Get("X-Keep-Me"))
	}
}

// ResponseHeaderTimeout must abort a stalled upstream that never writes headers
// and allow fallback to the next candidate.
func TestResponseHeaderTimeoutTriggersFallback(t *testing.T) {
	unblockStalled := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		select {
		case <-unblockStalled:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblockStalled)
		stalled.Close()
	}()

	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fallback-ok"))
	}))
	defer healthy.Close()

	cfg := &config.Config{
		Strategy: config.StrategyConfig{
			Head:     config.HeadConfig{FirstTimeout: "200ms", Grace: "50ms", Retries: 0},
			Download: config.DownloadConfig{Timeout: "0s", ResponseHeaderTimeout: "100ms"},
		},
		Upstreams: []config.Upstream{
			{Name: "stalled", URL: stalled.URL, Priority: 1},
			{Name: "healthy", URL: healthy.URL, Priority: 2},
		},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"stalled", "healthy"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/pkg", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "fallback-ok" {
		t.Fatalf("status=%d body=%q, want 200 fallback-ok", rec.Code, rec.Body.String())
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("fallback took too long: %v", time.Since(start))
	}
}

// A stripPrefix route without a trailing slash (e.g. "/npm") must enforce a
// path segment boundary so "/npm-pkg" falls through to "/" instead of stripping
// into "-pkg", while a non-stripPrefix route ("/zzc-") still matches prefix.
func TestRoutePrefixBoundaryForStripPrefix(t *testing.T) {
	var seenA, seenB, seenC []string
	mkSrv := func(dst *[]string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*dst = append(*dst, r.URL.Path)
			w.WriteHeader(http.StatusOK)
		}))
	}
	srvA := mkSrv(&seenA)
	defer srvA.Close()
	srvB := mkSrv(&seenB)
	defer srvB.Close()
	srvC := mkSrv(&seenC)
	defer srvC.Close()

	cfg := &config.Config{
		Upstreams: []config.Upstream{
			{Name: "a", URL: srvA.URL},
			{Name: "b", URL: srvB.URL},
			{Name: "c", URL: srvC.URL},
		},
		Routes: []config.Route{
			{Prefix: "/zzc-", Upstreams: []string{"c"}, StripPrefix: false},
			{Prefix: "/npm", Upstreams: []string{"a"}, StripPrefix: true},
			{Prefix: "/", Upstreams: []string{"b"}, StripPrefix: false},
		},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/npm/lodash", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/npm-pkg", nil))
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/zzc-gopage", nil))

	if len(seenA) != 1 || seenA[0] != "/lodash" {
		t.Errorf("route /npm saw %v, want [/lodash]", seenA)
	}
	if len(seenB) != 1 || seenB[0] != "/npm-pkg" {
		t.Errorf("catch-all / saw %v, want [/npm-pkg]", seenB)
	}
	if len(seenC) != 1 || seenC[0] != "/zzc-gopage" {
		t.Errorf("non-strip /zzc- saw %v, want [/zzc-gopage]", seenC)
	}
}

// redactURLError must strip both userinfo and query tokens from *url.Error.
func TestRedactURLError(t *testing.T) {
	uErr := &url.Error{
		Op:  "Get",
		URL: "https://alice:topsecret@registry.example.com/pkg?token=secret123",
		Err: io.EOF,
	}
	got := redactURLError(uErr).Error()
	if strings.Contains(got, "topsecret") || strings.Contains(got, "secret123") {
		t.Errorf("redactURLError leaked sensitive info: %q", got)
	}
	if !strings.Contains(got, "https://registry.example.com/pkg") {
		t.Errorf("redactURLError lost base path: %q", got)
	}
}

// End-to-end test against a real local SOCKS5 proxy supporting RFC 1929
// username/password authentication.
func TestSOCKS5ProxyWithAuthEndToEnd(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("via-socks5:" + r.URL.Path))
	}))
	defer target.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var authed int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handleMinimalSOCKS5(c, "user1", "pass1", &authed)
		}
	}()

	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name: "s5",
			URL:  target.URL,
			Proxy: config.ProxyConfig{
				Enabled: true,
				URL:     "socks5://user1:pass1@" + ln.Addr().String(),
			},
		}},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"s5"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/lodash", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "via-socks5:/lodash" {
		t.Fatalf("status=%d body=%q, want 200 via-socks5:/lodash", rec.Code, rec.Body.String())
	}
	if atomic.LoadInt32(&authed) < 1 {
		t.Error("expected SOCKS5 proxy authentication to be invoked")
	}
}

func handleMinimalSOCKS5(c net.Conn, wantUser, wantPass string, authed *int32) {
	defer c.Close()
	buf := make([]byte, 512)
	// Greeting: VER NMETHODS METHODS...
	if _, err := io.ReadFull(c, buf[:2]); err != nil || buf[0] != 5 {
		return
	}
	nMethods := int(buf[1])
	if _, err := io.ReadFull(c, buf[:nMethods]); err != nil {
		return
	}
	// Select username/password auth (0x02).
	_, _ = c.Write([]byte{5, 2})

	// RFC 1929 subnegotiation: VER ULEN UNAME PLEN PASSWD
	if _, err := io.ReadFull(c, buf[:2]); err != nil || buf[0] != 1 {
		return
	}
	uLen := int(buf[1])
	if _, err := io.ReadFull(c, buf[:uLen+1]); err != nil {
		return
	}
	user := string(buf[:uLen])
	pLen := int(buf[uLen])
	if _, err := io.ReadFull(c, buf[:pLen]); err != nil {
		return
	}
	pass := string(buf[:pLen])
	if user != wantUser || pass != wantPass {
		_, _ = c.Write([]byte{1, 1})
		return
	}
	atomic.AddInt32(authed, 1)
	_, _ = c.Write([]byte{1, 0})

	// CONNECT request: VER CMD RSV ATYP DST.ADDR DST.PORT
	if _, err := io.ReadFull(c, buf[:4]); err != nil || buf[1] != 1 {
		return
	}
	var host string
	switch buf[3] {
	case 1: // IPv4
		if _, err := io.ReadFull(c, buf[:4]); err != nil {
			return
		}
		host = net.IP(buf[:4]).String()
	case 3: // Domain
		if _, err := io.ReadFull(c, buf[:1]); err != nil {
			return
		}
		dLen := int(buf[0])
		if _, err := io.ReadFull(c, buf[:dLen]); err != nil {
			return
		}
		host = string(buf[:dLen])
	default:
		return
	}
	if _, err := io.ReadFull(c, buf[:2]); err != nil {
		return
	}
	port := int(buf[0])<<8 | int(buf[1])
	dst, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 2*time.Second)
	if err != nil {
		return
	}
	defer dst.Close()

	// Reply: succeeded
	_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
	go func() {
		_, _ = io.Copy(dst, c)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	_, _ = io.Copy(c, dst)
}

// Verify IPv6 fixed-IP resolve works when IPv6 loopback is available.
func TestResolveIPv6Loopback(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	srv := &httptest.Server{
		Listener: ln,
		Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ipv6-ok:" + r.Host))
		})},
	}
	srv.Start()
	defer srv.Close()

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	cfg := &config.Config{
		Upstreams: []config.Upstream{{
			Name:    "v6",
			URL:     "http://registry.ipv6.test:" + port,
			Resolve: "::1",
		}},
		Routes: []config.Route{{Prefix: "/", Upstreams: []string{"v6"}}},
	}
	r, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/pkg", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ipv6-ok:registry.ipv6.test:"+port {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}
