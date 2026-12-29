// Package proxy builds per-upstream transports (with optional HTTP/SOCKS5 proxy
// and fixed-IP resolution) and races HEAD probes across upstreams before
// downloading from the highest-priority healthy one.
package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"npm-auto-proxy/internal/config"
)

// hopByHopHeaders are headers that must not be forwarded between client and upstream.
var hopByHopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// Upstream is the runtime form of a configured upstream: its parsed base URL,
// priority, and dedicated connection-pooled clients (optionally proxied and/or
// pinned to a fixed IP).
type Upstream struct {
	cfg             *config.Upstream
	base            *url.URL
	priority        int
	headClient      *http.Client // does not follow redirects
	forwardClient   *http.Client // follows redirects; Timeout = download timeout
	rewriteEnabled  bool         // rewrite dist.tarball URLs in metadata responses
	rewriteExternal string       // explicit rewrite base URL; "" = derive per request
}

// NewUpstream builds the upstream runtime, including its transport and clients.
// dlTimeout applies to the forward (download) client (0 means unlimited);
// respHeaderTimeout bounds waiting for upstream response headers (0 means unlimited).
// rewriteEnabled/rewriteExternal control metadata tarball URL rewriting (shared
// across all upstreams since the rewrite target is this proxy, not the upstream).
func NewUpstream(cfg *config.Upstream, dlTimeout, respHeaderTimeout time.Duration, rewriteEnabled bool, rewriteExternal string) (*Upstream, error) {
	base, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("invalid upstream url %q", cfg.URL)
	}

	tr, err := buildTransport(cfg, base.Hostname(), respHeaderTimeout)
	if err != nil {
		return nil, err
	}

	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Upstream{
		cfg:             cfg,
		base:            base,
		priority:        cfg.Priority,
		headClient:      &http.Client{Transport: tr, CheckRedirect: noRedirect},
		forwardClient:   &http.Client{Transport: tr, Timeout: dlTimeout},
		rewriteEnabled:  rewriteEnabled,
		rewriteExternal: rewriteExternal,
	}, nil
}

// Name returns the upstream name.
func (u *Upstream) Name() string { return u.cfg.Name }

// Priority returns the upstream priority (lower number = preferred).
func (u *Upstream) Priority() int { return u.priority }

// BaseURL returns the parsed upstream base URL.
func (u *Upstream) BaseURL() *url.URL { return u.base }

// ProxyEnabled reports whether this upstream routes through a proxy.
func (u *Upstream) ProxyEnabled() bool { return u.cfg.Proxy.Enabled && u.cfg.Proxy.URL != "" }

