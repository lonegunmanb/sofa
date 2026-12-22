package server

import (
	"context"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qcDecisionFixture struct {
	srv      *Server
	real     *nibTestRealServer
	backend  *issue153CacheSpyBackend
	hub      *WSHub
	decision nibclient.Decision
}

func newQCDecisionFixture(t *testing.T, admission *run.BeginSchedulingAdmissionResp) *qcDecisionFixture {
	t.Helper()
	owner := nibTestOwner("run-1", "worker.one")
	decision := nibclient.Decision{
		ID:         "dec-task",
		OwnerRef:   owner,
		TaskID:     "task-1",
		Generation: 1,
		Status:     "PENDING",
		Prompt:     "Approve?",
	}
	real := startRealNibTestServer(t, []nibclient.Decision{decision})
	real.tasks.mu.Lock()
	real.tasks.tasks[nibTestTaskKey("task-1", 1)] = task.GetTaskResp{
		Found: true, Status: model.TaskStatusDecisionAnswered, Generation: 1, Attempt: 1,
		ControlVersion: 2, PendingDecisionID: "dec-task",
	}
	real.tasks.resumeStatus = model.TaskStatusQueued
	real.tasks.mu.Unlock()

	backend := &issue153CacheSpyBackend{nibTestStateBackend: &nibTestStateBackend{
		admissionResp: admission,
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1", Status: run.RunStatusPaused,
				ManualPaused: true, PauseSource: run.PauseSourceGlobal,
				Nodes: []run.NodeRunSummary{{
					Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker",
					Status: run.StatusWaitingHuman, CurrentEpoch: 7,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.one": {
				RunID: "run-1", NodeAddr: "worker.one", Status: run.StatusWaitingHuman,
				DecisionCards: []run.DecisionCard{{
					CardID: "dec-task", RunID: "run-1", NodeAddr: "worker.one",
					Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusPending, Epoch: 7,
				}},
			},
		},
	}}
	hub := NewWSHub(defaultWSClientBuffer)
	t.Cleanup(hub.Close)
	fixed := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg: Config{
			DevMode:   true,
			NibClient: nibclient.New(real.ts.URL, nibTestToken),
			Backend:   backend,
			Clock:     func() time.Time { return fixed },
		},
		hub: hub,
	}
	return &qcDecisionFixture{srv: srv, real: real, backend: backend, hub: hub, decision: decision}
}

func (f *qcDecisionFixture) answer(t *testing.T, viaMCP bool) *run.SubmitDecisionResp {
	t.Helper()
	ctx := context.Background()
	if viaMCP {
		view, err := f.srv.MCPRespondDecision(ctx, mcpserver.RespondDecisionQuery{
			RunID: "run-1", NodeAddr: "worker.one", CardID: "dec-task", SelectedOption: "approve",
		})
		require.NoError(t, err)
		payload, ok := view.Payload.(*run.SubmitDecisionResp)
		require.True(t, ok, "MCP task decision must resolve to SubmitDecisionResp: %T", view.Payload)
		return payload
	}
	resolution, err := f.srv.RespondDecision(ctx, RespondDecisionRequest{
		RunID: "run-1", NodeAddr: "worker.one", CardID: "dec-task", SelectedOption: "approve",
	})
	require.NoError(t, err)
	payload, ok := resolution.Payload.(*run.SubmitDecisionResp)
	require.True(t, ok, "REST task decision must resolve to SubmitDecisionResp: %T", resolution.Payload)
	return payload
}

func (f *qcDecisionFixture) taskStatus() model.TaskStatus {
	f.real.tasks.mu.Lock()
	defer f.real.tasks.mu.Unlock()
	return f.real.tasks.tasks[nibTestTaskKey("task-1", 1)].Status
}

// QC-001: when a decision card is answered while the durable global pause lock is active, the
// answer stays durable but automatic task resumption must not enqueue the worker.
func TestSystemPause_DecisionAnswerDuringGlobalPauseKeepsWorkerParked(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		viaMCP bool
	}{
		{name: "rest", viaMCP: false},
		{name: "mcp", viaMCP: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newQCDecisionFixture(t, &run.BeginSchedulingAdmissionResp{
				Granted: false, Paused: true, ErrorCode: run.ErrCodeSystemPaused,
			})
			payload := f.answer(t, tc.viaMCP)
			assert.True(t, payload.Accepted)
			assert.False(t, payload.AutoResumed, "global pause must fence automatic task resumption")
			assert.NotEqual(t, run.StatusQueuedSlot, payload.Status)

			f.real.tasks.mu.Lock()
			resumeCalls := f.real.tasks.resumeCalls
			f.real.tasks.mu.Unlock()
			assert.Zero(t, resumeCalls, "denied admission must not call ResumeTask")
			assert.Equal(t, model.TaskStatusDecisionAnswered, f.taskStatus(),
				"task must stay parked in DECISION_ANSWERED while the pause lock holds")
			assert.Equal(t, []string{"run-1"}, f.backend.admissionRunIDs)
			assert.Zero(t, f.backend.admissionEnded, "no lease is held when admission is denied")

			// The decision answer itself must remain durable even though resumption was fenced.
			_, err := f.srv.RespondDecision(ctx, RespondDecisionRequest{
				RunID: "run-1", NodeAddr: "worker.one", CardID: "dec-task", SelectedOption: "approve",
			})
			require.Error(t, err, "the accepted answer must be persisted as already answered")
		})
	}
}

// QC-001 positive control: once admission is permitted, the same shared decision path resumes the
// task and releases its bounded admission lease.
func TestSystemPause_DecisionAnswerAllowedResumesAndReleasesLease(t *testing.T) {
	cases := []struct {
		name   string
		viaMCP bool
	}{
		{name: "rest", viaMCP: false},
		{name: "mcp", viaMCP: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newQCDecisionFixture(t, nil)
			payload := f.answer(t, tc.viaMCP)
			assert.True(t, payload.Accepted)
			assert.True(t, payload.AutoResumed)
			assert.Equal(t, run.StatusQueuedSlot, payload.Status)

			f.real.tasks.mu.Lock()
			resumeCalls := f.real.tasks.resumeCalls
			f.real.tasks.mu.Unlock()
			assert.Equal(t, 1, resumeCalls)
			assert.Equal(t, []string{"run-1"}, f.backend.admissionRunIDs)
			assert.Equal(t, 1, f.backend.admissionEnded)
			require.Len(t, f.backend.admissionEndedID, 1)
			assert.NotEmpty(t, f.backend.admissionEndedID[0])
		})
	}
}
