package node_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type migrationBindingState struct {
	CurrentEpoch                 uint64 `json:"current_epoch"`
	MigrationStartSHA            string `json:"migration_start_sha,omitempty"`
	MigrationStartEpoch          uint64 `json:"migration_start_epoch,omitempty"`
	RegisteredCheckpointBranches map[string]struct {
		RepoURL string `json:"repo_url"`
		Branch  string `json:"branch"`
		BaseSHA string `json:"base_sha"`
		Epoch   uint64 `json:"epoch"`
	} `json:"registered_checkpoint_branches,omitempty"`
	PendingBranchRegs []node.RegisterManagedBranchReq `json:"pending_branch_regs,omitempty"`
}

func readMigrationBindingState(t *testing.T, rig *testRig) migrationBindingState {
	t.Helper()
	rig.sm.mu.Lock()
	raw := append([]byte(nil), rig.sm.persisted["node_actor_v1"]...)
	rig.sm.mu.Unlock()
	require.NotEmpty(t, raw)
	var state migrationBindingState
	require.NoError(t, json.Unmarshal(raw, &state))
	return state
}

func TestBindMigrationStartAtomicallyPersistsBranchAndOutbox(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-migration-bind", "worker.migrate"
	const r1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const r2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	rig := newTestRig(t, runID, nodeAddr)
	actor := rig.newDaprModeActor()
	_, err := actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	branch := git.CheckpointBranchName(runID, nodeAddr, 1)

	before := rig.sm.SaveCount()
	resp, err := actor.BindMigrationStart(ctx, &node.BindMigrationStartReq{
		Epoch:   1,
		RepoURL: baseStartReq(runID, nodeAddr).RepoURL,
		Branch:  branch,
		BaseSHA: r1,
	})
	require.NoError(t, err)
	require.True(t, resp.OK)
	assert.Equal(t, r1, resp.BaseSHA)
	assert.Equal(t, before+1, rig.sm.SaveCount(), "migration SHA, branch ledger, and outbox must be persisted by one save")

	state := readMigrationBindingState(t, rig)
	assert.Equal(t, r1, state.MigrationStartSHA)
	assert.Equal(t, uint64(1), state.MigrationStartEpoch)
	require.Len(t, state.RegisteredCheckpointBranches, 1)
	for _, entry := range state.RegisteredCheckpointBranches {
		assert.Equal(t, branch, entry.Branch)
		assert.Equal(t, r1, entry.BaseSHA)
		assert.Equal(t, uint64(1), entry.Epoch)
	}
	require.Len(t, state.PendingBranchRegs, 1)
	assert.Equal(t, branch, state.PendingBranchRegs[0].Branch)
	assert.Equal(t, r1, state.PendingBranchRegs[0].BaseSHA)

	// First writer wins: a concurrent/serialized retry with another candidate cannot replace R1 or
	// append a second branch registration.
	before = rig.sm.SaveCount()
	again, err := actor.BindMigrationStart(ctx, &node.BindMigrationStartReq{
		Epoch:   1,
		RepoURL: baseStartReq(runID, nodeAddr).RepoURL,
		Branch:  branch,
		BaseSHA: r2,
	})
	require.NoError(t, err)
	assert.Equal(t, r1, again.BaseSHA)
	assert.Equal(t, before, rig.sm.SaveCount(), "a repeated binding is a pure read of the first writer's value")
	assert.Len(t, readMigrationBindingState(t, rig).PendingBranchRegs, 1)

	bound, err := actor.GetMigrationStart(ctx, &node.GetMigrationStartReq{Epoch: 1})
	require.NoError(t, err)
	assert.Equal(t, r1, bound.BaseSHA)
}

func TestBindMigrationStartRejectsStaleEpoch(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-migration-stale", "worker.migrate"
	rig := newTestRig(t, runID, nodeAddr)
	actor := rig.newDaprModeActor()
	_, err := actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	resp, err := actor.BindMigrationStart(ctx, &node.BindMigrationStartReq{
		Epoch:   2,
		RepoURL: baseStartReq(runID, nodeAddr).RepoURL,
		Branch:  git.CheckpointBranchName(runID, nodeAddr, 2),
		BaseSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	})
	require.NoError(t, err)
	require.False(t, resp.OK)
	assert.True(t, resp.StaleEpoch)
}
