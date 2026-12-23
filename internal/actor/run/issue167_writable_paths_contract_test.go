package run

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func issue167FixedClock() time.Time {
	return time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
}

func issue167SeedState(t *testing.T, sm *probeStateManager, runID string, rec *nodeStateRecord) {
	t.Helper()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes:  map[string]*nodeStateRecord{rec.CanonicalAddress: rec},
	})
}

func issue167LoadState(t *testing.T, sm *probeStateManager) persistedRunState {
	t.Helper()
	var st persistedRunState
	require.NoError(t, sm.Get(context.Background(), runStateKey, &st))
	return st
}

func TestIssue167_GrantNodeWritablePaths_RunningAppendsGrantsAndAudit(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-running"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address:                        "worker.w1",
		CanonicalAddress:               "worker.w1",
		Kind:                           "worker",
		Status:                         StatusRunning,
		CurrentEpoch:                   2,
		InitialWritablePaths:           []string{"src/"},
		InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved:   true,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	ctx := context.Background()

	resp, err := a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
		RunID:      runID,
		NodeAddr:   "worker.w1",
		Paths:      []string{" docs/ ", "./docs/guide.md", "docs"},
		Reason:     "need docs access",
		GrantedBy:  "operator-1",
		DecisionID: "decision-1",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"src/"}, resp.InitialWritablePaths)
	assert.Equal(t, []string{"docs/", "docs/guide.md", "docs"}, resp.GrantedWritablePaths)
	assert.Equal(t, []string{"src/", "docs/", "docs/guide.md", "docs"}, resp.EffectiveWritablePaths)
	assert.True(t, resp.RefreshNeeded, "running node whose effective allowlist grew must request a refresh")

	st := issue167LoadState(t, sm)
	rec := st.Nodes["worker.w1"]
	require.NotNil(t, rec)
	assert.Equal(t, []string{"docs/", "docs/guide.md", "docs"}, rec.GrantedWritablePaths)
	assert.True(t, rec.WritablePathsRefreshNeeded)
	require.Len(t, rec.Conversation, 1)
	audit := rec.Conversation[0]
	assert.Equal(t, uint64(1), audit.TimelineSeq)
	assert.Equal(t, uint64(2), audit.Epoch)
	assert.Equal(t, nibsession.ConversationKindDecisionResponse, audit.Kind)
	assert.Equal(t, "writable_paths_grant", audit.DecisionKind)
	assert.Equal(t, "decision-1", audit.CardID)
	assert.Equal(t, issue167FixedClock(), audit.CreatedAt)
	assert.Contains(t, audit.Text, "docs")
	assert.Contains(t, audit.Text, "need docs access")
	assert.Contains(t, audit.Text, "operator-1")
	assert.Contains(t, audit.Text, "decision-1")
	assert.NotEmpty(t, audit.ID)

	// A duplicate-only grant does not grow the effective set and keeps the timeline monotonic.
	resp, err = a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
		RunID:    runID,
		NodeAddr: "worker.w1",
		Paths:    []string{"docs"},
	})
	require.NoError(t, err)
	assert.False(t, resp.RefreshNeeded)
	assert.Equal(t, []string{"docs/", "docs/guide.md", "docs"}, resp.GrantedWritablePaths)

	// A fresh path grows the set again and appends a second audit entry.
	resp, err = a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
		RunID:    runID,
		NodeAddr: "worker.w1",
		Paths:    []string{"tmp"},
	})
	require.NoError(t, err)
	assert.True(t, resp.RefreshNeeded)
	assert.Equal(t, []string{"docs/", "docs/guide.md", "docs", "tmp"}, resp.GrantedWritablePaths)

	rec = issue167LoadState(t, sm).Nodes["worker.w1"]
	require.Len(t, rec.Conversation, 3)
	assert.Equal(t, uint64(2), rec.Conversation[1].TimelineSeq)
	assert.Equal(t, uint64(3), rec.Conversation[2].TimelineSeq)
}

