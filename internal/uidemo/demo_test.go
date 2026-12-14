package uidemo_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/uidemo"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func b64Node(addr string) string {
	return url.PathEscape(addr)
}

func TestMemBlobStoreLifecycleAndVerification(t *testing.T) {
	ctx := context.Background()
	store := uidemo.NewMemBlobStore()

	payload := []byte("hello sofa ui demo")
	meta, err := store.Put(ctx, "demo/test.txt", bytes.NewReader(payload), "")
	require.NoError(t, err)
	assert.Equal(t, "demo/test.txt", meta.Key)
	assert.Equal(t, int64(len(payload)), meta.SizeBytes)
	assert.True(t, blob.IsValidSHA256Hex(meta.SHA256))

	// Digest mismatch on Put is rejected.
	_, err = store.Put(ctx, "demo/bad.txt", bytes.NewReader(payload), strings.Repeat("0", 64))
	require.ErrorIs(t, err, blob.ErrDigestMismatch)

	// Stat & Get with verified digest.
	stat, err := store.Stat(ctx, "demo/test.txt")
	require.NoError(t, err)
	assert.Equal(t, meta.SHA256, stat.SHA256)

	rc, gotMeta, err := store.Get(ctx, "demo/test.txt", meta.SHA256)
	require.NoError(t, err)
	gotBytes, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, payload, gotBytes)
	assert.Equal(t, meta.SHA256, gotMeta.SHA256)

	// Wrong digest on Get fails.
	_, _, err = store.Get(ctx, "demo/test.txt", strings.Repeat("f", 64))
	require.ErrorIs(t, err, blob.ErrDigestMismatch)

	// DeletePrefix removes matching keys.
	_, err = store.Put(ctx, "demo/sub/a.txt", bytes.NewReader([]byte("a")), "")
	require.NoError(t, err)
	require.NoError(t, store.DeletePrefix(ctx, "demo/"))
	_, err = store.Stat(ctx, "demo/test.txt")
	require.ErrorIs(t, err, blob.ErrNotFound)
}

func startTestDemoServer(t *testing.T, liveLogs bool, interval time.Duration) (*uidemo.DemoServer, string) {
	t.Helper()
	ctx := context.Background()
	ds, err := uidemo.NewServer(uidemo.Options{
		Addr:        "127.0.0.1:0",
		LiveLogs:    liveLogs,
		LogInterval: interval,
	})
	require.NoError(t, err)
	require.NoError(t, ds.Start(ctx))
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = ds.Stop(stopCtx)
	})
	return ds, "http://" + ds.Addr()
}

func getJSON[T any](t *testing.T, url string) T {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "GET %s failed: %s", url, string(body))
	var out T
	require.NoError(t, json.Unmarshal(body, &out))
	return out
}

