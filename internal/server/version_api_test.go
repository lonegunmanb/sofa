package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVersionSurface(t *testing.T) {
	srv, err := server.New(server.Config{PublicAddr: "127.0.0.1:0", DevMode: true})
	require.NoError(t, err)

	t.Run("healthz keeps status and adds version", func(t *testing.T) {
		rec := httptest.NewRecorder()
		srv.PublicHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "ok", body["status"])
		assert.Equal(t, version.Version, body["version"])
	})

	t.Run("api v1 version returns full build info", func(t *testing.T) {
		rec := httptest.NewRecorder()
		srv.PublicHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/version", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, version.Info().Version, body["version"])
		assert.Equal(t, version.Info().Commit, body["commit"])
		assert.Equal(t, version.Info().Date, body["date"])
	})
}
