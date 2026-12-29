package proxy

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"npm-auto-proxy/internal/cache"
	"npm-auto-proxy/internal/config"
)

// Router matches incoming request paths against configured routes (longest
// prefix first) and, for each match, races HEAD probes across the route's
// candidate upstreams and downloads from the highest-priority healthy one.
type Router struct {
	routes      []compiledRoute
	headFirst   time.Duration // max wait for the first HEAD success
	headGrace   time.Duration // extra wait after the first success
	headRetries int           // re-run the whole race if every probe times out
	debug       bool          // emit per-request debug logs
	cache       *cache.Cache  // optional tarball cache; nil when caching is disabled
}

// requestInfo carries per-request tracing data (the upstream that served the
// request, or a failure hint) so ServeHTTP can emit a single completion line.
type requestInfo struct {
	upstream string
}

type compiledRoute struct {
	prefix      string
	stripPrefix bool
	upstreams   []*Upstream
}

// NewRouter compiles config routes and builds the per-upstream clients.
func NewRouter(cfg *config.Config) (*Router, error) {
	dlTimeout := cfg.DownloadTimeoutDur()
	respHeaderTimeout := cfg.ResponseHeaderTimeoutDur()

	built := make(map[string]*Upstream, len(cfg.Upstreams))
	for i := range cfg.Upstreams {
		u, err := NewUpstream(&cfg.Upstreams[i], dlTimeout, respHeaderTimeout, cfg.RewriteEnabled(), cfg.RewriteExternalURL())
		if err != nil {
			return nil, fmt.Errorf("upstream %q: %w", cfg.Upstreams[i].Name, err)
		}
		built[u.Name()] = u
		log.Printf("upstream %q -> %s (priority=%d)", u.Name(), u.BaseURL().Redacted(), u.Priority())
	}

	routes := make([]compiledRoute, 0, len(cfg.Routes))
	for i := range cfg.Routes {
		r := &cfg.Routes[i]
		ups := make([]*Upstream, 0, len(r.Upstreams))
		for _, name := range r.Upstreams {
			ups = append(ups, built[name])
		}
		routes = append(routes, compiledRoute{
			prefix:      r.Prefix,
			stripPrefix: r.StripPrefix,
			upstreams:   ups,
		})
		log.Printf("route %s -> %v (stripPrefix=%v)", r.Prefix, r.Upstreams, r.StripPrefix)
	}

	var ch *cache.Cache
	if len(cfg.Cache.Directories) > 0 {
		c, err := cache.New(cfg.CacheReadDirs(), cfg.CacheWriteDir(), config.IsDebug())
		if err != nil {
			return nil, fmt.Errorf("cache: %w", err)
		}
		ch = c
		log.Printf("cache: readDirs=%v writeDir=%q", cfg.CacheReadDirs(), cfg.CacheWriteDir())
	}

	return &Router{
		routes:      routes,
		headFirst:   cfg.HeadFirstTimeoutDur(),
		headGrace:   cfg.HeadGraceDur(),
		headRetries: cfg.HeadRetries(),
		debug:       config.IsDebug(),
		cache:       ch,
	}, nil
}

// captureWriter wraps w for tarball caching when applicable; otherwise it returns
// the original writer and a nil finalizer.
func (r *Router) captureWriter(w http.ResponseWriter, req *http.Request) (http.ResponseWriter, func(bool)) {
	if r.cache == nil {
		return w, nil
	}
	return r.cache.Capture(w, req)
}