// Check performs a GET against the upstream base URL (through the same
// transport, including any proxy) and returns nil if it is reachable.
func (u *Upstream) Check(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.base.String(), nil)
	if err != nil {
		return err
	}
	resp, err := u.forwardClient.Do(req)
	if err != nil {
		return redactURLError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 500 {
		return fmt.Errorf("upstream returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// Head issues a non-following HEAD against the upstream for the given relative
// path (preserving raw path encoding and query string) and returns the HTTP
// status (and/or an error).
func (u *Upstream) Head(ctx context.Context, path, rawPath, rawQuery string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "", nil)
	if err != nil {
		return 0, err
	}
	req.URL = &url.URL{
		Scheme:   u.base.Scheme,
		Host:     u.base.Host,
		Path:     joinPath(u.base.Path, path),
		RawPath:  joinRawPath(u.base.Path, rawPath),
		RawQuery: rawQuery,
	}
	req.Host = u.base.Host
	resp, err := u.headClient.Do(req)
	if err != nil {
		return 0, redactURLError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// Forward streams the request body to the upstream and the upstream response to
// the client. routePrefix is the stripped route prefix (e.g. "/npmjs/") to
// re-attach when rewriting metadata tarball URLs, or "" if no prefix was stripped.
// It returns (committed, complete, status):
//   - committed=true, complete=true, status<400: full successful response written to w
//     (safe for callers to commit to permanent cache).
//   - committed=true, complete=false: headers/partial body or relayed error written to w
//     (cannot fall back, and callers MUST NOT commit staged cache bytes).
//   - committed=false, status==0: connection/protocol error, zero bytes written.
//   - committed=false, status>=400 (only when relayErrors is false): upstream gave a
//     definitive HTTP error, zero bytes written so the caller may try another upstream.
//
// When relayErrors is true (single-candidate GET), definitive >=400 responses are
// streamed directly on the first request without a second Relay round-trip.
func (u *Upstream) Forward(ctx context.Context, w http.ResponseWriter, inReq *http.Request, path, rawPath, routePrefix string, relayErrors bool) (committed bool, complete bool, status int) {
	outReq := inReq.Clone(ctx)
	outReq.URL.Scheme = u.base.Scheme
	outReq.URL.Host = u.base.Host
	outReq.Host = u.base.Host
	outReq.URL.Path = joinPath(u.base.Path, path)
	outReq.URL.RawPath = joinRawPath(u.base.Path, rawPath)
	outReq.RequestURI = ""
	dropHopByHop(outReq.Header)

	// Metadata responses are buffered and have their dist.tarball URLs rewritten,
	// which only works on a decoded (non-gzip) body. Strip the client's
	// Accept-Encoding so Go's transport adds its own gzip and transparently
	// decompresses; otherwise a gzipped manifest would be passed through with
	// unrewritten tarballs pointing at the upstream. Only for the metadata path —
	// tarballs stream through untouched and keep the client's encoding.
	rewriteMetadata := u.rewriteEnabled && inReq.Method == http.MethodGet && isPackageMetadataPath(path)
	if rewriteMetadata {
		outReq.Header.Del("Accept-Encoding")
	}

	resp, err := u.forwardClient.Do(outReq)
	if err != nil {
		log.Printf("download [%s %s -> %s]: %v", inReq.Method, inReq.URL.Path, u.Name(), redactURLError(err))
		return false, false, 0
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		log.Printf("download [%s %s -> %s]: upstream returned HTTP %d", inReq.Method, inReq.URL.Path, u.Name(), resp.StatusCode)
		if !relayErrors {
			// Bounded drain so HTTP/1.1 keep-alive connections return to the pool.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			return false, false, resp.StatusCode
		}
		copyResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		if n, err := io.Copy(w, resp.Body); err != nil && !isCompletedCancel(err, n, resp.ContentLength) {
			log.Printf("download [%s %s -> %s]: error body stream interrupted: %v", inReq.Method, inReq.URL.Path, u.Name(), err)
		}
		return true, false, resp.StatusCode
	}

	// Package metadata: buffer and rewrite dist.tarball URLs so downstream
	// caches fetch tarballs through this proxy. Tarballs and other responses
	// stream through untouched.
	if rewriteMetadata {
		if u.serveRewrittenMetadata(w, inReq, resp, routePrefix) {
			return true, false, resp.StatusCode
		}
		return false, false, 0
	}

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	n, err := io.Copy(w, resp.Body)
	complete = err == nil || isCompletedCancel(err, n, resp.ContentLength)
	if !complete {
		log.Printf("download [%s %s -> %s]: stream interrupted: %v", inReq.Method, inReq.URL.Path, u.Name(), err)
	}
	return true, complete, resp.StatusCode
}

// Relay fetches the resource from the upstream and streams the response to w
// verbatim — status code, headers, and body — regardless of the status code. It
// is used both for non-GET requests (no fallback chain) and as the terminal
// fallback when no GET candidate committed a 2xx/3xx response but at least one
// returned a definitive HTTP status. It writes to the original ResponseWriter
// (not the cache tee) so error responses are never cached. Returns the status
// code written, or 0 on a transport error (nothing written, letting the caller
// fall back to 502).
func (u *Upstream) Relay(ctx context.Context, w http.ResponseWriter, inReq *http.Request, path, rawPath string) int {
	outReq := inReq.Clone(ctx)
	outReq.URL.Scheme = u.base.Scheme
	outReq.URL.Host = u.base.Host
	outReq.Host = u.base.Host
	outReq.URL.Path = joinPath(u.base.Path, path)
	outReq.URL.RawPath = joinRawPath(u.base.Path, rawPath)
	outReq.RequestURI = ""
	dropHopByHop(outReq.Header)

	resp, err := u.forwardClient.Do(outReq)
	if err != nil {
		log.Printf("relay [%s %s -> %s]: %v", inReq.Method, inReq.URL.Path, u.Name(), redactURLError(err))
		return 0
	}
	defer resp.Body.Close()
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if n, err := io.Copy(w, resp.Body); err != nil && !isCompletedCancel(err, n, resp.ContentLength) {
		log.Printf("relay [%s %s -> %s]: stream interrupted: %v", inReq.Method, inReq.URL.Path, u.Name(), err)
	}
	return resp.StatusCode
}

// serveRewrittenMetadata buffers a metadata response (up to maxMetadataBytes),
// rewrites its tarball URLs to point back at this proxy, then writes it. Called
// only after the upstream returned status < 400. Conditional 304 responses are
// forwarded with validator headers and no body. Responses exceeding
// maxMetadataBytes are streamed through verbatim without truncation. A read
// error before committing headers returns false with zero bytes written so the
// caller can fall back to another upstream.
func (u *Upstream) serveRewrittenMetadata(w http.ResponseWriter, inReq *http.Request, resp *http.Response, routePrefix string) bool {
	if resp.StatusCode == http.StatusNotModified {
		h := w.Header()
		copyResponseHeaders(h, resp.Header)
		h.Del("Content-Length")
		if u.rewriteExternal == "" {
			appendVary(h, "Host", "X-Forwarded-Host", "X-Forwarded-Proto")
		}
		w.WriteHeader(http.StatusNotModified)
		return true
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil {
		log.Printf("download [%s %s -> %s]: read metadata body: %v", inReq.Method, inReq.URL.Path, u.Name(), err)
		return false
	}
	if int64(len(body)) > maxMetadataBytes {
		log.Printf("download [%s %s -> %s]: metadata exceeds %d bytes, streaming without rewrite",
			inReq.Method, inReq.URL.Path, u.Name(), maxMetadataBytes)
		h := w.Header()
		copyResponseHeaders(h, resp.Header)
		w.WriteHeader(resp.StatusCode)
		if _, werr := w.Write(body); werr != nil {
			log.Printf("download [%s %s -> %s]: write oversized metadata prefix: %v", inReq.Method, inReq.URL.Path, u.Name(), werr)
			return true
		}
		if n, cerr := io.Copy(w, resp.Body); cerr != nil && !isCompletedCancel(cerr, int64(len(body))+n, resp.ContentLength) {
			log.Printf("download [%s %s -> %s]: stream oversized metadata interrupted: %v", inReq.Method, inReq.URL.Path, u.Name(), cerr)
		}
		return true
	}

	targetBase := rewriteBaseURL(inReq, u.rewriteExternal)
	if rp := strings.TrimRight(routePrefix, "/"); rp != "" {
		targetBase += rp
	}
	rewritten := rewriteTarballs(body, targetBase, u.base.Path)
	out := body
	if rewritten != nil {
		out = rewritten
	}
	h := w.Header()
	copyResponseHeaders(h, resp.Header)
	h.Del("Content-Length") // body length may have changed; let Go recompute / chunk
	if rewritten != nil {
		h.Set("Content-Type", "application/json; charset=utf-8")
		if u.rewriteExternal == "" {
			appendVary(h, "Host", "X-Forwarded-Host", "X-Forwarded-Proto")
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(out); err != nil {
		log.Printf("download [%s %s -> %s]: write metadata body: %v", inReq.Method, inReq.URL.Path, u.Name(), err)
	}
	return true
}

func buildTransport(cfg *config.Upstream, targetHost string, respHeaderTimeout time.Duration) (*http.Transport, error) {
	maxIdle := cfg.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 100
	}
	perHost := cfg.IdleConnsPerHost
	if perHost <= 0 {
		perHost = 32
	}

	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	tr := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdle,
		MaxIdleConnsPerHost:   perHost,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: respHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext:           dialer.DialContext,
	}
	if cfg.InsecureSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}

	// Proxy takes precedence over fixed-IP resolve so an HTTP/HTTPS proxy is
	// dialed at its own address rather than hijacked by resolve.
	if cfg.Proxy.Enabled && cfg.Proxy.URL != "" {
		if err := applyProxy(tr, cfg.Proxy.URL, dialer); err != nil {
			return nil, fmt.Errorf("proxy: %w", err)
		}
		log.Printf("upstream %q: proxy enabled (%s)", cfg.Name, schemeOf(cfg.Proxy.URL))
	} else if cfg.Resolve != "" {
		applyResolve(tr, targetHost, cfg.Resolve)
	}
	return tr, nil
}

// applyResolve wraps the transport's DialContext so connections to targetHost
// are dialed at ip (keeping Host/TLS SNI), while redirects to external hosts
// (e.g. CDN/object storage) still use normal DNS.
func applyResolve(tr *http.Transport, targetHost, ip string) {
	base := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if host, port, err := net.SplitHostPort(addr); err == nil && strings.EqualFold(host, targetHost) {
			addr = net.JoinHostPort(ip, port)
		}
		return base(ctx, network, addr)
	}
}

func applyProxy(tr *http.Transport, proxyURL string, forward *net.Dialer) error {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return fmt.Errorf("parse proxy url: %w", err)
	}
	switch u.Scheme {
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		dialer, err := proxy.SOCKS5("tcp", u.Host, auth, forward)
		if err != nil {
			return fmt.Errorf("socks5: %w", err)
		}
		// proxy.SOCKS5 returns a dialer that also implements proxy.ContextDialer,
		// so cancellations and forward dial timeouts propagate to SOCKS5.
		if cd, ok := dialer.(proxy.ContextDialer); ok {
			tr.DialContext = cd.DialContext
		} else {
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialer.Dial(network, addr)
			}
		}
	case "http", "https":
		tr.Proxy = http.ProxyURL(u)
	default:
		return fmt.Errorf("unsupported proxy scheme %q (use http, https, socks5 or socks5h)", u.Scheme)
	}
	return nil
}

// isCompletedCancel reports whether io.Copy ended with context.Canceled only
// after every declared Content-Length byte had already been written to w. This
// happens routinely behind reverse proxies (e.g. nginx HTTP/1.0) that close the
// upstream connection as soon as Content-Length bytes arrive, canceling
// req.Context() before an HTTP/2 upstream's trailing END_STREAM frame arrives.
func isCompletedCancel(err error, written, contentLength int64) bool {
	return contentLength >= 0 && written == contentLength && errors.Is(err, context.Canceled)
}

func schemeOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "?"
	}
	return u.Scheme
}

