package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
)

func qcVerdictSummaryJSON(t *testing.T, round int, decision, summary string, issues []runner.QCRoundVerdictIssueSummary, ts time.Time) string {
	t.Helper()
	raw, err := json.Marshal(runner.QCRoundVerdictSummary{
		Round:     round,
		Decision:  decision,
		Summary:   summary,
		Issues:    issues,
		Timestamp: ts,
	})
	require.NoError(t, err)
	return string(raw)
}

func harnessQCVerdictPayload(t *testing.T, round int, summaryJSON string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"kind":         runner.QCVerdictSummaryKind,
		"session_role": "qc",
		"round":        round,
		"result":       json.RawMessage(summaryJSON),
	})
	require.NoError(t, err)
	return string(raw)
}

func TestQCVerdictRework_NibFencedDurabilityAcrossServers(t *testing.T) {
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	at := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	reviseSummary := qcVerdictSummaryJSON(t, 1, "revise", "revise summary", []runner.QCRoundVerdictIssueSummary{
		{ID: "qc-1", Criterion: "c", Code: "N", Severity: "blocker", Message: "fix"},
	}, at)
	passSummary := qcVerdictSummaryJSON(t, 1, "pass", "pass summary", []runner.QCRoundVerdictIssueSummary{}, at.Add(time.Minute))
	revise := nibTaskEventFixture("v1", "task-1", 1, 1, "lease-1", "run-1", "worker.a", 1,
		"harness."+runner.QCVerdictSummaryKind, harnessQCVerdictPayload(t, 1, reviseSummary), at.Add(time.Minute))
	pass := nibTaskEventFixture("v2", "task-1", 1, 1, "lease-1", "run-1", "worker.a", 2,
		"harness."+runner.QCVerdictSummaryKind, harnessQCVerdictPayload(t, 2, passSummary), at.Add(2*time.Minute))

	client := newNibTaskTestClient()
	client.setTask("task-1", &task.GetTaskResp{
		Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 1, LeaseID: "lease-1",
	})
	client.setEvents("task-1", revise, pass)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID:     "run-1",
				Namespace: "default",
				Status:    run.RunStatusRunning,
				Nodes: []run.NodeRunSummary{{
					Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker",
					Status: run.StatusRunning, CurrentEpoch: 2, TaskID: "task-1", Generation: 1,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.a": {RunID: "run-1", NodeAddr: "worker.a", CurrentEpoch: 2},
		},
	}
	srv := newNibTaskTestServer(t, client, backend, store)

	for _, event := range []task.TaskEvent{revise, pass} {
		raw, marshalErr := json.Marshal(event)
		require.NoError(t, marshalErr)
		for replay := 0; replay < 2; replay++ {
			require.NoError(t, srv.HandlePubSubEvent(ctx, task.TopicTaskLogs, raw))
		}
	}

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a/logs", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), runner.QCVerdictSummaryKind)
	assert.Contains(t, rec.Body.String(), "revise summary")
	assert.Contains(t, rec.Body.String(), "pass summary")

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.Len(t, detail.QCVerdicts, 2)
	assert.Equal(t, "revise", detail.QCVerdicts[0].Decision)
	assert.Equal(t, "pass", detail.QCVerdicts[1].Decision)

	records := srv.readDurableQCVerdictRecords(ctx, "run-1", "worker.a")
	require.Len(t, records, 2, "replayed fenced events must dedup by epoch/round")
	assert.Equal(t, uint64(1), records[0].Epoch)
	assert.Equal(t, uint64(2), records[1].Epoch)

	// Recreate the SOFA server against the same durable store with an empty Nib event window.
	recreatedClient := newNibTaskTestClient()
	recreatedClient.setTask("task-1", &task.GetTaskResp{
		Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 1, LeaseID: "lease-1",
	})
	recreated := newNibTaskTestServer(t, recreatedClient, backend, store)
	rec = doNibProxyRequest(t, recreated, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var recreatedDetail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &recreatedDetail))
	require.Len(t, recreatedDetail.QCVerdicts, 2)
	assert.Equal(t, "revise", recreatedDetail.QCVerdicts[0].Decision)
	assert.Equal(t, "pass", recreatedDetail.QCVerdicts[1].Decision)
}

func TestQCVerdictRework_TaskEventResultRestoresLogEventText(t *testing.T) {
	summary := qcVerdictSummaryJSON(t, 1, "pass", "clean", []runner.QCRoundVerdictIssueSummary{}, time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC))
	payload := harnessQCVerdictPayload(t, 1, summary)
	event := task.TaskEvent{
		EventID: "e1", TaskID: "t1", RunID: "run-1", NodeAddr: "worker.a", Epoch: 1,
		Type: "harness." + runner.QCVerdictSummaryKind, Payload: json.RawMessage(payload),
		CreatedAt: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
	}
	logEvent := taskEventToDaemonLog(event)
	assert.Equal(t, runner.QCVerdictSummaryKind, logEvent.Kind)
	parsed, ok := runner.ParseQCRoundVerdictSummary(logEvent.Text)
	require.True(t, ok, logEvent.Text)
	assert.Equal(t, "pass", parsed.Decision)
	assert.Equal(t, 1, parsed.Round)
}

