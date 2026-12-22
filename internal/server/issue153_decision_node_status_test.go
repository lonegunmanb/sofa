package server

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

// issue153CacheSpyBackend wraps the shared nib test backend to observe run cache invalidations.
type issue153CacheSpyBackend struct {
	*nibTestStateBackend
	mu          sync.Mutex
	invalidated []string
}

func (b *issue153CacheSpyBackend) InvalidateRun(runID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.invalidated = append(b.invalidated, runID)
}

func (b *issue153CacheSpyBackend) invalidatedRuns() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.invalidated...)
}

type issue153NodeStatusFrame struct {
	Kind     string `json:"kind"`
	RunID    string `json:"run_id"`
	NodeAddr string `json:"node_addr"`
	Status   string `json:"status"`
	Epoch    uint64 `json:"epoch"`
}

func TestIssue153_AnswerNibDecisionInvalidatesCacheAndBroadcastsQueuedSlot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner := nibTestOwner("run-1", "worker.one")
	real := startRealNibTestServer(t, []nibclient.Decision{{
		ID:         "dec-task",
		OwnerRef:   owner,
		TaskID:     "task-1",
		Generation: 1,
		Status:     "PENDING",
		Prompt:     "Approve?",
	}})
	real.tasks.mu.Lock()
	real.tasks.tasks[nibTestTaskKey("task-1", 1)] = task.GetTaskResp{
		Found: true, Status: model.TaskStatusDecisionAnswered, Generation: 1, Attempt: 1, ControlVersion: 2,
		PendingDecisionID: "dec-task",
	}
	real.tasks.resumeStatus = model.TaskStatusQueued
	real.tasks.mu.Unlock()

	hub := NewWSHub(defaultWSClientBuffer)
	t.Cleanup(hub.Close)
	_, ch, ok := hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)

	backend := &issue153CacheSpyBackend{nibTestStateBackend: &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1", Status: run.RunStatusWaitingHuman,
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
	fixed := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg: Config{
			DevMode:   true,
			NibClient: nibclient.New(real.ts.URL, nibTestToken),
			Backend:   backend,
			Clock:     func() time.Time { return fixed },
		},
		hub: hub,
	}

	resolution, err := srv.RespondDecision(ctx, RespondDecisionRequest{
		RunID:          "run-1",
		NodeAddr:       "worker.one",
		CardID:         "dec-task",
		SelectedOption: "approve",
	})
	require.NoError(t, err)
	require.NotNil(t, resolution)

	payload, ok := resolution.Payload.(*run.SubmitDecisionResp)
	require.True(t, ok, "nib task decision must resolve to SubmitDecisionResp: %T", resolution.Payload)
	require.True(t, payload.Accepted)
	require.True(t, payload.AutoResumed)
	require.Equal(t, run.StatusQueuedSlot, payload.Status)

	require.Contains(t, backend.invalidatedRuns(), "run-1",
		"answering a nib decision must invalidate the cached run projection")

	select {
	case raw := <-ch:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(raw, &frame))
		require.Equal(t, run.DefaultRunEventsTopic, frame.Topic)
		require.Equal(t, "node_status", frame.Type)
		require.Equal(t, "run-1", frame.RunID)
		require.Equal(t, "worker.one", frame.NodeAddr)
		var body issue153NodeStatusFrame
		require.NoError(t, json.Unmarshal(frame.Payload, &body))
		require.Equal(t, "node_status", body.Kind)
		require.Equal(t, "run-1", body.RunID)
		require.Equal(t, "worker.one", body.NodeAddr)
		require.Equal(t, string(run.StatusQueuedSlot), body.Status)
		require.Equal(t, uint64(7), body.Epoch)
	case <-time.After(2 * time.Second):
		t.Fatal("expected node_status QUEUED_SLOT frame on sofa.run.events")
	}
}

func TestIssue153_AnswerNibDecisionWithoutAutoResumeInvalidatesCacheWithoutBroadcast(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	owner := nibTestOwner("run-1", "worker.one")
	real := startRealNibTestServer(t, []nibclient.Decision{{
		ID:         "dec-task",
		OwnerRef:   owner,
		TaskID:     "task-1",
		Generation: 1,
		Status:     "PENDING",
		Prompt:     "Approve?",
	}})
	real.tasks.mu.Lock()
	real.tasks.tasks[nibTestTaskKey("task-1", 1)] = task.GetTaskResp{
		Found: true, Status: model.TaskStatusDecisionAnswered, Generation: 1, Attempt: 1, ControlVersion: 2,
		PendingDecisionID: "dec-task",
	}
	real.tasks.resumeReject = true
	real.tasks.mu.Unlock()

	hub := NewWSHub(defaultWSClientBuffer)
	t.Cleanup(hub.Close)
	_, ch, ok := hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)

	backend := &issue153CacheSpyBackend{nibTestStateBackend: &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1", Status: run.RunStatusWaitingHuman,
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
	srv := &Server{
		cfg: Config{
			DevMode:   true,
			NibClient: nibclient.New(real.ts.URL, nibTestToken),
			Backend:   backend,
			Clock:     func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) },
		},
		hub: hub,
	}

	resolution, err := srv.RespondDecision(ctx, RespondDecisionRequest{
		RunID:          "run-1",
		NodeAddr:       "worker.one",
		CardID:         "dec-task",
		SelectedOption: "approve",
	})
	require.NoError(t, err)
	require.NotNil(t, resolution)

	payload, ok := resolution.Payload.(*run.SubmitDecisionResp)
	require.True(t, ok, "nib task decision must resolve to SubmitDecisionResp: %T", resolution.Payload)
	require.True(t, payload.Accepted)
	require.False(t, payload.AutoResumed, "a rejected resume must not report auto_resumed")

	require.Contains(t, backend.invalidatedRuns(), "run-1",
		"answering a nib decision without auto-resume must still invalidate the cached run projection")
	select {
	case raw := <-ch:
		t.Fatalf("unexpected node_status broadcast when auto_resume was not confirmed: %s", raw)
	default:
	}
}