// redactURLError strips userinfo and query parameters from *url.Error URLs so
// credentials and signed query tokens never leak into logs.
func redactURLError(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	safeURL := ue.URL
	if u, perr := url.Parse(ue.URL); perr == nil {
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		safeURL = u.String()
	}
	return fmt.Errorf("%s %q: %w", ue.Op, safeURL, ue.Err)
}

// copyResponseHeaders copies upstream headers to dst while stripping RFC 9110
// hop-by-hop headers (both static and those listed in Connection).
func copyResponseHeaders(dst, src http.Header) {
	skip := hopByHopSet(src)
	for k, vs := range src {
		if skip[textproto.CanonicalMIMEHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func dropHopByHop(h http.Header) {
	for k := range hopByHopSet(h) {
		h.Del(k)
	}
}

func hopByHopSet(h http.Header) map[string]bool {
	skip := make(map[string]bool, len(hopByHopHeaders)+4)
	for _, k := range hopByHopHeaders {
		skip[textproto.CanonicalMIMEHeaderKey(k)] = true
	}
	for _, connVal := range h.Values("Connection") {
		for _, field := range strings.Split(connVal, ",") {
			if f := strings.TrimSpace(field); f != "" {
				skip[textproto.CanonicalMIMEHeaderKey(f)] = true
			}
		}
	}
	return skip
}

// joinRawPath joins the upstream base path with a raw escaped request path when
// rawRest is non-empty (e.g. "/@scope%2fpkg"), returning "" when no custom
// escaping needs to be preserved.
func joinRawPath(basePath, rawRest string) string {
	if rawRest == "" {
		return ""
	}
	baseEsc := (&url.URL{Path: basePath}).EscapedPath()
	return joinPath(baseEsc, rawRest)
}

// joinPath merges the upstream base path (e.g. "/v1") with the request path,
// guaranteeing the result starts with "/" and has no duplicate slashes.
func joinPath(base, rest string) string {
	if rest == "" || rest == "/" {
		if base == "" {
			return "/"
		}
		return base
	}
	if !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	if base == "" || base == "/" {
		return rest
	}
	return strings.TrimSuffix(base, "/") + rest
}
