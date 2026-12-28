package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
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

func TestPublicRunAPIDecodesEncodedRunID(t *testing.T) {
	t.Parallel()
	const runID = "build:1@batch"
	runs := server.NewMemoryRunStore(server.RunStoreConfig{})
	_, err := runs.Upsert(context.Background(), client.UpsertRunRequest{RunID: runID, Namespace: "demo"}, true)
	require.NoError(t, err)
	srv := newTestServer(t, server.Config{Runs: runs})
	h := srv.PublicHandler()
	for _, suffix := range []string{"", "/topology"} {
		for _, param := range []string{runID, "build%3A1%40batch"} {
			rec := doJSONRequest(t, h, http.MethodGet, "/api/v1/runs/"+param+suffix, testAPIToken, nil, nil)
			require.Equal(t, http.StatusOK, rec.Code, param+suffix)
			if suffix == "" {
				summary := decodeResponse[client.RunSummary](t, rec)
				require.Equal(t, runID, summary.RunID)
				continue
			}
			topology := decodeResponse[client.RunTopologyResponse](t, rec)
			require.Equal(t, runID, topology.Run.RunID)
		}
	}
	for _, suffix := range []string{"", "/topology"} {
		rec := doJSONRequest(t, h, http.MethodGet, "/api/v1/runs/"+runID+suffix, "", nil, nil)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Equal(t, "UNAUTHORIZED", decodeResponse[map[string]string](t, rec)["code"])
	}
}

func TestPublicWebUIMethodDelegation(t *testing.T) {
	t.Parallel()
	defaultSrv, err := server.New(server.Config{DevMode: true})
	require.NoError(t, err)
	for _, method := range []string{http.MethodPost, http.MethodOptions} {
		rec := doJSONRequest(t, defaultSrv.PublicHandler(), method, "/runs/r1", "", nil, nil)
		require.Equal(t, http.StatusMethodNotAllowed, rec.Code, method)
		require.Equal(t, "GET, HEAD", rec.Header().Get("Allow"), method)
	}

	calls := 0
	custom := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	srv, err := server.New(server.Config{DevMode: true, WebUI: custom})
	require.NoError(t, err)
	h := srv.PublicHandler()
	for _, path := range []string{"/runs/r1", "/unreserved/ui/route"} {
		options := doJSONRequest(t, h, http.MethodOptions, path, "", nil, nil)
		require.Equal(t, http.StatusNoContent, options.Code, path)
	}
	require.Equal(t, 2, calls)
	for _, path := range []string{"/api/v1/missing", "/healthz/missing", "/actors/missing", "/pubsub/nib-worker-shutdown"} {
		before := calls
		rec := doJSONRequest(t, h, http.MethodOptions, path, "", nil, nil)
		require.Equal(t, http.StatusNotFound, rec.Code, path)
		require.Equal(t, before, calls, path)
	}

	disabledCalls := 0
	disabled, err := server.New(server.Config{
		DevMode: true, WebUI: countingWebUI(&disabledCalls), DisableWebUI: true,
	})
	require.NoError(t, err)
	disabledRec := doJSONRequest(t, disabled.PublicHandler(), http.MethodOptions, "/runs/r1", "", nil, nil)
	requirePublicWebUINotFound(t, disabledRec)
	require.Zero(t, disabledCalls)
}
