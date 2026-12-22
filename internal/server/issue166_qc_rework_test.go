package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

func issue166HTTPGet(t *testing.T, ts *httptest.Server, path string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var raw json.RawMessage
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&raw))
	return resp.StatusCode, raw
}

func issue166HTTPPost(t *testing.T, ts *httptest.Server, path, body string) (int, []byte) {
	t.Helper()
	resp, err := http.Post(ts.URL+path, "application/json", strings.NewReader(body))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var raw json.RawMessage
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&raw))
	return resp.StatusCode, raw
}

// QC-001: a nib-backed worker parked in WAITING_HUMAN must keep its pending decision even when
// the RunActor node summary still lags in RUNNING/QUEUED_SLOT, while stale task states are pruned.
func TestIssue166NibWorkerWaitingTaskCorrelation(t *testing.T) {
	const (
		runID    = "run-nib-waiting"
		nodeAddr = "worker.w1"
		taskID   = "task-nib-waiting"
		cardID   = "dec-waiting"
	)
	cases := []struct {
		name       string
		taskStatus model.TaskStatus
		pendingID  string
		taskGen    uint64
		wantStatus string
		wantCount  int
	}{
		{
			name: "waiting_human_live", taskStatus: model.TaskStatusWaitingHuman,
			pendingID: cardID, taskGen: 2,
			wantStatus: string(run.DecisionStatusPending), wantCount: 1,
		},
		{
			name: "succeeded_stale", taskStatus: model.TaskStatusSucceeded,
			pendingID: cardID, taskGen: 2,
			wantStatus: string(run.DecisionStatusInvalidated), wantCount: 0,
		},
		{
			name: "pending_decision_mismatch", taskStatus: model.TaskStatusWaitingHuman,
			pendingID: "other-card", taskGen: 2,
			wantStatus: string(run.DecisionStatusInvalidated), wantCount: 0,
		},
		{
			name: "generation_mismatch", taskStatus: model.TaskStatusWaitingHuman,
			pendingID: cardID, taskGen: 3,
			wantStatus: string(run.DecisionStatusInvalidated), wantCount: 0,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			state := newNibTestHTTP(nil, []nibclient.Decision{{
				ID: cardID, OwnerRef: nibTestOwner(runID, nodeAddr), TaskID: taskID,
				Generation: 2, Status: "PENDING", Prompt: "Approve?",
			}}, map[string]task.GetTaskResp{
				nibTestTaskKey(taskID, 2): {
					Found: true, Generation: tc.taskGen, Status: tc.taskStatus,
					PendingDecisionID: tc.pendingID,
				},
			})
			ts := startNibTestHTTP(t, state)
			backend := &nibTestStateBackend{
				runStates: map[string]*run.GetRunStateResp{
					runID: {
						RunID: runID, Namespace: "default", Status: run.RunStatusRunning,
						Nodes: []run.NodeRunSummary{{
							Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker",
							Status: run.StatusRunning, TaskID: taskID, Generation: 2,
						}},
					},
				},
			}
			srv, err := New(Config{
				PublicAddr: "127.0.0.1:0", DevMode: true,
				NibClient: nibTestClient(ts), Backend: backend,
			})
			require.NoError(t, err)
			httpTS := httptest.NewServer(srv.PublicHandler())
			t.Cleanup(httpTS.Close)

			status, raw := issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID+"&status=PENDING&count_only=true")
			require.Equal(t, http.StatusOK, status, string(raw))
			var countBody struct {
				Count int `json:"count"`
			}
			require.NoError(t, json.Unmarshal(raw, &countBody))
			assert.Equal(t, tc.wantCount, countBody.Count, "pending badge count")

			status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID+"&status=PENDING")
			require.Equal(t, http.StatusOK, status, string(raw))
			var pendingBody struct {
				Decisions []struct {
					CardID string `json:"card_id"`
					Status string `json:"status"`
				} `json:"decisions"`
			}
			require.NoError(t, json.Unmarshal(raw, &pendingBody))
			if tc.wantCount == 1 {
				require.Len(t, pendingBody.Decisions, 1)
				assert.Equal(t, cardID, pendingBody.Decisions[0].CardID)
				assert.Equal(t, string(run.DecisionStatusPending), pendingBody.Decisions[0].Status)
			} else {
				assert.Empty(t, pendingBody.Decisions)
			}

			status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID)
			require.Equal(t, http.StatusOK, status, string(raw))
			var allBody struct {
				Decisions []struct {
					CardID string `json:"card_id"`
					Status string `json:"status"`
				} `json:"decisions"`
			}
			require.NoError(t, json.Unmarshal(raw, &allBody))
			require.Len(t, allBody.Decisions, 1)
			assert.Equal(t, tc.wantStatus, allBody.Decisions[0].Status, "unfiltered projection")
		})
	}
}

