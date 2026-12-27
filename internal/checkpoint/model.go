// Package checkpoint defines checkpoint records and local checkpoint persistence.
package checkpoint

import (
	"context"
	"regexp"
	"strings"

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

// DiaryInput is an alias for nibcheckpoint.DiaryInput.
type DiaryInput = nibcheckpoint.DiaryInput

// CheckpointRecord stores sofa-specific metadata and structured diary context for a single
// two-phase checkpoint. Field names and JSON tags are frozen for Dapr State deserialization
// compatibility.
type CheckpointRecord struct {
	Seq uint64 `json:"seq"`
	// TimelineSeq is a node-wide monotonic position shared by checkpoints and node board
	// conversation entries, so a replayed timeline is strictly ordered. It is unrelated to Seq,
	// which stays the 1-based per-node checkpoint ordinal.
	TimelineSeq uint64 `json:"timeline_seq,omitempty"`
	Epoch       uint64 `json:"epoch"`
	Branch      string `json:"branch"`
	// BaseSHA is the pinned base of the checkpoint branch this record belongs to. Unlike InitialSHA,
	// which advances with every checkpoint, BaseSHA stays stable across the epoch branch.
	BaseSHA           string           `json:"base_sha,omitempty"`
	InitialSHA        string           `json:"initial_sha"`
	FinalSHA          string           `json:"final_sha"`
	CommitSHA         string           `json:"commit_sha,omitempty"`
	ArtifactsSnapshot *blob.ObjectMeta `json:"artifacts_snapshot,omitempty"`
	QCReprosSnapshot  *blob.ObjectMeta `json:"qc_repros_snapshot,omitempty"`
	Diary             DiaryInput       `json:"diary"`
	Status            Status           `json:"status"`
	// ConsecutivePedanticRounds carries the QC circuit-breaker streak earned in this epoch so a
	// same-epoch replacement worker can resume it without a shared control plane.
	ConsecutivePedanticRounds int `json:"consecutive_pedantic_rounds,omitempty"`
	// QCCircuitBroken carries the tripped QC circuit-breaker flag across same-epoch recovery.
	QCCircuitBroken bool `json:"qc_circuit_broken,omitempty"`
	// QCLedgerSnapshot carries the consumed QC round and ledger state so a checkpoint-preserving
	// resume can continue the existing round budget when reset_qc_rounds=false.
	QCLedgerSnapshot []byte `json:"qc_ledger_snapshot,omitempty"`
}

// CheckpointEnvelope is a deprecated alias for nibcheckpoint.CheckpointEnvelope.
//
// Deprecated: use nib/checkpoint.CheckpointEnvelope instead.
type CheckpointEnvelope = nibcheckpoint.CheckpointEnvelope

var commitSHALowerPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// IsValidCommitSHA reports whether sha is an exact 40-character (SHA-1) or 64-character
// (SHA-256) lowercase hex Git commit hash.
func IsValidCommitSHA(sha string) bool {
	return commitSHALowerPattern.MatchString(strings.TrimSpace(sha))
}

// Clone returns a deep copy of r so callers cannot mutate store-owned slices or pointers.
func (r CheckpointRecord) Clone() CheckpointRecord {
	out := r
	out.ArtifactsSnapshot = nibcheckpoint.CloneObjectMeta(r.ArtifactsSnapshot)
	out.QCReprosSnapshot = nibcheckpoint.CloneObjectMeta(r.QCReprosSnapshot)
	out.Diary = nibcheckpoint.CloneDiaryInput(r.Diary)
	out.QCLedgerSnapshot = append([]byte(nil), r.QCLedgerSnapshot...)
	return out
}

// CloneRecords deep-copies a checkpoint record slice.
func CloneRecords(records []CheckpointRecord) []CheckpointRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]CheckpointRecord, len(records))
	for i, r := range records {
		out[i] = r.Clone()
	}
	return out
}

// ValidatePromotableRecord checks that record is a completed checkpoint with a valid commit SHA
// and returns that SHA. It is the single promotion validation shared by the RunActor mutation
// and the server projection.
func ValidatePromotableRecord(record CheckpointRecord) (commitSHA, cause string, ok bool) {
	if record.Seq == 0 {
		return "", "checkpoint record has no sequence", false
	}
	if record.Status != StatusComplete {
		return "", "checkpoint record is not a completed checkpoint", false
	}
	sha := strings.TrimSpace(record.CommitSHA)
	if sha == "" {
		sha = strings.TrimSpace(record.FinalSHA)
	}
	if !IsValidCommitSHA(sha) {
		return "", "checkpoint record has no valid commit sha", false
	}
	return sha, "", true
}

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
