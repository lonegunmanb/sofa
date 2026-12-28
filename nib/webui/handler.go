// Package webui exposes the embedded control plane UI handler.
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
)

//go:embed all:dist
var embedded embed.FS

const (
	immutableCacheControl  = "public, max-age=31536000, immutable"
	revalidateCacheControl = "no-cache"
	contentSecurityPolicy  = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self' ws: wss:; img-src 'self' data:; font-src 'self' data:; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"
)

const unbuiltFallbackHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>nib Web UI — Not Built</title>
  <style>
    body { font-family: system-ui, sans-serif; margin: 0; padding: 3rem 1.5rem; background: #111827; color: #e5e7eb; }
    main { max-width: 640px; margin: 0 auto; padding: 2rem; border: 1px solid #374151; border-radius: 12px; background: #1f2937; }
    code, pre { background: #030712; color: #7dd3fc; }
    pre { padding: 0.9rem 1rem; border-radius: 8px; overflow-x: auto; }
  </style>
</head>
<body>
  <main>
    <h1>nib Web UI — Not Built</h1>
    <p>The frontend bundle in <code>nib/webui/dist</code> is not present. Build and sync the embedded bundle with the Go helper:</p>
    <pre><code>go run ./nib/scripts/build-webui.go</code></pre>
    <p>Or run the frontend build directly; its output remains in <code>nib/web/dist</code> and is not copied into <code>nib/webui/dist</code>:</p>
    <pre><code>npm --prefix nib/web run build</code></pre>
  </main>
</body>
</html>
`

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
	".html":  {},
	".htm":   {},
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

type spaHandler struct {
	distFS fs.FS
	index  []byte
}

// NewHandler returns a handler for the bundled Web UI.
func NewHandler() http.Handler {
	dist, err := fs.Sub(embedded, "dist")
	if err != nil {
		return NewHandlerFromFS(nil)
	}
	return NewHandlerFromFS(dist)
}

// NewHandlerFromFS returns a handler for the supplied distribution directory.
func NewHandlerFromFS(distFS fs.FS) http.Handler {
	if distFS == nil {
		return http.HandlerFunc(serveUnbuiltFallback)
	}
	info, err := fs.Stat(distFS, "index.html")
	if err != nil || info.IsDir() {
		return http.HandlerFunc(serveUnbuiltFallback)
	}
	index, err := fs.ReadFile(distFS, "index.html")
	if err != nil {
		return http.HandlerFunc(serveUnbuiltFallback)
	}
	return &spaHandler{distFS: distFS, index: index}
}

func (h *spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rejectUnsafePath(w, r) || !allowGetHead(w, r) {
		return
	}
	name := cleanResourceName(r.URL.Path)
	if name != "" && name != "." {
		if info, err := fs.Stat(h.distFS, name); err == nil {
			if info.IsDir() {
				http.NotFound(w, r)
				return
			}
			data, readErr := fs.ReadFile(h.distFS, name)
			if readErr != nil {
				http.NotFound(w, r)
				return
			}
			writeWebContent(w, r, name, data, cacheControlFor(name))
			return
		}
		if isAssetRequest(name) && !isRunDetailRoute(name) {
			http.NotFound(w, r)
			return
		}
	}
	writeWebContent(w, r, "index.html", h.index, revalidateCacheControl)
}

func serveUnbuiltFallback(w http.ResponseWriter, r *http.Request) {
	if rejectUnsafePath(w, r) || !allowGetHead(w, r) {
		return
	}
	name := cleanResourceName(r.URL.Path)
	if name != "" && name != "." && isAssetRequest(name) && !isRunDetailRoute(name) {
		http.NotFound(w, r)
		return
	}
	writeWebContent(w, r, "index.html", []byte(unbuiltFallbackHTML), revalidateCacheControl)
}

func rejectUnsafePath(w http.ResponseWriter, r *http.Request) bool {
	if r == nil || r.URL == nil {
		http.NotFound(w, r)
		return true
	}
	raw := r.URL.Path
	cleaned := path.Clean("/" + raw)
	if isReservedPath(raw) || isReservedPath(cleaned) || isHiddenPath(raw) || isHiddenPath(cleaned) {
		http.NotFound(w, r)
		return true
	}
	return false
}

func allowGetHead(w http.ResponseWriter, r *http.Request) bool {
	if r != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

func writeWebContent(w http.ResponseWriter, r *http.Request, name string, data []byte, cacheControl string) {
	contentType := detectMIME(name, data)
	headers := w.Header()
	headers.Set("Cache-Control", cacheControl)
	headers.Set("Vary", "Accept-Encoding")
	setSecurityHeaders(headers, isHTMLMediaType(contentType))
	headers.Set("Content-Type", contentType)

	body := data
	etag := strongETag(data, false)
	if acceptsGzip(strings.Join(r.Header.Values("Accept-Encoding"), ",")) {
		if compressed, err := gzipContent(data); err == nil {
			body = compressed
			etag = strongETag(compressed, true)
			headers.Set("Content-Encoding", "gzip")
		}
	}
	headers.Set("ETag", etag)
	if etagMatches(strings.Join(r.Header.Values("If-None-Match"), ","), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	headers.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	//nolint:gosec // G705: body is a verified embedded asset or the fixed fallback page with explicit MIME type and strict CSP.
	_, _ = w.Write(body)
}

func setSecurityHeaders(headers http.Header, html bool) {
	headers.Set("X-Content-Type-Options", "nosniff")
	headers.Set("Referrer-Policy", "no-referrer")
	headers.Set("X-Frame-Options", "DENY")
	if html {
		headers.Set("Content-Security-Policy", contentSecurityPolicy)
	}
}

func gzipContent(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write(data); err != nil {
		_ = writer.Close()
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func strongETag(data []byte, gzipped bool) string {
	sum := sha256.Sum256(data)
	tag := `"sha256-` + hex.EncodeToString(sum[:])
	if gzipped {
		tag += "-gzip"
	}
	return tag + `"`
}

func etagMatches(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

func acceptsGzip(header string) bool {
	gzipQuality := -1.0
	wildcardQuality := -1.0
	for _, part := range strings.Split(header, ",") {
		encoding, params, _ := strings.Cut(part, ";")
		encoding = strings.ToLower(strings.TrimSpace(encoding))
		if encoding == "" {
			continue
		}
		quality := parseQuality(params)
		switch encoding {
		case "gzip", "x-gzip":
			if quality > gzipQuality {
				gzipQuality = quality
			}
		case "*":
			if quality > wildcardQuality {
				wildcardQuality = quality
			}
		}
	}
	if gzipQuality >= 0 {
		return gzipQuality > 0
	}
	return wildcardQuality > 0
}

func parseQuality(params string) float64 {
	quality := 1.0
	for _, param := range strings.Split(params, ";") {
		name, value, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "q") {
			continue
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || parsed < 0 {
			return 0
		}
		quality = parsed
	}
	return quality
}

func cacheControlFor(name string) string {
	if name == "assets" || strings.HasPrefix(name, "assets/") {
		return immutableCacheControl
	}
	return revalidateCacheControl
}

func isAssetRequest(name string) bool {
	if name == "assets" || strings.HasPrefix(name, "assets/") {
		return true
	}
	_, ok := staticAssetExts[strings.ToLower(path.Ext(name))]
	return ok
}

func isHTMLMediaType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && strings.EqualFold(mediaType, "text/html")
}

func isRunDetailRoute(name string) bool {
	segments := strings.Split(name, "/")
	return len(segments) == 2 && segments[0] == "runs" && segments[1] != ""
}

func cleanResourceName(rawPath string) string {
	return strings.TrimPrefix(path.Clean("/"+rawPath), "/")
}

func isReservedPath(p string) bool {
	for _, prefix := range []string{"/api", "/actors", "/dapr", "/healthz"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

func isHiddenPath(p string) bool {
	for _, segment := range strings.Split(p, "/") {
		if strings.HasPrefix(segment, ".") {
			return true
		}
	}
	return false
}

func detectMIME(name string, data []byte) string {
	ext := strings.ToLower(path.Ext(name))
	if contentType, ok := explicitMIMETypes[ext]; ok {
		return contentType
	}
	if ext != "" {
		if contentType := mime.TypeByExtension(ext); contentType != "" {
			return contentType
		}
	}
	return http.DetectContentType(data)
}
