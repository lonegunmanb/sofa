package server

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestUIContractParity_Adversarial(t *testing.T) {
	t.Parallel()
	t.Run("authed routes fail closed for absent and wrong credentials", func(t *testing.T) {
		t.Parallel()
		h := newUIParityHarness(t)
		cases := []struct{ method, path string }{
			{http.MethodGet, "/api/v1/runs/" + uiRunID},
			{http.MethodGet, "/api/v1/runs/" + uiRunID + "/nodes/" + uiNodeAddr},
			{http.MethodGet, "/api/v1/decisions"},
			{http.MethodGet, "/api/v1/workers"},
			{http.MethodGet, "/api/v1/runs/" + uiRunID + "/nodes/" + uiNodeAddr + "/sidecar-ask"},
		}
		for _, tc := range cases {
			uiAssertRouteRejectsBadCredentials(t, h, tc.method, tc.path)
		}
	})
	t.Run("artifact preview tickets cannot cross run or artifact scope", func(t *testing.T) {
		t.Parallel()
		uiAssertArtifactTicketScope(t, newUIParityHarness(t))
	})
	t.Run("stale lower-generation task replay cannot regress terminal REST state", func(t *testing.T) {
		t.Parallel()
		uiAssertStaleReplayDoesNotRegress(t, newUIParityHarness(t))
	})
	t.Run("multi-byte UTF-8 board text round trips through REST and persistence", func(t *testing.T) {
		t.Parallel()
		uiAssertUnicodeBoardRoundTrip(t, newUIParityHarness(t))
	})
	t.Run("empty decision center returns arrays instead of null", func(t *testing.T) {
		t.Parallel()
		h := newUIParityHarness(t)
		status, raw := uiRequest(t, h, http.MethodGet, "/api/v1/decisions", "", true)
		require.Equal(t, http.StatusOK, status, "body=%s", raw)
		resp := uiJSONMap(t, raw)
		require.Empty(t, uiSliceField(t, resp, "decisions"))

		status, raw = uiRequest(t, h, http.MethodGet, "/api/v1/decisions?count_only=true", "", true)
		require.Equal(t, http.StatusOK, status, "body=%s", raw)
		require.EqualValues(t, 0, uiJSONMap(t, raw)["count"])
	})
}

func uiAssertRouteRejectsBadCredentials(t *testing.T, h *uiContractHarness, method, path string) {
	t.Helper()
	status, raw := uiRequest(t, h, method, path, "", false)
	require.Equal(t, http.StatusUnauthorized, status, "missing credentials %s %s body=%s", method, path, raw)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, h.baseURL+path, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer wrong-token")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, "wrong credentials %s %s body=%s", method, path, body)
}

func uiAssertArtifactTicketScope(t *testing.T, h *uiContractHarness) {
	t.Helper()
	body := []byte("scoped artifact bytes\n")
	key := "runs/run-1/artifacts/report.txt"
	uiPutBlob(t, h.local, key, body)
	uiAdoptTerminalArtifactsViaProduction(t, h, []model.ArtifactRef{{
		Name: "report.txt", Type: "file", RelPath: "report.txt", BlobKey: key,
		Digest: uiSHA256(body), SizeBytes: int64(len(body)),
	}})
	status, raw := uiRequest(t, h, http.MethodPost,
		"/api/v1/runs/"+uiRunID+"/artifacts/report.txt/preview-ticket", "", true)
	require.Equal(t, http.StatusOK, status, "body=%s", raw)
	ticket := url.QueryEscape(uiStringField(t, uiJSONMap(t, raw), "ticket"))

	for _, wrongPath := range []string{
		"/api/v1/runs/run-2/artifacts/report.txt/content?ticket=" + ticket,
		"/api/v1/runs/" + uiRunID + "/artifacts/bundle/content?ticket=" + ticket,
	} {
		status, raw = uiRequest(t, h, http.MethodGet, wrongPath, "", false)
		require.Equal(t, http.StatusUnauthorized, status, "cross-scope path=%s body=%s", wrongPath, raw)
	}
	status, raw = uiRequest(t, h, http.MethodGet,
		"/api/v1/runs/"+uiRunID+"/artifacts/report.txt/content?ticket="+ticket, "", false)
	require.Equal(t, http.StatusOK, status, "body=%s", raw)
	require.Equal(t, body, raw)
}

func uiAssertStaleReplayDoesNotRegress(t *testing.T, h *uiContractHarness) {
	t.Helper()
	uiSetLifecycleTask(t, h, 5, 1, "lease-1", model.TaskStatusSucceeded, "")
	uiEmitLifecycleEvent(t, h, 5, 1, "lease-1", "sofa.worker.outcome",
		uiOutcomePayload(model.TaskStatusSucceeded, "succeeded", "", 5, 1))
	uiAssertRunNodeSnapshot(t, h, run.StatusSucceeded, 5, "")

	uiEnsureLifecycleTask(t, h, 4, 1, "lease-old", model.TaskStatusRunning, "")
	uiEmitLifecycleEvent(t, h, 4, 1, "lease-old", "task_started", nil)
	uiAssertRunNodeSnapshot(t, h, run.StatusSucceeded, 5, "")
}

func uiAssertUnicodeBoardRoundTrip(t *testing.T, h *uiContractHarness) {
	t.Helper()
	uiSeedCheckpointTimeline(t, h, 10)
	text := "请检查 🧪 café <tag>&\"quote\""
	post := uiPostBoardMessage(t, h, map[string]any{
		"message": text, "target": "both", "wait_for_confirmation": true,
	})
	uiAssertBoardPostResp(t, post, "both", true, 1, 5)
	id := uiStringField(t, post, "id")

	status, raw := uiRequest(t, h, http.MethodGet,
		"/api/v1/runs/"+uiRunID+"/nodes/"+uiNodeAddr+"/messages", "", true)
	require.Equal(t, http.StatusOK, status, "body=%s", raw)
	entry := uiSliceMap(t, uiSliceField(t, uiJSONMap(t, raw), "conversation"), 0)
	require.Equal(t, id, uiStringField(t, entry, "id"))
	require.Equal(t, text, uiStringField(t, entry, "text"))
	require.Equal(t, "human_message", uiStringField(t, entry, "kind"))

	rawBoard, board := uiReadPersistedBoard(t, h)
	require.True(t, strings.Contains(string(rawBoard), "next_timeline_seq"))
	require.Len(t, board.Interjections, 1)
	require.Equal(t, text, board.Interjections[0].Message)
	require.Len(t, board.Conversation, 1)
	require.Equal(t, text, board.Conversation[0].Text)
	uiAssertBoardProjection(t, h, 1, id, 1)
}
