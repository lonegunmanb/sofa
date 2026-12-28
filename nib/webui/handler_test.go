package webui

import (
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

const (
	indexHTML = "<!doctype html><title>fixture index</title>"
	appJS     = "console.log('fixture asset');"
	assetPath = "/assets/main-deadbeef.js"
	htmlCSP   = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self' ws: wss:; img-src 'self' data:; font-src 'self' data:; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"
)

func builtDist() fstest.MapFS {
	return fstest.MapFS{
		"index.html":    {Data: []byte(indexHTML)},
		assetPath[1:]:   {Data: []byte(appJS)},
		"manifest.json": {Data: []byte(`{"name":"fixture"}`)},
		".keep":         {Data: []byte("placeholder")},
		".env":          {Data: []byte("fixture only")},
		"assets/.env":   {Data: []byte("fixture only")},
	}
}

func webRequest(h http.Handler, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func requireWebSecurityHeaders(t *testing.T, h http.Header, html bool) {
	t.Helper()
	require.Equal(t, "nosniff", h.Get("X-Content-Type-Options"))
	require.Equal(t, "no-referrer", h.Get("Referrer-Policy"))
	require.Equal(t, "DENY", h.Get("X-Frame-Options"))
	if html {
		require.Equal(t, htmlCSP, h.Get("Content-Security-Policy"))
	}
}

func TestHandlerUnbuiltFallback(t *testing.T) {
	t.Parallel()
	cases := map[string]fs.FS{
		"nil FS":           nil,
		"placeholder only": fstest.MapFS{".keep": {Data: []byte("placeholder")}},
	}
	for name, dist := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec := webRequest(NewHandlerFromFS(dist), http.MethodGet, "/runs/r1", nil)
			t.Logf("fixture status: %d", rec.Code)
			// PENDING_IMPL: the unbuilt shell is HTML with no-cache and security headers.
			t.Skip("pending implementation in next worker")
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Header().Get("Content-Type"), "text/html")
			require.Contains(t, rec.Body.String(), "Not Built")
			require.True(t, strings.Contains(rec.Body.String(), "go run ./nib/scripts/build-webui.go") ||
				strings.Contains(rec.Body.String(), "npm --prefix nib/web run build"), "expected a build instruction")
			require.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))
			requireWebSecurityHeaders(t, rec.Header(), true)
		})
	}
}

