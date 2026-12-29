package proxy

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// maxMetadataBytes bounds how much of a metadata response is buffered for
// rewriting. Package manifests are small (typically < 1 MB); responses larger
// than this limit are streamed through verbatim without truncation.
var maxMetadataBytes int64 = 64 << 20 // 64 MB

// rewriteBaseURL returns the base URL (scheme://host[:port]) that rewritten
// tarball URLs should point at. Priority:
//  1. configured (explicit rewrite.externalUrl), if non-empty
//  2. X-Forwarded-Proto + X-Forwarded-Host (when behind a reverse proxy)
//  3. the request's own scheme and Host header
//
// This makes generated tarball URLs reachable whether a downstream cache hits
// the proxy directly (Host = 127.0.0.1:48180) or through an nginx layer that
// forwards the original client Host/Proto. X-Forwarded-* chains are honored by
// taking the first (left-most, original-client) value.
func rewriteBaseURL(r *http.Request, configured string) string {
	if configured != "" {
		return strings.TrimRight(configured, "/")
	}
	scheme := "http"
	if proto := strings.ToLower(firstForwarded(r, "X-Forwarded-Proto")); proto == "http" || proto == "https" {
		scheme = proto
	} else if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if fh := firstForwarded(r, "X-Forwarded-Host"); fh != "" && !strings.ContainsAny(fh, " \t\r\n/@") {
		host = fh
	}
	return scheme + "://" + host
}

// firstForwarded returns the first (left-most) value of a possibly comma-separated
// forwarded header, trimmed of surrounding whitespace.
func firstForwarded(r *http.Request, key string) string {
	v := r.Header.Get(key)
	if v == "" {
		return ""
	}
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

// isPackageMetadataPath reports whether path targets a package metadata
// document (the version manifest JSON), as opposed to a tarball download or a
// registry special endpoint. Heuristic: tarballs and /-/ endpoints contain
// "/-/" (e.g. /pkg/-/pkg-1.0.0.tgz, /-/v1/search, /-/ping); metadata paths
// (e.g. /pkg, /@scope/pkg, /pkg/1.0.0) do not.
func isPackageMetadataPath(path string) bool {
	if path == "" || path == "/" {
		return false
	}
	return !strings.Contains(path, "/-/")
}

// rewriteTarballs rewrites every dist.tarball URL in a package metadata JSON
// document so it points at baseURL. If upstreamBasePath is non-empty (e.g. a
// Nexus upstream at "/repository/npm-group"), a matching prefix on the original
// tarball URL is stripped so subsequent requests through this proxy do not
// double the upstream base path. It uses json.RawMessage to avoid deserializing
// unrelated fields (readme, dependencies, scripts, etc.) on multi-megabyte
// manifests. It returns the rewritten bytes, or nil if body is not a metadata
// document containing any tarball URL — in which case the caller must pass the
// original body through unchanged.
func rewriteTarballs(body []byte, baseURL string, upstreamBasePath ...string) []byte {
	var stripUp string
	if len(upstreamBasePath) > 0 {
		stripUp = upstreamBasePath[0]
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil // not a JSON object; leave untouched
	}
	changed := false
	var rewrittenVersions map[string]any
	var rewrittenDist map[string]json.RawMessage

	// Full manifest: versions.<ver>.dist.tarball
	if rawVersions, ok := doc["versions"]; ok {
		var versions map[string]json.RawMessage
		if err := json.Unmarshal(rawVersions, &versions); err == nil {
			outVersions := make(map[string]any, len(versions))
			versionsChanged := false
			for verKey, rawVer := range versions {
				var ver map[string]json.RawMessage
				if err := json.Unmarshal(rawVer, &ver); err != nil {
					outVersions[verKey] = rawVer
					continue
				}
				if rawDist, ok := ver["dist"]; ok {
					if updatedDist, ok := rewriteDistRaw(rawDist, baseURL, stripUp); ok {
						verOut := make(map[string]any, len(ver))
						for k, v := range ver {
							verOut[k] = v
						}
						verOut["dist"] = updatedDist
						outVersions[verKey] = verOut
						versionsChanged = true
						continue
					}
				}
				outVersions[verKey] = rawVer
			}
			if versionsChanged {
				rewrittenVersions = outVersions
				changed = true
			}
		}
	}

	// Single-version shorthand: top-level dist.tarball
	if rawDist, ok := doc["dist"]; ok {
		if updatedDist, ok := rewriteDistRaw(rawDist, baseURL, stripUp); ok {
			rewrittenDist = updatedDist
			changed = true
		}
	}

	if !changed {
		return nil
	}
	// Marshal once at the root so untouched json.RawMessage fields are copied
	// only once rather than re-compacted at every nesting level.
	outDoc := make(map[string]any, len(doc))
	for k, v := range doc {
		outDoc[k] = v
	}
	if rewrittenVersions != nil {
		outDoc["versions"] = rewrittenVersions
	}
	if rewrittenDist != nil {
		outDoc["dist"] = rewrittenDist
	}
	out, err := json.Marshal(outDoc)
	if err != nil {
		return nil
	}
	return out
}

func rewriteDistRaw(rawDist json.RawMessage, baseURL, upstreamBasePath string) (map[string]json.RawMessage, bool) {
	var d map[string]json.RawMessage
	if err := json.Unmarshal(rawDist, &d); err != nil {
		return nil, false
	}
	rawTB, ok := d["tarball"]
	if !ok {
		return nil, false
	}
	var tb string
	if err := json.Unmarshal(rawTB, &tb); err != nil || tb == "" {
		return nil, false
	}
	rewritten := rewriteTarballURL(tb, baseURL, upstreamBasePath)
	if rewritten == tb {
		return nil, false
	}
	encodedTB, err := json.Marshal(rewritten)
	if err != nil {
		return nil, false
	}
	d["tarball"] = encodedTB
	return d, true
}

// rewriteTarballURL returns orig with its scheme://host[:port] (and optional
// baseURL path prefix) replaced by baseURL, stripping any matching upstream
// base path prefix so proxied downloads do not duplicate it. If either side
// fails to parse, orig is returned unchanged.
func rewriteTarballURL(orig, baseURL string, upstreamBasePath ...string) string {
	u, err := url.Parse(orig)
	if err != nil || u.Path == "" {
		return orig
	}
	base, err := url.Parse(baseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return orig
	}
	u.Scheme = base.Scheme
	u.Host = base.Host
	u.User = nil

	path := u.Path
	pathModified := false
	if len(upstreamBasePath) > 0 {
		upPrefix := strings.TrimRight(upstreamBasePath[0], "/")
		if upPrefix != "" && (path == upPrefix || strings.HasPrefix(path, upPrefix+"/")) {
			path = strings.TrimPrefix(path, upPrefix)
			if path == "" {
				path = "/"
			}
			pathModified = true
		}
	}
	if base.Path != "" && base.Path != "/" {
		path = joinPath(base.Path, path)
		pathModified = true
	}
	if pathModified {
		u.Path = path
		u.RawPath = ""
	}
	return u.String()
}

// appendVary adds header names to Vary without duplicating existing tokens.
func appendVary(h http.Header, names ...string) {
	seen := make(map[string]bool)
	for _, v := range h.Values("Vary") {
		for _, tok := range strings.Split(v, ",") {
			if t := strings.ToLower(strings.TrimSpace(tok)); t != "" {
				seen[t] = true
			}
		}
	}
	for _, name := range names {
		low := strings.ToLower(name)
		if !seen[low] {
			h.Add("Vary", name)
			seen[low] = true
		}
	}
}