func TestIssue167_GrantNodeWritablePaths_QueuedNodeDoesNotRequestRefresh(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-queued"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address:                        "worker.w1",
		CanonicalAddress:               "worker.w1",
		Kind:                           "worker",
		Status:                         StatusPending,
		CurrentEpoch:                   1,
		InitialWritablePaths:           []string{"src"},
		InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved:   true,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})

	resp, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
		NodeAddr: "worker.w1",
		Paths:    []string{"docs"},
	})
	require.NoError(t, err)
	assert.False(t, resp.RefreshNeeded)
	assert.Equal(t, []string{"src", "docs"}, resp.EffectiveWritablePaths)

	rec := issue167LoadState(t, sm).Nodes["worker.w1"]
	assert.False(t, rec.WritablePathsRefreshNeeded)
	assert.Equal(t, []string{"docs"}, rec.GrantedWritablePaths)
	require.Len(t, rec.Conversation, 1)
}

func TestIssue167_GrantNodeWritablePaths_ValidationAndTerminalRefusal(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-refusal"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address:          "worker.w1",
		CanonicalAddress: "worker.w1",
		Kind:             "worker",
		Status:           StatusRunning,
		CurrentEpoch:     1,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	ctx := context.Background()

	cases := []struct {
		name    string
		req     *GrantNodeWritablePathsReq
		wantErr string
	}{
		{name: "nil request", req: nil, wantErr: "node_addr is required"},
		{name: "empty node addr", req: &GrantNodeWritablePathsReq{Paths: []string{"docs"}}, wantErr: "node_addr is required"},
		{name: "empty paths", req: &GrantNodeWritablePathsReq{NodeAddr: "worker.w1"}, wantErr: "at least one path"},
		{name: "invalid path", req: &GrantNodeWritablePathsReq{NodeAddr: "worker.w1", Paths: []string{"../etc"}}, wantErr: "traversal"},
		{name: "git path", req: &GrantNodeWritablePathsReq{NodeAddr: "worker.w1", Paths: []string{".git/config"}}, wantErr: ".git or .sofa"},
		{name: "unknown node", req: &GrantNodeWritablePathsReq{NodeAddr: "worker.missing", Paths: []string{"docs"}}, wantErr: "not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp, err := a.GrantNodeWritablePaths(ctx, tc.req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Nil(t, resp)
		})
	}

	// The rejected calls must not have appended grants or audit entries.
	rec := issue167LoadState(t, sm).Nodes["worker.w1"]
	assert.Empty(t, rec.GrantedWritablePaths)
	assert.Empty(t, rec.Conversation)
}

func TestIssue167_GrantNodeWritablePaths_RefusesTerminalNodes(t *testing.T) {
	t.Parallel()
	for _, status := range []NodeStatus{StatusSucceeded, StatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			const runID = "run-issue167-terminal"
			sm := newProbeStateManager()
			issue167SeedState(t, sm, runID, &nodeStateRecord{
				Address:          "worker.w1",
				CanonicalAddress: "worker.w1",
				Kind:             "worker",
				Status:           status,
				CurrentEpoch:     1,
			})
			a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})

			resp, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
				NodeAddr: "worker.w1",
				Paths:    []string{"docs"},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "terminal")
			assert.Nil(t, resp)

			rec := issue167LoadState(t, sm).Nodes["worker.w1"]
			assert.Empty(t, rec.GrantedWritablePaths)
			assert.Empty(t, rec.Conversation)
		})
	}
}