type issue153LegacyDecisionBackend struct {
	*issue153CacheSpyBackend
	resp *run.SubmitDecisionResp
}

func (b *issue153LegacyDecisionBackend) SubmitDecision(context.Context, string, string, *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	return b.resp, nil
}

func TestIssue153_LegacySubmitDecisionInvalidatesCacheAndBroadcastsQueuedSlot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hub := NewWSHub(defaultWSClientBuffer)
	t.Cleanup(hub.Close)
	_, ch, ok := hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)

	backend := &issue153LegacyDecisionBackend{
		issue153CacheSpyBackend: &issue153CacheSpyBackend{nibTestStateBackend: &nibTestStateBackend{
			runStates: map[string]*run.GetRunStateResp{
				"run-1": {
					RunID: "run-1", Status: run.RunStatusWaitingHuman,
					Nodes: []run.NodeRunSummary{{
						Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker",
						Status: run.StatusWaitingHuman, CurrentEpoch: 3,
					}},
				},
			},
		}},
		resp: &run.SubmitDecisionResp{
			Accepted: true, Epoch: 4, Status: run.StatusQueuedSlot, AutoResumed: true,
		},
	}
	srv := &Server{
		cfg: Config{
			Backend: backend,
			Clock:   func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) },
		},
		hub: hub,
	}

	resolution, err := srv.RespondDecision(ctx, RespondDecisionRequest{
		RunID:          "run-1",
		NodeAddr:       "worker.one",
		CardID:         "dec-legacy",
		SelectedOption: "approve",
	})
	require.NoError(t, err)
	require.NotNil(t, resolution)
	require.Contains(t, backend.invalidatedRuns(), "run-1")

	select {
	case raw := <-ch:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(raw, &frame))
		require.Equal(t, run.DefaultRunEventsTopic, frame.Topic)
		require.Equal(t, "node_status", frame.Type)
		var body issue153NodeStatusFrame
		require.NoError(t, json.Unmarshal(frame.Payload, &body))
		require.Equal(t, string(run.StatusQueuedSlot), body.Status)
		require.Equal(t, uint64(4), body.Epoch)
	case <-time.After(2 * time.Second):
		t.Fatal("expected node_status QUEUED_SLOT frame on sofa.run.events")
	}
}

func TestIssue153_LegacySubmitDecisionWithoutAutoResumeInvalidatesCacheWithoutBroadcast(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hub := NewWSHub(defaultWSClientBuffer)
	t.Cleanup(hub.Close)
	_, ch, ok := hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)

	backend := &issue153LegacyDecisionBackend{
		issue153CacheSpyBackend: &issue153CacheSpyBackend{nibTestStateBackend: &nibTestStateBackend{
			runStates: map[string]*run.GetRunStateResp{
				"run-1": {
					RunID: "run-1", Status: run.RunStatusWaitingHuman,
					Nodes: []run.NodeRunSummary{{
						Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker",
						Status: run.StatusWaitingHuman, CurrentEpoch: 3,
					}},
				},
			},
		}},
		resp: &run.SubmitDecisionResp{
			Accepted: true, Epoch: 3, Status: run.StatusWaitingHuman, AutoResumed: false,
		},
	}
	srv := &Server{
		cfg: Config{
			Backend: backend,
			Clock:   func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) },
		},
		hub: hub,
	}

	resolution, err := srv.RespondDecision(ctx, RespondDecisionRequest{
		RunID:          "run-1",
		NodeAddr:       "worker.one",
		CardID:         "dec-legacy",
		SelectedOption: "approve",
	})
	require.NoError(t, err)
	require.NotNil(t, resolution)

	payload, ok := resolution.Payload.(*run.SubmitDecisionResp)
	require.True(t, ok, "legacy decision must resolve to SubmitDecisionResp: %T", resolution.Payload)
	require.True(t, payload.Accepted)
	require.False(t, payload.AutoResumed)
	require.Contains(t, backend.invalidatedRuns(), "run-1",
		"a legacy answer without auto-resume must still invalidate the cached run projection")
	select {
	case raw := <-ch:
		t.Fatalf("unexpected node_status broadcast when auto_resume was not confirmed: %s", raw)
	default:
	}
}