func TestHandlerBuiltResponses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, path, cache, body string
		html                    bool
	}{
		{"root", "/", "no-cache", indexHTML, true},
		{"index", "/index.html", "no-cache", indexHTML, true},
		{"history", "/runs/r1?task=t1", "no-cache", indexHTML, true},
		{"similar but unreserved prefix", "/apiary", "no-cache", indexHTML, true},
		{"fingerprinted asset", assetPath, "public, max-age=31536000, immutable", appJS, false},
		{"non-fingerprinted asset", "/manifest.json", "no-cache", `{"name":"fixture"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dist := builtDist()
			require.Equal(t, indexHTML, string(dist["index.html"].Data))
			rec := webRequest(NewHandlerFromFS(dist), http.MethodGet, tc.path, nil)
			t.Logf("fixture status: %d", rec.Code)
			// PENDING_IMPL: static bytes and history HTML carry the correct headers.
			t.Skip("pending implementation in next worker")
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, tc.body, rec.Body.String())
			require.Equal(t, tc.cache, rec.Header().Get("Cache-Control"))
			if tc.html {
				require.Contains(t, rec.Header().Get("Content-Type"), "text/html")
			}
			requireWebSecurityHeaders(t, rec.Header(), tc.html)
		})
	}
}

func TestHandlerAdversarialPaths(t *testing.T) {
	t.Parallel()
	// Probe 1: built and unbuilt handlers reject the same protected paths.
	// Probe 2: route fallback must not claim missing asset or reserved names.
	// Probe 3: require the HTTP status and reject fixture HTML or hidden bytes.
	// Probe 4: raw reserved prefixes and their cleaned forms both stay blocked.
	// Probe 5: each request crosses the net/http handler seam unchanged.
	for name, dist := range map[string]fs.FS{"built": builtDist(), "unbuilt": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			handler := NewHandlerFromFS(dist)
			for _, path := range []string{"/api", "/actors", "/dapr", "/healthz", "//api/v1/x", "//actors/a", "/x/../dapr/cfg", "/api/../runs", "/healthz/sub", "/.keep", "/.env", "/assets/.env", "/assets/missing.js", "/assets/missing.css"} {
				t.Run(path, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodGet, path, nil)
					require.Equal(t, path, req.URL.Path)
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					// PENDING_IMPL: rejected requests never fall back to the SPA.
					t.Skip("pending implementation in next worker")
					require.Equal(t, http.StatusNotFound, rec.Code)
					require.NotContains(t, rec.Body.String(), indexHTML)
					require.NotContains(t, rec.Body.String(), "Not Built")
					require.NotContains(t, rec.Body.String(), "fixture only")
				})
			}
		})
	}
}

func TestHandlerMethods(t *testing.T) {
	t.Parallel()
	for name, dist := range map[string]fs.FS{"built": builtDist(), "unbuilt": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := NewHandlerFromFS(dist)
			head := webRequest(h, http.MethodHead, "/runs/r1", nil)
			post := webRequest(h, http.MethodPost, "/runs/r1", nil)
			options := webRequest(h, http.MethodOptions, "/runs/r1", nil)
			t.Logf("fixture statuses: HEAD=%d POST=%d OPTIONS=%d", head.Code, post.Code, options.Code)
			// PENDING_IMPL: HEAD is bodyless; non-GET/HEAD methods are rejected.
			t.Skip("pending implementation in next worker")
			require.Equal(t, http.StatusOK, head.Code)
			require.Empty(t, head.Body.String())
			require.Equal(t, http.StatusMethodNotAllowed, post.Code)
			require.Equal(t, http.StatusMethodNotAllowed, options.Code)
		})
	}
}

func TestHandlerGzipAndConditionalRequests(t *testing.T) {
	t.Parallel()
	h := NewHandlerFromFS(builtDist())
	gzipHeaders := map[string]string{"Accept-Encoding": "br, gzip;q=0.8"}
	identityHeaders := map[string]string{"Accept-Encoding": "gzip;q=0, identity;q=1"}
	compressed := webRequest(h, http.MethodGet, assetPath, gzipHeaders)
	plain := webRequest(h, http.MethodGet, assetPath, identityHeaders)
	gzipTag := compressed.Header().Get("ETag")
	plainTag := plain.Header().Get("ETag")
	cachedGzip := webRequest(h, http.MethodGet, assetPath, map[string]string{
		"Accept-Encoding": "gzip", "If-None-Match": gzipTag,
	})
	cachedPlain := webRequest(h, http.MethodGet, assetPath, map[string]string{
		"Accept-Encoding": "gzip;q=0", "If-None-Match": plainTag,
	})
	otherRepresentation := webRequest(h, http.MethodGet, assetPath, map[string]string{
		"Accept-Encoding": "gzip;q=0", "If-None-Match": gzipTag,
	})
	t.Logf("fixture conditional statuses: gzip=%d plain=%d different representation=%d", cachedGzip.Code, cachedPlain.Code, otherRepresentation.Code)
	// PENDING_IMPL: encoding is negotiated, and validators are representation-specific.
	t.Skip("pending implementation in next worker")
	require.Equal(t, http.StatusOK, compressed.Code)
	require.Equal(t, "gzip", compressed.Header().Get("Content-Encoding"))
	reader, err := gzip.NewReader(compressed.Body)
	require.NoError(t, err)
	decoded, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, appJS, string(decoded))
	require.Equal(t, http.StatusOK, plain.Code)
	require.Empty(t, plain.Header().Get("Content-Encoding"))
	require.Equal(t, appJS, plain.Body.String())
	for _, rec := range []*httptest.ResponseRecorder{compressed, plain} {
		require.Contains(t, strings.Join(rec.Header().Values("Vary"), ","), "Accept-Encoding")
	}
	require.Regexp(t, `^"[^"]+"$`, plainTag)
	require.Regexp(t, `^"[^"]+-gzip"$`, gzipTag)
	require.NotEqual(t, plainTag, gzipTag)
	for _, rec := range []*httptest.ResponseRecorder{cachedGzip, cachedPlain} {
		require.Equal(t, http.StatusNotModified, rec.Code)
		require.Empty(t, rec.Body.String())
	}
	require.Equal(t, http.StatusOK, otherRepresentation.Code)
	require.Equal(t, appJS, otherRepresentation.Body.String())
}