func TestIssue167_GrantNodeWritablePaths_TriStateAndCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("unrestricted nil initial stays nil", func(t *testing.T) {
		t.Parallel()
		const runID = "run-issue167-unrestricted"
		sm := newProbeStateManager()
		issue167SeedState(t, sm, runID, &nodeStateRecord{
			Address:                      "worker.w1",
			CanonicalAddress:             "worker.w1",
			Kind:                         "worker",
			Status:                       StatusRunning,
			CurrentEpoch:                 1,
			InitialWritablePathsResolved: true,
		})
		a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
		resp, err := a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
			NodeAddr: "worker.w1",
			Paths:    []string{"docs"},
		})
		require.NoError(t, err)
		assert.Nil(t, resp.InitialWritablePaths)
		assert.Nil(t, resp.EffectiveWritablePaths)
		assert.False(t, resp.RefreshNeeded)
		assert.Equal(t, []string{"docs"}, resp.GrantedWritablePaths)
	})

	t.Run("restricted empty initial expands to grants", func(t *testing.T) {
		t.Parallel()
		const runID = "run-issue167-restricted-empty"
		sm := newProbeStateManager()
		issue167SeedState(t, sm, runID, &nodeStateRecord{
			Address:                        "worker.w1",
			CanonicalAddress:               "worker.w1",
			Kind:                           "worker",
			Status:                         StatusRunning,
			CurrentEpoch:                   1,
			InitialWritablePathsRestricted: true,
			InitialWritablePathsResolved:   true,
		})
		a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
		resp, err := a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
			NodeAddr: "worker.w1",
			Paths:    []string{"docs"},
		})
		require.NoError(t, err)
		require.NotNil(t, resp.InitialWritablePaths)
		assert.Empty(t, resp.InitialWritablePaths)
		assert.Equal(t, []string{"docs"}, resp.EffectiveWritablePaths)
		assert.True(t, resp.RefreshNeeded)
	})

	t.Run("accumulated grants capped at nibsession.MaxWritablePathGrants", func(t *testing.T) {
		t.Parallel()
		const runID = "run-issue167-cap"
		existing := make([]string, nibsession.MaxWritablePathGrants-1)
		for i := range existing {
			existing[i] = fmt.Sprintf("dir-%02d", i)
		}
		sm := newProbeStateManager()
		issue167SeedState(t, sm, runID, &nodeStateRecord{
			Address:                        "worker.w1",
			CanonicalAddress:               "worker.w1",
			Kind:                           "worker",
			Status:                         StatusRunning,
			CurrentEpoch:                   1,
			InitialWritablePaths:           []string{"src"},
			InitialWritablePathsRestricted: true,
			InitialWritablePathsResolved:   true,
			GrantedWritablePaths:           existing,
			GrantedWritablePathsEpoch:      1,
		})
		a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})

		resp, err := a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
			NodeAddr: "worker.w1",
			Paths:    []string{"dir-last"},
		})
		require.NoError(t, err)
		assert.Len(t, resp.GrantedWritablePaths, nibsession.MaxWritablePathGrants)

		resp, err = a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
			NodeAddr: "worker.w1",
			Paths:    []string{"dir-overflow"},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds max")
		assert.Nil(t, resp)

		rec := issue167LoadState(t, sm).Nodes["worker.w1"]
		assert.Len(t, rec.GrantedWritablePaths, nibsession.MaxWritablePathGrants)
		assert.NotContains(t, rec.GrantedWritablePaths, "dir-overflow")
		assert.Len(t, rec.Conversation, 1)
	})
}

func TestIssue167_ResetWritablePathStateClearsTransientGrants(t *testing.T) {
	t.Parallel()

	rec := &nodeStateRecord{
		GrantedWritablePaths:       []string{"docs"},
		WritablePathsRefreshNeeded: true,
		Conversation:               []nibsession.ConversationEntry{{TimelineSeq: 1, Kind: nibsession.ConversationKindDecisionResponse}},
	}
	rec.GrantedWritablePathsEpoch = 3
	resetWritablePathState(rec)
	assert.Nil(t, rec.GrantedWritablePaths)
	assert.Zero(t, rec.GrantedWritablePathsEpoch)
	assert.False(t, rec.WritablePathsRefreshNeeded)
	assert.Len(t, rec.Conversation, 1, "audit conversation entries survive epoch reset")
}

