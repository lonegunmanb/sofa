package runner

import (
	"context"

	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// checkpointSeqFloor is implemented by checkpoint stores that can raise their
// next-sequence floor (for example after a stale resume assignment).
type checkpointSeqFloor interface {
	AdvanceCheckpointSeq(uint64)
}

// checkpointWatermarkSource is implemented by checkpoint stores that can read
// the durable task actor watermark under the active attempt fence.
type checkpointWatermarkSource interface {
	TaskCheckpointWatermark(context.Context) (uint64, bool)
}

// advanceMirrorCheckpointFloor raises the checkpoint store floor so the next
// mirrored checkpoint sequence is strictly above every known sequence.
func advanceMirrorCheckpointFloor(store nibworker.CheckpointStore, floor uint64) {
	if store == nil {
		return
	}
	if advancer, ok := store.(checkpointSeqFloor); ok {
		advancer.AdvanceCheckpointSeq(floor)
	}
}
