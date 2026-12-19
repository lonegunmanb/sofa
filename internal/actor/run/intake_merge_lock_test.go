package run

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mergeapi"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actorrt"
)

func TestOnMergeCandidateResult_ArchiveLoadErrorDoesNotDoubleUnlock(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	a := NewRunActor(RunOptions{})
	a.SetID("run-archive-err")
	a.SetStateManager(sm)

	st := persistedRunState{
		RunID:       "run-archive-err",
		Status:      RunStatusRunning,
		PlanBlobKey: "missing/plan.sofaplan",
		Nodes:       map[string]*nodeStateRecord{},
	}
	a.mu.Lock()
	require.NoError(t, a.saveStateLocked(ctx, st))
	a.mu.Unlock()

	_, err := a.OnMergeCandidateResult(ctx, &mergeapi.MergeCandidateNotification{
		RequestID:      "req-1",
		RunID:          "run-archive-err",
		MergeNodeAddr:  "merge.main",
		MergeEpoch:     1,
		SourceNodeAddr: "worker.a",
		SourceEpoch:    1,
		Result: runner.MergeCandidateResult{
			Status: runner.MergeStatusSucceeded,
		},
		OccurredAt: time.Now().UTC(),
	})
	require.Error(t, err, "missing plan archive must return an error without panicking on double unlock")
}
