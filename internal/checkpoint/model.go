// Package checkpoint defines checkpoint records and local checkpoint persistence.
package checkpoint

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
)

// Status is a deprecated alias for nibcheckpoint.Status.
//
// Deprecated: use nib/checkpoint.Status instead.
type Status = nibcheckpoint.Status

const (
	// Deprecated: use nib/checkpoint.StatusPending instead.
	StatusPending = nibcheckpoint.StatusPending
	// Deprecated: use nib/checkpoint.StatusComplete instead.
	StatusComplete = nibcheckpoint.StatusComplete
)

var (
	// Deprecated: use nib/checkpoint.ErrStaleEpoch instead.
	ErrStaleEpoch = nibcheckpoint.ErrStaleEpoch
	// Deprecated: use nib/checkpoint.ErrNoAlignedCheckpoint instead.
	ErrNoAlignedCheckpoint = nibcheckpoint.ErrNoAlignedCheckpoint
)

// CheckpointRecord is a deprecated alias for nibcheckpoint.CheckpointRecord.
//
// Deprecated: use nib/checkpoint.CheckpointRecord instead.
type CheckpointRecord = nibcheckpoint.CheckpointRecord

// CheckpointEnvelope is a deprecated alias for nibcheckpoint.CheckpointEnvelope.
//
// Deprecated: use nib/checkpoint.CheckpointEnvelope instead.
type CheckpointEnvelope = nibcheckpoint.CheckpointEnvelope

// NodeStateStore abstracts control-plane persistence and epoch fencing for node checkpoints. The
// Git branch registration method keeps this contract in the sofa Git checkpoint extension.
type NodeStateStore interface {
	// RegisterCheckpointBranch registers an e<epoch> checkpoint branch in the Run branch ledger before first push.
	RegisterCheckpointBranch(ctx context.Context, epoch uint64, repoURL, branch, baseSHA string) error
	// BeginCheckpoint verifies reqEpoch == currentEpoch, allocates the next Seq, and persists a StatusPending record.
	BeginCheckpoint(ctx context.Context, reqEpoch uint64, branch, initialSHA string, diary session.DiaryInput) (uint64, error)
	// AppendFinalSHA verifies reqEpoch == currentEpoch and records a new Git commit SHA onto an existing record.
	AppendFinalSHA(ctx context.Context, reqEpoch, seq uint64, finalSHA string) error
	// CompleteCheckpoint verifies reqEpoch == currentEpoch, stores ArtifactsSnapshot, and marks StatusComplete.
	CompleteCheckpoint(ctx context.Context, reqEpoch, seq uint64, finalSHA string, artifactsSnap *blob.ObjectMeta) error
	// ListCheckpoints returns all checkpoint records ordered newest-to-oldest (Seq descending).
	ListCheckpoints(ctx context.Context) ([]CheckpointRecord, error)
}

// QCReprosCheckpointStore is an optional NodeStateStore extension that also persists a
// QCReprosSnapshot alongside ArtifactsSnapshot when completing a checkpoint.
type QCReprosCheckpointStore interface {
	CompleteCheckpointWithQCRepros(ctx context.Context, reqEpoch, seq uint64, finalSHA string, artifactsSnap, qcReprosSnap *blob.ObjectMeta) error
}

func cloneObjectMeta(meta *blob.ObjectMeta) *blob.ObjectMeta {
	return nibcheckpoint.CloneObjectMeta(meta)
}

func cloneDiaryInput(d session.DiaryInput) session.DiaryInput {
	return nibcheckpoint.CloneDiaryInput(d)
}
