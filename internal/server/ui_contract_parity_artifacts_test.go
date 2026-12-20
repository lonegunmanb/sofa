package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/model"
)

type uiArtifactExpectation struct {
	ID      string
	Name    string
	Type    string
	RelPath string
	BlobKey string
	SHA256  string
	Size    int64
}

func TestUIContractParity_TerminalArtifacts(t *testing.T) {
	t.Run("remote nib blobs use browser preview tickets", func(t *testing.T) {
		t.Parallel()
		uiTerminalArtifactsAcrossBoundary(t, true)
	})
	t.Run("local control-plane blobs remain supported", func(t *testing.T) {
		t.Parallel()
		uiTerminalArtifactsAcrossBoundary(t, false)
	})
}

func uiTerminalArtifactsAcrossBoundary(t *testing.T, remote bool) {
	t.Helper()
	h := newUIParityHarness(t)
	uiAssertNoRunArtifacts(t, h)
	refs, expect, fileData, dirHTML, dirNote := uiTerminalArtifactRefs(t, h, remote)

	uiAdoptTerminalArtifactsViaProduction(t, h, refs)
	payload, err := json.Marshal(map[string]any{"status": "SUCCEEDED"})
	require.NoError(t, err)
	require.NoError(t, h.nibSrv.EmitTaskEvent(context.Background(), task.TaskEvent{
		TaskID: uiTaskID, Generation: 5, Attempt: 1, LeaseID: "lease-1", ProcessID: "proc-1",
		AppID: "app-1", RunID: uiRunID, NodeAddr: uiNodeAddr, Epoch: 5,
		Type: "task_succeeded", Payload: payload, CreatedAt: h.fixed,
	}))

	uiAssertRunAndNodeArtifacts(t, h, expect)
	uiAssertArtifactTicketAndContent(t, h, expect["report.txt"], "", fileData, "text/plain")
	uiAssertArtifactTicketAndContent(t, h, expect["bundle"], "", dirHTML, "text/html")
	uiAssertArtifactTicketAndContent(t, h, expect["bundle"], "notes.txt", dirNote, "text/plain")
	uiAssertArtifactAuthorization(t, h)
	uiAssertArtifactBlobOwnership(t, h, remote, expect)
}

func uiTerminalArtifactRefs(
	t *testing.T, h *uiContractHarness, remote bool,
) ([]model.ArtifactRef, map[string]uiArtifactExpectation, []byte, []byte, []byte) {
	t.Helper()
	fileData := []byte("ui contract remote artifact report\n")
	dirHTML := []byte("<html><body>ui contract remote bundle</body></html>")
	dirNote := []byte("remote directory notes\n")
	dirZip := uiZip(t, [][2]string{{"tree/index.html", string(dirHTML)}, {"tree/notes.txt", string(dirNote)}})
	fileKey := "runs/run-1/artifacts/report.txt"
	dirKey := "runs/run-1/artifacts/bundle.zip"
	target := h.local
	if remote {
		target = h.remote
	}
	uiPutBlob(t, target, fileKey, fileData)
	uiPutBlob(t, target, dirKey, dirZip)
	refs := []model.ArtifactRef{
		{Name: "report.txt", Type: "file", RelPath: "report.txt", BlobKey: fileKey,
			Digest: uiSHA256(fileData), SizeBytes: int64(len(fileData))},
		{Name: "bundle", Type: "directory", RelPath: "bundle", BlobKey: dirKey,
			Digest: uiSHA256(dirZip), SizeBytes: int64(len(dirZip))},
	}
	expect := map[string]uiArtifactExpectation{
		"report.txt": {ID: "report.txt", Name: "report.txt", Type: "file", RelPath: "report.txt",
			BlobKey: fileKey, SHA256: uiSHA256(fileData), Size: int64(len(fileData))},
		"bundle": {ID: "bundle", Name: "bundle", Type: "directory", RelPath: "bundle",
			BlobKey: dirKey, SHA256: uiSHA256(dirZip), Size: int64(len(dirZip))},
	}
	return refs, expect, fileData, dirHTML, dirNote
}

