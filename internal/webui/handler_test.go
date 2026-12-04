package webui_test

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/lonegunmanb/sofa/internal/webui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandler_UnbuiltFallbackPage(t *testing.T) {
	unbuiltFS := fstest.MapFS{
		".keep": &fstest.MapFile{Data: []byte("placeholder")},
	}
	h := webui.NewHandlerFromFS(unbuiltFS)

	for _, reqPath := range []string{"/", "/runs/123", "/decisions"} {
		req := httptest.NewRequest(http.MethodGet, reqPath, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		res := rec.Result()
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		_ = res.Body.Close()

		assert.Equal(t, http.StatusOK, res.StatusCode, "path=%s", reqPath)
		assert.Contains(t, res.Header.Get("Content-Type"), "text/html")
		assert.Contains(t, string(body), "go run ./scripts/build-webui.go")
	}
}

func TestHandler_BuiltSPAHistoryFallbackAndStaticMIME(t *testing.T) {
	builtFS := fstest.MapFS{
		"index.html":      &fstest.MapFile{Data: []byte("<!doctype html><html><body>sofa-ui</body></html>")},
		"assets/app.js":   &fstest.MapFile{Data: []byte("console.log('sofa');")},
		"assets/app.css":  &fstest.MapFile{Data: []byte("body { color: #111; }")},
		"assets/logo.svg": &fstest.MapFile{Data: []byte("<svg></svg>")},
		"favicon.ico":     &fstest.MapFile{Data: []byte("ico")},
	}
	h := webui.NewHandlerFromFS(builtFS)

	// SPA History routes fall back to index.html
	for _, route := range []string{"/", "/runs", "/runs/123", "/decisions", "/settings"} {
		req := httptest.NewRequest(http.MethodGet, route, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		res := rec.Result()
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		_ = res.Body.Close()

		assert.Equal(t, http.StatusOK, res.StatusCode, "route=%s", route)
		assert.Contains(t, res.Header.Get("Content-Type"), "text/html")
		assert.Contains(t, string(body), "sofa-ui")
	}

	// Static JS asset served with JavaScript MIME type
	jsReq := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	jsRec := httptest.NewRecorder()
	h.ServeHTTP(jsRec, jsReq)
	assert.Equal(t, http.StatusOK, jsRec.Code)
	jsCT := jsRec.Header().Get("Content-Type")
	assert.True(t,
		assert.ObjectsAreEqual(true, len(jsCT) > 0) &&
			(containsAny(jsCT, "application/javascript", "text/javascript")),
		"expected JS MIME type, got %q", jsCT,
	)
	assert.Equal(t, "console.log('sofa');", jsRec.Body.String())

	// Static CSS asset served with text/css
	cssReq := httptest.NewRequest(http.MethodGet, "/assets/app.css", nil)
	cssRec := httptest.NewRecorder()
	h.ServeHTTP(cssRec, cssReq)
	assert.Equal(t, http.StatusOK, cssRec.Code)
	assert.Contains(t, cssRec.Header().Get("Content-Type"), "text/css")
	assert.Equal(t, "body { color: #111; }", cssRec.Body.String())

	// Missing static asset extension returns 404 (not index.html)
	missingReq := httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil)
	missingRec := httptest.NewRecorder()
	h.ServeHTTP(missingRec, missingReq)
	assert.Equal(t, http.StatusNotFound, missingRec.Code)
}

func TestHandler_NeverInterceptsReservedPrefixes(t *testing.T) {
	builtFS := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte("<html><body>spa</body></html>")},
	}
	h := webui.NewHandlerFromFS(builtFS)

	for _, reserved := range []string{"/api", "/api/v1/unknown", "/actors/foo", "/dapr/config", "/healthz"} {
		req := httptest.NewRequest(http.MethodGet, reserved, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, "reserved=%s", reserved)
	}
}

func TestHandler_NewHandlerEmbeddedSmoke(t *testing.T) {
	h := webui.NewHandler()
	require.NotNil(t, h)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Type"), "text/html")
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && containsFold(s, sub) {
			return true
		}
	}
	return false
}

