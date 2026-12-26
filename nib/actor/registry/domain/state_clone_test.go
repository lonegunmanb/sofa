package domain

import (
	"testing"
	"time"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/require"
)

func TestStateCloneDeepCopiesDeadAtAndPendingEventSlices(t *testing.T) {
	t.Parallel()

	deadAt := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	orig := NewState()
	orig.Processes["proc-1"] = regtypes.ProcessRecord{
		ProcessID: "proc-1",
		DeadAt:    &deadAt,
	}
	orig.PendingEvents = []regtypes.WorkerLifecycleEvent{
		{
			EventID:        "ev-1",
			Taints:         []string{"gpu=drain"},
			PreviousTaints: []string{"old=taint"},
		},
	}

	cloned := orig.Clone()
	*cloned.Processes["proc-1"].DeadAt = deadAt.Add(time.Hour)
	cloned.PendingEvents[0].Taints[0] = "mutated"
	cloned.PendingEvents[0].PreviousTaints[0] = "mutated-prev"

	require.Equal(t, deadAt, *orig.Processes["proc-1"].DeadAt, "DeadAt pointer must not alias across Clone")
	require.Equal(t, []string{"gpu=drain"}, orig.PendingEvents[0].Taints, "PendingEvents Taints must not alias across Clone")
	require.Equal(t, []string{"old=taint"}, orig.PendingEvents[0].PreviousTaints, "PendingEvents PreviousTaints must not alias across Clone")
}