// QC-006: after a rerun advances the RunActor node generation (and clears its TaskID), the
// historical nib task can still report its original generation and matching PendingDecisionID.
// The card must still project INVALIDATED on list/detail/lookup and reject answer admission
// without contacting nib SubmitDecision. The matching-identity control keeps the lagging card live.
func TestIssue166NibRerunSupersedesHistoricalTaskCard(t *testing.T) {
	const (
		runID    = "run-nib-rerun"
		nodeAddr = "worker.w1"
		taskID   = "task-nib-old"
		cardID   = "dec-rerun"
	)
	cases := []struct {
		name       string
		nodeTaskID string
		nodeGen    uint64
		wantStatus string
		wantCount  int
	}{
		{
			name: "generation_advanced_task_cleared", nodeTaskID: "", nodeGen: 3,
			wantStatus: string(run.DecisionStatusInvalidated), wantCount: 0,
		},
		{
			name: "task_replaced_same_generation", nodeTaskID: "task-nib-new", nodeGen: 2,
			wantStatus: string(run.DecisionStatusInvalidated), wantCount: 0,
		},
		{
			name: "matching_identity_lagging_status", nodeTaskID: taskID, nodeGen: 2,
			wantStatus: string(run.DecisionStatusPending), wantCount: 1,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			state := newNibTestHTTP(nil, []nibclient.Decision{{
				ID: cardID, OwnerRef: nibTestOwner(runID, nodeAddr), TaskID: taskID,
				Generation: 2, Status: "PENDING", Prompt: "Approve?",
			}}, map[string]task.GetTaskResp{
				// The historical task still reports its original generation and matching pending ID.
				nibTestTaskKey(taskID, 2): {
					Found: true, Generation: 2, Status: model.TaskStatusWaitingHuman,
					PendingDecisionID: cardID,
				},
			})
			ts := startNibTestHTTP(t, state)
			backend := &nibTestStateBackend{
				runStates: map[string]*run.GetRunStateResp{
					runID: {
						RunID: runID, Namespace: "default", Status: run.RunStatusRunning,
						Nodes: []run.NodeRunSummary{{
							Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker",
							Status: run.StatusRunning, TaskID: tc.nodeTaskID, Generation: tc.nodeGen,
						}},
					},
				},
			}
			srv, err := New(Config{
				PublicAddr: "127.0.0.1:0", DevMode: true,
				NibClient: nibTestClient(ts), Backend: backend,
			})
			require.NoError(t, err)
			httpTS := httptest.NewServer(srv.PublicHandler())
			t.Cleanup(httpTS.Close)

			status, raw := issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID+"&status=PENDING&count_only=true")
			require.Equal(t, http.StatusOK, status, string(raw))
			var countBody struct {
				Count int `json:"count"`
			}
			require.NoError(t, json.Unmarshal(raw, &countBody))
			assert.Equal(t, tc.wantCount, countBody.Count, "pending badge count")

			status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID+"&status=PENDING")
			require.Equal(t, http.StatusOK, status, string(raw))
			var pendingBody struct {
				Decisions []struct {
					CardID string `json:"card_id"`
					Status string `json:"status"`
				} `json:"decisions"`
			}
			require.NoError(t, json.Unmarshal(raw, &pendingBody))
			if tc.wantCount == 1 {
				require.Len(t, pendingBody.Decisions, 1)
				assert.Equal(t, cardID, pendingBody.Decisions[0].CardID)
				assert.Equal(t, string(run.DecisionStatusPending), pendingBody.Decisions[0].Status)
			} else {
				assert.Empty(t, pendingBody.Decisions)
			}

			status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID)
			require.Equal(t, http.StatusOK, status, string(raw))
			var allBody struct {
				Decisions []struct {
					CardID string `json:"card_id"`
					Status string `json:"status"`
				} `json:"decisions"`
			}
			require.NoError(t, json.Unmarshal(raw, &allBody))
			require.Len(t, allBody.Decisions, 1)
			assert.Equal(t, tc.wantStatus, allBody.Decisions[0].Status, "unfiltered projection")

			status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions/"+cardID+"?run="+runID+"&node="+nodeAddr)
			require.Equal(t, http.StatusOK, status, string(raw))
			var lookup struct {
				CardID string `json:"card_id"`
				Status string `json:"status"`
			}
			require.NoError(t, json.Unmarshal(raw, &lookup))
			assert.Equal(t, cardID, lookup.CardID)
			assert.Equal(t, tc.wantStatus, lookup.Status, "deep-link lookup projection")

			status, raw = issue166HTTPGet(t, httpTS, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr)
			require.Equal(t, http.StatusOK, status, string(raw))
			var detail struct {
				DecisionCards []struct {
					CardID string `json:"card_id"`
					Status string `json:"status"`
				} `json:"decision_cards"`
			}
			require.NoError(t, json.Unmarshal(raw, &detail))
			require.Len(t, detail.DecisionCards, 1)
			assert.Equal(t, tc.wantStatus, detail.DecisionCards[0].Status, "node detail projection")

			if tc.wantCount == 0 {
				status, raw = issue166HTTPPost(t, httpTS,
					"/api/v1/decisions/"+cardID+"/respond",
					`{"run_id":"`+runID+`","node_addr":"`+nodeAddr+`","selected_option":"approve"}`)
				assert.GreaterOrEqual(t, status, http.StatusBadRequest, string(raw))
				assert.Less(t, status, http.StatusInternalServerError, string(raw))
				assert.Empty(t, state.answerCalls, "superseded card must never reach nib answer admission")
			}
		})
	}
}

