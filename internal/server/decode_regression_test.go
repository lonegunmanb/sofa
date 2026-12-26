package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

func TestDecodeSingleJSONRejectsTrailingTokens(t *testing.T) {
	t.Parallel()

	var dst struct {
		A int `json:"a"`
	}
	require.NoError(t, decodeSingleJSON(strings.NewReader(`{"a":1}`), &dst))
	require.Equal(t, 1, dst.A)
	require.Error(t, decodeSingleJSON(strings.NewReader(`{"a":1}{"a":2}`), &dst))
	require.NoError(t, decodeOptionalSingleJSON(strings.NewReader(``), &dst))
	require.Error(t, decodeOptionalSingleJSON(strings.NewReader(`{"a":1} trailing`), &dst))
	require.Error(t, decodeOptionalStrictJSON(strings.NewReader(`{"a":1}{"a":2}`), &dst))
}

func TestDecodeNodeIDParamAvoidsDoubleUnescape(t *testing.T) {
	t.Parallel()

	// Already decoded segment (RawPath == "") must not be double-unescaped.
	reqPlain := httptest.NewRequest(http.MethodGet, "/api/v1/runs/r1/nodes/worker.a", nil)
	rctxPlain := chi.NewRouteContext()
	rctxPlain.URLParams.Add("node_id", "worker.a%20b")
	reqPlain = reqPlain.WithContext(context.WithValue(reqPlain.Context(), chi.RouteCtxKey, rctxPlain))
	require.Equal(t, "worker.a%20b", decodeNodeIDParam(reqPlain))

	// Raw-encoded segment (RawPath != "") unescapes %2F once.
	reqRaw := httptest.NewRequest(http.MethodGet, "/api/v1/runs/r1/nodes/worker.a%2Fb", nil)
	reqRaw.URL.RawPath = "/api/v1/runs/r1/nodes/worker.a%2Fb"
	rctxRaw := chi.NewRouteContext()
	rctxRaw.URLParams.Add("node_id", "worker.a%2Fb")
	reqRaw = reqRaw.WithContext(context.WithValue(reqRaw.Context(), chi.RouteCtxKey, rctxRaw))
	require.Equal(t, "worker.a/b", decodeNodeIDParam(reqRaw))
}
