package executor_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

func TestNormalizeAndIsSidecarRole(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "work", executor.NormalizeSidecarRole("  WORK\t"))
	assert.Equal(t, "qc", executor.NormalizeSidecarRole("Qc"))
	assert.Equal(t, "", executor.NormalizeSidecarRole("   "))

	assert.True(t, executor.IsSidecarRole("work"))
	assert.True(t, executor.IsSidecarRole(" QC "))
	assert.False(t, executor.IsSidecarRole("expert1"), "duo_review expert roles must never be forkable")
	assert.False(t, executor.IsSidecarRole(""))
}

func TestLiveSessionRegistryRegisterThenResolve(t *testing.T) {
	t.Parallel()

	reg := executor.NewLiveSessionRegistry()
	require.Empty(t, reg.ActiveRole())

	require.True(t, reg.Register(executor.LiveSessionRecord{Role: "WORK", SessionID: "s-work"}))
	assert.Equal(t, executor.SidecarRoleWork, reg.ActiveRole())

	rec, err := reg.Resolve("")
	require.NoError(t, err)
	assert.Equal(t, "s-work", rec.SessionID)
	assert.Equal(t, executor.SidecarRoleWork, rec.Role, "Register normalizes the stored role")

	require.True(t, reg.Register(executor.LiveSessionRecord{Role: executor.SidecarRoleQC, SessionID: "s-qc"}))
	assert.Equal(t, executor.SidecarRoleQC, reg.ActiveRole())

	rec, err = reg.Resolve("")
	require.NoError(t, err)
	assert.Equal(t, "s-qc", rec.SessionID)

	rec, err = reg.Resolve("work")
	require.NoError(t, err)
	assert.Equal(t, "s-work", rec.SessionID, "an explicit role still resolves the older record")
}

func TestLiveSessionRegistryRejectsNonForkableRolesWithoutTouchingState(t *testing.T) {
	t.Parallel()

	reg := executor.NewLiveSessionRegistry()
	require.True(t, reg.Register(executor.LiveSessionRecord{Role: executor.SidecarRoleWork, SessionID: "s-work"}))

	for _, role := range []string{"expert1", "expert2", "", "unknown"} {
		assert.False(t, reg.Register(executor.LiveSessionRecord{Role: role, SessionID: "poison"}), role)
	}

	assert.Equal(t, executor.SidecarRoleWork, reg.ActiveRole())
	rec, err := reg.Resolve("")
	require.NoError(t, err)
	assert.Equal(t, "s-work", rec.SessionID)
	assert.Len(t, reg.Snapshot(), 1)
}

func TestLiveSessionRegistryResolveErrors(t *testing.T) {
	t.Parallel()

	reg := executor.NewLiveSessionRegistry()
	_, err := reg.Resolve("")
	assert.ErrorIs(t, err, executor.ErrSidecarSessionNotFound)

	require.True(t, reg.Register(executor.LiveSessionRecord{Role: executor.SidecarRoleWork, SessionID: "s-work"}))
	_, err = reg.Resolve("qc")
	require.Error(t, err)
	assert.ErrorIs(t, err, executor.ErrSidecarSessionNotFound)

	var nilReg *executor.LiveSessionRegistry
	_, err = nilReg.Resolve("work")
	assert.ErrorIs(t, err, executor.ErrSidecarSessionNotFound)
	assert.Empty(t, nilReg.ActiveRole())
	assert.Nil(t, nilReg.Snapshot())
	assert.False(t, nilReg.Register(executor.LiveSessionRecord{Role: executor.SidecarRoleWork}))
}

func TestLiveSessionRegistrySnapshotIsDeterministicAndIsolated(t *testing.T) {
	t.Parallel()

	reg := executor.NewLiveSessionRegistry()
	require.True(t, reg.Register(executor.LiveSessionRecord{Role: executor.SidecarRoleQC, SessionID: "s-qc"}))
	require.True(t, reg.Register(executor.LiveSessionRecord{Role: executor.SidecarRoleWork, SessionID: "s-work"}))

	snap := reg.Snapshot()
	require.Len(t, snap, 2)
	assert.Equal(t, executor.SidecarRoleWork, snap[0].Role, "Snapshot order is work then qc regardless of registration order")
	assert.Equal(t, executor.SidecarRoleQC, snap[1].Role)
}

func TestLiveSessionRecordCloneDeepCopiesMutableFields(t *testing.T) {
	t.Parallel()

	model := "gpt"
	record := executor.LiveSessionRecord{
		Role:               executor.SidecarRoleWork,
		HarnessEnv:         map[string]string{"A": "1"},
		HarnessOptionsJSON: []byte(`{"x":1}`),
		Sandbox:            spec.SandboxConfig{Mounts: []spec.MountSpec{{Source: "/src", Target: "/dst"}}},
		Model:              model,
	}

	cloned := record.Clone()
	cloned.HarnessEnv["A"] = "mutated"
	cloned.HarnessOptionsJSON[0] = 'X'
	cloned.Sandbox.Mounts[0].Source = "/other"

	assert.Equal(t, "1", record.HarnessEnv["A"])
	assert.Equal(t, byte('{'), record.HarnessOptionsJSON[0])
	assert.Equal(t, "/src", record.Sandbox.Mounts[0].Source)

	// A record with nil collections stays nil so declaring a nil record never allocates.
	assert.Nil(t, executor.LiveSessionRecord{}.Clone().HarnessEnv)
}

func TestSidecarErrorSentinelsAreDistinct(t *testing.T) {
	t.Parallel()

	assert.False(t, errors.Is(executor.ErrSidecarSessionNotFound, executor.ErrSidecarUnsupported))
	assert.Equal(t, "worker runner: no live harness session registered for the requested role", executor.ErrSidecarSessionNotFound.Error())
	assert.Equal(t, "worker runner: harness does not support native session fork", executor.ErrSidecarUnsupported.Error())
}