// QC-008: rerunning a dynamic or serialized parent removes its child node records from the current
// topology. The historical child task can still report its original generation and
// PendingDecisionID, but the detached child card must project INVALIDATED and reject answers.
func TestIssue166NibRerunRemovedChildCardSuperseded(t *testing.T) {
	const (
		runID      = "run-nib-rerun-child"
		childAddr  = "worker.dyn[0]"
		parentAddr = "worker.dyn"
		taskID     = "task-nib-child"
		cardID     = "dec-child"
	)
	state := newNibTestHTTP(nil, []nibclient.Decision{{
		ID: cardID, OwnerRef: nibTestOwner(runID, childAddr), TaskID: taskID,
		Generation: 2, Status: "PENDING", Prompt: "Approve child?",
	}}, map[string]task.GetTaskResp{
		nibTestTaskKey(taskID, 2): {
			Found: true, Generation: 2, Status: model.TaskStatusWaitingHuman,
			PendingDecisionID: cardID,
		},
	})
	ts := startNibTestHTTP(t, state)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID: runID, Namespace: "default", Status: run.RunStatusRunning,
				Nodes: []run.NodeRunSummary{{
					Address: parentAddr, CanonicalAddress: parentAddr, Kind: "dynamic_worker",
					Status: run.StatusRunning, Generation: 3,
				}},
			},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", DevMode: true,
		NibClient: nibTestClient(ts), Backend: backend,
	})
	require.NoError(t, err)
	httpTS := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(httpTS.Close)

	status, raw := issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID+"&status=PENDING&count_only=true")
	require.Equal(t, http.StatusOK, status, string(raw))
	var countBody struct {
		Count int `json:"count"`
	}
	require.NoError(t, json.Unmarshal(raw, &countBody))
	assert.Equal(t, 0, countBody.Count, "detached child card must not count as pending")

	status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID+"&status=PENDING")
	require.Equal(t, http.StatusOK, status, string(raw))
	var pendingBody struct {
		Decisions []struct {
			CardID string `json:"card_id"`
			Status string `json:"status"`
		} `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(raw, &pendingBody))
	assert.Empty(t, pendingBody.Decisions)

	status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID)
	require.Equal(t, http.StatusOK, status, string(raw))
	var allBody struct {
		Decisions []struct {
			CardID string `json:"card_id"`
			Status string `json:"status"`
		} `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(raw, &allBody))
	require.Len(t, allBody.Decisions, 1)
	assert.Equal(t, string(run.DecisionStatusInvalidated), allBody.Decisions[0].Status)

	status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions/"+cardID+"?run="+runID)
	require.Equal(t, http.StatusOK, status, string(raw))
	var lookup struct {
		CardID string `json:"card_id"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(raw, &lookup))
	assert.Equal(t, cardID, lookup.CardID)
	assert.Equal(t, string(run.DecisionStatusInvalidated), lookup.Status)

	status, raw = issue166HTTPPost(t, httpTS,
		"/api/v1/decisions/"+cardID+"/respond",
		`{"run_id":"`+runID+`","node_addr":"`+childAddr+`","selected_option":"approve"}`)
	assert.GreaterOrEqual(t, status, http.StatusBadRequest, string(raw))
	assert.Less(t, status, http.StatusInternalServerError, string(raw))
	assert.Empty(t, state.answerCalls, "removed child card must never reach nib answer admission")
}

// QC-003: a taskless nib human-trap card whose RunActor metadata was invalidated by a host rerun
// must project INVALIDATED on detail/list/lookup, must not gate board operations, and must reject
// a stale answer. The live control keeps a current-epoch parked trap answerable.
func TestIssue166NibStaleTasklessTrapSuperseded(t *testing.T) {
	const (
		runID       = "run-nib-trap"
		nodeAddr    = "worker.w1"
		cardID      = "trap-human-old"
		trapName    = "worker.w1.trap_human"
		invalidated = "superseded: node left WAITING_HUMAN"
	)
	cases := []struct {
		name          string
		metaStatus    run.DecisionCardStatus
		nodeStatus    run.NodeStatus
		afterSteps    []run.AfterStepRecord
		wantPending   int
		wantStatus    string
		wantTrapBlock bool
	}{
		{
			name: "superseded_trap", metaStatus: run.DecisionStatusInvalidated,
			nodeStatus: run.StatusRunning, afterSteps: nil,
			wantPending: 0, wantStatus: string(run.DecisionStatusInvalidated), wantTrapBlock: false,
		},
		{
			name: "live_parked_trap", metaStatus: run.DecisionStatusPending,
			nodeStatus: run.StatusWaitingHuman,
			afterSteps: []run.AfterStepRecord{{
				Index: 0, Address: trapName, Kind: run.AfterKindTrap, TrapType: "human",
				Status: run.StatusWaitingHuman, TrapCardID: cardID,
			}},
			wantPending: 1, wantStatus: string(run.DecisionStatusPending), wantTrapBlock: true,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			state := newNibTestHTTP(nil, []nibclient.Decision{{
				ID: cardID, OwnerRef: nibTestHumanTrapOwner(runID, nodeAddr, "trap-human:0:1"),
				Status: "PENDING", Prompt: "Approve?",
			}}, nil)
			ts := startNibTestHTTP(t, state)
			meta := run.DecisionCard{
				CardID: cardID, RunID: runID, NodeAddr: nodeAddr, Kind: run.DecisionKindTrapHuman,
				Status: tc.metaStatus, InvalidatedReason: invalidated, Epoch: 1, TrapName: trapName,
			}
			backend := &nibTestStateBackend{
				runStates: map[string]*run.GetRunStateResp{
					runID: {
						RunID: runID, Namespace: "default", Status: run.RunStatusRunning,
						Nodes: []run.NodeRunSummary{{
							Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker",
							Status: tc.nodeStatus, AfterSteps: tc.afterSteps,
						}},
					},
				},
				nibTrapMetadata: map[string][]run.DecisionCard{runID: {meta}},
			}
			srv, err := New(Config{
				PublicAddr: "127.0.0.1:0", DevMode: true,
				NibClient: nibTestClient(ts), Backend: backend,
			})
			require.NoError(t, err)
			httpTS := httptest.NewServer(srv.PublicHandler())
			t.Cleanup(httpTS.Close)

			status, raw := issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID+"&status=PENDING&count_only=true")
			require.Equal(t, http.StatusOK, status, string(raw))
			var countBody struct {
				Count int `json:"count"`
			}
			require.NoError(t, json.Unmarshal(raw, &countBody))
			assert.Equal(t, tc.wantPending, countBody.Count, "pending badge count")

			status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions?run="+runID)
			require.Equal(t, http.StatusOK, status, string(raw))
			var allBody struct {
				Decisions []struct {
					CardID string `json:"card_id"`
					Status string `json:"status"`
				} `json:"decisions"`
			}
			require.NoError(t, json.Unmarshal(raw, &allBody))
			require.Len(t, allBody.Decisions, 1)
			assert.Equal(t, tc.wantStatus, allBody.Decisions[0].Status, "unfiltered list projection")

			status, raw = issue166HTTPGet(t, httpTS, "/api/v1/decisions/"+cardID+"?run="+runID+"&node="+nodeAddr)
			require.Equal(t, http.StatusOK, status, string(raw))
			var lookup struct {
				CardID string `json:"card_id"`
				Status string `json:"status"`
			}
			require.NoError(t, json.Unmarshal(raw, &lookup))
			assert.Equal(t, cardID, lookup.CardID)
			assert.Equal(t, tc.wantStatus, lookup.Status, "deep-link lookup projection")

			status, raw = issue166HTTPGet(t, httpTS, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr)
			require.Equal(t, http.StatusOK, status, string(raw))
			var detail struct {
				DecisionCards []struct {
					CardID string `json:"card_id"`
					Status string `json:"status"`
				} `json:"decision_cards"`
			}
			require.NoError(t, json.Unmarshal(raw, &detail))
			require.Len(t, detail.DecisionCards, 1)
			assert.Equal(t, tc.wantStatus, detail.DecisionCards[0].Status, "node detail projection")

			_, blocking := srv.pendingRunOwnedTrap(context.Background(), runID, nodeAddr)
			assert.Equal(t, tc.wantTrapBlock, blocking, "board gate must only block on a live trap")

			status, raw = issue166HTTPPost(t, httpTS,
				"/api/v1/decisions/"+cardID+"/respond",
				`{"run_id":"`+runID+`","node_addr":"`+nodeAddr+`","selected_option":"approve"}`)
			if tc.wantStatus == string(run.DecisionStatusInvalidated) {
				assert.GreaterOrEqual(t, status, http.StatusBadRequest, string(raw))
				assert.Less(t, status, http.StatusInternalServerError, string(raw))
				assert.Empty(t, state.answerCalls, "superseded trap must never reach nib answer admission")
				_, _, _, trapSubmit, _, _ := backend.calls()
				assert.Zero(t, trapSubmit, "superseded trap must not fall back to legacy trap submission")
			}
		})
	}
}
