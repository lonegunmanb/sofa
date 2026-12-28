package domain

import (
	"encoding/json"
	"maps"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// TaskRecord is the rich, persisted task document owned by the pure domain.
type TaskRecord struct {
	TaskID                   string                    `json:"task_id"`
	Spec                     model.TaskSpec            `json:"spec"`
	Generation               uint64                    `json:"generation"`
	Attempt                  uint64                    `json:"attempt"`
	LeaseID                  string                    `json:"lease_id,omitempty"`
	LeaseKey                 string                    `json:"lease_key,omitempty"`
	PendingClaimKey          string                    `json:"pending_claim_key,omitempty"`
	ProcessID                string                    `json:"process_id,omitempty"`
	AppID                    string                    `json:"app_id,omitempty"`
	CheckpointSeq            uint64                    `json:"checkpoint_seq,omitempty"`
	CheckpointDigest         string                    `json:"checkpoint_digest,omitempty"`
	CheckpointBlobKey        string                    `json:"checkpoint_blob_key,omitempty"`
	CheckpointHistory        []tasktypes.CheckpointRef `json:"checkpoint_history,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Status                   model.TaskStatus          `json:"status"`
	AppliedControlVersion    uint64                    `json:"applied_control_version,omitempty"`
	PendingDecisionID        string                    `json:"pending_decision_id,omitempty"`
	DecisionAnswer           json.RawMessage           `json:"decision_answer,omitempty"`
	IssuedAt                 time.Time                 `json:"issued_at"`
	SubmitDeadline           time.Time                 `json:"submit_deadline"`
	UpdatedAt                time.Time                 `json:"updated_at"`
	FinishedAt               time.Time                 `json:"finished_at,omitzero"`
	ArtifactPin              tasktypes.ArtifactPin     `json:"artifact_pin"`
	TerminalStatus           model.TaskStatus          `json:"terminal_status,omitempty"`
	ResultUnknown            bool                      `json:"result_unknown,omitempty"`
	RequeueAfterRelease      bool                      `json:"requeue_after_release,omitempty"`
	WaitForHumanAfterRelease bool                      `json:"wait_for_human_after_release,omitempty"`
	ManualPaused             bool                      `json:"manual_paused,omitempty"`
	// PauseSource records the provenance of the current pause so a manual or
	// E-Stop pause can never be resumed by an evacuation coordinator. Legacy
	// records with ManualPaused=true and an empty PauseSource are treated as
	// manual pauses.
	PauseSource tasktypes.PauseSource `json:"pause_source,omitempty"`
	// EvacuationProcessID fences the worker process that owned the task when an
	// evacuation pause committed; only that process may resume it.
	EvacuationProcessID string `json:"evacuation_process_id,omitempty"`
	// PauseFenceEscalated records that an evacuation-owned pause was escalated
	// to E-Stop ownership only by the independent EstopGeneration fence, without
	// a fresh versioned Pause. While set, AppliedControlVersion was not written
	// by a Pause, so an equal-version Pause retry must stay rejected until a
	// fresh versioned pause is accepted or the task resumes.
	PauseFenceEscalated bool `json:"pause_fence_escalated,omitempty"`
	// EstopGeneration fences an attempt that was active when a global E-Stop
	// committed. While non-zero the authoritative write boundary rejects any
	// checkpoint or completion from that attempt regardless of its lease tuple.
	EstopGeneration uint64 `json:"estop_generation,omitempty"`
	// TerminalFromCancel marks a terminal receipt/projection written by the
	// control plane's Cancel rather than by a worker completion. A late in-flight
	// worker outcome must never be mistaken for a duplicate of that cancellation.
	TerminalFromCancel bool `json:"terminal_from_cancel,omitempty"`
	// LastAttemptReason records why the previous attempt ended (for example
	// WORKER_LOST or EVACUATED) so idempotent plugins can reconcile attempts.
	LastAttemptReason string `json:"last_attempt_reason,omitempty"`
	// AttemptStarted witnesses that StartExecution or a first Checkpoint was
	// accepted for the current attempt.
	AttemptStarted bool `json:"attempt_started,omitempty"`
	// Ready reports the fenced readiness of the active RUNNING attempt.
	Ready bool `json:"ready,omitempty"`
	// ReadinessMessage is the normalized human-readable readiness message.
	ReadinessMessage string `json:"readiness_message,omitempty"`
	// StatusAnnotations carries bounded ASCII-keyed diagnostics for the active
	// attempt; terminal states retain the last map for troubleshooting.
	StatusAnnotations map[string]string `json:"status_annotations,omitempty"` //nolint:tmgocheck // optional diagnostics map omitted when empty by contract
	// CancelAbort* retain the fenced assignment that was active when Cancel
	// committed. clearTaskLease drops the live lease identity, but a retried
	// CancelTask must still replay the idempotent abort if the first actor
	// reply was lost after commit.
	CancelAbortLeaseID    string `json:"cancel_abort_lease_id,omitempty"`
	CancelAbortGeneration uint64 `json:"cancel_abort_generation,omitempty"`
	CancelAbortAttempt    uint64 `json:"cancel_abort_attempt,omitempty"`
	CancelAbortProcessID  string `json:"cancel_abort_process_id,omitempty"`
	CancelAbortAppID      string `json:"cancel_abort_app_id,omitempty"`
}

// State is the persisted TaskActor domain document.
type State struct {
	Task                   *TaskRecord                `json:"task,omitempty"`
	Tombstone              *tasktypes.Tombstone       `json:"tombstone,omitempty"`
	Terminal               *tasktypes.TerminalReceipt `json:"terminal,omitempty"`
	PendingReleases        []tasktypes.PendingRelease `json:"pending_releases,omitempty"`
	PendingEvents          []tasktypes.PendingEvent   `json:"pending_events,omitempty"`
	NextEventSeq           uint64                     `json:"next_event_seq,omitempty"`
	PendingJournalEvents   []tasktypes.PendingEvent   `json:"pending_journal_events,omitempty"`
	LastJournalStatus      model.TaskStatus           `json:"last_journal_status,omitempty"`
	LastJournalDecisionID  string                     `json:"last_journal_decision_id,omitempty"`
	LastJournalTerminalKey string                     `json:"last_journal_terminal_key,omitempty"`
}

// clearTaskLease drops the active lease identity along with the worker attribution
// captured when the lease was bound and any pending registry claim key.
func clearTaskLease(rec *TaskRecord) {
	if rec == nil {
		return
	}
	rec.LeaseID, rec.LeaseKey = "", ""
	rec.ProcessID, rec.AppID = "", ""
	rec.PendingClaimKey = ""
	rec.Ready = false
	rec.ReadinessMessage = ""
}

// enqueueRelease appends one deduplicated durable release obligation.
func enqueueRelease(st *State, rel tasktypes.PendingRelease) {
	if st == nil || (rel.LeaseID == "" && rel.LeaseKey == "") {
		return
	}
	for _, existing := range st.PendingReleases {
		if rel.LeaseKey != "" && existing.LeaseKey == rel.LeaseKey {
			return
		}
		if rel.LeaseID != "" && existing.LeaseID == rel.LeaseID {
			return
		}
	}
	st.PendingReleases = append(st.PendingReleases, rel)
}

// releaseActiveClaim queues durable release obligations for the active lease
// and/or queued pending claim, then clears both from the record. It returns true
// when at least one release obligation was recorded.
func releaseActiveClaim(st *State, rec *TaskRecord, now time.Time) bool {
	if st == nil || rec == nil {
		return false
	}
	released := false
	if rec.LeaseID != "" || rec.LeaseKey != "" {
		enqueueRelease(st, tasktypes.PendingRelease{
			LeaseID: rec.LeaseID, LeaseKey: rec.LeaseKey, RequestedAt: now.UTC(),
		})
		released = true
	}
	if rec.PendingClaimKey != "" && rec.PendingClaimKey != rec.LeaseKey {
		enqueueRelease(st, tasktypes.PendingRelease{
			LeaseKey: rec.PendingClaimKey, RequestedAt: now.UTC(),
		})
		released = true
	}
	clearTaskLease(rec)
	return released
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
		task.CheckpointHistory = append([]tasktypes.CheckpointRef(nil), s.Task.CheckpointHistory...)
		task.ArtifactPin.Refs = cloneRefs(s.Task.ArtifactPin.Refs)
		task.StatusAnnotations = maps.Clone(s.Task.StatusAnnotations)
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
	out.PendingJournalEvents = cloneEvents(s.PendingJournalEvents)
	return out
}

func cloneSpec(in model.TaskSpec) model.TaskSpec {
	out := in
	out.Payload = cloneRaw(in.Payload)
	out.Inputs = cloneRefs(in.Inputs)
	out.SecretRefs = append([]model.SecretRef(nil), in.SecretRefs...)
	out.DependsOn = append([]model.TaskDependency(nil), in.DependsOn...)
	out.ParentTaskIDs = append([]string(nil), in.ParentTaskIDs...)
	if in.Run != nil {
		run := *in.Run
		out.Run = &run
	}
	out.Resources.Affinities = append([]model.Affinity(nil), in.Resources.Affinities...)
	out.Resources.Tolerations = append([]string(nil), in.Resources.Tolerations...)
	if in.RequeueOnWorkerLoss != nil {
		policy := *in.RequeueOnWorkerLoss
		out.RequeueOnWorkerLoss = &policy
	}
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
