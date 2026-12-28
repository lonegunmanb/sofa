package server_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/server"
)

func publicWebUIRequest(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	require.Equal(t, path, req.URL.Path)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func requirePublicWebUINotFound(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	require.JSONEq(t, `{"code":"NOT_FOUND","message":"not found"}`, rec.Body.String())
}

func TestPublicWebUIDefaultMount(t *testing.T) {
	t.Parallel()
	s, err := server.New(server.Config{DevMode: true})
	require.NoError(t, err)
	h := s.PublicHandler()
	root := publicWebUIRequest(t, h, "/")
	deep := publicWebUIRequest(t, h, "/runs/r1")
	t.Logf("fixture statuses: root=%d history=%d", root.Code, deep.Code)
	// PENDING_IMPL: the default mount serves the shell at root and for history routes.
	t.Skip("pending implementation in next worker")
	for _, rec := range []*httptest.ResponseRecorder{root, deep} {
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Header().Get("Content-Type"), "text/html")
		require.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))
		require.Contains(t, rec.Body.String(), "nib")
	}
	require.Equal(t, root.Body.String(), deep.Body.String())
}

func TestPublicWebUIAdversarialMount(t *testing.T) {
	t.Parallel()
	// Probe 1: the health route still dispatches after the SPA mount.
	// Probe 2: API, callback, health, and UI paths share one router.
	// Probe 3: independently count custom handler calls to catch dispatch.
	// Probe 4: raw and cleaned path aliases cannot enter the UI.
	// Probe 5: use New and PublicHandler with real net/http requests.
	paths := []struct {
		path string
		json bool
	}{
		{"/api/v1/does-not-exist", true}, {"//api/v1/x", true},
		{"/x/../api/v1/x", true}, {"/api/../runs", true}, {"/api", true},
		{"/actors", false}, {"//actors/a", false}, {"/dapr", false},
		{"/x/../dapr/cfg", false}, {"/healthz/x", false},
	}
	for _, custom := range []bool{false, true} {
		name := "default"
		if custom {
			name = "custom"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			cfg := server.Config{DevMode: true}
			if custom {
				cfg.WebUI = countingWebUI(&calls)
			}
			s, err := server.New(cfg)
			require.NoError(t, err)
			h := s.PublicHandler()
			health := publicWebUIRequest(t, h, "/healthz")
			require.Equal(t, http.StatusOK, health.Code)
			for _, tc := range paths {
				t.Run(tc.path, func(t *testing.T) {
					before := calls
					rec := publicWebUIRequest(t, h, tc.path)
					t.Logf("fixture response: status=%d UI calls before=%d after=%d", rec.Code, before, calls)
					// PENDING_IMPL: reserved paths never dispatch to either WebUI.
					t.Skip("pending implementation in next worker")
					require.Equal(t, before, calls)
					if tc.json {
						requirePublicWebUINotFound(t, rec)
					} else {
						require.Equal(t, http.StatusNotFound, rec.Code)
						require.Contains(t, rec.Header().Get("Content-Type"), "text/plain")
					}
				})
			}
		})
	}
}

func countingWebUI(calls *int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*calls++
		_, _ = w.Write([]byte("custom UI"))
	})
}

func TestPublicWebUICustomAndDisablePrecedence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		disable bool
	}{{"custom", false}, {"disabled", true}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			s, err := server.New(server.Config{
				DevMode: true, WebUI: countingWebUI(&calls), DisableWebUI: tc.disable,
			})
			require.NoError(t, err)
			rec := publicWebUIRequest(t, s.PublicHandler(), "/runs/r1")
			t.Logf("fixture response: status=%d", rec.Code)
			// PENDING_IMPL: the custom mount works only when WebUI is enabled.
			t.Skip("pending implementation in next worker")
			if tc.disable {
				requirePublicWebUINotFound(t, rec)
				require.Zero(t, calls)
			} else {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, "custom UI", rec.Body.String())
				require.Equal(t, 1, calls)
			}
		})
	}
}
