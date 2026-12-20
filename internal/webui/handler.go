package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

//go:embed all:dist
var embeddedDist embed.FS

const unbuiltFallbackHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>sofa Web UI — Not Built</title>
  <style>
    body { font-family: system-ui, -apple-system, sans-serif; background: #0f172a; color: #e2e8f0; margin: 0; padding: 3rem 1.5rem; }
    main { max-width: 640px; margin: 0 auto; background: #1e293b; border: 1px solid #334155; border-radius: 12px; padding: 2rem; }
    h1 { margin-top: 0; font-size: 1.35rem; color: #f8fafc; }
    p { line-height: 1.6; color: #cbd5e1; }
    pre { background: #020617; border: 1px solid #334155; border-radius: 8px; padding: 0.9rem 1rem; overflow-x: auto; color: #38bdf8; }
  </style>
</head>
<body>
  <main>
    <h1>sofa Web UI bundle is not built yet</h1>
    <p>This binary was compiled without a built frontend bundle in <code>internal/webui/dist</code>. Run the following command from the repository root to build and embed the Vue 3 dashboard:</p>
    <pre><code>go run ./scripts/build-webui.go</code></pre>
    <p>REST endpoints under <code>/api/v1/*</code> and <code>/healthz</code> remain active.</p>
  </main>
</body>
</html>
`

const (
	immutableCacheControl  = "public, max-age=31536000, immutable"
	revalidateCacheControl = "no-cache"
)

var staticAssetExts = map[string]struct{}{
	".js":    {},
	".mjs":   {},
	".css":   {},
	".map":   {},
	".png":   {},
	".jpg":   {},
	".jpeg":  {},
	".gif":   {},
	".svg":   {},
	".ico":   {},
	".woff":  {},
	".woff2": {},
	".ttf":   {},
	".eot":   {},
	".json":  {},
	".wasm":  {},
	".txt":   {},
}

// compressibleExts lists the text formats worth paying gzip CPU for; already-compressed binary
// formats (png/woff2/wasm) are served identity.
var compressibleExts = map[string]struct{}{
	".js":   {},
	".mjs":  {},
	".css":  {},
	".html": {},
	".svg":  {},
	".json": {},
	".map":  {},
	".txt":  {},
}

var explicitMIMETypes = map[string]string{
	".html":  "text/html; charset=utf-8",
	".htm":   "text/html; charset=utf-8",
	".js":    "application/javascript; charset=utf-8",
	".mjs":   "application/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".json":  "application/json; charset=utf-8",
	".map":   "application/json; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".gif":   "image/gif",
	".ico":   "image/x-icon",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".wasm":  "application/wasm",
	".txt":   "text/plain; charset=utf-8",
}

// gzipRepresentation is one cached compressed asset revision. The embedded dist is immutable for
// the process lifetime, so a plain per-name cache never goes stale.
type gzipRepresentation struct {
	etag string
	data []byte
}

// spaHandler serves a built SPA: immutable fingerprinted assets, an ETag-revalidated index with
// History fallback, and gzip for text representations.
type spaHandler struct {
	distFS    fs.FS
	index     []byte
	indexETag string
	gzipCache sync.Map // clean path -> gzipRepresentation
}

// NewHandler returns an http.Handler backed by the embedded frontend dist filesystem.
func NewHandler() http.Handler {
	sub, err := fs.Sub(embeddedDist, "dist")
	if err != nil {
		return NewHandlerFromFS(nil)
	}
	return NewHandlerFromFS(sub)
}

// NewHandlerFromFS returns an http.Handler serving a built SPA from distFS with History
// routing fallback, or an unbuilt status page when index.html is absent.
func NewHandlerFromFS(distFS fs.FS) http.Handler {
	if distFS == nil {
		return http.HandlerFunc(serveUnbuiltFallback)
	}
	index, err := fs.ReadFile(distFS, "index.html")
	if err != nil {
		return http.HandlerFunc(serveUnbuiltFallback)
	}
	return &spaHandler{
		distFS:    distFS,
		index:     index,
		indexETag: strongETag(index, false),
	}
}

func (h *spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r == nil || r.URL == nil {
		http.NotFound(w, r)
		return
	}
	if isReservedPath(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	clean := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if clean != "" && clean != "." && clean != ".keep" {
		// Static files win over the SPA fallback so a mistyped asset path stays a 404 instead of
		// being answered with HTML that the browser would try to execute as JS/CSS.
		if info, err := fs.Stat(h.distFS, clean); err == nil && !info.IsDir() {
			if data, readErr := fs.ReadFile(h.distFS, clean); readErr == nil {
				// Only the precomputed index may reuse h.indexETag; every other file must be
				// validated against its own bytes or an unchanged index would mask changed assets.
				h.serveFile(w, r, clean, data, cacheControlFor(clean), "")
				return
			}
		}
		if ext := strings.ToLower(path.Ext(clean)); isAssetExt(ext) {
			http.NotFound(w, r)
			return
		}
	}

	h.serveFile(w, r, "index.html", h.index, revalidateCacheControl, h.indexETag)
}

// serveFile writes one representation. knownETag is used for the precomputed index; every other
// file derives its tag from its bytes.
func (h *spaHandler) serveFile(w http.ResponseWriter, r *http.Request, name string, data []byte, cacheControl, knownETag string) {
	w.Header().Set("Content-Type", detectMIME(name, data))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", cacheControl)

	compressible := isCompressibleExt(strings.ToLower(path.Ext(name)))
	if compressible {
		// Caches must key on the encoding even for the identity response, otherwise a proxy could
		// hand gzip bytes to a client that never advertised support.
		w.Header().Set("Vary", "Accept-Encoding")
	}

	body := data
	etag := knownETag
	if compressible && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		gzEtag, gzData := h.gzipFor(name, data)
		body = gzData
		etag = gzEtag
		w.Header().Set("Content-Encoding", "gzip")
	}
	if etag == "" {
		etag = strongETag(data, false)
	}
	w.Header().Set("ETag", etag)

	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	//nolint:gosec // G705: body is the embedded/dist SPA asset served with explicit Content-Type and nosniff
	_, _ = w.Write(body)
}

// gzipFor returns the cached gzip representation for name, computing it once per process.
func (h *spaHandler) gzipFor(name string, data []byte) (string, []byte) {
	if cached, ok := h.gzipCache.Load(name); ok {
		rep := cached.(gzipRepresentation)
		return rep.etag, rep.data
	}

	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return strongETag(data, false), data
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return strongETag(data, false), data
	}
	if err := zw.Close(); err != nil {
		return strongETag(data, false), data
	}
	compressed := buf.Bytes()
	rep := gzipRepresentation{
		// The -gzip suffix keeps the encoded representation from ever colliding with the identity
		// one in a shared cache.
		etag: strongETag(compressed, true),
		data: compressed,
	}
	h.gzipCache.Store(name, rep)
	return rep.etag, rep.data
}

// strongETag derives a content-addressed validator; the gzip variant is suffixed so the two
// representations never share a tag.
func strongETag(data []byte, gzipped bool) string {
	sum := sha256.Sum256(data)
	tag := `"sha256-` + hex.EncodeToString(sum[:])
	if gzipped {
		tag += "-gzip"
	}
	return tag + `"`
}

// etagMatches implements If-None-Match for a single strong validator, tolerating weak prefixes
// and comma-separated lists.
func etagMatches(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		// RFC 9110 §13.1.2: "*" matches any current representation, which for a GET/HEAD of an
		// existing resource means 304 (§13.2.2). Callers only reach this check after a
		// representation has been resolved, so a missing asset still 404s before evaluation.
		if candidate == "*" {
			return true
		}
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == etag {
			return true
		}
	}
	return false
}

// acceptsGzip reports whether the Accept-Encoding header advertises gzip support.
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		encoding, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(encoding), "gzip") {
			continue
		}
		// A quality weight must be compared numerically: "q=0" is a refusal, but a substring
		// test would also match the positive "q=0.5" and wrongly drop compression.
		if qualityExplicitlyZero(params) {
			continue
		}
		return true
	}
	return false
}

// qualityExplicitlyZero reports whether the parameters carry an exact q=0 weight.
func qualityExplicitlyZero(params string) bool {
	for _, param := range strings.Split(params, ";") {
		name, value, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "q") {
			continue
		}
		weight, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return false
		}
		return weight <= 0
	}
	return false
}

func cacheControlFor(clean string) string {
	if clean == "assets" || strings.HasPrefix(clean, "assets/") {
		return immutableCacheControl
	}
	return revalidateCacheControl
}

func isAssetExt(ext string) bool {
	_, ok := staticAssetExts[ext]
	return ok
}

func isCompressibleExt(ext string) bool {
	_, ok := compressibleExts[ext]
	return ok
}

func isReservedPath(p string) bool {
	for _, prefix := range []string{"/api", "/actors", "/dapr", "/healthz"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

func serveUnbuiltFallback(w http.ResponseWriter, r *http.Request) {
	if r == nil || r.URL == nil {
		http.NotFound(w, r)
		return
	}
	if isReservedPath(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data := []byte(unbuiltFallbackHTML)
	w.Header().Set("Content-Type", detectMIME("index.html", data))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = bytes.NewReader(data).WriteTo(w)
}

func detectMIME(name string, data []byte) string {
	ext := strings.ToLower(path.Ext(name))
	if ct, ok := explicitMIMETypes[ext]; ok {
		return ct
	}
	if ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	return http.DetectContentType(data)
}