func containsFold(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		match := true
		for j := 0; j < len(sub); j++ {
			a, b := s[i+j], sub[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// assetsFS is the shared fixture: a built bundle with one JS and one CSS asset.
func assetsFS() fstest.MapFS {
	return fstest.MapFS{
		"index.html":     &fstest.MapFile{Data: []byte("<!doctype html><html><body>sofa-ui</body></html>")},
		"assets/app.js":  &fstest.MapFile{Data: []byte("console.log('sofa-asset-payload');")},
		"assets/app.css": &fstest.MapFile{Data: []byte("body { color: #111; }")},
	}
}

func TestHandler_AssetsAreImmutableAndGzipped(t *testing.T) {
	h := webui.NewHandlerFromFS(assetsFS())

	req := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	res := rec.Result()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	_ = res.Body.Close()

	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, "public, max-age=31536000, immutable", res.Header.Get("Cache-Control"))
	assert.Equal(t, "gzip", res.Header.Get("Content-Encoding"))
	assert.Contains(t, res.Header.Get("Vary"), "Accept-Encoding")
	assert.Equal(t, strconv.Itoa(len(body)), res.Header.Get("Content-Length"))

	gz, err := gzip.NewReader(bytes.NewReader(body))
	require.NoError(t, err, "the body must be a valid gzip stream")
	decoded, err := io.ReadAll(gz)
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	assert.Equal(t, "console.log('sofa-asset-payload');", string(decoded))
}

func TestHandler_IndexETagAnd304(t *testing.T) {
	h := webui.NewHandlerFromFS(assetsFS())

	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/", nil))

	require.Equal(t, http.StatusOK, first.Code)
	etag := first.Header().Get("ETag")
	require.NotEmpty(t, etag, "the SPA entry must carry a strong ETag")
	assert.Regexp(t, `^"sha256-[0-9a-f]{64}"$`, etag)
	assert.Equal(t, "no-cache", first.Header().Get("Cache-Control"))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	res := rec.Result()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	_ = res.Body.Close()

	assert.Equal(t, http.StatusNotModified, res.StatusCode)
	assert.Empty(t, body, "a 304 must carry no body")
}

func TestHandler_MissingAssetStill404(t *testing.T) {
	h := webui.NewHandlerFromFS(assetsFS())

	for _, gzipAccept := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil)
		if gzipAccept {
			req.Header.Set("Accept-Encoding", "gzip")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code, "gzip=%v", gzipAccept)
		assert.NotContains(t, rec.Body.String(), "sofa-ui", "a missing asset must never fall back to the SPA index")
	}
}

func TestHandler_NoGzipWhenNotAccepted(t *testing.T) {
	h := webui.NewHandlerFromFS(assetsFS())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))

	res := rec.Result()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	_ = res.Body.Close()

	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.Empty(t, res.Header.Get("Content-Encoding"))
	assert.Equal(t, "console.log('sofa-asset-payload');", string(body))
	assert.Contains(t, res.Header.Get("Vary"), "Accept-Encoding")
}

func TestHandler_GzipAndIdentityETagsDiffer(t *testing.T) {
	h := webui.NewHandlerFromFS(assetsFS())

	identity := httptest.NewRecorder()
	h.ServeHTTP(identity, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))

	gzReq := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	gzReq.Header.Set("Accept-Encoding", "gzip")
	gzipped := httptest.NewRecorder()
	h.ServeHTTP(gzipped, gzReq)

	require.NotEmpty(t, identity.Header().Get("ETag"))
	require.NotEmpty(t, gzipped.Header().Get("ETag"))
	assert.NotEqual(t, identity.Header().Get("ETag"), gzipped.Header().Get("ETag"),
		"compressed and identity representations must never share an ETag")
}

// TestHandler_IdentityAssetETagTracksOwnBytes guards against an asset inheriting the index
// validator: two handlers sharing an unchanged index but serving different asset bytes must emit
// different validators, so a stale 304 can never leave old asset bytes cached.
func TestHandler_IdentityAssetETagTracksOwnBytes(t *testing.T) {
	index := []byte("<!doctype html><html><body>sofa-ui</body></html>")
	firstFS := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: index},
		"assets/app.js": &fstest.MapFile{Data: []byte("console.log('v1');")},
	}
	secondFS := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: index},
		"assets/app.js": &fstest.MapFile{Data: []byte("console.log('v2');")},
	}

	fetch := func(h http.Handler, ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	first := fetch(webui.NewHandlerFromFS(firstFS), "")
	require.Equal(t, http.StatusOK, first.Code)
	firstETag := first.Header().Get("ETag")
	require.NotEmpty(t, firstETag)
	assert.Equal(t, "console.log('v1');", first.Body.String())

	second := fetch(webui.NewHandlerFromFS(secondFS), firstETag)
	assert.Equal(t, http.StatusOK, second.Code,
		"a changed asset must not be answered with a 304 derived from the index validator")
	assert.Equal(t, "console.log('v2');", second.Body.String())
	assert.NotEqual(t, firstETag, second.Header().Get("ETag"),
		"an identity asset must be validated against its own bytes")

	// Revalidating the same asset revision still yields a 304.
	same := fetch(webui.NewHandlerFromFS(firstFS), firstETag)
	assert.Equal(t, http.StatusNotModified, same.Code)

	// The index validator must remain stable across handler instances with the same index.
	idxETag := func(h http.Handler) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		return rec.Header().Get("ETag")
	}
	assert.Equal(t, idxETag(webui.NewHandlerFromFS(firstFS)), idxETag(webui.NewHandlerFromFS(secondFS)),
		"an unchanged index must keep a stable ETag")
}