func TestIssue167_DTOWireShape(t *testing.T) {
	t.Parallel()

	card := DecisionCard{
		CardID:                 "card-1",
		RequestedWritablePaths: []string{"docs"},
		GrantedWritablePaths:   []string{"docs"},
	}
	raw, err := json.Marshal(card)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"requested_writable_paths":["docs"]`)
	assert.Contains(t, string(raw), `"granted_writable_paths":["docs"]`)

	submitReq := SubmitDecisionReq{GrantWritablePaths: []string{"docs"}}
	raw, err = json.Marshal(submitReq)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"grant_writable_paths":["docs"]`)

	submitResp := SubmitDecisionResp{GrantedWritablePaths: []string{"docs"}}
	raw, err = json.Marshal(submitResp)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"granted_writable_paths":["docs"]`)

	grantReq := GrantNodeWritablePathsReq{
		RunID:      "run-1",
		NodeAddr:   "worker.w1",
		Paths:      []string{"docs"},
		Reason:     "why",
		GrantedBy:  "op",
		DecisionID: "dec-1",
	}
	raw, err = json.Marshal(grantReq)
	require.NoError(t, err)
	for _, key := range []string{
		`"run_id":"run-1"`, `"node_addr":"worker.w1"`, `"paths":["docs"]`,
		`"reason":"why"`, `"granted_by":"op"`, `"decision_id":"dec-1"`,
	} {
		assert.Contains(t, string(raw), key)
	}
	var decodedReq GrantNodeWritablePathsReq
	require.NoError(t, json.Unmarshal(raw, &decodedReq))
	assert.Equal(t, grantReq, decodedReq)

	grantResp := GrantNodeWritablePathsResp{
		InitialWritablePaths:   []string{"src"},
		GrantedWritablePaths:   []string{"docs"},
		EffectiveWritablePaths: []string{"src", "docs"},
		RefreshNeeded:          true,
	}
	raw, err = json.Marshal(grantResp)
	require.NoError(t, err)
	for _, key := range []string{
		`"initial_writable_paths":["src"]`,
		`"granted_writable_paths":["docs"]`,
		`"effective_writable_paths":["src","docs"]`,
		`"refresh_needed":true`,
	} {
		assert.Contains(t, string(raw), key)
	}
	var decodedResp GrantNodeWritablePathsResp
	require.NoError(t, json.Unmarshal(raw, &decodedResp))
	assert.Equal(t, grantResp, decodedResp)

	startReq := StartOrResumeReq{RunID: "run-1", NodeAddr: "worker.w1", GrantedWritablePaths: []string{"docs"}}
	raw, err = json.Marshal(startReq)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"granted_writable_paths":["docs"]`)

	dispatch := DispatchSpec{RunID: "run-1", NodeAddr: "worker.w1", GrantedWritablePaths: []string{"docs"}}
	raw, err = json.Marshal(dispatch)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"granted_writable_paths":["docs"]`)
}

func TestIssue167_GrantNodeWritablePaths_RejectsUnresolvedScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name string
		rec  *nodeStateRecord
	}{
		{
			name: "pre-dispatch queued worker with restricted empty scope",
			rec: &nodeStateRecord{
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: StatusPending, CurrentEpoch: 1,
				InitialWritablePathsRestricted: true,
			},
		},
		{
			name: "pre-upgrade persisted running worker",
			rec: &nodeStateRecord{
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: StatusRunning, CurrentEpoch: 2,
				InitialWritablePaths: []string{"src"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const runID = "run-issue167-unresolved"
			sm := newProbeStateManager()
			issue167SeedState(t, sm, runID, tc.rec)
			a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
			resp, err := a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
				RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"},
			})
			require.Error(t, err)
			require.ErrorIs(t, err, ErrWritablePathScopeUnresolved)
			assert.Nil(t, resp)
			rec := issue167LoadState(t, sm).Nodes["worker.w1"]
			assert.Empty(t, rec.GrantedWritablePaths)
			assert.Empty(t, rec.Conversation)
			assert.False(t, rec.WritablePathsRefreshNeeded)
		})
	}
}

func TestIssue167_GrantNodeWritablePaths_RejectsSettledStatuses(t *testing.T) {
	t.Parallel()
	for _, status := range []NodeStatus{StatusSucceeded, StatusFailed, StatusFallbackTriggered} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			const runID = "run-issue167-settled"
			sm := newProbeStateManager()
			issue167SeedState(t, sm, runID, &nodeStateRecord{
				Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
				Status: status, CurrentEpoch: 1,
				InitialWritablePaths: []string{"src"}, InitialWritablePathsRestricted: true,
				InitialWritablePathsResolved: true,
			})
			a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
			resp, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
				RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"},
			})
			require.Error(t, err)
			assert.Nil(t, resp)
			rec := issue167LoadState(t, sm).Nodes["worker.w1"]
			assert.Empty(t, rec.GrantedWritablePaths)
			assert.Empty(t, rec.Conversation)
			assert.False(t, rec.WritablePathsRefreshNeeded)
		})
	}
}

func TestIssue167_GrantNodeWritablePaths_EpochFenceAndCascadeResets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("stale epoch grants are fenced and dropped", func(t *testing.T) {
		t.Parallel()
		const runID = "run-issue167-epoch"
		sm := newProbeStateManager()
		issue167SeedState(t, sm, runID, &nodeStateRecord{
			Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
			Status: StatusRunning, CurrentEpoch: 2,
			InitialWritablePaths: []string{"src/"}, InitialWritablePathsRestricted: true,
			InitialWritablePathsResolved: true,
			GrantedWritablePaths:         []string{"docs/"},
			GrantedWritablePathsEpoch:    1,
			WritablePathsRefreshNeeded:   true,
		})
		a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
		resp, err := a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
			RunID: runID, NodeAddr: "worker.w1", Paths: []string{"tmp/"},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"tmp/"}, resp.GrantedWritablePaths)
		assert.Equal(t, []string{"src/", "tmp/"}, resp.EffectiveWritablePaths)
		rec := issue167LoadState(t, sm).Nodes["worker.w1"]
		assert.Equal(t, uint64(2), rec.GrantedWritablePathsEpoch)
	})

	t.Run("cascade reset helpers clear grants but keep audit", func(t *testing.T) {
		t.Parallel()
		audit := []nibsession.ConversationEntry{{TimelineSeq: 1, Kind: nibsession.ConversationKindDecisionResponse}}
		seed := func() *nodeStateRecord {
			return &nodeStateRecord{
				Address: "worker.w1", CanonicalAddress: "worker.w1",
				GrantedWritablePaths: []string{"docs/"}, GrantedWritablePathsEpoch: 1,
				WritablePathsRefreshNeeded: true, Conversation: slices.Clone(audit),
			}
		}
		rec := seed()
		resetWorkerRecordForCascade(rec, false)
		assert.Nil(t, rec.GrantedWritablePaths)
		assert.Zero(t, rec.GrantedWritablePathsEpoch)
		assert.False(t, rec.WritablePathsRefreshNeeded)
		assert.Len(t, rec.Conversation, 1)

		rec = seed()
		resetMergeRecordForCascade(rec)
		assert.Nil(t, rec.GrantedWritablePaths)
		assert.False(t, rec.WritablePathsRefreshNeeded)
		assert.Len(t, rec.Conversation, 1)

		dyn := seed()
		st := &persistedRunState{Nodes: map[string]*nodeStateRecord{dyn.CanonicalAddress: dyn}}
		var workers []string
		resetDynamicParentForCascade(st, dyn, &workers)
		assert.Nil(t, dyn.GrantedWritablePaths)
		assert.False(t, dyn.WritablePathsRefreshNeeded)
		assert.Len(t, dyn.Conversation, 1)

		downstreamWorker := seed()
		downstreamWorker.CanonicalAddress = "worker.w2"
		downstreamWorker.Kind = "worker"
		downstreamMerge := seed()
		downstreamMerge.CanonicalAddress = "merge.m1"
		downstreamMerge.Kind = "merge"
		cascadeState := &persistedRunState{RunID: "run-issue167-trap", Nodes: map[string]*nodeStateRecord{
			"worker.w2": downstreamWorker,
			"merge.m1":  downstreamMerge,
		}}
		_, _ = resetTrapCascadeRecords(cascadeState, []string{"worker.w2", "merge.m1"}, "trap-rework")
		for _, rec := range []*nodeStateRecord{downstreamWorker, downstreamMerge} {
			assert.Nil(t, rec.GrantedWritablePaths)
			assert.False(t, rec.WritablePathsRefreshNeeded)
			assert.Len(t, rec.Conversation, 1)
		}
	})
}

func TestIssue167_GrantNodeWritablePaths_AuditReadPathAndHighWater(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-audit"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
		Status: StatusRunning, CurrentEpoch: 3,
		InitialWritablePaths: []string{"src/"}, InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved: true,
		Conversation: []nibsession.ConversationEntry{{
			ID: "prior", TimelineSeq: 7, Epoch: 3, Kind: nibsession.ConversationKindDecisionResponse,
		}},
		BoardTimelineHighWater: 10,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	_, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
		RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"},
		Reason: "audit", GrantedBy: "op-7", DecisionID: "dec-9",
	})
	require.NoError(t, err)

	// Reload in a cold actor so the audit must come from durable state, not memory.
	cold := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	state, err := cold.GetRunState(context.Background(), &GetRunStateReq{})
	require.NoError(t, err)
	require.Len(t, state.Nodes, 1)
	node := state.Nodes[0]
	require.Len(t, node.Conversation, 2)
	grant := node.Conversation[1]
	assert.Equal(t, uint64(10), grant.TimelineSeq)
	assert.Equal(t, uint64(3), grant.Epoch)
	assert.Equal(t, "writable_paths_grant", grant.DecisionKind)
	assert.Equal(t, "dec-9", grant.CardID)
	assert.NotEmpty(t, grant.ID)
	assert.Equal(t, []string{"docs/"}, node.GrantedWritablePaths)
	assert.Equal(t, []string{"src/"}, node.InitialWritablePaths)
}

func TestIssue167_GrantNodeWritablePaths_ConfigProjectionAfterReloadAndRerun(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-projection"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
		Status: StatusRunning, CurrentEpoch: 1,
		InitialWritablePaths: []string{"src/"}, InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved: true,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	_, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
		RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"},
	})
	require.NoError(t, err)

	cold := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	state, err := cold.GetRunState(context.Background(), &GetRunStateReq{})
	require.NoError(t, err)
	require.Len(t, state.Nodes, 1)
	assert.Equal(t, []string{"src/"}, state.Nodes[0].InitialWritablePaths)
	assert.Equal(t, []string{"docs/"}, state.Nodes[0].GrantedWritablePaths)
	require.Len(t, state.Nodes[0].Conversation, 1)

	// Simulate a rerun fresh-execution transition: grants clear, initial scope and audit survive.
	st := issue167LoadState(t, sm)
	rec := st.Nodes["worker.w1"]
	resetWorkerRecordForCascade(rec, false)
	st.Revision++
	require.NoError(t, sm.Set(context.Background(), runStateKey, st))
	require.NoError(t, sm.Save(context.Background()))

	rerun := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	state, err = rerun.GetRunState(context.Background(), &GetRunStateReq{})
	require.NoError(t, err)
	require.Len(t, state.Nodes, 1)
	assert.Equal(t, []string{"src/"}, state.Nodes[0].InitialWritablePaths)
	assert.Empty(t, state.Nodes[0].GrantedWritablePaths)
	require.Len(t, state.Nodes[0].Conversation, 1, "grant audit survives rerun")
}

func TestIssue167_GrantNodeWritablePaths_RefreshIgnoresCoveredLiteral(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-covered"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
		Status: StatusRunning, CurrentEpoch: 1,
		InitialWritablePaths: []string{"src/"}, InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved: true,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	ctx := context.Background()

	resp, err := a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
		RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"},
	})
	require.NoError(t, err)
	assert.True(t, resp.RefreshNeeded)

	// A literal already covered by the recursive docs/ grant does not widen the scope.
	resp, err = a.GrantNodeWritablePaths(ctx, &GrantNodeWritablePathsReq{
		RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/guide.md"},
	})
	require.NoError(t, err)
	assert.False(t, resp.RefreshNeeded)
	assert.Equal(t, []string{"docs/", "docs/guide.md"}, resp.GrantedWritablePaths)
}

func TestIssue167_WritablePathsJSONTriState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		initial  []string
		wantJSON string
	}{
		{name: "nil unrestricted", initial: nil, wantJSON: `"initial_writable_paths":null`},
		{name: "explicit empty restricted", initial: []string{}, wantJSON: `"initial_writable_paths":[]`},
		{name: "non-empty", initial: []string{"src/"}, wantJSON: `"initial_writable_paths":["src/"]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := GrantNodeWritablePathsResp{
				InitialWritablePaths:   tc.initial,
				GrantedWritablePaths:   nil,
				EffectiveWritablePaths: tc.initial,
			}
			raw, err := json.Marshal(resp)
			require.NoError(t, err)
			assert.Contains(t, string(raw), tc.wantJSON)
			var decoded GrantNodeWritablePathsResp
			require.NoError(t, json.Unmarshal(raw, &decoded))
			if tc.initial == nil {
				assert.Nil(t, decoded.InitialWritablePaths)
			} else {
				require.NotNil(t, decoded.InitialWritablePaths)
				assert.Equal(t, tc.initial, decoded.InitialWritablePaths)
			}

			summary := NodeRunSummary{
				InitialWritablePaths: tc.initial,
				GrantedWritablePaths: tc.initial,
			}
			raw, err = json.Marshal(summary)
			require.NoError(t, err)
			assert.Contains(t, string(raw), tc.wantJSON)
			var decodedSummary NodeRunSummary
			require.NoError(t, json.Unmarshal(raw, &decodedSummary))
			if tc.initial == nil {
				assert.Nil(t, decodedSummary.InitialWritablePaths)
				assert.Nil(t, decodedSummary.GrantedWritablePaths)
			} else {
				require.NotNil(t, decodedSummary.InitialWritablePaths)
				assert.Equal(t, tc.initial, decodedSummary.InitialWritablePaths)
			}
		})
	}
}

