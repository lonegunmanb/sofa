// Package checkpoint provides the domain-neutral checkpoint envelope shared by any distributed
// workflow substrate. Git-specific commit and epoch-branch orchestration lives in the consumer.
package checkpoint

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/nib/blob"
)

// Status represents the lifecycle completion state of a two-phase checkpoint record.
type Status string

const (
	// StatusPending indicates Phase 1 diary persistence has started, before alignment completes.
	StatusPending Status = "PENDING"
	// StatusComplete indicates the domain commit, diary final digest, and BlobStore snapshot are aligned.
	StatusComplete Status = "COMPLETE"
)

var (
	// ErrStaleEpoch is returned when a superseded worker epoch attempts to mutate control-plane state.
	ErrStaleEpoch = errors.New("checkpoint: stale execution epoch")
	// ErrNoAlignedCheckpoint is returned when no aligned complete checkpoint exists for recovery.
	ErrNoAlignedCheckpoint = errors.New("checkpoint: no aligned checkpoint found")
)

// DiaryInput captures the structured checkpoint diary submitted by an agent.
type DiaryInput struct {
	Completed     []string `json:"completed"`
	Hypotheses    []string `json:"hypotheses,omitempty"`
	Decisions     []string `json:"decisions,omitempty"`
	TestEvidence  []string `json:"test_evidence,omitempty"`
	OpenQuestions []string `json:"open_questions,omitempty"`
	NextSteps     []string `json:"next_steps"`
}

// Validate checks that DiaryInput satisfies the domain-neutral protocol invariants.
func (d DiaryInput) Validate() error {
	if err := validateStringSlice("completed", d.Completed); err != nil {
		return err
	}
	if err := validateStringSlice("hypotheses", d.Hypotheses); err != nil {
		return err
	}
	if err := validateStringSlice("decisions", d.Decisions); err != nil {
		return err
	}
	if err := validateStringSlice("test_evidence", d.TestEvidence); err != nil {
		return err
	}
	if err := validateStringSlice("open_questions", d.OpenQuestions); err != nil {
		return err
	}
	if err := validateStringSlice("next_steps", d.NextSteps); err != nil {
		return err
	}
	if len(d.Completed) == 0 && len(d.NextSteps) == 0 {
		return fmt.Errorf("diary must include at least one item in completed or next_steps")
	}
	return nil
}

func validateStringSlice(field string, items []string) error {
	for i, item := range items {
		if strings.TrimSpace(item) == "" {
			return fmt.Errorf("%s[%d] must not be empty", field, i)
		}
	}
	return nil
}

// CheckpointRecord stores metadata and structured diary context for a single two-phase checkpoint.
// Field names and JSON tags are frozen for Dapr State deserialization compatibility.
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

// CheckpointEnvelope is the domain-neutral spelling of CheckpointRecord.
type CheckpointEnvelope = CheckpointRecord

// Clone returns a deep copy of r so callers cannot mutate store-owned slices or pointers.
func (r CheckpointRecord) Clone() CheckpointRecord {
	out := r
	out.ArtifactsSnapshot = CloneObjectMeta(r.ArtifactsSnapshot)
	out.QCReprosSnapshot = CloneObjectMeta(r.QCReprosSnapshot)
	out.Diary = CloneDiaryInput(r.Diary)
	out.QCLedgerSnapshot = append([]byte(nil), r.QCLedgerSnapshot...)
	return out
}

// CloneObjectMeta returns a deep copy of meta.
func CloneObjectMeta(meta *blob.ObjectMeta) *blob.ObjectMeta {
	if meta == nil {
		return nil
	}
	cp := *meta
	return &cp
}

// CloneDiaryInput deep-copies every diary slice.
func CloneDiaryInput(d DiaryInput) DiaryInput {
	return DiaryInput{
		Completed:     append([]string(nil), d.Completed...),
		Hypotheses:    append([]string(nil), d.Hypotheses...),
		Decisions:     append([]string(nil), d.Decisions...),
		TestEvidence:  append([]string(nil), d.TestEvidence...),
		OpenQuestions: append([]string(nil), d.OpenQuestions...),
		NextSteps:     append([]string(nil), d.NextSteps...),
	}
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