func TestQCVerdictRework_EmptyIssuesSurviveWarmDigestCache(t *testing.T) {
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	ts := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	summaryJSON := qcVerdictSummaryJSON(t, 1, "pass", "clean pass", []runner.QCRoundVerdictIssueSummary{}, ts)
	require.Contains(t, summaryJSON, `"issues":[]`)
	event := runner.LogEvent{
		Timestamp: ts, RunID: "run-1", NodeAddr: "worker.a", Epoch: 1,
		Kind: runner.QCVerdictSummaryKind, Text: summaryJSON, SessionRole: "qc", Round: 1,
	}
	writeNodeLogShard(t, store, "run-1", "worker.a", 1, []runner.LogEvent{event})

	backend := &issueBackend{
		runState:     issueWorkerRunState("task-1", 5, 1),
		nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("no legacy node actor")),
	}
	nib := &issueNibClient{task: &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning, Generation: 5}}
	srv := issueTestServer(t, backend, nib, store)

	for attempt := 0; attempt < 2; attempt++ {
		resp := issueHTTP(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		raw, readErr := io.ReadAll(resp.Body)
		require.NoError(t, readErr)
		require.NoError(t, resp.Body.Close())
		body := string(raw)
		assert.Contains(t, body, `"issues":[]`, "attempt %d must keep empty issue array", attempt)
		assert.NotContains(t, body, `"issues":null`, "attempt %d must not serialize null issues", attempt)
		var detail NodeDetailResponse
		require.NoError(t, json.Unmarshal(raw, &detail))
		require.Len(t, detail.QCVerdicts, 1)
		assert.NotNil(t, detail.QCVerdicts[0].Issues)
		assert.Empty(t, detail.QCVerdicts[0].Issues)
	}
}

func TestQCVerdictRework_DivergeCopiedEpochOrdersRerunLast(t *testing.T) {
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	ts := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	sourceSummary := qcVerdictSummaryJSON(t, 1, "pass", "source verdict", []runner.QCRoundVerdictIssueSummary{}, ts)
	writeNodeLogShard(t, store, "src-run", "worker.a", 4, []runner.LogEvent{{
		Timestamp: ts, RunID: "src-run", NodeAddr: "worker.a", Epoch: 4,
		Kind: runner.QCVerdictSummaryKind, Text: sourceSummary, SessionRole: "qc", Round: 1,
	}})
	srv := &Server{cfg: Config{BlobStore: store}}
	_, err = srv.copyReusedBlobs(ctx, divergeCloneInput{
		source:   &run.GetRunStateResp{RunID: "src-run"},
		newRunID: "dst-run",
	}, []run.NodeRunSummary{{
		Address: "worker.a", CanonicalAddress: "worker.a", CurrentEpoch: 4,
	}})
	require.NoError(t, err)

	rerunSummary := qcVerdictSummaryJSON(t, 1, "pass", "rerun verdict", []runner.QCRoundVerdictIssueSummary{}, ts.Add(time.Minute))
	writeNodeLogShard(t, store, "dst-run", "worker.a", 2, []runner.LogEvent{{
		Timestamp: ts.Add(time.Minute), RunID: "dst-run", NodeAddr: "worker.a", Epoch: 2,
		Kind: runner.QCVerdictSummaryKind, Text: rerunSummary, SessionRole: "qc", Round: 1,
	}})

	verdicts := srv.projectNodeQCVerdictsForNode(ctx, "dst-run", "worker.a", "", nil, 2)
	require.Len(t, verdicts, 2)
	assert.Equal(t, "source verdict", verdicts[0].Summary)
	assert.Equal(t, "rerun verdict", verdicts[1].Summary)

	backend := &issueBackend{
		runState: &run.GetRunStateResp{
			RunID:     "dst-run",
			Namespace: "default",
			Status:    run.RunStatusRunning,
			Nodes: []run.NodeRunSummary{{
				Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker",
				Status: run.StatusRunning, CurrentEpoch: 2,
			}},
		},
		nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("no legacy node actor")),
	}
	nib := &issueNibClient{task: &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning, Generation: 5}}
	tsrv := issueTestServer(t, backend, nib, store)
	resp := issueHTTP(t, tsrv, http.MethodGet, "/api/v1/runs/dst-run/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, readErr := io.ReadAll(resp.Body)
	require.NoError(t, readErr)
	require.NoError(t, resp.Body.Close())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(raw, &detail))
	require.Len(t, detail.QCVerdicts, 2)
	assert.Equal(t, "source verdict", detail.QCVerdicts[0].Summary)
	assert.Equal(t, "rerun verdict", detail.QCVerdicts[1].Summary, "rerun verdict must be latest")

	fourthSummary := qcVerdictSummaryJSON(t, 1, "revise", "fourth verdict", []runner.QCRoundVerdictIssueSummary{}, ts.Add(2*time.Minute))
	writeNodeLogShard(t, store, "dst-run", "worker.a", 4, []runner.LogEvent{{
		Timestamp: ts.Add(2 * time.Minute), RunID: "dst-run", NodeAddr: "worker.a", Epoch: 4,
		Kind: runner.QCVerdictSummaryKind, Text: fourthSummary, SessionRole: "qc", Round: 1,
	}})
	verdicts = srv.projectNodeQCVerdictsForNode(ctx, "dst-run", "worker.a", "", nil, 4)
	require.Len(t, verdicts, 3)
	assert.Equal(t, []string{"source verdict", "rerun verdict", "fourth verdict"}, []string{
		verdicts[0].Summary, verdicts[1].Summary, verdicts[2].Summary,
	})
}