func uiAssertNoRunArtifacts(t *testing.T, h *uiContractHarness) {
	t.Helper()
	status, raw := uiRequest(t, h, http.MethodGet, "/api/v1/runs/run-1", "", true)
	require.Equal(t, http.StatusOK, status, "body=%s", raw)
	runMap := uiJSONMap(t, raw)
	node := uiSliceMap(t, uiSliceField(t, runMap, "nodes"), 0)
	_, hasArtifacts := node["artifacts"]
	require.False(t, hasArtifacts, "run fixture must start without published artifacts: %#v", node)

	status, raw = uiRequest(t, h, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "", true)
	require.Equal(t, http.StatusOK, status, "body=%s", raw)
	detail := uiJSONMap(t, raw)
	_, hasArtifacts = detail["artifacts"]
	require.False(t, hasArtifacts, "node fixture must start without artifacts: %#v", detail)
}

func uiAssertRunAndNodeArtifacts(t *testing.T, h *uiContractHarness, expect map[string]uiArtifactExpectation) {
	t.Helper()
	var runMap, detail map[string]any
	require.Eventually(t, func() bool {
		runMap = uiFetchJSONMap(h, "/api/v1/runs/run-1")
		detail = uiFetchJSONMap(h, "/api/v1/runs/run-1/nodes/worker.a")
		if runMap == nil || detail == nil {
			return false
		}
		nodes, ok := runMap["nodes"].([]any)
		if !ok || len(nodes) == 0 {
			return false
		}
		node, ok := nodes[0].(map[string]any)
		if !ok {
			return false
		}
		runArtifacts, _ := node["artifacts"].([]any)
		detailArtifacts, _ := detail["artifacts"].([]any)
		return runMap["status"] == "SUCCEEDED" && node["status"] == "SUCCEEDED" &&
			detail["status"] == "SUCCEEDED" && len(runArtifacts) == len(expect) &&
			len(detailArtifacts) == len(expect)
	}, 5*time.Second, 10*time.Millisecond, "terminal task event did not propagate through the nib bridge")

	assert.Equal(t, "SUCCEEDED", uiStringField(t, runMap, "status"))
	node := uiSliceMap(t, uiSliceField(t, runMap, "nodes"), 0)
	assert.Equal(t, "SUCCEEDED", uiStringField(t, node, "status"))
	assert.EqualValues(t, 5, node["current_epoch"])
	uiAssertArtifactList(t, uiSliceField(t, node, "artifacts"), expect)

	assert.Equal(t, "SUCCEEDED", uiStringField(t, detail, "status"))
	assert.EqualValues(t, 5, detail["current_epoch"])
	uiAssertArtifactList(t, uiSliceField(t, detail, "artifacts"), expect)
	summary := uiMapField(t, detail, "summary")
	uiAssertArtifactList(t, uiSliceField(t, summary, "artifacts"), expect)
}

func uiAssertArtifactList(t *testing.T, list []any, expect map[string]uiArtifactExpectation) {
	t.Helper()
	require.Len(t, list, len(expect))
	for id, want := range expect {
		art := uiFindMap(list, "id", id)
		require.NotNil(t, art, "artifact %q missing from %#v", id, list)
		assert.Equal(t, want.ID, uiStringField(t, art, "id"))
		assert.Equal(t, want.Name, uiStringField(t, art, "name"))
		assert.Equal(t, want.Type, uiStringField(t, art, "type"))
		assert.Equal(t, want.RelPath, uiStringField(t, art, "rel_path"))
		assert.Equal(t, want.BlobKey, uiStringField(t, art, "blob_key"))
		assert.Equal(t, want.SHA256, uiStringField(t, art, "sha256"))
		assert.EqualValues(t, want.Size, art["size_bytes"])
	}
}

func uiAssertArtifactTicketAndContent(
	t *testing.T, h *uiContractHarness, want uiArtifactExpectation, entry string, body []byte, contentType string,
) {
	t.Helper()
	path := "/api/v1/runs/run-1/artifacts/" + url.PathEscape(want.ID)
	status, raw := uiRequest(t, h, http.MethodPost, path+"/preview-ticket", "", true)
	require.Equal(t, http.StatusOK, status, "body=%s", raw)
	ticketResp := uiJSONMap(t, raw)
	ticket := uiStringField(t, ticketResp, "ticket")
	require.NotEmpty(t, ticket)
	require.NotEmpty(t, uiStringField(t, ticketResp, "expires_at"))

	contentPath := path + "/content?ticket=" + url.QueryEscape(ticket)
	if entry != "" {
		contentPath += "&entry=" + url.QueryEscape(entry)
	}
	status, headers, raw := uiRequestRaw(t, h, http.MethodGet, contentPath, "", false)
	require.Equal(t, http.StatusOK, status, "body=%s", raw)
	assert.Equal(t, body, raw)
	assert.Contains(t, headers.Get("Content-Type"), contentType)
	assert.NotEmpty(t, headers.Get("Content-Security-Policy"))
	assert.Equal(t, "nosniff", headers.Get("X-Content-Type-Options"))
}

