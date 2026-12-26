package run

import (
	"context"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/stretchr/testify/require"
)

type cancelAwareStateManager struct {
	*actorrt.MemStateManager
}

func (m cancelAwareStateManager) Save(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.MemStateManager.Save(ctx)
}

func TestCleanupRejectedRunAdmissionGetsFreshBudgetAfterLock(t *testing.T) {
	origBudget := rejectedAdmissionCleanupTimeout
	rejectedAdmissionCleanupTimeout = 50 * time.Millisecond
	t.Cleanup(func() { rejectedAdmissionCleanupTimeout = origBudget })

	a := NewRunActor(RunOptions{})
	sm := cancelAwareStateManager{MemStateManager: actorrt.NewMemStateManager()}
	a.SetStateManager(sm)
	require.NoError(t, sm.Set(t.Context(), runStateKey, persistedRunState{RunID: "r-rejected"}))
	require.NoError(t, sm.Save(t.Context()))

	a.mu.Lock()
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(started)
		a.cleanupRejectedRunAdmission(t.Context())
		close(done)
	}()
	<-started

	// Hold the actor lock past the entire cleanup RPC persistence budget.
	holdTimer := time.NewTimer(90 * time.Millisecond)
	<-holdTimer.C
	a.mu.Unlock()
	<-done

	exists, err := sm.SimulateDeactivate().Contains(t.Context(), runStateKey)
	require.NoError(t, err)
	require.False(t, exists, "rejected run state must be removed with a fresh post-lock persistence budget")
}
