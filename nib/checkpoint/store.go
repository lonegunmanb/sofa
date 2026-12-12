package checkpoint

import (
	"context"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/session"
)

// NodeStateStore abstracts control-plane persistence and epoch fencing for node checkpoints. The
// Git branch registration method keeps this contract in the workflow substrate's vocabulary: a
// consumer that does not use Git-backed epochs can implement it as a no-op, but it must still be
// present so the fencing contract stays uniform.
type NodeStateStore interface {
	// RegisterCheckpointBranch registers an e<epoch> checkpoint branch in the run branch ledger
	// before first push.
	RegisterCheckpointBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error
	// BeginCheckpoint verifies reqEpoch == currentEpoch, allocates the next Seq, and persists a
	// StatusPending record.
	BeginCheckpoint(ctx context.Context, reqEpoch uint64, branch, initialSHA string, diary session.DiaryInput) (uint64, error)
	// AppendFinalSHA verifies reqEpoch == currentEpoch and records a new commit SHA onto an
	// existing record.
	AppendFinalSHA(ctx context.Context, reqEpoch, seq uint64, finalSHA string) error
	// CompleteCheckpoint verifies reqEpoch == currentEpoch, stores the artifacts snapshot, and
	// marks the record StatusComplete.
	CompleteCheckpoint(ctx context.Context, reqEpoch, seq uint64, finalSHA string, artifactsSnap *blob.ObjectMeta) error
	// ListCheckpoints returns all checkpoint records ordered newest-to-oldest (Seq descending).
	ListCheckpoints(ctx context.Context) ([]CheckpointRecord, error)
}