func uiAssertArtifactAuthorization(t *testing.T, h *uiContractHarness) {
	t.Helper()
	status, raw := uiRequest(t, h, http.MethodGet, "/api/v1/runs/run-1/artifacts/report.txt/content", "", false)
	require.Equal(t, http.StatusUnauthorized, status, "body=%s", raw)
	status, raw = uiRequest(t, h, http.MethodGet,
		"/api/v1/runs/run-1/artifacts/report.txt/content?ticket=forged", "", false)
	require.Equal(t, http.StatusUnauthorized, status, "body=%s", raw)
	status, raw = uiRequest(t, h, http.MethodPost,
		"/api/v1/runs/run-1/artifacts/report.txt/preview-ticket", "", false)
	require.Equal(t, http.StatusUnauthorized, status, "body=%s", raw)
}

func uiAssertArtifactBlobOwnership(
	t *testing.T, h *uiContractHarness, remote bool, expect map[string]uiArtifactExpectation,
) {
	t.Helper()
	for _, want := range expect {
		localRaw, localOK := h.local.raw(want.BlobKey)
		remoteRaw, remoteOK := h.remote.raw(want.BlobKey)
		if remote {
			require.False(t, localOK, "remote artifact %q must not exist in the control-plane store", want.ID)
			require.True(t, remoteOK, "remote artifact %q missing from nib store", want.ID)
			assert.Equal(t, want.SHA256, uiSHA256(remoteRaw))
			continue
		}
		require.True(t, localOK, "local artifact %q missing from control-plane store", want.ID)
		require.False(t, remoteOK, "local artifact %q must not exist in the nib store", want.ID)
		assert.Equal(t, want.SHA256, uiSHA256(localRaw))
	}
}

// uiAdoptTerminalArtifactsViaProduction publishes a real nib terminal receipt and runs the
// production RunActor observation/adoption pass (pin -> persist -> AckTaskTerminal) so run and
// node artifact metadata can only come from receipt adoption rather than fixture pre-injection.
func uiAdoptTerminalArtifactsViaProduction(t *testing.T, h *uiContractHarness, refs []model.ArtifactRef) {
	t.Helper()
	h.tasks.set(task.GetTaskResp{
		Found: true, Status: model.TaskStatusSucceeded, Generation: 5, Attempt: 1,
		LeaseID: "lease-1", ProcessID: "proc-1", AppID: "app-1", ControlVersion: 1,
		Terminal: &task.TerminalReceipt{
			TaskID: uiTaskID, Generation: 5, Status: model.TaskStatusSucceeded,
			ArtifactRefs: append([]model.ArtifactRef(nil), refs...), FinishedAt: h.fixed,
		},
	})
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	require.NoError(t, sm.Set(ctx, "run_actor_v1", map[string]any{
		"run_id": uiRunID, "status": run.RunStatusRunning,
		"created_at": h.fixed, "updated_at": h.fixed,
		"nodes": map[string]any{uiNodeAddr: map[string]any{
			"address": uiNodeAddr, "canonical_address": uiNodeAddr, "kind": "worker",
			"status": run.StatusRunning, "current_epoch": 5, "generation": 5,
			"task_id": uiTaskID, "work_branch": "run-1/worker.a", "commit_sha": uiCommitSHA(),
		}},
	}))
	require.NoError(t, sm.Save(ctx))
	pins := artifact.NewMemoryPinStore()
	actor := run.NewRunActor(run.RunOptions{
		NibClient:      h.client,
		ArtifactPinner: run.NewRunArtifactPinner(pins),
		Clock:          func() time.Time { return h.fixed },
	})
	actor.SetID(uiRunID)
	actor.SetStateManager(sm)
	h.backend.setRunActor(actor)
	require.NoError(t, actor.ReconcileNibTerminalReceipts(ctx))
	state, err := actor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusSucceeded, state.Status)
	require.Len(t, state.PublishedArtifacts, len(refs))
	if len(state.Nodes) > 0 {
		require.Len(t, state.Nodes[0].Artifacts, len(refs))
	}
}
