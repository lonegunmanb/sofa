package domain

import (
	"encoding/json"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// TaskRecord is the rich, persisted task document owned by the pure domain.
type TaskRecord struct {
	TaskID                   string                `json:"task_id"`
	Spec                     model.TaskSpec        `json:"spec"`
	Generation               uint64                `json:"generation"`
	Attempt                  uint64                `json:"attempt"`
	LeaseID                  string                `json:"lease_id,omitempty"`
	LeaseKey                 string                `json:"lease_key,omitempty"`
	CheckpointSeq            uint64                `json:"checkpoint_seq,omitempty"`
	CheckpointDigest         string                `json:"checkpoint_digest,omitempty"`
	CheckpointBlobKey        string                `json:"checkpoint_blob_key,omitempty"`
	Status                   model.TaskStatus      `json:"status"`
	AppliedControlVersion    uint64                `json:"applied_control_version,omitempty"`
	PendingDecisionID        string                `json:"pending_decision_id,omitempty"`
	DecisionAnswer           json.RawMessage       `json:"decision_answer,omitempty"`
	IssuedAt                 time.Time             `json:"issued_at"`
	SubmitDeadline           time.Time             `json:"submit_deadline"`
	UpdatedAt                time.Time             `json:"updated_at"`
	FinishedAt               time.Time             `json:"finished_at,omitempty"`
	ArtifactPin              tasktypes.ArtifactPin `json:"artifact_pin"`
	TerminalStatus           model.TaskStatus      `json:"terminal_status,omitempty"`
	ResultUnknown            bool                  `json:"result_unknown,omitempty"`
	RequeueAfterRelease      bool                  `json:"requeue_after_release,omitempty"`
	WaitForHumanAfterRelease bool                  `json:"wait_for_human_after_release,omitempty"`
}

// State is the persisted TaskActor domain document.
type State struct {
	Task               *TaskRecord                `json:"task,omitempty"`
	Tombstone          *tasktypes.Tombstone       `json:"tombstone,omitempty"`
	Terminal           *tasktypes.TerminalReceipt `json:"terminal,omitempty"`
	PendingReleases    []tasktypes.PendingRelease `json:"pending_releases,omitempty"`
	PendingEvents      []tasktypes.PendingEvent   `json:"pending_events,omitempty"`
	NextEventSeq       uint64                     `json:"next_event_seq,omitempty"`
	LogEvents          []tasktypes.TaskLogEvent   `json:"log_events,omitempty"`
	LogEventBytes      int                        `json:"log_event_bytes,omitempty"`
	LogEventsTruncated bool                       `json:"log_events_truncated,omitempty"`
	NextLogSeq         uint64                     `json:"next_log_seq,omitempty"`
}

// NewState returns an empty domain document.
func NewState() State {
	return State{
		PendingReleases: make([]tasktypes.PendingRelease, 0),
		PendingEvents:   make([]tasktypes.PendingEvent, 0),
	}
}

// Clone deep-copies the mutable parts of the domain document. The generated
// runtime calls it before handing the domain to a decision boundary.
func (s State) Clone() State {
	out := s
	if s.Task != nil {
		task := *s.Task
		task.Spec = cloneSpec(s.Task.Spec)
		task.DecisionAnswer = cloneRaw(s.Task.DecisionAnswer)
		task.ArtifactPin.Refs = cloneRefs(s.Task.ArtifactPin.Refs)
		out.Task = &task
	}
	if s.Tombstone != nil {
		tomb := *s.Tombstone
		out.Tombstone = &tomb
	}
	if s.Terminal != nil {
		receipt := *s.Terminal
		receipt.ArtifactRefs = cloneRefs(s.Terminal.ArtifactRefs)
		if s.Terminal.AckedAt != nil {
			ackedAt := *s.Terminal.AckedAt
			receipt.AckedAt = &ackedAt
		}
		out.Terminal = &receipt
	}
	out.PendingReleases = append([]tasktypes.PendingRelease(nil), s.PendingReleases...)
	out.PendingEvents = cloneEvents(s.PendingEvents)
	out.LogEvents = cloneTaskLogEvents(s.LogEvents)
	return out
}

func cloneSpec(in model.TaskSpec) model.TaskSpec {
	out := in
	out.Payload = cloneRaw(in.Payload)
	out.Inputs = cloneRefs(in.Inputs)
	out.SecretRefs = append([]model.SecretRef(nil), in.SecretRefs...)
	out.Resources.Affinities = append([]model.Affinity(nil), in.Resources.Affinities...)
	out.Resources.Tolerations = append([]string(nil), in.Resources.Tolerations...)
	return out
}

func cloneRefs(in []model.ArtifactRef) []model.ArtifactRef {
	return append([]model.ArtifactRef(nil), in...)
}

func cloneRaw(in json.RawMessage) json.RawMessage {
	if in == nil {
		return nil
	}
	return append(json.RawMessage(nil), in...)
}

func cloneEvents(in []tasktypes.PendingEvent) []tasktypes.PendingEvent {
	out := make([]tasktypes.PendingEvent, len(in))
	for i := range in {
		out[i] = in[i]
		out[i].Payload = cloneRaw(in[i].Payload)
	}
	return out
}

func cloneTaskLogEvents(in []tasktypes.TaskLogEvent) []tasktypes.TaskLogEvent {
	if len(in) == 0 {
		return nil
	}
	out := make([]tasktypes.TaskLogEvent, len(in))
	for i := range in {
		out[i] = cloneTaskLogEvent(in[i])
	}
	return out
}

func cloneTaskLogEvent(in tasktypes.TaskLogEvent) tasktypes.TaskLogEvent {
	out := in
	if in.Usage != nil {
		usage := *in.Usage
		out.Usage = &usage
	}
	return out
}