// TestHandler_GzipQualityWeights pins the exact-weight classification of Accept-Encoding q values.
func TestHandler_GzipQualityWeights(t *testing.T) {
	cases := []struct {
		name     string
		header   string
		wantGzip bool
	}{
		{name: "plain gzip", header: "gzip", wantGzip: true},
		{name: "q=1", header: "gzip;q=1", wantGzip: true},
		{name: "q=0.5", header: "gzip;q=0.5", wantGzip: true},
		{name: "q=0.001", header: "gzip;q=0.001", wantGzip: true},
		{name: "q=0 refuses", header: "gzip;q=0", wantGzip: false},
		{name: "q=0.000 refuses", header: "gzip;q=0.000", wantGzip: false},
		{name: "upper case Q=0 refuses", header: "gzip;Q=0", wantGzip: false},
		{name: "other encoding does not enable gzip", header: "br, deflate", wantGzip: false},
		{name: "alias gzip with weight", header: "br;q=1, gzip;q=0.3", wantGzip: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
			req.Header.Set("Accept-Encoding", tc.header)
			rec := httptest.NewRecorder()
			webui.NewHandlerFromFS(assetsFS()).ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			if tc.wantGzip {
				assert.Equal(t, "gzip", rec.Header().Get("Content-Encoding"), "header=%q", tc.header)
				return
			}
			assert.Empty(t, rec.Header().Get("Content-Encoding"), "header=%q", tc.header)
			assert.Equal(t, "console.log('sofa-asset-payload');", rec.Body.String())
		})
	}
}

func TestHandler_IfNoneMatchWildcard(t *testing.T) {
	builtFS := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte("<!doctype html><html><body>sofa-ui</body></html>")},
		"assets/app.js": &fstest.MapFile{Data: []byte("console.log('sofa');")},
	}
	h := webui.NewHandlerFromFS(builtFS)

	fetch := func(path, ifNoneMatch string) (*http.Response, []byte) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		res := rec.Result()
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		_ = res.Body.Close()
		return res, body
	}

	// Establish each representation's own validator from an unconditional request.
	indexRes, _ := fetch("/", "")
	require.Equal(t, http.StatusOK, indexRes.StatusCode)
	indexTag := indexRes.Header.Get("ETag")
	assetRes, _ := fetch("/assets/app.js", "")
	require.Equal(t, http.StatusOK, assetRes.StatusCode)
	assetTag := assetRes.Header.Get("ETag")
	require.NotEmpty(t, indexTag)
	require.NotEmpty(t, assetTag)
	require.NotEqual(t, indexTag, assetTag)

	// "*" on an existing SPA representation must yield a bodyless 304 carrying that validator.
	res, body := fetch("/", "*")
	assert.Equal(t, http.StatusNotModified, res.StatusCode)
	assert.Empty(t, body)
	assert.Equal(t, indexTag, res.Header.Get("ETag"))

	// "*" on an existing asset revalidates the asset, not the index.
	res, body = fetch("/assets/app.js", "*")
	assert.Equal(t, http.StatusNotModified, res.StatusCode)
	assert.Empty(t, body)
	assert.Equal(t, assetTag, res.Header.Get("ETag"))

	// "*" must not turn a missing asset into a 304: absence still short-circuits to 404.
	res, _ = fetch("/assets/missing.js", "*")
	assert.Equal(t, http.StatusNotFound, res.StatusCode)

	// Explicit tokens stay exact: an unrelated tag is still a 200 with the full body.
	res, body = fetch("/", `"sha256-unrelated"`)
	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.NotEmpty(t, body)
}