func TestIssue167_GrantNodeWritablePaths_LiteralToRecursiveRequestsRefresh(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-literal-recursive"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
		Status: StatusRunning, CurrentEpoch: 1,
		InitialWritablePaths: []string{"docs"}, InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved: true,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})

	resp, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
		RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"},
	})
	require.NoError(t, err)
	// Prior literal "docs" only authorizes the directory entry itself; recursive "docs/" newly
	// authorizes descendants and must request a RUNNING worker refresh.
	assert.True(t, resp.RefreshNeeded)
	assert.Equal(t, []string{"docs/"}, resp.GrantedWritablePaths)
	assert.Equal(t, []string{"docs", "docs/"}, resp.EffectiveWritablePaths)
	assert.True(t, nibsession.PathWithinWritablePaths(resp.EffectiveWritablePaths, "docs/guide.md"))
}

func TestIssue167_GrantNodeWritablePaths_NarrowGlobDoesNotCoverRecursiveGrant(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-narrow-glob"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
		Status: StatusRunning, CurrentEpoch: 1,
		InitialWritablePaths: []string{"docs/*/*"}, InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved: true,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})

	resp, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
		RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"},
	})
	require.NoError(t, err)
	// docs/*/* matches only two-level descendants and cannot prove coverage of the full
	// recursive docs/ subtree (e.g. docs/guide.md or deeper files).
	assert.False(t, nibsession.PathWithinWritablePaths([]string{"docs/*/*"}, "docs/guide.md"))
	assert.True(t, resp.RefreshNeeded)
	assert.Equal(t, []string{"docs/"}, resp.GrantedWritablePaths)
	assert.Equal(t, []string{"docs/*/*", "docs/"}, resp.EffectiveWritablePaths)
	assert.True(t, nibsession.PathWithinWritablePaths(resp.EffectiveWritablePaths, "docs/guide.md"))
}

