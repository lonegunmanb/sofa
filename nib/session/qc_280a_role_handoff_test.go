package session

import (
	"fmt"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQC280aRoleChangeRestoresWritableHandoff(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		SessionRole:          "worker",
		Policy:               testReadOnlyPolicy("reviewer"),
		InitialRecentDiaries: []TimelineCheckpoint{{Seq: 1, Diary: DiaryInput{Completed: []string{"SEEDED_DIARY"}}}},
	})
	require.NotEmpty(t, gates.RecentDiarySummary())
	require.False(t, gates.IsReadOnlyCheckpointRole())

	gates.SetSessionRole("reviewer")
	assert.True(t, gates.IsReadOnlyCheckpointRole())
	assert.Empty(t, gates.RecentDiarySummary())

	gates.SetSessionRole("worker")
	assert.False(t, gates.IsReadOnlyCheckpointRole())
	assert.Empty(t, gates.RecentDiarySummary(), "cleared diary history must not reappear")

	gates.ObserveSessionEvent(gates.SessionGeneration(), runtime.Event{
		Kind: runtime.EventContextPressure,
		ContextPressure: &runtime.ContextPressure{
			Known: true, CurrentContextTokens: 82000, EffectiveAutoCompactLimit: 100000, FillRatio: .82,
		},
	})
	assert.True(t, gates.HandoffDraining())
	assert.False(t, gates.IsReadOnlyCheckpointRole())
}

func TestQC280aRoleChangePreservesExplicitReadOnlyOverride(t *testing.T) {
	gates := newTestGateController(GateControllerConfig{
		SessionRole:            "worker",
		ReadOnlyCheckpointRole: true,
		Policy:                 testReadOnlyPolicy("reviewer"),
	})
	require.True(t, gates.IsReadOnlyCheckpointRole())
	gates.SetSessionRole("worker")
	assert.True(t, gates.IsReadOnlyCheckpointRole())
	gates.SetSessionRole("reviewer")
	assert.True(t, gates.IsReadOnlyCheckpointRole())
	gates.SetReadOnlyCheckpointRole(false)
	assert.True(t, gates.IsReadOnlyCheckpointRole())
	gates.SetSessionRole("worker")
	assert.False(t, gates.IsReadOnlyCheckpointRole())
}

func TestQC280aSetSessionRoleExemptsPolicyRoleFromNoChangeWatchdog(t *testing.T) {
	hooks := &watchdogResultHooks{results: []CheckpointResult{{NoChanges: true}}}
	handler := newWatchdogCheckpointHandler(t,
		GateControllerConfig{Hooks: hooks, Policy: testReadOnlyPolicy("expert2")},
		watchdogCheckpointOptions{HasCustomTerminate: true, SessionRole: "expert2"},
	)
	for i := 1; i <= 9; i++ {
		payload := invokeWatchdogCheckpoint(t, handler, fmt.Sprintf("role-only-%d", i))
		assertNoWatchdogWarning(t, payload)
	}
}
