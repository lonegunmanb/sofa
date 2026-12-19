package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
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

type archiveGetTimeoutStore struct {
	blob.Store

	mu          sync.Mutex
	timeoutNext bool
}

func (s *archiveGetTimeoutStore) armNextArchiveGetTimeout() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timeoutNext = true
}

func (s *archiveGetTimeoutStore) Get(
	ctx context.Context,
	key, expectedSHA256 string,
) (io.ReadCloser, blob.ObjectMeta, error) {
	s.mu.Lock()
	if s.timeoutNext && strings.Contains(key, "/qc-verdicts/") {
		s.timeoutNext = false
		s.mu.Unlock()
		return nil, blob.ObjectMeta{}, errors.New("transient archive read timeout")
	}
	s.mu.Unlock()
	return s.Store.Get(ctx, key, expectedSHA256)
}

func qcVerdictTestBackend(nodes ...run.NodeRunSummary) *nibTestStateBackend {
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID:     "run-1",
				Namespace: "default",
				Status:    run.RunStatusRunning,
				Nodes:     append([]run.NodeRunSummary(nil), nodes...),
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{},
	}
	for _, node := range nodes {
		backend.nodeStates["run-1|"+node.CanonicalAddress] = &run.GetNodeStateResp{
			RunID:        "run-1",
			NodeAddr:     node.CanonicalAddress,
			CurrentEpoch: node.CurrentEpoch,
		}
	}
	return backend
}

func qcVerdictTestNode(addr, taskID string, epoch uint64) run.NodeRunSummary {
	return run.NodeRunSummary{
		Address:          addr,
		CanonicalAddress: addr,
		Kind:             "worker",
		Status:           run.StatusRunning,
		CurrentEpoch:     epoch,
		TaskID:           taskID,
		Generation:       1,
	}
}

func getNodeDetailOverHTTP(t *testing.T, srv *Server, runID, nodeAddr string) NodeDetailResponse {
	t.Helper()
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/"+runID+"/nodes/"+url.PathEscape(nodeAddr), nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(raw, &detail))
	return detail
}

func publishTaskLogEvent(t *testing.T, srv *Server, event task.TaskEvent) {
	t.Helper()
	raw, err := json.Marshal(event)
	require.NoError(t, err)
	require.NoError(t, srv.HandlePubSubEvent(context.Background(), task.TopicTaskLogs, raw))
}