func TestIssue167_GrantNodeWritablePaths_TrailingSpacePrefixRuleDoesNotCoverRecursiveGrant(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-space-prefix"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
		Status: StatusRunning, CurrentEpoch: 1,
		InitialWritablePaths: []string{"docs /**"}, InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved: true,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})

	resp, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
		RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"},
	})
	require.NoError(t, err)
	// "docs /**" targets directory "docs " (trailing space), not "docs"; its extracted
	// prefix must not be whitespace-trimmed into apparent coverage of docs/guide.md.
	assert.False(t, nibsession.PathWithinWritablePaths([]string{"docs /**"}, "docs/guide.md"))
	assert.True(t, resp.RefreshNeeded)
	assert.Equal(t, []string{"docs/"}, resp.GrantedWritablePaths)
	assert.Equal(t, []string{"docs /**", "docs/"}, resp.EffectiveWritablePaths)
	assert.True(t, nibsession.PathWithinWritablePaths(resp.EffectiveWritablePaths, "docs/guide.md"))
}

func TestIssue167_GrantNodeWritablePaths_AncestorRecursiveRuleSuppressesRefresh(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-ancestor-recursive"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
		Status: StatusRunning, CurrentEpoch: 1,
		InitialWritablePaths: []string{"docs/"}, InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved: true,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})

	resp, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
		RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/sub/"},
	})
	require.NoError(t, err)
	// The existing recursive docs/ rule demonstrably contains the full docs/sub/ subtree.
	assert.False(t, resp.RefreshNeeded)
	assert.Equal(t, []string{"docs/sub/"}, resp.GrantedWritablePaths)
}

