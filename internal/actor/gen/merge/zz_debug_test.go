package merge_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
)

func TestDebugSerialDispatchLoss(t *testing.T) {
	for iter := 0; iter < 400; iter++ {
		ctx := context.Background()
		rig := newMergeTestRig(t, 1, nil)
		reqs := []*mergetypes.EnqueueCandidateReq{
			enqueueReq("worker.w1", "sofa/work/run-1/w1"),
			enqueueReq("worker.w2", "sofa/work/run-1/w2"),
			enqueueReq("worker.w3", "sofa/work/run-1/w3"),
		}
		var wg sync.WaitGroup
		for _, req := range reqs {
			wg.Add(1)
			go func(req *mergetypes.EnqueueCandidateReq) {
				defer wg.Done()
				_, _ = rig.actor.EnqueueCandidate(ctx, req)
			}(req)
		}
		wg.Wait()
		state, err := rig.actor.GetState(ctx, &mergetypes.GetMergeStateReq{})
		if err != nil {
			t.Fatal(err)
		}
		if countTickets(state) != 3 {
			fmt.Printf("ITER %d LOST: inflight=%v queue=%d history=%d\n", iter, state.InFlight != nil, len(state.Queue), len(state.History))
			for _, h := range state.History {
				fmt.Printf("  history: src=%s id=%s status=%s err=%q\n", h.SourceNodeAddr, h.RequestID, h.Status, h.ErrorMessage)
			}
			if state.InFlight != nil {
				fmt.Printf("  inflight: src=%s id=%s status=%s err=%q\n", state.InFlight.SourceNodeAddr, state.InFlight.RequestID, state.InFlight.Status, state.InFlight.ErrorMessage)
			}
			for _, q := range state.Queue {
				fmt.Printf("  queue: src=%s id=%s status=%s\n", q.SourceNodeAddr, q.RequestID, q.Status)
			}
			fmt.Printf("  notifications=%d started=%d\n", len(rig.notifier.Notifications()), len(rig.disp.Started()))
			return
		}
	}
	t.Log("no loss observed")
}