func TestQCVerdictRound2Overlay(t *testing.T) {
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

	t.Run("late delivery from reclaimed lease after restart", func(t *testing.T) {
		store, err := blob.NewLocalStore(t.TempDir())
		require.NoError(t, err)
		backend := qcVerdictTestBackend(qcVerdictTestNode("worker.a", "task-1", 1))

		client := newNibTaskTestClient()
		client.setTask("task-1", &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 2, LeaseID: "lease-2",
		})
		srv := newNibTaskTestServer(t, client, backend, store)

		currentSummary := qcVerdictSummaryJSON(t, 1, "pass", "current pass", []runner.QCRoundVerdictIssueSummary{}, at)
		publishTaskLogEvent(t, srv, nibTaskEventFixture("pass-evt", "task-1", 1, 2, "lease-2", "run-1", "worker.a", 1,
			"harness."+runner.QCVerdictSummaryKind, harnessQCVerdictPayload(t, 1, currentSummary), at))

		recreatedClient := newNibTaskTestClient()
		recreatedClient.setTask("task-1", &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 2, LeaseID: "lease-2",
		})
		recreated := newNibTaskTestServer(t, recreatedClient, backend, store)

		staleSummary := qcVerdictSummaryJSON(t, 1, "revise", "obsolete revise", []runner.QCRoundVerdictIssueSummary{}, at.Add(time.Minute))
		publishTaskLogEvent(t, recreated, nibTaskEventFixture("revise-evt", "task-1", 1, 1, "lease-1", "run-1", "worker.a", 1,
			"harness."+runner.QCVerdictSummaryKind, harnessQCVerdictPayload(t, 1, staleSummary), at.Add(time.Minute)))

		detail := getNodeDetailOverHTTP(t, recreated, "run-1", "worker.a")
		require.Len(t, detail.QCVerdicts, 1, "delayed superseded-lease verdict must not enter the archive")
		assert.Equal(t, "pass", detail.QCVerdicts[0].Decision)
		assert.Equal(t, "current pass", detail.QCVerdicts[0].Summary)
	})

	t.Run("distinct dynamic worker node addresses keep separate archives", func(t *testing.T) {
		store, err := blob.NewLocalStore(t.TempDir())
		require.NoError(t, err)
		slashAddr := "dynamic_worker.build[linux/arm64]"
		underscoreAddr := "dynamic_worker.build[linux_arm64]"
		backend := qcVerdictTestBackend(
			qcVerdictTestNode(slashAddr, "task-slash", 1),
			qcVerdictTestNode(underscoreAddr, "task-under", 1),
		)

		client := newNibTaskTestClient()
		client.setTask("task-slash", &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 1, LeaseID: "lease-slash",
		})
		client.setTask("task-under", &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 1, LeaseID: "lease-under",
		})
		srv := newNibTaskTestServer(t, client, backend, store)

		slashSummary := qcVerdictSummaryJSON(t, 1, "pass", "slash verdict", []runner.QCRoundVerdictIssueSummary{}, at)
		publishTaskLogEvent(t, srv, nibTaskEventFixture("slash-evt", "task-slash", 1, 1, "lease-slash", "run-1", slashAddr, 1,
			"harness."+runner.QCVerdictSummaryKind, harnessQCVerdictPayload(t, 1, slashSummary), at))
		underscoreSummary := qcVerdictSummaryJSON(t, 1, "revise", "underscore verdict", []runner.QCRoundVerdictIssueSummary{}, at)
		publishTaskLogEvent(t, srv, nibTaskEventFixture("under-evt", "task-under", 1, 1, "lease-under", "run-1", underscoreAddr, 1,
			"harness."+runner.QCVerdictSummaryKind, harnessQCVerdictPayload(t, 1, underscoreSummary), at))

		recreatedClient := newNibTaskTestClient()
		recreatedClient.setTask("task-slash", &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 1, LeaseID: "lease-slash",
		})
		recreatedClient.setTask("task-under", &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 1, LeaseID: "lease-under",
		})
		recreated := newNibTaskTestServer(t, recreatedClient, backend, store)

		slashDetail := getNodeDetailOverHTTP(t, recreated, "run-1", slashAddr)
		require.Len(t, slashDetail.QCVerdicts, 1)
		assert.Equal(t, "slash verdict", slashDetail.QCVerdicts[0].Summary)
		underscoreDetail := getNodeDetailOverHTTP(t, recreated, "run-1", underscoreAddr)
		require.Len(t, underscoreDetail.QCVerdicts, 1)
		assert.Equal(t, "underscore verdict", underscoreDetail.QCVerdicts[0].Summary)
	})

	t.Run("one blob read timeout cannot erase prior verdict", func(t *testing.T) {
		store, err := blob.NewLocalStore(t.TempDir())
		require.NoError(t, err)
		wrapped := &archiveGetTimeoutStore{Store: store}
		backend := qcVerdictTestBackend(qcVerdictTestNode("worker.a", "task-1", 2))

		client := newNibTaskTestClient()
		client.setTask("task-1", &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		})
		srv := newNibTaskTestServer(t, client, backend, wrapped)

		firstSummary := qcVerdictSummaryJSON(t, 1, "revise", "saved first", []runner.QCRoundVerdictIssueSummary{}, at)
		publishTaskLogEvent(t, srv, nibTaskEventFixture("first-evt", "task-1", 1, 1, "lease-1", "run-1", "worker.a", 1,
			"harness."+runner.QCVerdictSummaryKind, harnessQCVerdictPayload(t, 1, firstSummary), at))

		wrapped.armNextArchiveGetTimeout()
		secondSummary := qcVerdictSummaryJSON(t, 1, "pass", "saved second", []runner.QCRoundVerdictIssueSummary{}, at.Add(time.Minute))
		secondEvent := nibTaskEventFixture("second-evt", "task-1", 1, 1, "lease-1", "run-1", "worker.a", 2,
			"harness."+runner.QCVerdictSummaryKind, harnessQCVerdictPayload(t, 1, secondSummary), at.Add(time.Minute))
		publishTaskLogEvent(t, srv, secondEvent)

		recreatedClient := newNibTaskTestClient()
		recreatedClient.setTask("task-1", &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		})
		recreated := newNibTaskTestServer(t, recreatedClient, backend, wrapped)

		detail := getNodeDetailOverHTTP(t, recreated, "run-1", "worker.a")
		require.Len(t, detail.QCVerdicts, 1)
		assert.Equal(t, "saved first", detail.QCVerdicts[0].Summary)

		publishTaskLogEvent(t, recreated, secondEvent)
		retriedDetail := getNodeDetailOverHTTP(t, recreated, "run-1", "worker.a")
		require.Len(t, retriedDetail.QCVerdicts, 2)
		assert.Equal(t, "saved first", retriedDetail.QCVerdicts[0].Summary)
		assert.Equal(t, "saved second", retriedDetail.QCVerdicts[1].Summary)
	})

	t.Run("scrubbed result payload projects to parseable public log event", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			secret  string
			summary string
		}{
			{name: "decision prefix secret", secret: "pas", summary: "clean pas"},
			{name: "result key prefix secret", secret: "res", summary: "clean res"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				verdict := runner.QCRoundVerdictSummary{
					Round:     1,
					Decision:  "pass",
					Summary:   strings.ReplaceAll(tc.summary, tc.secret, "[redacted]"),
					Issues:    []runner.QCRoundVerdictIssueSummary{},
					Timestamp: at,
				}
				summaryJSON, err := json.Marshal(verdict)
				require.NoError(t, err)
				payload, err := json.Marshal(map[string]any{
					"kind":         runner.QCVerdictSummaryKind,
					"session_role": "qc",
					"round":        1,
					"result":       json.RawMessage(summaryJSON),
				})
				require.NoError(t, err)
				event := task.TaskEvent{
					EventID: "e1", TaskID: "task-1", RunID: "run-1", NodeAddr: "worker.a", Epoch: 1,
					Type: "harness." + runner.QCVerdictSummaryKind, Payload: payload, CreatedAt: at,
				}
				logEvent := taskEventToDaemonLog(event)
				assert.Equal(t, runner.QCVerdictSummaryKind, logEvent.Kind)
				parsed, ok := runner.ParseQCRoundVerdictSummary(logEvent.Text)
				require.True(t, ok, logEvent.Text)
				assert.Equal(t, "pass", parsed.Decision)
				assert.Contains(t, parsed.Summary, "[redacted]")
				assert.NotContains(t, parsed.Summary, tc.secret)
			})
		}
	})
}