func TestIssue167_GrantNodeWritablePaths_BoardTimelineProjectionAfterReload(t *testing.T) {
	t.Parallel()
	const runID = "run-issue167-board-projection"
	sm := newProbeStateManager()
	issue167SeedState(t, sm, runID, &nodeStateRecord{
		Address: "worker.w1", CanonicalAddress: "worker.w1", Kind: "worker",
		Status: StatusRunning, CurrentEpoch: 2,
		InitialWritablePaths: []string{"src/"}, InitialWritablePathsRestricted: true,
		InitialWritablePathsResolved: true,
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	_, err := a.GrantNodeWritablePaths(context.Background(), &GrantNodeWritablePathsReq{
		RunID: runID, NodeAddr: "worker.w1", Paths: []string{"docs/"},
		Reason: "board projection", GrantedBy: "op-1", DecisionID: "dec-board-1",
	})
	require.NoError(t, err)

	cold := newProbeRunActor(t, runID, sm, RunOptions{Clock: issue167FixedClock})
	state, err := cold.GetRunState(context.Background(), &GetRunStateReq{})
	require.NoError(t, err)
	require.Len(t, state.Nodes, 1)
	persisted := state.Nodes[0].Conversation
	require.Len(t, persisted, 1)
	persistedID := persisted[0].ID
	persistedEpoch := persisted[0].Epoch

	// A normal board entry already exists (no failed resume handoff): its sequence is already
	// occupied, so the persisted grant audit must project after it without colliding.
	board := []nibsession.ConversationEntry{{
		ID: "board-1", TimelineSeq: 1, Epoch: 2, Text: "existing board entry",
	}}
	combined := state.Nodes[0].MergeBoardTimeline(board, 1)
	require.Len(t, combined, 2)
	assert.Equal(t, "board-1", combined[0].ID)
	assert.Equal(t, uint64(1), combined[0].TimelineSeq)
	grant := combined[1]
	assert.Equal(t, "writable_paths_grant", grant.DecisionKind)
	assert.Equal(t, persistedID, grant.ID)
	assert.Equal(t, persistedEpoch, grant.Epoch)
	assert.Greater(t, grant.TimelineSeq, combined[0].TimelineSeq)
	assert.Equal(t, uint64(1), persisted[0].TimelineSeq, "projection must not mutate actor audit state")
	assert.Equal(t, uint64(1), board[0].TimelineSeq, "projection must not mutate board input")

	// A later board entry must still precede the newly persisted grant audit even if the actor's
	// persisted sequence was assigned before it knew about the board timeline.
	laterBoard := []nibsession.ConversationEntry{{
		ID: "board-5", TimelineSeq: 5, Epoch: 2, Text: "later board entry",
	}}
	combined = MergeNodeBoardTimeline(laterBoard, 2, persisted)
	require.Len(t, combined, 2)
	assert.Equal(t, "board-5", combined[0].ID)
	assert.Equal(t, uint64(5), combined[0].TimelineSeq)
	assert.Equal(t, persistedID, combined[1].ID)
	assert.Equal(t, persistedEpoch, combined[1].Epoch)
	assert.Equal(t, uint64(6), combined[1].TimelineSeq)

	// The checkpoint cursor is part of the high-water floor for canonical ordering.
	combined = state.Nodes[0].MergeBoardTimeline(board, 9)
	require.Len(t, combined, 2)
	assert.Equal(t, uint64(10), combined[1].TimelineSeq)
	assert.Equal(t, persistedID, combined[1].ID)
	assert.Equal(t, persistedEpoch, combined[1].Epoch)
}