// Upstreams returns the upstreams referenced by any route (sorted by name) for the check command.
func (r *Router) Upstreams() []*Upstream {
	seen := make(map[string]bool)
	out := make([]*Upstream, 0)
	for _, cr := range r.routes {
		for _, u := range cr.upstreams {
			if !seen[u.Name()] {
				seen[u.Name()] = true
				out = append(out, u)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}

// ServeHTTP dispatches the request to the first matching route's strategy.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	for i := range r.routes {
		cr := &r.routes[i]
		if cr.matches(req.URL.Path) {
			r.debugf(">> %s %s: route %q (candidates=%v, stripPrefix=%v)",
				req.Method, req.URL.Path, cr.prefix, upstreamNames(cr.upstreams), cr.stripPrefix)
			info := &requestInfo{}
			cr.serve(w, req, r, info)
			r.debugf("<< %s %s: %s in %s", req.Method, req.URL.Path, info.upstream, time.Since(start))
			return
		}
	}
	r.debugf(">> %s %s: no matching route -> 404", req.Method, req.URL.Path)
	http.NotFound(w, req)
}

// matches reports whether reqPath matches this route prefix. When stripPrefix
// is enabled and prefix lacks a trailing slash (e.g. "/npm"), it enforces a
// segment boundary so "/npm-pkg" is not stripped into "-pkg".
func (cr *compiledRoute) matches(reqPath string) bool {
	if !cr.stripPrefix || cr.prefix == "/" || strings.HasSuffix(cr.prefix, "/") {
		return strings.HasPrefix(reqPath, cr.prefix)
	}
	return reqPath == cr.prefix || strings.HasPrefix(reqPath, cr.prefix+"/")
}

// serve applies the racing/fallback strategy for this route.
func (cr *compiledRoute) serve(w http.ResponseWriter, req *http.Request, r *Router, info *requestInfo) {
	path := cr.strip(req.URL.Path)
	rawPath := cr.stripRaw(req.URL.RawPath)
	routePrefix := ""
	if cr.stripPrefix {
		routePrefix = cr.prefix
	}
	candidates := cr.upstreams

	// Non-GET: request bodies can only be consumed once, so there is no race or
	// fallback. Relay directly to the highest-priority candidate so real 4xx/5xx
	// answers (e.g. 401/404/409 on publish/login/audit) reach the client verbatim.
	if req.Method != http.MethodGet {
		target := candidates[0]
		if len(candidates) > 1 {
			target = sortByPriority(candidates)[0]
		}
		if relayed := target.Relay(req.Context(), w, req, path, rawPath); relayed > 0 {
			info.upstream = fmt.Sprintf("relayed %d from %s", relayed, target.Name())
			return
		}
		info.upstream = "502 upstream " + target.Name() + " unreachable"
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}

	// Fast path: a cached tarball is served straight from disk, bypassing
	// upstreams, per-path locking, and HEAD racing.
	if r.cache != nil {
		if hit, ok := r.cache.OpenHit(req); ok {
			hit.Serve(w, req)
			info.upstream = "served by cache"
			return
		}

		// Serialize per-path downloads when a write directory is configured so
		// concurrent identical requests share one upstream fetch. Followers open
		// the freshly cached file and release the lock BEFORE streaming over the
		// network so slow clients never block other cache hits.
		release, acquired := r.cache.Acquire(req.Context(), req)
		if !acquired {
			info.upstream = "canceled waiting for cache"
			return
		}
		if release != nil {
			if hit, ok := r.cache.OpenHit(req); ok {
				release()
				hit.Serve(w, req)
				info.upstream = "served by cache"
				return
			}
			defer release()
		}
	}

	// Tee tarball downloads into the cache. ww == w and finalize == nil when the
	// path is not cacheable (no write dir / not a tarball), so this is zero
	// overhead for metadata and other responses.
	ww, finalize := r.captureWriter(w, req)

	// Single candidate GET: no race and no fallback, so definitive >=400
	// responses are relayed in the same round-trip (relayErrors=true) without a
	// second upstream fetch.
	if len(candidates) == 1 {
		committed, complete, status := candidates[0].Forward(req.Context(), ww, req, path, rawPath, routePrefix, true)
		if committed {
			if finalize != nil {
				finalize(complete)
			}
			if status >= 400 {
				info.upstream = fmt.Sprintf("relayed %d from %s", status, candidates[0].Name())
			} else {
				info.upstream = "served by " + candidates[0].Name()
			}
			return
		}
		if finalize != nil {
			finalize(false)
		}
		if req.Context().Err() != nil {
			info.upstream = "canceled"
			return
		}
		info.upstream = "502 upstream " + candidates[0].Name() + " unreachable"
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}

	// Multi-candidate GET: run a HEAD race before downloading. Healthy upstreams
	// are tried in priority order; a download failure falls back to the next.
	alive := r.raceHead(req, cr)
	if req.Context().Err() != nil {
		if finalize != nil {
			finalize(false)
		}
		info.upstream = "canceled"
		return
	}
	r.debugf("   %s %s: head race healthy=%v", req.Method, req.URL.Path, upstreamNames(alive))
	if len(alive) == 0 {
		alive = sortByPriority(candidates) // race found no healthy candidate: best-effort by priority
	}
	// Remember the highest-priority candidate that returned a definitive HTTP
	// status (alive is priority-sorted). If nobody commits a 2xx/3xx, relaying
	// its real status (e.g. 404) beats a synthetic 502.
	var bestDefinitive *Upstream
	for _, u := range alive {
		if req.Context().Err() != nil {
			if finalize != nil {
				finalize(false)
			}
			info.upstream = "canceled"
			return
		}
		committed, complete, status := u.Forward(req.Context(), ww, req, path, rawPath, routePrefix, false)
		if committed {
			if finalize != nil {
				finalize(complete)
			}
			info.upstream = "served by " + u.Name()
			return
		}
		if status >= 400 && bestDefinitive == nil {
			bestDefinitive = u
		}
		r.debugf("   %s %s: upstream %q failed (status %d), falling back", req.Method, req.URL.Path, u.Name(), status)
	}
	if finalize != nil {
		finalize(false)
	}
	if req.Context().Err() != nil {
		info.upstream = "canceled"
		return
	}
	if bestDefinitive != nil {
		if relayed := bestDefinitive.Relay(req.Context(), w, req, path, rawPath); relayed > 0 {
			info.upstream = fmt.Sprintf("relayed %d from %s", relayed, bestDefinitive.Name())
			return
		}
	}
	info.upstream = "502 all upstreams failed"
	http.Error(w, "all upstreams failed", http.StatusBadGateway)
}

func (cr *compiledRoute) strip(path string) string {
	if !cr.stripPrefix {
		return path
	}
	return strings.TrimPrefix(path, cr.prefix)
}

func (cr *compiledRoute) stripRaw(rawPath string) string {
	if !cr.stripPrefix || rawPath == "" {
		return rawPath
	}
	if strings.HasPrefix(rawPath, cr.prefix) {
		return strings.TrimPrefix(rawPath, cr.prefix)
	}
	return ""
}

// raceHead concurrently probes candidates with HEAD and returns the ones that
// reported the resource available, ordered by priority (highest first). Only
// rounds that suffered timeouts, transport errors, or 5xx responses are retried
// up to r.headRetries times; unanimous definitive 4xx responses or canceled
// contexts exit immediately without amplifying traffic.
func (r *Router) raceHead(req *http.Request, cr *compiledRoute) []*Upstream {
	path := cr.strip(req.URL.Path)
	rawPath := cr.stripRaw(req.URL.RawPath)
	rawQuery := req.URL.RawQuery
	for attempt := 0; attempt <= r.headRetries; attempt++ {
		if req.Context().Err() != nil {
			return nil
		}
		healthy, anyTransient := r.raceHeadOnce(req.Context(), path, rawPath, rawQuery, cr.upstreams)
		if len(healthy) > 0 {
			return sortByPriority(healthy)
		}
		if !anyTransient || req.Context().Err() != nil {
			return nil
		}
		if attempt < r.headRetries {
			log.Printf("head race %s: no healthy upstream after %d probes, retrying (%d/%d)",
				req.URL.Path, len(cr.upstreams), attempt+1, r.headRetries)
		}
	}
	return nil
}

type headResult struct {
	u      *Upstream
	status int
	err    error
}

// raceHeadOnce runs a single HEAD race: wait up to headFirst for the first
// success, then up to headGrace longer for the rest. Returns healthy upstreams
// and whether any probe timed out or encountered a transient error (transport
// error or 5xx) warranting a retry.
func (r *Router) raceHeadOnce(parent context.Context, path, rawPath, rawQuery string, candidates []*Upstream) ([]*Upstream, bool) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	ch := make(chan headResult, len(candidates))
	for _, u := range candidates {
		go func(u *Upstream) {
			status, err := u.Head(ctx, path, rawPath, rawQuery)
			if err != nil {
				r.debugf("   head %s %s: %v", path, u.Name(), err)
			} else {
				r.debugf("   head %s %s: HTTP %d", path, u.Name(), status)
			}
			ch <- headResult{u, status, err}
		}(u)
	}

	timer := time.NewTimer(r.headFirst)
	defer timer.Stop()

	var healthy []*Upstream
	pending := len(candidates)
	firstDone := false
	anyTransient := false

	for pending > 0 {
		select {
		case <-parent.Done():
			return nil, false
		case res := <-ch:
			pending--
			if res.err == nil && res.status >= 200 && res.status < 400 {
				healthy = append(healthy, res.u)
				if !firstDone {
					firstDone = true
					resetTimer(timer, r.headGrace)
				}
			} else if res.err != nil || res.status >= 500 {
				anyTransient = true
			}
		case <-timer.C:
			collectHealthy(ch, &healthy)
			return healthy, true
		}
	}
	return healthy, anyTransient
}

// sortByPriority returns a copy ordered by priority, lowest first (lower number
// = preferred; stable for ties).
func sortByPriority(upstreams []*Upstream) []*Upstream {
	out := append([]*Upstream(nil), upstreams...)
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Priority() < out[j].Priority()
	})
	return out
}

// resetTimer stops t (draining a pending fire) and resets it to d.
func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// collectHealthy non-blockingly drains any already-arrived healthy results.
func collectHealthy(ch <-chan headResult, healthy *[]*Upstream) {
	for {
		select {
		case res := <-ch:
			if res.err == nil && res.status >= 200 && res.status < 400 {
				*healthy = append(*healthy, res.u)
			}
		default:
			return
		}
	}
}

// debugf emits a [debug]-prefixed log line only when debug mode is enabled.
func (r *Router) debugf(format string, args ...any) {
	if r.debug {
		log.Printf("[debug] "+format, args...)
	}
}

// upstreamNames returns the names of the given upstreams, in order.
func upstreamNames(us []*Upstream) []string {
	names := make([]string, len(us))
	for i, u := range us {
		names[i] = u.Name()
	}
	return names
}
