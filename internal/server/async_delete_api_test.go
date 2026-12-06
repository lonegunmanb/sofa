package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
)

// TestDeleteRunNoWaitQueryIsPlumbed proves the REST surface forwards `no_wait` into the backend and
// returns the async DELETING acknowledgement unchanged.
func TestDeleteRunNoWaitQueryIsPlumbed(t *testing.T) {
	t.Parallel()

	srv, backend, _ := newTestServer(t, nil)
	backend.runs["run-async"] = &run.GetRunStateResp{
		RunID:     "run-async",
		Namespace: "default",
		Status:    run.RunStatusRunning,
	}
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/runs/run-async?no_wait=true", nil)
	req.Header.Set("Authorization", "Bearer test-secret-token-123")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var body run.DeleteRunResp
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.False(t, body.Deleted)
	assert.Equal(t, run.RunStatusDeleting, body.Status)

	backend.mu.Lock()
	defer backend.mu.Unlock()
	require.Len(t, backend.deleteCalls, 1)
	assert.Equal(t, "run-async", backend.deleteCalls[0])
	require.Len(t, backend.deleteNoWaitCalls, 1)
	assert.True(t, backend.deleteNoWaitCalls[0])
}
