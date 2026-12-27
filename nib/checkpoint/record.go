// Package checkpoint provides the domain-neutral checkpoint envelope shared by any distributed
// workflow substrate. Git-specific commit and epoch-branch orchestration lives in the consumer.
package checkpoint

import (
	"encoding/json"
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

// CheckpointEnvelope stores domain-neutral metadata and structured diary context for a single
// two-phase checkpoint. Domain-specific state belongs in DomainMeta.
type CheckpointEnvelope struct {
	Seq               uint64           `json:"seq"`
	TimelineSeq       uint64           `json:"timeline_seq,omitempty"`
	Epoch             uint64           `json:"epoch"`
	ArtifactsSnapshot *blob.ObjectMeta `json:"artifacts_snapshot,omitempty"`
	Diary             DiaryInput       `json:"diary"`
	Status            Status           `json:"status"`
	DomainMeta        json.RawMessage  `json:"domain_meta,omitempty"`
}

// Clone returns a deep copy of e so callers cannot mutate store-owned slices or pointers.
func (e CheckpointEnvelope) Clone() CheckpointEnvelope {
	out := CheckpointEnvelope{
		Seq:         e.Seq,
		TimelineSeq: e.TimelineSeq,
		Epoch:       e.Epoch,
		Status:      e.Status,
	}
	out.ArtifactsSnapshot = CloneObjectMeta(e.ArtifactsSnapshot)
	out.Diary = CloneDiaryInput(e.Diary)
	if e.DomainMeta != nil {
		out.DomainMeta = append(json.RawMessage(nil), e.DomainMeta...)
	}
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