func TestDemoServerPresetRunsAndDAGInvariants(t *testing.T) {
	_, baseURL := startTestDemoServer(t, false, 0)

	// /healthz and SPA root return 200.
	healthResp, err := http.Get(baseURL + "/healthz")
	require.NoError(t, err)
	_ = healthResp.Body.Close()
	assert.Equal(t, http.StatusOK, healthResp.StatusCode)

	rootResp, err := http.Get(baseURL + "/")
	require.NoError(t, err)
	_ = rootResp.Body.Close()
	assert.Equal(t, http.StatusOK, rootResp.StatusCode)

	// ListRuns returns at least 5 preset runs.
	listResp := getJSON[struct {
		Runs []run.RunSummary `json:"runs"`
	}](t, baseURL+"/api/v1/runs")
	require.GreaterOrEqual(t, len(listResp.Runs), 5)

	runIDs := map[string]bool{}
	for _, r := range listResp.Runs {
		runIDs[r.RunID] = true
	}
	assert.True(t, runIDs[uidemo.RunIDStage12])
	assert.True(t, runIDs[uidemo.RunIDComplex])
	assert.True(t, runIDs[uidemo.RunIDScale])
	assert.True(t, runIDs[uidemo.RunIDInteractive])
	assert.True(t, runIDs[uidemo.RunIDDiverged])

	// Validate DAG invariants across every preset run: all depends_on targets exist, every node is queryable.
	for _, r := range listResp.Runs {
		detail := getJSON[struct {
			Run   run.RunSummary       `json:"run"`
			Nodes []run.NodeRunSummary `json:"nodes"`
		}](t, baseURL+"/api/v1/runs/"+r.RunID)
		require.NotEmpty(t, detail.Nodes, "run %s has no nodes", r.RunID)

		nodeSet := make(map[string]run.NodeRunSummary, len(detail.Nodes))
		for _, n := range detail.Nodes {
			key := n.CanonicalAddress
			if key == "" {
				key = n.Address
			}
			nodeSet[key] = n
		}
		for _, n := range detail.Nodes {
			for _, dep := range n.DependsOn {
				assert.Contains(t, nodeSet, dep, "run %s node %s depends on missing %s", r.RunID, n.CanonicalAddress, dep)
			}
			if n.ParentDynamicAddr != "" {
				assert.Contains(t, nodeSet, n.ParentDynamicAddr, "run %s node %s parent %s missing", r.RunID, n.CanonicalAddress, n.ParentDynamicAddr)
			}
		}
	}

	// Scale run must have >= 30 nodes including >6 homogeneous SUCCEEDED dynamic children for compound folding.
	scaleDetail := getJSON[struct {
		Nodes []run.NodeRunSummary `json:"nodes"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDScale)
	assert.GreaterOrEqual(t, len(scaleDetail.Nodes), 30)
	succeededChildrenByParent := map[string]int{}
	for _, n := range scaleDetail.Nodes {
		if n.ParentDynamicAddr != "" && n.Status == node.StatusSucceeded {
			succeededChildrenByParent[n.ParentDynamicAddr]++
		}
	}
	hasCompoundCandidate := false
	for _, count := range succeededChildrenByParent {
		if count > 6 {
			hasCompoundCandidate = true
		}
	}
	assert.True(t, hasCompoundCandidate, "scale run should trigger >6 homogeneous succeeded dynamic slices")
}

func TestDemoServerRichSurfacesLogsVarsHCLPreviewsAndWorkers(t *testing.T) {
	_, baseURL := startTestDemoServer(t, false, 0)

	// 1. Multi-epoch logs + tail_lines + explicit epoch on interactive run's running node.
	nodeParam := b64Node(uidemo.InteractiveRunningNode)
	logsResp, err := http.Get(baseURL + "/api/v1/runs/" + uidemo.RunIDInteractive + "/nodes/" + nodeParam + "/logs?tail_lines=50")
	require.NoError(t, err)
	logBody, err := io.ReadAll(logsResp.Body)
	_ = logsResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, logsResp.StatusCode, string(logBody))
	assert.GreaterOrEqual(t, strings.Count(strings.TrimSpace(string(logBody)), "\n")+1, 50)

	epoch1Resp, err := http.Get(baseURL + "/api/v1/runs/" + uidemo.RunIDInteractive + "/nodes/" + nodeParam + "/logs?epoch=1")
	require.NoError(t, err)
	_ = epoch1Resp.Body.Close()
	assert.Equal(t, http.StatusOK, epoch1Resp.StatusCode)

	// 2. Real .sofaplan vars projection & node HCL extraction.
	varsResp := getJSON[struct {
		RunID string `json:"run_id"`
		Vars  []struct {
			Name      string `json:"name"`
			Sensitive bool   `json:"sensitive"`
		} `json:"vars"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/vars")
	assert.Equal(t, uidemo.RunIDInteractive, varsResp.RunID)
	require.NotEmpty(t, varsResp.Vars)

	hclResp := getJSON[run.NodeHCLResponse](t, baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/nodes/"+nodeParam+"/hcl")
	assert.NotEmpty(t, hclResp.HCL)

	// 3. Artifact preview ticket + sandboxed HTML content + WorkerConfig/QC + decision_request board join.
	runningDetail := getJSON[struct {
		WorkerConfig *node.WorkerConfigSummary `json:"worker_config"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/nodes/"+nodeParam)
	require.NotNil(t, runningDetail.WorkerConfig, "expected rich worker_config on running node")
	require.NotNil(t, runningDetail.WorkerConfig.QC, "expected QC config block")
	assert.NotEmpty(t, runningDetail.WorkerConfig.QC.Criteria)
	assert.NotEmpty(t, runningDetail.WorkerConfig.QC.Gatekeepers)
	assert.NotNil(t, runningDetail.WorkerConfig.Sandbox)
	assert.NotEmpty(t, runningDetail.WorkerConfig.Fallbacks)

	waitingBoard := getJSON[struct {
		Conversation []struct {
			Kind   string `json:"kind"`
			CardID string `json:"card_id"`
		} `json:"conversation"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/nodes/"+b64Node(uidemo.InteractiveWaitingNode)+"/messages")
	hasDecisionRequestEntry := false
	for _, entry := range waitingBoard.Conversation {
		if entry.Kind == "decision_request" && entry.CardID == "dec-sec-csp-01" {
			hasDecisionRequestEntry = true
			break
		}
	}
	assert.True(t, hasDecisionRequestEntry, "expected decision_request conversation entry for NodeInlinePanel join")

	nodeDetail := getJSON[struct {
		Summary run.NodeRunSummary `json:"summary"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/nodes/"+b64Node(uidemo.InteractiveWaitingNode))
	require.NotEmpty(t, nodeDetail.Summary.Artifacts)
	artID := nodeDetail.Summary.Artifacts[0].ID

	ticketResp, err := http.Post(baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/artifacts/"+artID+"/preview-ticket", "application/json", nil)
	require.NoError(t, err)
	var ticket struct {
		Ticket string `json:"ticket"`
	}
	require.NoError(t, json.NewDecoder(ticketResp.Body).Decode(&ticket))
	_ = ticketResp.Body.Close()
	require.Equal(t, http.StatusOK, ticketResp.StatusCode)
	require.NotEmpty(t, ticket.Ticket)

	artContentResp, err := http.Get(baseURL + "/api/v1/runs/" + uidemo.RunIDInteractive + "/artifacts/" + artID + "/content?ticket=" + ticket.Ticket)
	require.NoError(t, err)
	_ = artContentResp.Body.Close()
	assert.Equal(t, http.StatusOK, artContentResp.StatusCode)

	// 4. Decision widget ticket + CSP sandboxed widget HTML.
	decisions := getJSON[struct {
		Decisions []node.DecisionCard `json:"decisions"`
	}](t, baseURL+"/api/v1/decisions")
	require.NotEmpty(t, decisions.Decisions)
	var widgetCard *node.DecisionCard
	for i := range decisions.Decisions {
		if decisions.Decisions[i].HasWidget && decisions.Decisions[i].Status == node.DecisionStatusPending {
			widgetCard = &decisions.Decisions[i]
			break
		}
	}
	require.NotNil(t, widgetCard, "expected at least one pending decision card with an HTML widget")

	wtResp, err := http.Post(baseURL+"/api/v1/runs/"+widgetCard.RunID+"/decisions/"+widgetCard.CardID+"/widget-ticket", "application/json", nil)
	require.NoError(t, err)
	var wt struct {
		Ticket string `json:"ticket"`
	}
	require.NoError(t, json.NewDecoder(wtResp.Body).Decode(&wt))
	_ = wtResp.Body.Close()
	require.Equal(t, http.StatusOK, wtResp.StatusCode)
	require.NotEmpty(t, wt.Ticket)

	widgetContentResp, err := http.Get(baseURL + "/api/v1/runs/" + widgetCard.RunID + "/decisions/" + widgetCard.CardID + "/widget?ticket=" + wt.Ticket)
	require.NoError(t, err)
	_ = widgetContentResp.Body.Close()
	assert.Equal(t, http.StatusOK, widgetContentResp.StatusCode)
	assert.Contains(t, widgetContentResp.Header.Get("Content-Security-Policy"), "sandbox allow-scripts")

	// 5. Workers fleet view populated with GPU/drain/pending claims, plus QC runtime round on scale events node.
	scaleEventsDetail := getJSON[struct {
		QCSession *server.NodeSessionDetail `json:"qc_session"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDScale+"/nodes/"+b64Node("module.services.worker.events"))
	require.NotNil(t, scaleEventsDetail.QCSession)
	require.NotNil(t, scaleEventsDetail.QCSession.Runtime, "expected qc_session.runtime derived from JSONL logs")
	assert.Equal(t, 2, scaleEventsDetail.QCSession.Runtime.Round)
	assert.NotNil(t, scaleEventsDetail.QCSession.Runtime.Usage)

	workers := getJSON[server.WorkersResponse](t, baseURL+"/api/v1/workers")
	require.GreaterOrEqual(t, len(workers.Workers), 3)
	assert.NotNil(t, workers.ActiveDrain)
	assert.NotEmpty(t, workers.PendingClaims)
}

func TestDemoServerInteractiveMutationsAndWebSocketEvents(t *testing.T) {
	_, baseURL := startTestDemoServer(t, true, 80*time.Millisecond)
	wsURL := strings.Replace(baseURL, "http://", "ws://", 1) + "/api/v1/ws?run_id=" + uidemo.RunIDInteractive

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	require.NoError(t, err)
	defer func() { _ = conn.CloseNow() }()

	// Verify live log ticker delivers at least one sofa.daemon.logs event.
	gotLogEvent := false
	for i := 0; i < 10; i++ {
		_, data, readErr := conn.Read(ctx)
		require.NoError(t, readErr)
		var ev server.WSEvent
		require.NoError(t, json.Unmarshal(data, &ev))
		if ev.Topic == daemon.EventsTopic {
			gotLogEvent = true
			break
		}
	}
	assert.True(t, gotLogEvent, "expected live log event over WebSocket")

	// Post a board message -> appends human message + simulated agent reply.
	msgBody := `{"message":"Please keep the migration backwards-compatible"}`
	postResp, err := http.Post(
		baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/nodes/"+b64Node(uidemo.InteractiveRunningNode)+"/messages",
		"application/json",
		strings.NewReader(msgBody),
	)
	require.NoError(t, err)
	_ = postResp.Body.Close()
	require.Equal(t, http.StatusOK, postResp.StatusCode)

	board := getJSON[struct {
		Conversation []struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
		} `json:"conversation"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/nodes/"+b64Node(uidemo.InteractiveRunningNode)+"/messages")
	require.GreaterOrEqual(t, len(board.Conversation), 2)
	last := board.Conversation[len(board.Conversation)-1]
	assert.Equal(t, "agent_reply", last.Kind)

	// Submit decision answer -> transitions card to ANSWERED.
	decisions := getJSON[struct {
		Decisions []node.DecisionCard `json:"decisions"`
	}](t, baseURL+"/api/v1/decisions?run_id="+uidemo.RunIDInteractive+"&status=PENDING")
	require.NotEmpty(t, decisions.Decisions)
	card := decisions.Decisions[0]
	ansBody, _ := json.Marshal(map[string]any{
		"run_id":          card.RunID,
		"node_addr":       card.NodeAddr,
		"selected_option": card.Options[0],
		"answer_text":     "Approved from demo test",
	})
	respDec, err := http.Post(baseURL+"/api/v1/decisions/"+card.CardID+"/respond", "application/json", bytes.NewReader(ansBody))
	require.NoError(t, err)
	_ = respDec.Body.Close()
	require.Equal(t, http.StatusOK, respDec.StatusCode)

	// Pause & Resume run.
	pauseResp, err := http.Post(baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/pause", "application/json", nil)
	require.NoError(t, err)
	_ = pauseResp.Body.Close()
	assert.Equal(t, http.StatusOK, pauseResp.StatusCode)

	resumeResp, err := http.Post(baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/resume", "application/json", nil)
	require.NoError(t, err)
	_ = resumeResp.Body.Close()
	assert.Equal(t, http.StatusOK, resumeResp.StatusCode)

	// Rerun node increments epoch and serves logs for the new epoch.
	rerunResp, err := http.Post(
		baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/nodes/"+b64Node(uidemo.InteractiveRunningNode)+"/rerun",
		"application/json",
		strings.NewReader(`{"reason":"test rerun"}`),
	)
	require.NoError(t, err)
	var rerunOut run.RerunNodeResp
	require.NoError(t, json.NewDecoder(rerunResp.Body).Decode(&rerunOut))
	_ = rerunResp.Body.Close()
	require.Equal(t, http.StatusOK, rerunResp.StatusCode)
	assert.True(t, rerunOut.Accepted)
	nodeAfter := getJSON[struct {
		Summary run.NodeRunSummary `json:"summary"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDInteractive+"/nodes/"+b64Node(uidemo.InteractiveRunningNode))
	assert.GreaterOrEqual(t, nodeAfter.Summary.CurrentEpoch, uint64(3))
}

func TestDemoServerStage12MidExecutionRunLogsDiaryAndArtifacts(t *testing.T) {
	_, baseURL := startTestDemoServer(t, false, 0)

	// 1. Run detail: RUNNING status, 21 nodes (10 SUCCEEDED, 2 RUNNING, 9 PENDING).
	detail := getJSON[struct {
		Status run.RunStatus        `json:"status"`
		Nodes  []run.NodeRunSummary `json:"nodes"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDStage12)
	assert.Equal(t, run.RunStatusRunning, detail.Status)
	require.Len(t, detail.Nodes, 21)

	counts := map[node.NodeStatus]int{}
	for _, n := range detail.Nodes {
		counts[n.Status]++
	}
	assert.Equal(t, 10, counts[node.StatusSucceeded])
	assert.Equal(t, 2, counts[node.StatusRunning])
	assert.Equal(t, 9, counts[node.StatusPending])

	// 2. Multi-epoch logs + structured Diary checkpoints on RUNNING node worker.s183.
	s183Param := b64Node(uidemo.Stage12RunningNodeA)
	s183Detail := getJSON[struct {
		Summary      run.NodeRunSummary        `json:"summary"`
		Checkpoints  []map[string]any          `json:"checkpoints"`
		Conversation []map[string]any          `json:"conversation"`
		WorkerConfig *node.WorkerConfigSummary `json:"worker_config"`
		QCSession    *server.NodeSessionDetail `json:"qc_session"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDStage12+"/nodes/"+s183Param)
	assert.Equal(t, node.StatusRunning, s183Detail.Summary.Status)
	assert.Equal(t, uint64(2), s183Detail.Summary.CurrentEpoch)
	require.Len(t, s183Detail.Checkpoints, 2)
	require.GreaterOrEqual(t, len(s183Detail.Conversation), 3)
	require.NotNil(t, s183Detail.WorkerConfig)
	require.NotNil(t, s183Detail.QCSession)
	require.NotNil(t, s183Detail.QCSession.Runtime)

	for _, ep := range []string{"1", "2"} {
		resp, err := http.Get(baseURL + "/api/v1/runs/" + uidemo.RunIDStage12 + "/nodes/" + s183Param + "/logs?epoch=" + ep)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		assert.NotEmpty(t, strings.TrimSpace(string(body)))
	}

	// 3. Parallel RUNNING node worker.s185 has logs and checkpoints.
	s185Param := b64Node(uidemo.Stage12RunningNodeB)
	s185Detail := getJSON[struct {
		Summary     run.NodeRunSummary `json:"summary"`
		Checkpoints []map[string]any   `json:"checkpoints"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDStage12+"/nodes/"+s185Param)
	assert.Equal(t, node.StatusRunning, s185Detail.Summary.Status)
	require.Len(t, s185Detail.Checkpoints, 2)

	// 4. Completed node worker.s175 exposes summary.md artifact previewable via ticket.
	s175Detail := getJSON[struct {
		Summary     run.NodeRunSummary `json:"summary"`
		Checkpoints []map[string]any   `json:"checkpoints"`
	}](t, baseURL+"/api/v1/runs/"+uidemo.RunIDStage12+"/nodes/"+b64Node("worker.s175"))
	require.NotEmpty(t, s175Detail.Summary.Artifacts)
	require.Len(t, s175Detail.Checkpoints, 2)
	artID := s175Detail.Summary.Artifacts[0].ID

	ticketResp, err := http.Post(baseURL+"/api/v1/runs/"+uidemo.RunIDStage12+"/artifacts/"+artID+"/preview-ticket", "application/json", nil)
	require.NoError(t, err)
	var ticket struct {
		Ticket string `json:"ticket"`
	}
	require.NoError(t, json.NewDecoder(ticketResp.Body).Decode(&ticket))
	_ = ticketResp.Body.Close()
	require.Equal(t, http.StatusOK, ticketResp.StatusCode)
	require.NotEmpty(t, ticket.Ticket)

	artResp, err := http.Get(baseURL + "/api/v1/runs/" + uidemo.RunIDStage12 + "/artifacts/" + artID + "/content?ticket=" + ticket.Ticket)
	require.NoError(t, err)
	artBody, err := io.ReadAll(artResp.Body)
	_ = artResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, artResp.StatusCode)
	assert.Contains(t, string(artBody), "Slice 175")

	// 5. .sofaplan vars & node HCL extraction work and contain no sensitive local paths/hosts.
	varsRawResp, err := http.Get(baseURL + "/api/v1/runs/" + uidemo.RunIDStage12 + "/vars")
	require.NoError(t, err)
	varsBody, err := io.ReadAll(varsRawResp.Body)
	_ = varsRawResp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, varsRawResp.StatusCode)
	assert.Contains(t, string(varsBody), "work_sandbox_image")
	assert.NotContains(t, string(varsBody), "192.168.")
	assert.NotContains(t, string(varsBody), "C:/Users")

	hclResp := getJSON[run.NodeHCLResponse](t, baseURL+"/api/v1/runs/"+uidemo.RunIDStage12+"/nodes/"+s183Param+"/hcl")
	assert.Contains(t, hclResp.HCL, `worker "s183"`)
}
