package server_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/server"
)

func TestValidateListenSecurity(t *testing.T) {
	require.NoError(t, server.ValidateListenSecurity("127.0.0.1:8080", "127.0.0.1:9000", "", true))
	require.NoError(t, server.ValidateListenSecurity("[::1]:8080", "[::1]:9000", "", true))
	require.NoError(t, server.ValidateListenSecurity("0.0.0.0:8080", "127.0.0.1:9000", "token", false))

	err := server.ValidateListenSecurity("127.0.0.1:8080", "127.0.0.1:9000", "", false)
	require.ErrorIs(t, err, server.ErrInsecureListenAddr)
	err = server.ValidateListenSecurity("0.0.0.0:8080", "127.0.0.1:9000", "", true)
	require.ErrorIs(t, err, server.ErrInsecureListenAddr)
	err = server.ValidateListenSecurity("127.0.0.1:8080", "0.0.0.0:9000", "token", false)
	require.Error(t, err)
}

func TestPublicAuthRequiresBearerUnlessDevLoopback(t *testing.T) {
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", "", task.SubmitTaskReq{}, nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, "UNAUTHORIZED", decodeResponse[map[string]string](t, rec)["code"])

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", "wrong", task.SubmitTaskReq{}, nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", testAPIToken, task.SubmitTaskReq{}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.submits, 1)

	rec = doJSONRequest(t, h, http.MethodGet, "/healthz", "", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestTokenlessModeRequiresDevModeAndLoopback(t *testing.T) {
	_, err := server.New(server.Config{PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0"})
	require.ErrorIs(t, err, server.ErrInsecureListenAddr)

	_, err = server.New(server.Config{
		PublicAddr:   "0.0.0.0:0",
		InternalAddr: "127.0.0.1:0",
		DevMode:      true,
	})
	require.ErrorIs(t, err, server.ErrInsecureListenAddr)

	registryClient := &fakeRegistryClient{}
	srv := newTestServer(t, server.Config{
		DevMode:  true,
		Registry: registryClient,
	})
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, "/api/v1/workers", "", nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestOriginAntiCSRFRejectsNullAndMismatchedHosts(t *testing.T) {
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", testAPIToken, task.SubmitTaskReq{}, map[string]string{
		"Origin": "null",
	})
	require.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "FORBIDDEN", decodeResponse[map[string]string](t, rec)["code"])

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", testAPIToken, task.SubmitTaskReq{}, map[string]string{
		"Origin": "https://evil.example",
	})
	require.Equal(t, http.StatusForbidden, rec.Code)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", testAPIToken, task.SubmitTaskReq{}, map[string]string{
		"Origin": "http://example.com",
	})
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/ws", testAPIToken, nil, map[string]string{
		"Origin": "null",
	})
	require.Equal(t, http.StatusForbidden, rec.Code)

	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/ws", testAPIToken, nil, map[string]string{
		"Origin": "https://other.example",
	})
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestInternalAppTokenMiddleware(t *testing.T) {
	srv := newTestServer(t, server.Config{AppAPIToken: "app-secret"})
	h := srv.InternalHandler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal", nil))
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	req := httptest.NewRequest(http.MethodGet, "/internal", nil)
	req.Header.Set(common.APITokenKey, "wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	req = httptest.NewRequest(http.MethodGet, "/internal", nil)
	req.Header.Set(common.APITokenKey, "app-secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.NotEqual(t, http.StatusUnauthorized, rec.Code)

	dynamic := newTestServer(t, server.Config{
		AppAPIToken:         "ignored",
		AppAPITokenProvider: func() string { return "rotated" },
	})
	req = httptest.NewRequest(http.MethodGet, "/internal", nil)
	req.Header.Set(common.APITokenKey, "rotated")
	rec = httptest.NewRecorder()
	dynamic.InternalHandler().ServeHTTP(rec, req)
	require.NotEqual(t, http.StatusUnauthorized, rec.Code)
}

func TestInternalMiddlewareRejectsUnexpectedHeaderWhenTokenEmpty(t *testing.T) {
	srv := newTestServer(t, server.Config{})
	req := httptest.NewRequest(http.MethodGet, "/internal", nil)
	req.Header.Set(common.APITokenKey, "unexpected")
	rec := httptest.NewRecorder()
	srv.InternalHandler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	rec = httptest.NewRecorder()
	srv.InternalHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal", nil))
	require.NotEqual(t, http.StatusUnauthorized, rec.Code)
}

func TestPublicRouterDoesNotExposeDaprOrActorRoutes(t *testing.T) {
	srv := newTestServer(t, server.Config{})
	for _, path := range []string{"/actors/TaskActor/t1", "/dapr/config"} {
		rec := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, path, "", nil, nil)
		require.Equal(t, http.StatusNotFound, rec.Code, path)
	}
}

func TestValidateListenSecurityLoopbackZones(t *testing.T) {
	require.NoError(t, server.ValidateListenSecurity("127.0.0.1:1", "", "token", false))
	require.NoError(t, server.ValidateListenSecurity("[::1]:1", "", "token", false))
	err := server.ValidateListenSecurity("", "", "", false)
	require.True(t, errors.Is(err, server.ErrInsecureListenAddr))
	err = server.ValidateListenSecurity("", "", "", true)
	require.True(t, errors.Is(err, server.ErrInsecureListenAddr))
}
