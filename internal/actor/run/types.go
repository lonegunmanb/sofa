package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"strings"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/actor/config"
	mergeapi "github.com/lonegunmanb/sofa/internal/actor/mergeapi"
	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/hcloverride"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

const (
	// OperatorActorType is the singleton Dapr Actor type name for cross-run indexing and recovery.
	OperatorActorType = "OperatorActor"
	// GlobalOperatorActorID is the singleton actor ID for OperatorActor.
	GlobalOperatorActorID = "global"
	// RunActorType is the Dapr Actor type name for per-Run DAG orchestration.
	RunActorType = "RunActor"

	// DefaultReconcileInterval is the default safety-net reminder cadence while a Run is active.
	DefaultReconcileInterval = 5 * time.Second
	// DefaultWorkerCleanupTimeout bounds best-effort worker bundle cleanup during DeleteRun.
	DefaultWorkerCleanupTimeout = 3 * time.Second
	// DefaultReconcileReminderName is the persistent reminder name used by RunActor.
	DefaultReconcileReminderName = "run-reconcile"
	// SystemTransitionRetryReminderName is the one-shot OperatorActor reminder that re-drives an
	// unfinished global pause/resume transition after a transient progress-write failure.
	SystemTransitionRetryReminderName = "operator-system-transition-retry"
	// SystemPauseFinalizeReminderName is the one-shot OperatorActor reminder that finalizes a
	// pending global pause as soon as all in-flight scheduling admission leases drain or expire.
	SystemPauseFinalizeReminderName = "operator-system-pause-finalize"
	// DefaultSchedulingAdmissionLeaseTTL bounds how long an orphaned scheduling admission lease can
	// delay a pending global pause commit after a RunActor crashes mid-admission.
	DefaultSchedulingAdmissionLeaseTTL = 2 * time.Minute
	// DefaultDeleteReminderName is the deterministic reminder that retries an async DeleteRun until
	// the Run reaches DELETED, including across process restarts.
	DefaultDeleteReminderName = "run-delete"
	// DefaultDeleteReminderInterval is the delete reminder's retry cadence.
	DefaultDeleteReminderInterval = 30 * time.Second

	// DefaultNamespace normalizes blank Run namespaces.
	DefaultNamespace = "default"
	// DefaultPubSubName is the default Dapr pubsub component name used for lifecycle events.
	DefaultPubSubName = "sofa-pubsub"
	// DefaultRunEventsTopic is the default pubsub topic for Run status and node event notifications.
	DefaultRunEventsTopic = "sofa.run.events"
	// DefaultSystemEventsTopic is the pubsub topic for authoritative global pause/resume progress.
	DefaultSystemEventsTopic = "sofa.system.events"
)

const (
	ErrCodeNotFound                = "NOT_FOUND"
	ErrCodeConflict                = "CONFLICT"
	ErrCodeInvalidInput            = "INVALID_INPUT"
	ErrCodeProtectedSourceBranch   = "PROTECTED_SOURCE_BRANCH"
	ErrCodeBranchOwnershipConflict = "BRANCH_OWNERSHIP_CONFLICT"
	ErrCodeInvalidBaseSHA          = "INVALID_BASE_SHA"
	ErrCodeInvalidState            = "INVALID_STATE"
	ErrCodeStaleEpoch              = "STALE_EPOCH"
	ErrCodeNoCheckpoint            = "NO_CHECKPOINT"
	ErrCodeGatekeeperUnverified    = "GATEKEEPER_UNVERIFIED"
	ErrCodeResumeTransient         = "RESUME_LOOKUP_TRANSIENT"
	ErrCodeForceSucceedTransient   = "FORCE_SUCCEED_LOOKUP_TRANSIENT"
	ErrCodeSystemPaused            = "SYSTEM_PAUSED"
)

var (
	// ErrRunNotFound indicates the target Run does not exist or has no persisted state.
	ErrRunNotFound = errors.New("run: run not found")
	// ErrNodeNotFound indicates the requested node address does not exist in the Run plan/state.
	ErrNodeNotFound = errors.New("run: node not found")
	// ErrRunConflict indicates an operation conflicts with the current Run lifecycle state.
	ErrRunConflict = errors.New("run: state conflict")
	// ErrNoCheckpoint indicates a FAILED node has no persisted resumable checkpoint.
	ErrNoCheckpoint = errors.New("run: failed node has no resumable checkpoint")
	// ErrGatekeeperUnverified indicates a checkpoint whose gatekeeper verification was not recorded.
	ErrGatekeeperUnverified = errors.New("run: checkpoint gatekeeper verification is required")
	// ErrResumeLookupTransient indicates checkpoint lookup failed transiently and may be retried.
	ErrResumeLookupTransient = errors.New("run: checkpoint lookup temporarily unavailable")
	// ErrForceSucceedLookupTransient indicates force-succeed checkpoint lookup failed transiently.
	ErrForceSucceedLookupTransient = errors.New("run: force-succeed checkpoint lookup temporarily unavailable")
)

// RunStatus identifies the authoritative lifecycle state of a RunActor.
type RunStatus string

const (
	RunStatusPending      RunStatus = "PENDING"
	RunStatusRunning      RunStatus = "RUNNING"
	RunStatusWaitingHuman RunStatus = "WAITING_HUMAN"
	RunStatusPausing      RunStatus = "PAUSING"
	RunStatusPaused       RunStatus = "PAUSED"
	RunStatusSucceeded    RunStatus = "SUCCEEDED"
	RunStatusFailed       RunStatus = "FAILED"
	RunStatusDeleting     RunStatus = "DELETING"
	RunStatusDeleted      RunStatus = "DELETED"
)

// RunSummary captures lightweight metadata stored in OperatorActor("global").
type RunSummary struct {
	RunID        string    `json:"run_id"`
	Namespace    string    `json:"namespace"`
	Status       RunStatus `json:"status"`
	PlanBlobKey  string    `json:"plan_blob_key,omitempty"`
	PlanSHA256   string    `json:"plan_sha256,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	// CreatedBy records which trusted caller created the Run, so the control plane can tell an
	// agent-created Run from an operator-created one without trusting the agent.
	CreatedBy session.CallerSource `json:"created_by,omitempty"`
	// MCPLineageDepth is 1 for an MCP-created Run and parent+1 for a Run it spawned, which bounds
	// runaway agent self-replication.
	MCPLineageDepth uint32 `json:"mcp_lineage_depth,omitempty"`
	// ManualPaused marks a paused Run; PauseSource distinguishes a manual pause from a global one.
	ManualPaused bool   `json:"manual_paused,omitempty"`
	PauseSource  string `json:"pause_source,omitempty"`
	// SystemGeneration is the newest global pause/resume intent generation this Run applied.
	SystemGeneration uint64 `json:"system_generation,omitempty"`
	// Revision is the monotonic RunActor state revision, used to fence stale projections.
	Revision uint64 `json:"revision,omitempty"`
	// ResumeQueued records a ResumeRun that arrived while the Run was still PAUSING.
	ResumeQueued       bool   `json:"resume_queued,omitempty"`
	ResumeQueuedSource string `json:"resume_queued_source,omitempty"`
}

// NodeRunSummary provides an authoritative snapshot of one Run DAG node for REST/UI queries.
type NodeRunSummary struct {
	Address          string     `json:"address"`
	CanonicalAddress string     `json:"canonical_address"`
	Kind             string     `json:"kind"`
	ModulePath       string     `json:"module_path,omitempty"`
	Status           NodeStatus `json:"status"`
	CurrentEpoch     uint64     `json:"current_epoch"`
	// TaskID/Generation/ControlVersion expose the nib task correlation owned by this node.
	TaskID         string `json:"task_id,omitempty"`
	Generation     uint64 `json:"generation,omitempty"`
	ControlVersion uint64 `json:"control_version,omitempty"`
	// PendingDecisionID names the single decision card the node currently awaits, if any.
	PendingDecisionID string                       `json:"pending_decision_id,omitempty"`
	WorkBranch        string                       `json:"work_branch,omitempty"`
	CommitSHA         string                       `json:"commit_sha,omitempty"`
	Artifacts         []artifact.PublishedArtifact `json:"artifacts,omitempty"`    //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	DynamicKeys       []string                     `json:"dynamic_keys,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ErrorMessage      string                       `json:"error_message,omitempty"`
	AfterSteps        []AfterStepRecord            `json:"after_steps,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// InitialRepoURL/InitialRef/InitialBaseSHA expose the pinned upstream triple a
	// serialized_worker chain always re-derives slice 0 from.
	InitialRepoURL string `json:"initial_repo_url,omitempty"`
	InitialRef     string `json:"initial_ref,omitempty"`
	InitialBaseSHA string `json:"initial_base_sha,omitempty"`
	// RepoURL/BaseSHA expose the pinned upstream pair this node is dispatched from, so a diverged
	// Run can anchor the exact commit it re-dispatches from without a second Actor round trip.
	RepoURL string `json:"repo_url,omitempty"`
	BaseSHA string `json:"base_sha,omitempty"`
	// WorkBranches lists the published branch of every serialized_worker slice in
	// declaration order as far as the rolling chain got.
	WorkBranches []string `json:"work_branches,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// Slices reports the per-slice rolling state of a serialized_worker chain.
	Slices []SerializedSliceSummary `json:"slices,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// DependsOn lists the canonical addresses of the DAG nodes this node consumes, sorted and
	// deduplicated. Only graph-bearing kinds appear: workers, merge hosts, modules and preserve
	// anchors. Plan-local resource blocks are never reported as edges.
	DependsOn []string `json:"depends_on,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// ParentDynamicAddr is the canonical address of the dynamic_worker / serialized_worker that
	// expanded this instance node. It is empty for every node declared directly in the plan.
	ParentDynamicAddr string `json:"parent_dynamic_addr,omitempty"`
	// ResumeGuidance* expose the durable guidance accepted by the latest checkpoint resume so the
	// control plane can idempotently reconcile a missing board projection after a crash.
	ResumeGuidanceID         string               `json:"resume_guidance_id,omitempty"`
	ResumeGuidanceSource     session.CallerSource `json:"resume_guidance_source,omitempty"`
	ResumeGuidanceMessage    string               `json:"resume_guidance_message,omitempty"`
	ResumeGuidanceGeneration uint64               `json:"resume_guidance_generation,omitempty"`
	// InheritedCheckpoint* expose the permitted pre-resume checkpoint reference so the control
	// plane can project server-computed resume eligibility scoped to the current lineage.
	InheritedCheckpointSeq     uint64 `json:"inherited_checkpoint_seq,omitempty"`
	InheritedCheckpointDigest  string `json:"inherited_checkpoint_digest,omitempty"`
	InheritedCheckpointBlobKey string `json:"inherited_checkpoint_blob_key,omitempty"`
	// LineageCheckpoints are the run-persisted lineage-scoped checkpoint references available
	// even after the nib task terminal receipt expires.
	LineageCheckpoints []task.CheckpointRef `json:"lineage_checkpoints,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// ForceAccepted and the ForceAccept* audit fields expose the operator override that
	// promoted a FAILED worker node's checkpoint commit to SUCCEEDED.
	ForceAccepted                 bool                 `json:"force_accepted,omitempty"`
	ForceAcceptReason             string               `json:"force_accept_reason,omitempty"`
	ForceAcceptSource             session.CallerSource `json:"force_accept_source,omitempty"`
	ForceAcceptCheckpointSeq      uint64               `json:"force_accept_checkpoint_seq,omitempty"`
	ForceAcceptCheckpointSHA      string               `json:"force_accept_checkpoint_sha,omitempty"`
	ForceAcceptGatekeeperVerified bool                 `json:"force_accept_gatekeeper_verified,omitempty"`
	ForceAcceptedAt               string               `json:"force_accepted_at,omitempty"`
	// ForceAcceptPending marks a force-accept whose shared work ref promotion has not yet confirmed.
	ForceAcceptPending bool `json:"force_accept_pending,omitempty"`
	// InitialWritablePaths and GrantedWritablePaths project the worker's persisted static
	// writable_paths scope and accumulated temporary grants after an actor state reload, including
	// after rerun (Issue #167). InitialWritablePaths keeps the Issue #47 tri-state across JSON:
	// nil encodes null (unrestricted) and an explicitly empty restricted allowlist encodes [].
	InitialWritablePaths []string `json:"initial_writable_paths"`
	GrantedWritablePaths []string `json:"granted_writable_paths"`
	// Conversation exposes the Run-owned node board/timeline entries (including writable_paths
	// grant audits) through the actor read projection.
	Conversation []session.ConversationEntry `json:"conversation,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// SerializedSliceSummary is the observability view of one serialized_worker slice.
type SerializedSliceSummary struct {
	Address    string     `json:"address"`
	Key        string     `json:"key"`
	Status     NodeStatus `json:"status"`
	WorkBranch string     `json:"work_branch,omitempty"`
	CommitSHA  string     `json:"commit_sha,omitempty"`
	// BasedSource/BaseSHA expose the locked baseline the slice was dispatched from, which is
	// always the preceding slice's published (work_branch, commit_sha) pair.
	BasedSource string `json:"based_source,omitempty"`
	BaseSHA     string `json:"base_sha,omitempty"`
}

// AfterStepRecord is one persisted step of a host node's serial `after` chain. The RunActor
// record is authoritative; NodeActor.GetState only mirrors it.
type AfterStepRecord struct {
	Index         int        `json:"index"`
	Address       string     `json:"address"`
	Kind          string     `json:"kind"`
	Status        NodeStatus `json:"status"`
	Output        *WireValue `json:"output,omitempty"`
	UpdatedURL    string     `json:"updated_url,omitempty"`
	UpdatedBranch string     `json:"updated_branch,omitempty"`
	UpdatedSHA    string     `json:"updated_sha,omitempty"`
	ErrorMessage  string     `json:"error_message,omitempty"`
	// TrapType is the trap type label of a `trap` step ("human" or "timer").
	TrapType string `json:"trap_type,omitempty"`
	// TrapCardID binds a `trap "human"` step to the decision card raised on its host.
	TrapCardID string `json:"trap_card_id,omitempty"`
	// TrapCardAttempt counts fresh taskless cards issued after an invalid answer to the same
	// parked step. Zero is the first card; every rotation increments it to keep card ids unique.
	TrapCardAttempt int `json:"trap_card_attempt,omitempty"`
	// DeadlineAt is the persisted zero-slot deadline of an ARMED `trap "timer"` step.
	DeadlineAt *time.Time `json:"deadline_at,omitempty"`
	// ReworkName records the last `rework` block that re-ran the host for this step.
	ReworkName string `json:"rework_name,omitempty"`
	// Outcome records the human answer that resolved a `trap "human"` step.
	Outcome string `json:"outcome,omitempty"`
	// ArmedAt is the wall-clock origin of a polling trap's outer timeout.
	ArmedAt time.Time `json:"armed_at,omitzero"`
	// PollInterval is the normalized poll cadence of a polling trap step.
	PollInterval time.Duration `json:"poll_interval,omitempty"`
	// PollLastAt is the time of the last accepted poll result.
	PollLastAt time.Time `json:"poll_last_at,omitzero"`
	// PollInFlight reports whether a dispatched poll has not been applied yet.
	PollInFlight bool `json:"poll_in_flight,omitempty"`
	// PollStartedAt is the in-flight token of the outstanding poll dispatch.
	PollStartedAt time.Time `json:"poll_started_at,omitzero"`
	// PollReminderName is the periodic Dapr reminder that drives polling.
	PollReminderName string `json:"poll_reminder_name,omitempty"`
	// ExpectedHeadSHA fences poll results and reworks against the pre-arm commit.
	ExpectedHeadSHA string `json:"expected_head_sha,omitempty"`
	// LastObserved is the last upstream status observed by a poll.
	LastObserved string `json:"last_observed,omitempty"`
	// LastReworkSHA records the head SHA that already triggered a rework.
	LastReworkSHA string `json:"last_rework_sha,omitempty"`
	// DispatchInFlight reports whether a dispatched attempt of this step has not come back yet.
	DispatchInFlight bool `json:"dispatch_in_flight,omitempty"`
	// DispatchStartedAt is the token of the outstanding dispatch attempt. It lets a lost callback
	// be detected instead of wedging the chain forever.
	DispatchStartedAt time.Time `json:"dispatch_started_at,omitzero"`
}

// WirePathStep serializes one step of a cty.Path for lossless sensitivity mark transport.
type WirePathStep struct {
	Attribute *string    `json:"attribute,omitempty"`
	Index     *WireIndex `json:"index,omitempty"`
}

// WireIndex encodes an index key along a cty.Path.
type WireIndex struct {
	Type  json.RawMessage `json:"type"`
	Value json.RawMessage `json:"value"`
}

// WireValue serializes a cty.Value alongside type info and golden.SensitiveMark paths.
type WireValue struct {
	TypeJSON       json.RawMessage  `json:"type_json,omitempty"`
	ValueJSON      json.RawMessage  `json:"value_json,omitempty"`
	Unknown        bool             `json:"unknown,omitempty"`
	Sensitive      bool             `json:"sensitive,omitempty"`
	HasMarks       bool             `json:"has_marks,omitempty"`
	SensitivePaths [][]WirePathStep `json:"sensitive_paths,omitempty"`
}

// EncodeWireValue encodes val into a JSON-safe WireValue preserving golden.SensitiveMark metadata.
func EncodeWireValue(val cty.Value) (WireValue, error) {
	if val == cty.NilVal {
		return WireValue{Unknown: true}, nil
	}
	unmarked, pathMarks := val.UnmarkDeepWithPaths()
	typeJSON, err := ctyjson.MarshalType(unmarked.Type())
	if err != nil {
		return WireValue{}, fmt.Errorf("encode cty type: %w", err)
	}

	var sensitivePaths [][]WirePathStep
	hasSensitive := val.HasMark(golden.SensitiveMark)
	for _, pvm := range pathMarks {
		if _, ok := pvm.Marks[golden.SensitiveMark]; !ok {
			continue
		}
		hasSensitive = true
		steps, err := encodeWirePath(pvm.Path)
		if err != nil {
			return WireValue{}, err
		}
		sensitivePaths = append(sensitivePaths, steps)
	}

	hasMarks := len(pathMarks) > 0 || val.HasMark(golden.SensitiveMark)
	if !unmarked.IsWhollyKnown() {
		return WireValue{
			TypeJSON:       typeJSON,
			Unknown:        true,
			Sensitive:      hasSensitive,
			HasMarks:       hasMarks,
			SensitivePaths: sensitivePaths,
		}, nil
	}

	valJSON, err := ctyjson.Marshal(unmarked, unmarked.Type())
	if err != nil {
		return WireValue{}, fmt.Errorf("encode cty value: %w", err)
	}
	return WireValue{
		TypeJSON:       typeJSON,
		ValueJSON:      valJSON,
		Sensitive:      hasSensitive,
		HasMarks:       hasMarks,
		SensitivePaths: sensitivePaths,
	}, nil
}

// DecodeWireValue reconstructs a cty.Value (including golden.SensitiveMark paths) from WireValue.
func (w WireValue) DecodeWireValue() (cty.Value, error) {
	if len(w.TypeJSON) == 0 {
		if w.Unknown {
			val := cty.DynamicVal
			if w.Sensitive || w.HasMarks {
				val = val.Mark(golden.SensitiveMark)
			}
			return val, nil
		}
		return cty.NilVal, nil
	}
	t, err := ctyjson.UnmarshalType(w.TypeJSON)
	if err != nil {
		return cty.NilVal, fmt.Errorf("decode cty type: %w", err)
	}
	var val cty.Value
	if w.Unknown || len(w.ValueJSON) == 0 {
		val = cty.UnknownVal(t)
	} else {
		val, err = ctyjson.Unmarshal(w.ValueJSON, t)
		if err != nil {
			return cty.NilVal, fmt.Errorf("decode cty value: %w", err)
		}
	}
	if len(w.SensitivePaths) > 0 {
		pvs := make([]cty.PathValueMarks, 0, len(w.SensitivePaths))
		for _, steps := range w.SensitivePaths {
			p, err := decodeWirePath(steps)
			if err != nil {
				return cty.NilVal, err
			}
			pvs = append(pvs, cty.PathValueMarks{
				Path:  p,
				Marks: cty.NewValueMarks(golden.SensitiveMark),
			})
		}
		val = val.MarkWithPaths(pvs)
	} else if w.Sensitive || w.HasMarks {
		val = val.Mark(golden.SensitiveMark)
	}
	return val, nil
}

func encodeWirePath(p cty.Path) ([]WirePathStep, error) {
	steps := make([]WirePathStep, 0, len(p))
	for _, step := range p {
		switch s := step.(type) {
		case cty.GetAttrStep:
			name := s.Name
			steps = append(steps, WirePathStep{Attribute: &name})
		case cty.IndexStep:
			unmarkedKey, _ := s.Key.UnmarkDeep()
			kt, err := ctyjson.MarshalType(unmarkedKey.Type())
			if err != nil {
				return nil, fmt.Errorf("encode path key type: %w", err)
			}
			kv, err := ctyjson.Marshal(unmarkedKey, unmarkedKey.Type())
			if err != nil {
				return nil, fmt.Errorf("encode path key value: %w", err)
			}
			steps = append(steps, WirePathStep{Index: &WireIndex{Type: kt, Value: kv}})
		default:
			return nil, fmt.Errorf("unsupported cty path step %T", step)
		}
	}
	return steps, nil
}

func decodeWirePath(steps []WirePathStep) (cty.Path, error) {
	if len(steps) == 0 {
		return nil, nil
	}
	p := make(cty.Path, 0, len(steps))
	for _, step := range steps {
		switch {
		case step.Attribute != nil:
			p = p.GetAttr(*step.Attribute)
		case step.Index != nil:
			kt, err := ctyjson.UnmarshalType(step.Index.Type)
			if err != nil {
				return nil, fmt.Errorf("decode path key type: %w", err)
			}
			kv, err := ctyjson.Unmarshal(step.Index.Value, kt)
			if err != nil {
				return nil, fmt.Errorf("decode path key value: %w", err)
			}
			p = p.Index(kv)
		default:
			return nil, errors.New("invalid empty wire path step")
		}
	}
	return p, nil
}

// EvaluatedOutput stores an evaluated Run output along with its declared sensitivity metadata.
type EvaluatedOutput struct {
	Name           string           `json:"name"`
	Description    string           `json:"description,omitempty"`
	Sensitive      bool             `json:"sensitive,omitempty"`
	HasMarks       bool             `json:"has_marks,omitempty"`
	Unknown        bool             `json:"unknown,omitempty"`
	TypeJSON       json.RawMessage  `json:"type_json,omitempty"`
	ValueJSON      json.RawMessage  `json:"value_json,omitempty"`
	SensitivePaths [][]WirePathStep `json:"sensitive_paths,omitempty"`
}

// DecodeValue reconstructs the evaluated cty.Value (including golden.SensitiveMark metadata).
func (o EvaluatedOutput) DecodeValue() (cty.Value, error) {
	wire := WireValue{
		TypeJSON:       o.TypeJSON,
		ValueJSON:      o.ValueJSON,
		Unknown:        o.Unknown,
		Sensitive:      o.Sensitive,
		HasMarks:       o.HasMarks,
		SensitivePaths: o.SensitivePaths,
	}
	val, err := wire.DecodeWireValue()
	if err != nil {
		return cty.NilVal, err
	}
	if o.Sensitive && !val.HasMark(golden.SensitiveMark) {
		val = val.Mark(golden.SensitiveMark)
	}
	return val, nil
}

// UpsertRunReq inserts or updates a RunSummary in OperatorActor("global").
type UpsertRunReq struct {
	Summary RunSummary `json:"summary"`
	// RequireNotPaused atomically refuses the first registration of a Run while the durable global
	// pause lock is active. OperatorActor serializes it with the global pause transition so a Run
	// can never slip into the index between the pause snapshot and the lock commit.
	RequireNotPaused bool `json:"require_not_paused,omitempty"`
}

// UpsertRunResp returns the normalized stored RunSummary.
type UpsertRunResp struct {
	OK           bool       `json:"ok"`
	Summary      RunSummary `json:"summary"`
	ErrorCode    string     `json:"error_code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
}

// GetRunSummaryReq fetches a single RunSummary by run_id from OperatorActor.
type GetRunSummaryReq struct {
	RunID string `json:"run_id"`
}

// GetRunSummaryResp returns whether the Run exists and its RunSummary.
type GetRunSummaryResp struct {
	Found     bool       `json:"found"`
	Summary   RunSummary `json:"summary,omitempty"`
	ErrorCode string     `json:"error_code,omitempty"`
}

// ListRunsReq lists indexed Runs optionally filtered by namespace or status.
type ListRunsReq struct {
	Namespace string    `json:"namespace,omitempty"`
	Status    RunStatus `json:"status,omitempty"`
}

// ListRunsResp returns matching RunSummary items sorted newest-first (CreatedAt desc, RunID asc).
type ListRunsResp struct {
	Runs []RunSummary `json:"runs"`
}

// RemoveRunReq removes a Run entry from OperatorActor("global") after DeleteRun completes.
type RemoveRunReq struct {
	RunID string `json:"run_id"`
}

// RemoveRunResp indicates whether an entry was deleted from OperatorActor.
type RemoveRunResp struct {
	Removed bool `json:"removed"`
}

// RecoverActiveRunsReq triggers OperatorActor to wake all RUNNING/PAUSING Runs after control-plane restart.
type RecoverActiveRunsReq struct {
	Reason string `json:"reason,omitempty"`
}

// RecoverActiveRunsResp reports which RunIDs were woken via Reconcile and any per-run failures.
type RecoverActiveRunsResp struct {
	RecoveredRunIDs []string          `json:"recovered_run_ids,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	FailedRuns      map[string]string `json:"failed_runs,omitempty"`       //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// StartRunReq initializes a new RunActor execution from an uploaded .sofaplan BlobStore archive.
type StartRunReq struct {
	RunID                 string                     `json:"run_id"`
	Namespace             string                     `json:"namespace,omitempty"`
	PlanBlobKey           string                     `json:"plan_blob_key,omitempty"`
	PlanSHA256            string                     `json:"plan_sha256,omitempty"`
	RunOverrides          map[string]string          `json:"run_overrides,omitempty"`
	RequiredArch          string                     `json:"required_arch,omitempty"`
	TargetPlatform        *harnessinstaller.Platform `json:"target_platform,omitempty"`
	MaxGatekeeperReworks  int                        `json:"max_gatekeeper_reworks,omitempty"`
	MaxArtifactReworks    int                        `json:"max_artifact_reworks,omitempty"`
	StallTimeout          time.Duration              `json:"stall_timeout,omitempty"`
	WatchdogCheckInterval time.Duration              `json:"watchdog_check_interval,omitempty"`
	// Lineage records the parent Run a diverged Run was cloned from.
	Lineage *DivergeLineage `json:"lineage,omitempty"`
	// DivergeOperation binds a diverged Run to the idempotent operation that created it so a
	// reserved operation can never reconcile an unrelated pre-existing Run at the same target ID.
	DivergeOperation *DivergeOperationOwnership `json:"diverge_operation,omitempty"`
	// DivergeCandidates requests independent candidate task execution for one or more worker
	// nodes. Each candidate receives its own nib OwnerRef.SubID and TaskSpec; the best succeeded
	// candidate commit is promoted to the node's shared work ref.
	DivergeCandidates []DivergeCandidateSpec `json:"diverge_candidates,omitempty"`
	// SeededNodes carries the reused upstream subgraph cloned from the parent Run. Keys are
	// canonical node addresses, including already expanded dynamic_worker child instances.
	SeededNodes map[string]SeededNodeSpec `json:"seeded_nodes,omitempty"`
	// SeededArtifacts holds the artifacts already copied under runs/<new_run_id>/.
	SeededArtifacts map[string]artifact.PublishedArtifact `json:"seeded_artifacts,omitempty"`
	// SeededLedgerEntries restores the gitx.Ledger entries of the branch pointers the parent
	// Run's cleanup must never delete (sofa/base/<run>/... anchors and reused work branches).
	SeededLedgerEntries []gitx.BranchEntry `json:"seeded_ledger_entries,omitempty"`
	// PinnedNodeBases locks the (BasedSource, BaseSHA) pair of the diverged start nodes so their
	// first dispatch can never re-resolve a moving source ref.
	PinnedNodeBases map[string]PinnedBaseSpec `json:"pinned_node_bases,omitempty"`
	// NodeOverrides carries the operator HCL overlay of every node in the diverged reset subgraph.
	// Keys are canonical node addresses; a seeded/reused node may never carry one.
	NodeOverrides map[string]PersistedNodeOverride `json:"node_overrides,omitempty"`
	// CreatedBy records the trusted caller identity that created the Run. It is minted by the
	// server (never by the caller of the API) and inherited unchanged by every later projection.
	CreatedBy session.CallerSource `json:"created_by,omitempty"`
	// MCPLineageDepth is the agent self-replication depth; 0 means "not an MCP-created Run".
	MCPLineageDepth uint32 `json:"mcp_lineage_depth,omitempty"`
	// SingleUse makes this start request refuse to resume an already initialized Run, so a
	// pre-allocated run_id can only ever be redeemed once.
	SingleUse bool `json:"single_use,omitempty"`
	// DivergeAdmission carries the RunActor-owned source admission fence that StartRun must
	// atomically commit before the child becomes durable. Nil preserves legacy StartRun.
	DivergeAdmission *DivergeAdmissionCommit `json:"diverge_admission,omitempty"`
}

// DivergeLineage records which parent Run and node a diverged Run was cloned from.
type DivergeLineage struct {
	ParentRunID      string `json:"parent_run_id"`
	DivergedFromNode string `json:"diverged_from_node"`
	// BaseMode is "base" for the original pinned base or "work_head" for the parent's head.
	BaseMode string `json:"base_mode"`
}

// DivergeOperationOwnership is the durable marker written into a diverged Run at StartRun. A
// reserved diverge operation may reconcile against an existing target Run only when both the
// operation identity and canonical request fingerprint match this marker.
type DivergeOperationOwnership struct {
	OperationIdentity  string `json:"operation_identity"`
	RequestFingerprint string `json:"request_fingerprint"`
}

// DivergeCandidateSpec describes one independently submitted candidate branch of a node.
type DivergeCandidateSpec struct {
	NodeAddr    string `json:"node_addr"`
	CandidateID string `json:"candidate_id"`
	Priority    int32  `json:"priority,omitempty"`
}

// DivergeGroupState persists the configured candidates of one Diverge parent node.
type DivergeGroupState struct {
	ParentAddr string                 `json:"parent_addr"`
	Candidates []DivergeCandidateSpec `json:"candidates,omitempty"`
}

// SeededNodeSpec is the cloned snapshot of one reused node from the parent Run.
type SeededNodeSpec struct {
	Status          NodeStatus                   `json:"status,omitempty"`
	Kind            string                       `json:"kind,omitempty"`
	BasedSource     string                       `json:"based_source,omitempty"`
	BaseSHA         string                       `json:"base_sha,omitempty"`
	RepoURL         string                       `json:"repo_url,omitempty"`
	WorkBranch      string                       `json:"work_branch,omitempty"`
	CommitSHA       string                       `json:"commit_sha,omitempty"`
	Result          *string                      `json:"result,omitempty"`
	Artifacts       []artifact.PublishedArtifact `json:"artifacts,omitempty"`
	DynamicExpanded bool                         `json:"dynamic_expanded,omitempty"`
	DynamicKeys     []string                     `json:"dynamic_keys,omitempty"`
	DynamicElements map[string]WireValue         `json:"dynamic_elements,omitempty"`
	ModuleOutputs   map[string]EvaluatedOutput   `json:"module_outputs,omitempty"`
	ReusedFrom      *ReusedNodeOrigin            `json:"reused_from,omitempty"`
}

// PinnedBaseSpec locks the base pair of a diverged start node.
type PinnedBaseSpec struct {
	RepoURL     string `json:"repo_url,omitempty"`
	BasedSource string `json:"based_source,omitempty"`
	BaseSHA     string `json:"base_sha"`
}

// PersistedNodeOverride stores the operator-authored HCL overlay of one diverged node. OverlayHCL
// is exactly what the operator submitted; MergedHCL is the effective source the RunActor derived
// from it, retained so a reload can re-derive the same dispatch config and so the audit trail
// shows what actually ran.
type PersistedNodeOverride struct {
	OverlayHCL string                   `json:"overlay_hcl"`
	Mode       hcloverride.OverrideMode `json:"mode"`
	MergedHCL  string                   `json:"merged_hcl,omitempty"`
}

// Clone returns a deep copy so the persisted map never aliases a caller's value.
func (o PersistedNodeOverride) Clone() PersistedNodeOverride { return o }

// AvailableSymbols is the HCL completion symbol table offered by the node editor. It aliases the
// diverge projection so the REST wire shape and the editor's expectation can never drift apart.
type AvailableSymbols = hcloverride.AvailableSymbols

// HclDiagnostic is one positional HCL validation diagnostic returned with a 422 response.
type HclDiagnostic = hcloverride.Diagnostic

// NodeHCLResponse is the `GET /api/v1/runs/{run_id}/nodes/{node_addr}/hcl` payload.
type NodeHCLResponse struct {
	RunID            string           `json:"run_id"`
	NodeAddr         string           `json:"node_addr"`
	Kind             string           `json:"kind"`
	HCL              string           `json:"hcl"`
	HasWorkHead      bool             `json:"has_work_head"`
	WorkHeadSHA      string           `json:"work_head_sha,omitempty"`
	BaseSHA          string           `json:"base_sha,omitempty"`
	AvailableSymbols AvailableSymbols `json:"available_symbols,omitempty"`
}

// DivergeRunRequest is the `POST /api/v1/runs/{run_id}/nodes/{node_addr}/diverge` payload.
// Envs and Secrets are the only credential inputs: the handler never inherits the source Run's
// override scope or its Run-scoped secrets.
type DivergeRunRequest struct {
	Namespace    string `json:"namespace"`
	BaseMode     string `json:"base_mode"`
	OverrideMode string `json:"override_mode"`
	// IdempotencyKey is the optional client-supplied operation identity. The HTTP surface also
	// accepts the Idempotency-Key header; when both are present they must match.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// TargetRunID optionally pins the Run ID created by this diverge operation. It is deterministic
	// and may also serve as the operation identity when no idempotency key is supplied.
	TargetRunID string `json:"target_run_id,omitempty"`
	// InlineHCL overrides the target node itself. OverrideFile is a server-side path holding the
	// same content. Overrides maps a canonical node address of the reset subgraph to its overlay.
	InlineHCL    string            `json:"inline_hcl,omitempty"`
	OverrideFile string            `json:"override_file,omitempty"`
	Overrides    map[string]string `json:"overrides,omitempty"`
	Envs         map[string]string `json:"envs,omitempty"`
	Secrets      map[string]string `json:"secrets,omitempty"`
	// ExpectedStatus optionally fences the diverge against a stale source node status.
	ExpectedStatus string `json:"expected_status,omitempty"`
	// ExpectedGeneration optionally fences the diverge against a stale source node generation.
	ExpectedGeneration uint64 `json:"expected_generation,omitempty"`
	// ExpectedControlVersion optionally fences the diverge against a stale source node control version.
	ExpectedControlVersion uint64 `json:"expected_control_version,omitempty"`
	// ExpectedRevision optionally fences the diverge against a stale source Run revision.
	ExpectedRevision uint64 `json:"expected_revision,omitempty"`
}

// DivergeRunResponse is the `201` payload of a successful diverge.
type DivergeRunResponse struct {
	RunID            string    `json:"run_id"`
	ParentRunID      string    `json:"parent_run_id,omitempty"`
	DivergedFromNode string    `json:"diverged_from_node,omitempty"`
	BaseMode         string    `json:"base_mode,omitempty"`
	Namespace        string    `json:"namespace,omitempty"`
	Status           RunStatus `json:"status,omitempty"`
}

const (
	// DivergeOperationPhaseReserved marks an operation identity durably claimed by one in-flight
	// diverge attempt. A second request with the same identity waits for or reconciles it.
	DivergeOperationPhaseReserved = "reserved"
	// DivergeOperationPhaseCommitted marks a durably completed diverge operation whose exact Run
	// must be returned for every subsequent identical request.
	DivergeOperationPhaseCommitted = "committed"
	// DivergeOperationPhaseFailed marks a definitively failed attempt. A retry with the same
	// identity and fingerprint may re-reserve the same target Run ID and try again.
	DivergeOperationPhaseFailed = "failed"
)

// DivergeOperationRecord is the durable control-plane record of one idempotent diverge request.
// It lives in OperatorActor("global") state so a server restart against the same Dapr state store
// can reconcile and replay the exact same target Run.
type DivergeOperationRecord struct {
	OperationIdentity     string              `json:"operation_identity"`
	RequestFingerprint    string              `json:"request_fingerprint"`
	RawRequestFingerprint string              `json:"raw_request_fingerprint,omitempty"`
	SourceRunID           string              `json:"source_run_id,omitempty"`
	NodeAddr              string              `json:"node_addr,omitempty"`
	TargetRunID           string              `json:"target_run_id"`
	Phase                 string              `json:"phase"`
	OwnerToken            string              `json:"owner_token,omitempty"`
	Result                *DivergeRunResponse `json:"result,omitempty"`
	ErrorCode             string              `json:"error_code,omitempty"`
	ErrorMessage          string              `json:"error_message,omitempty"`
	CreatedAt             time.Time           `json:"created_at,omitzero"`
	UpdatedAt             time.Time           `json:"updated_at,omitzero"`
	LeaseExpiresAt        time.Time           `json:"lease_expires_at,omitzero"`
}

// ReserveDivergeOperationReq atomically claims an operation identity or reports an existing
// committed/in-progress/conflicting record. TargetRunID is optional: empty asks OperatorActor to
// mint a stable Run ID that every retry of this operation reuses.
type ReserveDivergeOperationReq struct {
	OperationIdentity     string `json:"operation_identity"`
	RequestFingerprint    string `json:"request_fingerprint"`
	RawRequestFingerprint string `json:"raw_request_fingerprint,omitempty"`
	SourceRunID           string `json:"source_run_id,omitempty"`
	NodeAddr              string `json:"node_addr,omitempty"`
	TargetRunID           string `json:"target_run_id,omitempty"`
	LeaseSeconds          int    `json:"lease_seconds,omitempty"`
}

// ReserveDivergeOperationResp reports the atomic reservation outcome.
type ReserveDivergeOperationResp struct {
	Reserved     bool                    `json:"reserved,omitempty"`
	Replayed     bool                    `json:"replayed,omitempty"`
	InProgress   bool                    `json:"in_progress,omitempty"`
	Conflict     bool                    `json:"conflict,omitempty"`
	Takeover     bool                    `json:"takeover,omitempty"`
	OwnerToken   string                  `json:"owner_token,omitempty"`
	TargetRunID  string                  `json:"target_run_id,omitempty"`
	Record       *DivergeOperationRecord `json:"record,omitempty"`
	ErrorCode    string                  `json:"error_code,omitempty"`
	StableCode   string                  `json:"code,omitempty"`
	ErrorMessage string                  `json:"error_message,omitempty"`
}

// CompleteDivergeOperationReq persists the terminal successful result of a claimed operation.
type CompleteDivergeOperationReq struct {
	OperationIdentity string              `json:"operation_identity"`
	OwnerToken        string              `json:"owner_token,omitempty"`
	Result            *DivergeRunResponse `json:"result,omitempty"`
}

// CompleteDivergeOperationResp reports the committed record.
type CompleteDivergeOperationResp struct {
	OK           bool                    `json:"ok"`
	Record       *DivergeOperationRecord `json:"record,omitempty"`
	ErrorCode    string                  `json:"error_code,omitempty"`
	ErrorMessage string                  `json:"error_message,omitempty"`
}

// FailDivergeOperationReq records a definitive failure so a later retry can re-claim the same
// operation identity without changing its deterministic target Run ID.
type FailDivergeOperationReq struct {
	OperationIdentity string `json:"operation_identity"`
	OwnerToken        string `json:"owner_token,omitempty"`
	ErrorCode         string `json:"error_code,omitempty"`
	ErrorMessage      string `json:"error_message,omitempty"`
}

// FailDivergeOperationResp reports whether the failure was recorded.
type FailDivergeOperationResp struct {
	OK           bool                    `json:"ok"`
	Record       *DivergeOperationRecord `json:"record,omitempty"`
	ErrorCode    string                  `json:"error_code,omitempty"`
	ErrorMessage string                  `json:"error_message,omitempty"`
}

// GetDivergeOperationReq reads one durable operation record.
type GetDivergeOperationReq struct {
	OperationIdentity string `json:"operation_identity"`
}

// GetDivergeOperationResp reports the durable operation record, if any.
type GetDivergeOperationResp struct {
	Found  bool                    `json:"found"`
	Record *DivergeOperationRecord `json:"record,omitempty"`
}

// ControlPreconditionReq is the authoritative RunActor precondition check used by operations whose
// state transition is orchestrated outside the source RunActor (for example diverge). Every field
// is optional; zero/empty values are ignored so legacy callers remain compatible.
type ControlPreconditionReq struct {
	NodeAddr               string `json:"node_addr,omitempty"`
	ExpectedStatus         string `json:"expected_status,omitempty"`
	ExpectedGeneration     uint64 `json:"expected_generation,omitempty"`
	ExpectedControlVersion uint64 `json:"expected_control_version,omitempty"`
	ExpectedRevision       uint64 `json:"expected_revision,omitempty"`
}

// ControlPreconditionResp reports the authoritative state observed under the RunActor lock.
type ControlPreconditionResp struct {
	Accepted       bool       `json:"accepted"`
	RunID          string     `json:"run_id,omitempty"`
	NodeAddr       string     `json:"node_addr,omitempty"`
	RunStatus      RunStatus  `json:"run_status,omitempty"`
	Status         NodeStatus `json:"status,omitempty"`
	Revision       uint64     `json:"revision,omitempty"`
	Generation     uint64     `json:"generation,omitempty"`
	ControlVersion uint64     `json:"control_version,omitempty"`
	ErrorCode      string     `json:"error_code,omitempty"`
	StableCode     string     `json:"code,omitempty"`
	ErrorMessage   string     `json:"error_message,omitempty"`
	ErrorMeta      *ErrorMeta `json:"error_meta,omitempty"`
}

// DivergeAdmissionReq drives the RunActor-owned diverge admission fence. The source RunActor
// validates the optional preconditions and owns the reservation; Commit re-validates the source
// state atomically and transitions the reservation into the committing phase so a concurrent
// source control operation cannot advance a fenced field while the child StartRun is in flight.
type DivergeAdmissionReq struct {
	// Token identifies a reservation for Commit/Release. Begin ignores it and mints a new token.
	Token                  string `json:"token,omitempty"`
	NodeAddr               string `json:"node_addr,omitempty"`
	ChildRunID             string `json:"child_run_id,omitempty"`
	ExpectedStatus         string `json:"expected_status,omitempty"`
	ExpectedGeneration     uint64 `json:"expected_generation,omitempty"`
	ExpectedControlVersion uint64 `json:"expected_control_version,omitempty"`
	ExpectedRevision       uint64 `json:"expected_revision,omitempty"`
}

// DivergeAdmissionResp reports the authoritative source state observed under the RunActor lock.
// Accepted is true only when Begin minted a reservation or Commit confirmed it is still valid.
type DivergeAdmissionResp struct {
	Accepted       bool       `json:"accepted"`
	Token          string     `json:"token,omitempty"`
	RunID          string     `json:"run_id,omitempty"`
	NodeAddr       string     `json:"node_addr,omitempty"`
	RunStatus      RunStatus  `json:"run_status,omitempty"`
	Status         NodeStatus `json:"status,omitempty"`
	Revision       uint64     `json:"revision,omitempty"`
	Generation     uint64     `json:"generation,omitempty"`
	ControlVersion uint64     `json:"control_version,omitempty"`
	ErrorCode      string     `json:"error_code,omitempty"`
	StableCode     string     `json:"code,omitempty"`
	ErrorMessage   string     `json:"error_message,omitempty"`
	ErrorMeta      *ErrorMeta `json:"error_meta,omitempty"`
}

const (
	// DivergeAdmissionOutcomeAdmitted means the child Run state is already durably installed.
	DivergeAdmissionOutcomeAdmitted = "admitted"
	// DivergeAdmissionOutcomeAbandoned means the child durably recorded a tombstone and will never
	// admit the contested token.
	DivergeAdmissionOutcomeAbandoned = "abandoned"
)

// DivergeAdmissionSettleReq asks the authoritative child RunActor for the final outcome of a
// committing source fence. The child answers admitted when its Run state is installed, otherwise
// it durably records an abandoned tombstone for Token before answering abandoned.
type DivergeAdmissionSettleReq struct {
	Token       string `json:"token"`
	SourceRunID string `json:"source_run_id,omitempty"`
}

// DivergeAdmissionSettleResp reports the authoritative child admission outcome.
type DivergeAdmissionSettleResp struct {
	Settled      bool   `json:"settled"`
	Outcome      string `json:"outcome,omitempty"`
	RunID        string `json:"run_id,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// DivergeAdmissionCommit identifies the source RunActor reservation that a diverged child's
// StartRun must atomically commit before admitting the child.
type DivergeAdmissionCommit struct {
	SourceRunID string `json:"source_run_id"`
	Token       string `json:"token"`
	ChildRunID  string `json:"child_run_id,omitempty"`
}

// DivergeBaseModeBase and DivergeBaseModeWorkHead are the accepted `base_mode` values.
const (
	DivergeBaseModeBase     = "base"
	DivergeBaseModeWorkHead = "work_head"
)

// StartRunResp reports whether StartRun was accepted and the resulting RunStatus. Parked marks a
// Run that won durable admission before a global pause fenced its first reconcile: its archive and
// scoped inputs are retained and it stays visibly parked until SystemResume.
type StartRunResp struct {
	Accepted     bool       `json:"accepted"`
	Parked       bool       `json:"parked,omitempty"`
	RunID        string     `json:"run_id"`
	Status       RunStatus  `json:"status"`
	ErrorCode    string     `json:"error_code,omitempty"`
	StableCode   string     `json:"code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
	ErrorMeta    *ErrorMeta `json:"error_meta,omitempty"`
}

// ReconcileReq drives a non-blocking DAG reconciliation pass on a RunActor.
type ReconcileReq struct {
	Reason string `json:"reason,omitempty"`
}

// ReconcileResp reports RunStatus and counts of dispatched nodes / enqueued merges.
type ReconcileResp struct {
	RunID           string    `json:"run_id"`
	Status          RunStatus `json:"status"`
	DispatchedNodes int       `json:"dispatched_nodes,omitempty"`
	EnqueuedMerges  int       `json:"enqueued_merges,omitempty"`
	ErrorCode       string    `json:"error_code,omitempty"`
	ErrorMessage    string    `json:"error_message,omitempty"`
}

// RegisterManagedBranchReq matches RegisterManagedBranchReq and mergeapi.RegisterManagedBranchReq.
type RegisterManagedBranchReq struct {
	RunID    string          `json:"run_id"`
	NodeAddr string          `json:"node_addr"`
	Epoch    uint64          `json:"epoch"`
	RepoURL  string          `json:"repo_url"`
	Branch   string          `json:"branch"`
	BaseSHA  string          `json:"base_sha"`
	Kind     gitx.BranchKind `json:"kind"`
}

// RegisterManagedBranchResp carries lossless error metadata across Dapr InvokeMethod.
type RegisterManagedBranchResp struct {
	OK           bool   `json:"ok"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// OnNodeEventResp acknowledges a NodeActor lifecycle notification.
type OnNodeEventResp struct {
	Accepted     bool      `json:"accepted"`
	Duplicate    bool      `json:"duplicate,omitempty"`
	StaleEpoch   bool      `json:"stale_epoch,omitempty"`
	RunStatus    RunStatus `json:"run_status"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
}

// OnMergeCandidateResultResp acknowledges a MergeActor candidate integration notification.
type OnMergeCandidateResultResp struct {
	Accepted     bool      `json:"accepted"`
	Duplicate    bool      `json:"duplicate,omitempty"`
	IgnoredStale bool      `json:"ignored_stale,omitempty"`
	RunStatus    RunStatus `json:"run_status"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
}

// AfterStepResultNotification reports the outcome of one host `after` chain step. The fencing
// token is (RunID, HostNodeAddr, Epoch, StepIndex).
type AfterStepResultNotification struct {
	RunID         string     `json:"run_id"`
	HostNodeAddr  string     `json:"host_node_addr"`
	Epoch         uint64     `json:"epoch,omitempty"`
	StepIndex     int        `json:"step_index"`
	Succeeded     bool       `json:"succeeded"`
	Output        *WireValue `json:"output,omitempty"`
	UpdatedURL    string     `json:"updated_url,omitempty"`
	UpdatedBranch string     `json:"updated_branch,omitempty"`
	UpdatedSHA    string     `json:"updated_sha,omitempty"`
	ErrorMessage  string     `json:"error_message,omitempty"`
}

// OnAfterStepResultResp acknowledges an after step callback.
type OnAfterStepResultResp struct {
	Accepted     bool      `json:"accepted"`
	Duplicate    bool      `json:"duplicate,omitempty"`
	IgnoredStale bool      `json:"ignored_stale,omitempty"`
	RunStatus    RunStatus `json:"run_status"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
}

// GitTaskResultReq reports the outcome of one out-of-turn Git operation. The fencing token is
// (RunID, NodeAddr, Kind, Token) and the node epoch carried by NodeAddr's pending record.
type GitTaskResultReq struct {
	RunID                string    `json:"run_id"`
	NodeAddr             string    `json:"node_addr"`
	Kind                 GitOpKind `json:"kind"`
	Token                string    `json:"token"`
	Ref                  string    `json:"ref,omitempty"`
	BaseSHA              string    `json:"base_sha,omitempty"`
	CandidateRef         string    `json:"candidate_ref,omitempty"`
	ResolvedSHA          string    `json:"resolved_sha,omitempty"`
	CandidateResolvedSHA string    `json:"candidate_resolved_sha,omitempty"`
	ErrorMessage         string    `json:"error_message,omitempty"`
	OccurredAt           time.Time `json:"occurred_at"`
}

// GitTaskResultResp acknowledges a Git task callback. IgnoredStale marks a reply that no longer owned
// the node's outstanding operation; it must never be retried as a failure.
type GitTaskResultResp struct {
	Accepted     bool       `json:"accepted"`
	IgnoredStale bool       `json:"ignored_stale,omitempty"`
	RunStatus    RunStatus  `json:"run_status"`
	NodeStatus   NodeStatus `json:"node_status,omitempty"`
	ErrorCode    string     `json:"error_code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
}

// TrapPollResultReq reports the outcome of one out-of-turn polling-trap attempt. The fencing token
// is (RunID, HostNodeAddr, Epoch, StepIndex, Token).
type TrapPollResultReq struct {
	RunID        string                   `json:"run_id"`
	HostNodeAddr string                   `json:"host_node_addr"`
	Epoch        uint64                   `json:"epoch,omitempty"`
	StepIndex    int                      `json:"step_index"`
	Token        time.Time                `json:"token"`
	Reason       string                   `json:"reason,omitempty"`
	Request      runner.PollTrapRequest   `json:"request"`
	Response     *runner.PollTrapResponse `json:"response,omitempty"`
	ErrorMessage string                   `json:"error_message,omitempty"`
}

// TrapPollResultResp acknowledges a trap poll callback.
type TrapPollResultResp struct {
	Accepted     bool      `json:"accepted"`
	IgnoredStale bool      `json:"ignored_stale,omitempty"`
	RunStatus    RunStatus `json:"run_status"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
}

// WebhookTrapObservationReq carries one control-plane observation for a parked polling trap
// (`probe` / `github_pr`). It advances the gate without a worker poll, slot lease or empty Task.
type WebhookTrapObservationReq struct {
	HostNodeAddr    string                 `json:"host_node_addr"`
	StepIndex       int                    `json:"step_index"`
	Address         string                 `json:"address,omitempty"`
	TrapName        string                 `json:"trap_name,omitempty"`
	Epoch           uint64                 `json:"epoch"`
	ExpectedHeadSHA string                 `json:"expected_head_sha,omitempty"`
	State           string                 `json:"state"`
	Summary         string                 `json:"summary,omitempty"`
	LastObserved    string                 `json:"last_observed,omitempty"`
	ReworkName      string                 `json:"rework_name,omitempty"`
	ReworkOn        string                 `json:"rework_on,omitempty"`
	Output          runner.ActionWireValue `json:"output,omitempty"`
	UpdatedURL      string                 `json:"updated_url,omitempty"`
	UpdatedBranch   string                 `json:"updated_branch,omitempty"`
	UpdatedSHA      string                 `json:"updated_sha,omitempty"`
	Details         map[string]string      `json:"details,omitempty"`
	ObservedAt      time.Time              `json:"observed_at,omitzero"`
}

// WebhookTrapObservationResp acknowledges a control-plane trap observation.
type WebhookTrapObservationResp struct {
	Accepted     bool      `json:"accepted"`
	IgnoredStale bool      `json:"ignored_stale,omitempty"`
	RunStatus    RunStatus `json:"run_status,omitempty"`
	StepAddress  string    `json:"step_address,omitempty"`
	Outcome      string    `json:"outcome,omitempty"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
}

// Pause provenance values persisted per Run so a global resume never revives a manually paused Run.
const (
	PauseSourceManual = "manual"
	PauseSourceGlobal = "global"
	// PauseSourceEstop marks runs force-killed by a global emergency stop. A global resume clears
	// estop-paused runs too, while manual pauses always stay untouched.
	PauseSourceEstop = "estop"
)

// PauseRunReq transitions a Run into PAUSING (running sessions are asked to hand in their work)
// or PAUSED (nothing in flight). GraceSeconds is optional and must be positive: nil means no forced
// termination, a positive value forces termination of stragglers after that many seconds.
// Immediate skips the cooperative hand-in and force-terminates right away; it is mutually exclusive
// with GraceSeconds. PauseSource records who asked for the pause: empty or "manual" is an operator
// pause, "global" is a system-wide pause that a global resume may later clear.
type PauseRunReq struct {
	Reason       string `json:"reason,omitempty"`
	GraceSeconds *int   `json:"grace_seconds,omitempty"`
	Immediate    bool   `json:"immediate,omitempty"`
	PauseSource  string `json:"pause_source,omitempty"`
	// Generation is the monotonic global system intent generation. Zero means an operator-local
	// request that is not part of a global transition.
	Generation uint64 `json:"generation,omitempty"`
	// ExpectedRevision optionally fences the pause against a stale observed Run revision.
	ExpectedRevision uint64 `json:"expected_revision,omitempty"`
}

// PauseRunResp reports the Run status after PauseRun.
type PauseRunResp struct {
	Paused       bool       `json:"paused"`
	RunID        string     `json:"run_id"`
	Status       RunStatus  `json:"status"`
	ErrorCode    string     `json:"error_code,omitempty"`
	StableCode   string     `json:"code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
	ErrorMeta    *ErrorMeta `json:"error_meta,omitempty"`
	// PauseSource is the effective persisted provenance after the call.
	PauseSource string `json:"pause_source,omitempty"`
	// Skipped is true when a global pause left a manually paused Run untouched.
	Skipped bool `json:"skipped,omitempty"`
	// Revision is the RunActor state revision this response reflects.
	Revision uint64 `json:"revision,omitempty"`
}

// ResumeRunReq clears manual pause and resumes orchestration. Source is empty or "manual" for a
// single-run resume; "global" restricts the resume to Runs whose pause provenance is global.
type ResumeRunReq struct {
	Source string `json:"source,omitempty"`
	// Generation is the monotonic global system intent generation. Zero means an operator-local
	// request that is not part of a global transition.
	Generation uint64 `json:"generation,omitempty"`
	// ExpectedRevision optionally fences the resume against a stale observed Run revision.
	ExpectedRevision uint64 `json:"expected_revision,omitempty"`
	// ExpectedStatus optionally fences the resume against a stale observed Run status.
	ExpectedStatus string `json:"expected_status,omitempty"`
}

// ResumeRunResp reports the Run status after ResumeRun.
type ResumeRunResp struct {
	Resumed      bool       `json:"resumed"`
	RunID        string     `json:"run_id"`
	Status       RunStatus  `json:"status"`
	ErrorCode    string     `json:"error_code,omitempty"`
	StableCode   string     `json:"code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
	ErrorMeta    *ErrorMeta `json:"error_meta,omitempty"`
	// Queued is true when the run was still PAUSING: the resume intent is persisted and applies
	// automatically once the run reaches PAUSED.
	Queued bool `json:"queued,omitempty"`
	// PauseSource is the effective persisted provenance after the call.
	PauseSource string `json:"pause_source,omitempty"`
	// Skipped is true when a global resume left a manually paused or FAILED Run untouched.
	Skipped bool `json:"skipped,omitempty"`
	// Revision is the RunActor state revision this response reflects.
	Revision uint64 `json:"revision,omitempty"`
}

// SystemTransitionTarget states for durable global pause/resume progress.
const (
	SystemTargetPending = "pending"
	SystemTargetApplied = "applied"
	SystemTargetSkipped = "skipped"
	SystemTargetFailed  = "failed"
)

// SystemPauseTarget is one per-Run work item of a global pause/resume transition.
type SystemPauseTarget struct {
	RunID       string    `json:"run_id"`
	State       string    `json:"state,omitempty"`
	PauseSource string    `json:"pause_source,omitempty"`
	Status      RunStatus `json:"status,omitempty"`
	// Queued is true when a resume target was accepted while the Run was still PAUSING, so the
	// resume is confirmed queued rather than confirmed applied. It keeps queued outcomes distinct
	// from confirmed resumed IDs on the wire.
	Queued bool `json:"queued,omitempty"`
	// Resumed is true only when a resume target confirmed that the Run actually resumed.
	Resumed bool `json:"resumed,omitempty"`
	// PreviouslyGloballyPaused records that this resume target's RunSummary was globally paused
	// when the resume transition was created, so an idempotent retry of an already-resumed target
	// can be distinguished from a superseded pause that never paused the Run.
	PreviouslyGloballyPaused bool      `json:"previously_globally_paused,omitempty"`
	Error                    string    `json:"error,omitempty"`
	UpdatedAt                time.Time `json:"updated_at,omitzero"`
}

// SystemPauseTransition is the durable, generation-fenced record of the latest global pause or
// resume intent plus its recoverable per-Run progress. OperatorActor persists this record before
// applying anything and startup recovery re-drives every target still in pending.
type SystemPauseTransition struct {
	Generation    uint64    `json:"generation"`
	DesiredPaused bool      `json:"desired_paused"`
	Reason        string    `json:"reason,omitempty"`
	GraceSeconds  *int      `json:"grace_seconds,omitempty"`
	Immediate     bool      `json:"immediate,omitempty"`
	PausedAt      time.Time `json:"paused_at,omitzero"`
	StartedAt     time.Time `json:"started_at,omitzero"`
	CompletedAt   time.Time `json:"completed_at,omitzero"`
	// RetryAttempt counts consecutive transient result-write failures for this generation so the
	// durable retry wake uses a bounded exponential backoff. It survives restarts with the rest of
	// the transition record.
	RetryAttempt int                 `json:"retry_attempt,omitempty"`
	RetryDueAt   time.Time           `json:"retry_due_at,omitzero"`
	Targets      []SystemPauseTarget `json:"targets,omitempty"`
}

// SystemPauseState is the durable global pause lock persisted in OperatorActor state.
type SystemPauseState struct {
	Paused       bool      `json:"paused"`
	EStop        bool      `json:"estop,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	GraceSeconds *int      `json:"grace_seconds,omitempty"`
	Immediate    bool      `json:"immediate,omitempty"`
	PausedAt     time.Time `json:"paused_at,omitzero"`
	UpdatedAt    time.Time `json:"updated_at,omitzero"`
	// Generation is the monotonic system intent generation; every global pause/resume bumps it.
	Generation uint64 `json:"generation,omitempty"`
	// Revision is the monotonic progress revision within this generation. Every recorded target
	// result advances it so clients can order authoritative progress snapshots without relying on
	// wall-clock timestamps alone.
	Revision uint64 `json:"revision,omitempty"`
	// Transition carries the latest transition progress and survives restarts.
	Transition *SystemPauseTransition `json:"transition,omitempty"`
	// WorkerEstop carries the durable generation-scoped worker fan-out outcome so a dashboard
	// reload or CLI status read still sees unreachable workers and killed leases.
	WorkerEstop *WorkerEstopOutcomes `json:"worker_estop,omitempty"`
}

// Worker E-Stop status values surfaced by SystemPauseResp.WorkerEstopStatus.
const (
	WorkerEstopStatusPending         = "pending"
	WorkerEstopStatusConfirmed       = "confirmed"
	WorkerEstopStatusUnreachable     = "unreachable"
	WorkerEstopStatusDiscoveryFailed = "discovery_failed"
)

// WorkerEstopOutcomes is the durable, generation-scoped result of the E-Stop worker fan-out.
type WorkerEstopOutcomes struct {
	Generation         uint64           `json:"generation,omitempty"`
	DiscoveryFailed    bool             `json:"discovery_failed,omitempty"`
	DiscoveryError     string           `json:"discovery_error,omitempty"`
	WorkerAcks         []WorkerEstopAck `json:"worker_acks,omitempty"`
	UnreachableWorkers []string         `json:"unreachable_workers,omitempty"`
	KilledLeases       int              `json:"killed_leases,omitempty"`
	ReportedAt         time.Time        `json:"reported_at,omitzero"`
}

// RecordWorkerEstopOutcomesReq reports the generation-scoped worker fan-out outcome to the
// authoritative OperatorActor state. A stale generation is ignored.
type RecordWorkerEstopOutcomesReq struct {
	Generation         uint64           `json:"generation"`
	DiscoveryFailed    bool             `json:"discovery_failed,omitempty"`
	DiscoveryError     string           `json:"discovery_error,omitempty"`
	WorkerAcks         []WorkerEstopAck `json:"worker_acks,omitempty"`
	UnreachableWorkers []string         `json:"unreachable_workers,omitempty"`
	KilledLeases       int              `json:"killed_leases,omitempty"`
}

// RecordWorkerEstopOutcomesResp reports the resulting global pause summary.
type RecordWorkerEstopOutcomesResp struct {
	Summary *SystemPauseResp `json:"summary,omitempty"`
}

// RecordSystemTransitionResultReq reports the outcome of applying one global transition target.
type RecordSystemTransitionResultReq struct {
	Generation   uint64    `json:"generation"`
	RunID        string    `json:"run_id"`
	Paused       bool      `json:"paused,omitempty"`
	Resumed      bool      `json:"resumed,omitempty"`
	Queued       bool      `json:"queued,omitempty"`
	Skipped      bool      `json:"skipped,omitempty"`
	Status       RunStatus `json:"status,omitempty"`
	PauseSource  string    `json:"pause_source,omitempty"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
	ApplyError   string    `json:"apply_error,omitempty"`
	// RunRevision is the RunActor state revision observed for the target, so a late receipt cannot
	// overwrite a newer manual provenance projection.
	RunRevision uint64 `json:"run_revision,omitempty"`
}

// RecordSystemTransitionResultResp reports the resulting global pause summary.
type RecordSystemTransitionResultResp struct {
	Summary *SystemPauseResp `json:"summary,omitempty"`
}

// PendingSystemPauseState is the durable intent of a Pause All that arrived while one or more
// RunActor scheduling admission leases were active. It makes the system effectively paused
// immediately while deferring the durable lock commit until every in-flight admission drains, so
// fresh side effects can never start after the pause persists and in-flight ones finish before the
// lock commits.
type PendingSystemPauseState struct {
	Generation   uint64    `json:"generation"`
	Reason       string    `json:"reason,omitempty"`
	GraceSeconds *int      `json:"grace_seconds,omitempty"`
	Immediate    bool      `json:"immediate,omitempty"`
	RequestedAt  time.Time `json:"requested_at,omitzero"`
	TargetRunIDs []string  `json:"target_run_ids,omitempty"`
}

// SchedulingAdmissionLease is one durable RunActor admission-in-progress lease. Pause All waits
// for these leases to drain (or expire) before committing the global pause lock.
type SchedulingAdmissionLease struct {
	LeaseID   string    `json:"lease_id"`
	RunID     string    `json:"run_id,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// BeginSchedulingAdmissionReq asks OperatorActor for a side-effect admission lease.
type BeginSchedulingAdmissionReq struct {
	RunID   string `json:"run_id,omitempty"`
	LeaseID string `json:"lease_id,omitempty"`
}

// BeginSchedulingAdmissionResp reports whether fresh side-effect admission is allowed.
type BeginSchedulingAdmissionResp struct {
	Granted      bool   `json:"granted"`
	LeaseID      string `json:"lease_id,omitempty"`
	Paused       bool   `json:"paused,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	Generation   uint64 `json:"generation,omitempty"`
}

// EndSchedulingAdmissionReq releases one scheduling admission lease.
type EndSchedulingAdmissionReq struct {
	LeaseID string `json:"lease_id"`
}

// EndSchedulingAdmissionResp reports whether releasing the lease finalized a pending pause.
type EndSchedulingAdmissionResp struct {
	OK        bool `json:"ok"`
	Finalized bool `json:"finalized,omitempty"`
}

// GetSystemPauseReq queries the durable global pause status.
type GetSystemPauseReq struct{}

// SystemPauseReq requests a global cooperative pause of every eligible Run.
type SystemPauseReq struct {
	Reason       string `json:"reason,omitempty"`
	GraceSeconds *int   `json:"grace_seconds,omitempty"`
	Immediate    bool   `json:"immediate,omitempty"`
	// ExpectedGeneration optionally fences a control-plane request against a stale generation.
	ExpectedGeneration uint64 `json:"expected_generation,omitempty"`
}

// SystemResumeReq requests the global resume that clears the global pause lock and resumes only
// globally paused Runs.
type SystemResumeReq struct {
	// ExpectedGeneration optionally fences a control-plane request against a stale generation.
	ExpectedGeneration uint64 `json:"expected_generation,omitempty"`
}

// SystemEmergencyStopReq requests the global emergency stop. E-Stop immediately commits the
// durable global lock with estop provenance, fences all scheduling admission leases, and asks the
// control plane to hard-kill every worker workload without cooperative pause or checkpoints.
type SystemEmergencyStopReq struct {
	Reason string `json:"reason,omitempty"`
}

// WorkerEstopAck is one worker's acknowledgement of an emergency-stop hard-kill request.
type WorkerEstopAck struct {
	WorkerAppID   string   `json:"worker_app_id"`
	ProcessID     string   `json:"process_id,omitempty"`
	KilledLeases  int      `json:"killed_leases"`
	KilledTaskIDs []string `json:"killed_task_ids,omitempty"`
	Error         string   `json:"error,omitempty"`
}

// SystemPauseResp reports the durable global pause status plus the derived per-provenance counts.
type SystemPauseResp struct {
	Paused             bool             `json:"paused"`
	EStop              bool             `json:"estop"`
	PauseSource        string           `json:"pause_source,omitempty"`
	KilledLeases       int              `json:"killed_leases,omitempty"`
	WorkerAcks         []WorkerEstopAck `json:"worker_acks"`
	UnreachableWorkers []string         `json:"unreachable_workers"`
	// WorkerEstopStatus distinguishes a confirmed zero fan-out from an unreachable worker or a
	// failed worker enumeration. WorkerDiscoveryError carries the enumeration failure detail.
	WorkerEstopStatus    string `json:"worker_estop_status,omitempty"`
	WorkerDiscoveryError string `json:"worker_discovery_error,omitempty"`
	// RegistryLatchError is set when the durable registry reconnect latch could not yet be
	// reconciled to the authoritative generation.
	RegistryLatchError string            `json:"registry_latch_error,omitempty"`
	Reason             string            `json:"reason,omitempty"`
	GraceSeconds       *int              `json:"grace_seconds,omitempty"`
	Immediate          bool              `json:"immediate,omitempty"`
	PausedAt           *time.Time        `json:"paused_at,omitempty"`
	UpdatedAt          time.Time         `json:"updated_at,omitzero"`
	GlobalPausedCount  int               `json:"global_paused_count"`
	ManualPausedCount  int               `json:"manual_paused_count"`
	AffectedRunIDs     []string          `json:"affected_run_ids"`
	FailedRuns         map[string]string `json:"failed_runs"`
	// Generation is the monotonic system intent generation used by clients to reject stale
	// status snapshots that arrive after a newer WebSocket event.
	Generation uint64 `json:"generation,omitempty"`
	// Revision is the monotonic progress revision; it advances on every accepted target result so
	// a same-generation GET can still be ordered against an earlier optimistic broadcast.
	Revision uint64 `json:"revision,omitempty"`
	// PendingRunIDs / PendingCount distinguish transition targets whose outcome is still unknown
	// from the successfully applied runs counted in GlobalPausedCount / AffectedRunIDs.
	PendingRunIDs []string `json:"pending_run_ids"`
	PendingCount  int      `json:"pending_count"`
	// AppliedRunIDs lists transition targets whose application succeeded (state applied, not
	// skipped or failed). Resume targets appear here when their resume applied.
	AppliedRunIDs []string `json:"applied_run_ids"`
	// QueuedRunIDs / QueuedCount list resume transition targets whose resume was confirmed
	// queued because the Run was still PAUSING. They are distinct from pending targets and from
	// ResumedRunIDs, which only lists confirmed resumed Runs.
	QueuedRunIDs []string `json:"queued_run_ids"`
	QueuedCount  int      `json:"queued_count"`
	// ResumedRunIDs lists resume transition targets whose resume actually applied (confirmed).
	ResumedRunIDs []string   `json:"resumed_run_ids"`
	ErrorCode     string     `json:"error_code,omitempty"`
	StableCode    string     `json:"code,omitempty"`
	ErrorMessage  string     `json:"error_message,omitempty"`
	ErrorMeta     *ErrorMeta `json:"error_meta,omitempty"`
}

// MarshalJSON keeps collection fields as JSON arrays/objects even when unset so REST and MCP
// response schemas never see null for affected_run_ids, resumed_run_ids, or failed_runs.
func (r SystemPauseResp) MarshalJSON() ([]byte, error) {
	type alias SystemPauseResp
	if r.AffectedRunIDs == nil {
		r.AffectedRunIDs = []string{}
	}
	if r.ResumedRunIDs == nil {
		r.ResumedRunIDs = []string{}
	}
	if r.FailedRuns == nil {
		r.FailedRuns = map[string]string{}
	}
	if r.PendingRunIDs == nil {
		r.PendingRunIDs = []string{}
	}
	if r.AppliedRunIDs == nil {
		r.AppliedRunIDs = []string{}
	}
	if r.QueuedRunIDs == nil {
		r.QueuedRunIDs = []string{}
	}
	if r.WorkerAcks == nil {
		r.WorkerAcks = []WorkerEstopAck{}
	}
	if r.UnreachableWorkers == nil {
		r.UnreachableWorkers = []string{}
	}
	return json.Marshal(alias(r))
}

// RerunNodeReq requests an epoch++ rerun cascade starting at NodeAddr. Reason and
// ClearConversation are targeting-only: they apply to NodeAddr and never leak into the sibling
// nodes the cascade resets.
type RerunNodeReq struct {
	NodeAddr          string `json:"node_addr"`
	Reason            string `json:"reason,omitempty"`
	ClearConversation bool   `json:"clear_conversation,omitempty"`
}

// RerunNodeResp reports rerun acceptance or structured 409/404 domain errors.
type RerunNodeResp struct {
	Accepted     bool       `json:"accepted"`
	RunStatus    RunStatus  `json:"run_status"`
	ErrorCode    string     `json:"error_code,omitempty"`
	StableCode   string     `json:"code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
	ErrorMeta    *ErrorMeta `json:"error_meta,omitempty"`
}

// ResumeFailedNodeReq resumes one FAILED worker node from its latest persisted checkpoint
// while resetting the QC round budget. Message, when non-empty, is appended as an operator
// board message delivered on the resumed worker's first turn.
type ResumeFailedNodeReq struct {
	NodeAddr      string `json:"node_addr"`
	ResetQCRounds *bool  `json:"reset_qc_rounds,omitempty"`
	ExtraQCRounds int    `json:"extra_qc_rounds,omitempty"`
	Message       string `json:"message,omitempty"`
	// GuidanceID is the durable identity of Message; retries reuse it so the board entry and
	// worker guidance are idempotent and share one identity.
	GuidanceID string `json:"guidance_id,omitempty"`
	// Source records the trusted caller origin of Message so the worker keeps MCP provenance.
	Source session.CallerSource `json:"source,omitempty"`
	// BoardConversation/BoardNextTimelineSeq carry the prior node board conversation into the
	// resumed worker so it restores conversation context and timeline identity.
	BoardConversation    []session.ConversationEntry `json:"board_conversation,omitempty"`
	BoardNextTimelineSeq uint64                      `json:"board_next_timeline_seq,omitempty"`
	// ExpectedStatus optionally fences the resume against a stale observed node status.
	ExpectedStatus string `json:"expected_status,omitempty"`
	// ExpectedGeneration optionally fences the resume against a stale observed node generation.
	ExpectedGeneration uint64 `json:"expected_generation,omitempty"`
	// ExpectedControlVersion optionally fences the resume against a stale observed node control version.
	ExpectedControlVersion uint64 `json:"expected_control_version,omitempty"`
	// ExpectedRevision optionally fences the resume against a stale observed Run revision.
	ExpectedRevision uint64 `json:"expected_revision,omitempty"`
}

// ResumeFailedNodeResp reports the accepted resume decision or a structured 409/404 domain error.
type ResumeFailedNodeResp struct {
	Accepted      bool       `json:"accepted"`
	RunID         string     `json:"run_id,omitempty"`
	NodeAddr      string     `json:"node_addr,omitempty"`
	Status        NodeStatus `json:"status,omitempty"`
	Generation    uint64     `json:"generation,omitempty"`
	QCRoundBudget int        `json:"qc_round_budget,omitempty"`
	GuidanceID    string     `json:"guidance_id,omitempty"`
	CheckpointRef string     `json:"checkpoint_ref,omitempty"`
	RunStatus     RunStatus  `json:"run_status,omitempty"`
	ErrorCode     string     `json:"error_code,omitempty"`
	StableCode    string     `json:"code,omitempty"`
	ErrorMessage  string     `json:"error_message,omitempty"`
	ErrorMeta     *ErrorMeta `json:"error_meta,omitempty"`
}

// ForceSucceedNodeReq force-accepts one FAILED worker node's latest valid checkpoint commit as
// SUCCEEDED, promoting that commit to its shared work branch so downstream nodes can continue.
type ForceSucceedNodeReq struct {
	NodeAddr                  string `json:"node_addr"`
	Reason                    string `json:"reason"`
	AllowUnverifiedGatekeeper bool   `json:"allow_unverified_gatekeeper,omitempty"`
	// ExpectedCheckpointSHA is the checkpoint commit identity the operator confirmed. When set,
	// a differing selected checkpoint is rejected as a conflict rather than promoting another one.
	ExpectedCheckpointSHA string               `json:"expected_checkpoint_sha,omitempty"`
	Source                session.CallerSource `json:"source,omitempty"`
	// ExpectedGeneration optionally fences the mutation against a stale observed node generation.
	ExpectedGeneration uint64 `json:"expected_generation,omitempty"`
}

// ForceSucceedNodeResp reports the force-succeed promotion outcome or a structured domain error.
type ForceSucceedNodeResp struct {
	Succeeded          bool       `json:"succeeded"`
	ForceAccepted      bool       `json:"force_accepted"`
	Pending            bool       `json:"pending,omitempty"`
	AlreadySucceeded   bool       `json:"already_succeeded,omitempty"`
	RunID              string     `json:"run_id,omitempty"`
	NodeAddr           string     `json:"node_addr,omitempty"`
	Status             NodeStatus `json:"status,omitempty"`
	WorkBranch         string     `json:"work_branch,omitempty"`
	CommitSHA          string     `json:"commit_sha,omitempty"`
	AwakenedDownstream []string   `json:"awakened_downstream,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	RunStatus          RunStatus  `json:"run_status,omitempty"`
	CheckpointSeq      uint64     `json:"checkpoint_seq,omitempty"`
	CheckpointSHA      string     `json:"checkpoint_sha,omitempty"`
	GatekeeperVerified bool       `json:"gatekeeper_verified,omitempty"`
	ErrorCode          string     `json:"error_code,omitempty"`
	StableCode         string     `json:"code,omitempty"`
	ErrorMessage       string     `json:"error_message,omitempty"`
	ErrorMeta          *ErrorMeta `json:"error_meta,omitempty"`
}

// WakeFailedNodeReq wakes a single FAILED node without resurrecting its failed siblings.
type WakeFailedNodeReq struct {
	NodeAddr string `json:"node_addr"`
	Reason   string `json:"reason,omitempty"`
	// Epoch is the caller's observed node epoch; a mismatch is reported as StaleEpoch and changes
	// nothing, so a retried wake is idempotent.
	Epoch             uint64 `json:"epoch,omitempty"`
	ClearConversation bool   `json:"clear_conversation,omitempty"`
}

// WakeFailedNodeResp reports the wake decision and the resulting Run/node status.
type WakeFailedNodeResp struct {
	Accepted     bool       `json:"accepted"`
	StaleEpoch   bool       `json:"stale_epoch,omitempty"`
	RunStatus    RunStatus  `json:"run_status"`
	NodeStatus   NodeStatus `json:"node_status,omitempty"`
	Epoch        uint64     `json:"epoch,omitempty"`
	ErrorCode    string     `json:"error_code,omitempty"`
	StableCode   string     `json:"code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
	ErrorMeta    *ErrorMeta `json:"error_meta,omitempty"`
}

// NotifyNodeEventReq forwards one NodeEventNotification to the Run state machine.
type NotifyNodeEventReq struct {
	Notification *NodeEventNotification `json:"notification,omitempty"`
}

// DeleteRunReq triggers deferred branch, blob, ConfigActor scope, and OperatorActor cleanup.
type DeleteRunReq struct {
	// NoWait returns as soon as the Run is marked DELETING and the cleanup continues in the
	// background, driven by the Dapr delete reminder. A zero value keeps the synchronous contract.
	NoWait bool `json:"no_wait,omitempty"`
}

// DeleteRunResp reports cleanup results for DeleteRun.
type DeleteRunResp struct {
	Deleted         bool                `json:"deleted"`
	DeletedBranches []gitx.BranchTarget `json:"deleted_branches,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Status          RunStatus           `json:"status"`
	ErrorCode       string              `json:"error_code,omitempty"`
	StableCode      string              `json:"code,omitempty"`
	ErrorMessage    string              `json:"error_message,omitempty"`
	ErrorMeta       *ErrorMeta          `json:"error_meta,omitempty"`
	// Warning reports a degraded acknowledgement: the delete is running but one supporting
	// mechanism (such as the durable retry reminder) could not be armed. It is never an error
	// because the requested cleanup is still in progress.
	Warning string `json:"warning,omitempty"`
}

// GetRunStateReq queries the authoritative snapshot of a RunActor.
type GetRunStateReq struct{}

// GetRunStateResp contains the full authoritative Run state, nodes, outputs, and ledger.
type GetRunStateResp struct {
	RunID     string    `json:"run_id"`
	Namespace string    `json:"namespace"`
	Status    RunStatus `json:"status"`
	// Revision is the monotonic RunActor state revision, used to fence stale control requests.
	Revision     uint64                     `json:"revision,omitempty"`
	ManualPaused bool                       `json:"manual_paused"`
	PauseSource  string                     `json:"pause_source,omitempty"`
	PlanBlobKey  string                     `json:"plan_blob_key,omitempty"`
	PlanSHA256   string                     `json:"plan_sha256,omitempty"`
	ErrorMessage string                     `json:"error_message,omitempty"`
	Nodes        []NodeRunSummary           `json:"nodes,omitempty"`     //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Outputs      map[string]EvaluatedOutput `json:"outputs,omitempty"`   //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Sources      []SourceRuntimeState       `json:"sources,omitempty"`   //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Preserves    []gitx.PreserveRef         `json:"preserves,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	Ledger       gitx.LedgerSnapshot        `json:"ledger,omitempty"`
	CreatedAt    time.Time                  `json:"created_at"`
	UpdatedAt    time.Time                  `json:"updated_at"`
	ErrorCode    string                     `json:"error_code,omitempty"`
	StableCode   string                     `json:"code,omitempty"`
	ErrorMeta    *ErrorMeta                 `json:"error_meta,omitempty"`
	// TrapDecisions exposes the RunActor-owned trap cards parked on hosts without a NodeActor
	// (merge hosts), so the decision center can list every pending gate from one projection.
	TrapDecisions []DecisionCard `json:"trap_decisions,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// PublishedArtifacts projects the artifacts seeded or published by the Run, keyed by ID.
	PublishedArtifacts map[string]artifact.PublishedArtifact `json:"published_artifacts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// Lineage exposes the parent Run a diverged Run was cloned from.
	Lineage *DivergeLineage `json:"lineage,omitempty"`
	// DivergeOperation proves which idempotent diverge operation created this Run.
	DivergeOperation *DivergeOperationOwnership `json:"diverge_operation,omitempty"`
	// NodeOverrides exposes the persisted HCL overlays of the diverged nodes so an editor can
	// reopen a node with the operator's overlay already applied.
	NodeOverrides map[string]PersistedNodeOverride `json:"node_overrides,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// CreatedBy/MCPLineageDepth project the Run's trusted creator identity and agent depth.
	CreatedBy       session.CallerSource `json:"created_by,omitempty"`
	MCPLineageDepth uint32               `json:"mcp_lineage_depth,omitempty"`
}

// ListDecisionsReq queries human DecisionCards across a Run's nodes. When NodeAddr is set the
// response is scoped to the RunActor-owned trap cards parked for that host only, so a caller never
// has to enumerate every node of the run to find one node's pending gate. When Status is set the
// listing is pruned to the nodes that can actually own an undecided card, which keeps the fan-out
// bounded by the number of parked gates instead of the number of run nodes.
type ListDecisionsReq struct {
	NodeAddr string             `json:"node_addr,omitempty"`
	Status   DecisionCardStatus `json:"status,omitempty"`
}

// ListDecisionsResp returns DecisionCards collected across Run nodes.
type ListDecisionsResp struct {
	RunID        string         `json:"run_id"`
	Decisions    []DecisionCard `json:"decisions,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ErrorCode    string         `json:"error_code,omitempty"`
	ErrorMessage string         `json:"error_message,omitempty"`
}

// SubmitTrapDecisionReq resolves one RunActor-owned `trap "human"` decision card. It exists for
// hosts without a NodeActor (merge hosts); worker hosts resolve their cards on the NodeActor.
type SubmitTrapDecisionReq struct {
	CardID         string `json:"card_id"`
	SelectedOption string `json:"selected_option"`
	AnswerText     string `json:"answer_text,omitempty"`
	// Source records the trusted caller that answered the card, so a `trap "human"` gate keeps its
	// human-in-the-loop evidence even when the answer arrives through an agent tool.
	Source session.CallerSource `json:"source,omitempty"`
}

// SubmitTrapDecisionResp reports the resolved trap decision card and the Run status.
type SubmitTrapDecisionResp struct {
	Accepted     bool         `json:"accepted"`
	Card         DecisionCard `json:"card"`
	TrapAnswer   *TrapAnswer  `json:"trap_answer,omitempty"`
	RunStatus    RunStatus    `json:"run_status,omitempty"`
	ErrorCode    string       `json:"error_code,omitempty"`
	StableCode   string       `json:"code,omitempty"`
	ErrorMessage string       `json:"error_message,omitempty"`
	ErrorMeta    *ErrorMeta   `json:"error_meta,omitempty"`
}

// DecodeStartRunError translates StartRunResp domain codes back into Go sentinel errors.
func DecodeStartRunError(resp *StartRunResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil StartRun response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		meta.RunID = firstNonEmpty(meta.RunID, resp.RunID)
		if meta.ActualStatus == "" {
			meta.ActualStatus = string(resp.Status)
		}
		return DecodeRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	return nil
}

// DecodeResumeFailedNodeError translates ResumeFailedNodeResp domain codes back into Go sentinel errors.
func DecodeResumeFailedNodeError(resp *ResumeFailedNodeResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil ResumeFailedNode response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		meta.RunID = firstNonEmpty(meta.RunID, resp.RunID)
		meta.NodeAddr = firstNonEmpty(meta.NodeAddr, resp.NodeAddr)
		if meta.ActualStatus == "" {
			meta.ActualStatus = string(resp.Status)
		}
		if meta.ActualGeneration == nil && resp.Generation != 0 {
			meta.ActualGeneration = uint64Ptr(resp.Generation)
		}
		return decodeResponseRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	if !resp.Accepted {
		return ErrRunConflict
	}
	return nil
}

// DecodeControlPreconditionError translates ControlPreconditionResp domain codes back into Go
// sentinel errors while preserving the authoritative state snapshot on success.
func DecodeControlPreconditionError(resp *ControlPreconditionResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil ControlPrecondition response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		meta.RunID = firstNonEmpty(meta.RunID, resp.RunID)
		meta.NodeAddr = firstNonEmpty(meta.NodeAddr, resp.NodeAddr)
		if meta.ActualStatus == "" {
			if resp.NodeAddr != "" {
				meta.ActualStatus = string(resp.Status)
			} else {
				meta.ActualStatus = string(resp.RunStatus)
			}
		}
		if meta.ActualGeneration == nil && resp.Generation != 0 {
			meta.ActualGeneration = uint64Ptr(resp.Generation)
		}
		if meta.ActualRevision == nil && resp.Revision != 0 {
			meta.ActualRevision = uint64Ptr(resp.Revision)
		}
		if meta.ActualControlVersion == nil && resp.ControlVersion != 0 {
			meta.ActualControlVersion = uint64Ptr(resp.ControlVersion)
		}
		return decodeResponseRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	if !resp.Accepted {
		return ErrRunConflict
	}
	return nil
}

// DecodeDivergeAdmissionError translates DivergeAdmissionResp domain codes back into Go sentinel
// errors while preserving the authoritative source state snapshot on success.
func DecodeDivergeAdmissionError(resp *DivergeAdmissionResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil DivergeAdmission response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		meta.RunID = firstNonEmpty(meta.RunID, resp.RunID)
		meta.NodeAddr = firstNonEmpty(meta.NodeAddr, resp.NodeAddr)
		if meta.ActualStatus == "" {
			if resp.NodeAddr != "" {
				meta.ActualStatus = string(resp.Status)
			} else {
				meta.ActualStatus = string(resp.RunStatus)
			}
		}
		if meta.ActualGeneration == nil && resp.Generation != 0 {
			meta.ActualGeneration = uint64Ptr(resp.Generation)
		}
		if meta.ActualRevision == nil && resp.Revision != 0 {
			meta.ActualRevision = uint64Ptr(resp.Revision)
		}
		if meta.ActualControlVersion == nil && resp.ControlVersion != 0 {
			meta.ActualControlVersion = uint64Ptr(resp.ControlVersion)
		}
		return decodeResponseRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	if !resp.Accepted {
		return ErrRunConflict
	}
	return nil
}

// DecodeRerunNodeError translates RerunNodeResp domain codes back into Go sentinel errors.
func DecodeRerunNodeError(resp *RerunNodeResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil RerunNode response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		if meta.ActualStatus == "" {
			meta.ActualStatus = string(resp.RunStatus)
		}
		return decodeResponseRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	if !resp.Accepted {
		return ErrRunConflict
	}
	return nil
}

// DecodeRunStateError translates GetRunStateResp domain codes back into Go sentinel errors.
func DecodeRunStateError(resp *GetRunStateResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil GetRunState response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		meta.RunID = firstNonEmpty(meta.RunID, resp.RunID)
		if meta.ActualStatus == "" {
			meta.ActualStatus = string(resp.Status)
		}
		return DecodeRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	return nil
}

// DecodeSubmitTrapDecisionError translates SubmitTrapDecisionResp error fields into Go sentinel
// errors. An INVALID_INPUT answer surfaces as ErrInvalidDecision so the REST layer keeps its
// 400-vs-409 split without re-parsing free-form messages.
func DecodeSubmitTrapDecisionError(resp *SubmitTrapDecisionResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil SubmitTrapDecision response")
	}
	if resp.ErrorCode == "" && resp.StableCode == "" {
		return nil
	}
	if resp.ErrorCode == ErrCodeInvalidInput || resp.StableCode == ErrCodeInvalidInput {
		var cause error = ErrInvalidDecision
		if resp.ErrorMessage != "" {
			cause = fmt.Errorf("%w: %s", ErrInvalidDecision, resp.ErrorMessage)
		}
		return NewRunCodedError(ErrCodeInvalidInput, resp.ErrorCode, false, errorMetaFrom(resp.ErrorMeta), cause)
	}
	meta := errorMetaFrom(resp.ErrorMeta)
	if meta.ActualStatus == "" {
		meta.ActualStatus = string(resp.RunStatus)
	}
	return DecodeRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
}

// DecodePauseRunError translates PauseRunResp error fields into Go sentinel errors.
func DecodePauseRunError(resp *PauseRunResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil PauseRun response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		meta.RunID = firstNonEmpty(meta.RunID, resp.RunID)
		if meta.ActualStatus == "" {
			meta.ActualStatus = string(resp.Status)
		}
		if meta.ActualRevision == nil && resp.Revision != 0 {
			meta.ActualRevision = uint64Ptr(resp.Revision)
		}
		meta.ExpectedStatus = firstNonEmpty(meta.ExpectedStatus, "")
		return decodeResponseRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	return nil
}

// DecodeResumeRunError translates ResumeRunResp error fields into Go sentinel errors.
func DecodeResumeRunError(resp *ResumeRunResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil ResumeRun response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		meta.RunID = firstNonEmpty(meta.RunID, resp.RunID)
		if meta.ActualStatus == "" {
			meta.ActualStatus = string(resp.Status)
		}
		if meta.ActualRevision == nil && resp.Revision != 0 {
			meta.ActualRevision = uint64Ptr(resp.Revision)
		}
		return decodeResponseRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	return nil
}

// DecodeDeleteRunError translates DeleteRunResp error fields into Go sentinel errors.
func DecodeDeleteRunError(resp *DeleteRunResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil DeleteRun response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		if meta.ActualStatus == "" {
			meta.ActualStatus = string(resp.Status)
		}
		return DecodeRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	return nil
}

// DecodeForceSucceedNodeError translates ForceSucceedNodeResp domain codes back into sentinel errors.
func DecodeForceSucceedNodeError(resp *ForceSucceedNodeResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil ForceSucceedNode response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		meta.RunID = firstNonEmpty(meta.RunID, resp.RunID)
		meta.NodeAddr = firstNonEmpty(meta.NodeAddr, resp.NodeAddr)
		if meta.ActualStatus == "" {
			meta.ActualStatus = string(resp.Status)
		}
		return decodeResponseRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	if !resp.Succeeded && !resp.Pending {
		return ErrRunConflict
	}
	return nil
}

// DecodeWakeFailedNodeError translates WakeFailedNodeResp domain codes back into sentinel errors.
func DecodeWakeFailedNodeError(resp *WakeFailedNodeResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil WakeFailedNode response")
	}
	if resp.ErrorCode != "" || resp.StableCode != "" {
		meta := errorMetaFrom(resp.ErrorMeta)
		if meta.ActualStatus == "" {
			meta.ActualStatus = string(resp.NodeStatus)
		}
		if meta.ActualGeneration == nil && resp.Epoch != 0 {
			meta.ActualGeneration = uint64Ptr(resp.Epoch)
		}
		return decodeResponseRunError(resp.StableCode, resp.ErrorCode, resp.ErrorMessage, meta)
	}
	if !resp.Accepted {
		return ErrRunConflict
	}
	return nil
}

func errorMetaFrom(meta *ErrorMeta) ErrorMeta {
	if meta == nil {
		return ErrorMeta{}
	}
	return *meta
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func firstNonEmptyUint64Ptr(a, b *uint64) *uint64 {
	if a != nil {
		return a
	}
	return b
}

func decodeResponseRunError(stableCode, legacyCode, msg string, meta ErrorMeta) error {
	resolvedStable := strings.TrimSpace(stableCode)
	if resolvedStable == "" {
		resolvedStable = StableCodeForLegacy(legacyCode)
	}
	if errors.Is(DecodeRunError(resolvedStable, legacyCode, msg, meta), ErrRunNotFound) && meta.NodeAddr != "" {
		// Preserve the historical node-not-found sentinel when the response names a node.
		if msg != "" {
			return NewRunCodedError(resolvedStable, legacyCode, false, meta, fmt.Errorf("%w: %s", ErrNodeNotFound, msg))
		}
		return NewRunCodedError(resolvedStable, legacyCode, false, meta, ErrNodeNotFound)
	}
	return DecodeRunError(resolvedStable, legacyCode, msg, meta)
}

func mapRunErrorCode(code, msg string) error {
	wrap := func(sentinel error) error {
		if msg != "" {
			return fmt.Errorf("%w: %s", sentinel, msg)
		}
		return sentinel
	}
	switch code {
	case ErrCodeProtectedSourceBranch:
		return wrap(gitx.ErrProtectedSourceBranch)
	case ErrCodeBranchOwnershipConflict:
		return wrap(gitx.ErrBranchOwnershipConflict)
	case ErrCodeInvalidBaseSHA:
		return wrap(gitx.ErrInvalidBaseSHA)
	}
	return DecodeRunError("", code, msg, ErrorMeta{})
}

// NodeController dispatches and controls per-node NodeActors.
type NodeController interface {
	StartOrResume(ctx context.Context, runID, canonicalNodeAddr string, req *StartOrResumeReq) (*StartOrResumeResp, error)
	PauseNode(ctx context.Context, runID, canonicalNodeAddr string, req *PauseNodeReq) (*PauseNodeResp, error)
	AdvanceForRework(ctx context.Context, runID, canonicalNodeAddr string, req *AdvanceForReworkReq) (*AdvanceForReworkResp, error)
	ResetForRerun(ctx context.Context, runID, canonicalNodeAddr string, req *ResetForRerunReq) (*ResetForRerunResp, error)
	// SeedReusedNode clones a reused upstream node's succeeded outcome into a pristine node.
	SeedReusedNode(ctx context.Context, runID, canonicalNodeAddr string, req *SeedReusedNodeReq) (*SeedReusedNodeResp, error)
	GetNodeState(ctx context.Context, runID, canonicalNodeAddr string) (*GetNodeStateResp, error)
	RecordAfterSteps(ctx context.Context, runID, canonicalNodeAddr string, req *RecordAfterStepsReq) (*RecordAfterStepsResp, error)
	RaiseTrapDecision(ctx context.Context, runID, canonicalNodeAddr string, req *RaiseTrapDecisionReq) (*RaiseTrapDecisionResp, error)
	// EnqueueInterjection is the non-destructive failed-node recovery path: it records the operator
	// reason on the board and lets the node open a fresh epoch without clearing its checkpoints or
	// QC ledger.
	EnqueueInterjection(ctx context.Context, runID, canonicalNodeAddr string, req *EnqueueInterjectionReq) (*EnqueueInterjectionResp, error)
}

// MergeController interacts with target-branch MergeActors.
type MergeController interface {
	EnqueueCandidate(ctx context.Context, repoURL, effectiveTargetBranch string, req *mergeapi.EnqueueCandidateReq) (*mergeapi.EnqueueCandidateResp, error)
	CancelByRun(ctx context.Context, repoURL, effectiveTargetBranch string, req *mergeapi.CancelByRunReq) (*mergeapi.CancelByRunResp, error)
	GetMergeState(ctx context.Context, repoURL, effectiveTargetBranch string) (*mergeapi.GetMergeStateResp, error)
	// Recover reconciles a cold MergeActor snapshot during Run startup reconciliation.
	Recover(ctx context.Context, repoURL, effectiveTargetBranch string, req *mergeapi.RecoverReq) (*mergeapi.RecoverResp, error)
}

// OperatorIndex updates the global OperatorActor index on Run transitions and deletion.
type OperatorIndex interface {
	UpsertRun(ctx context.Context, req *UpsertRunReq) (*UpsertRunResp, error)
	RemoveRun(ctx context.Context, req *RemoveRunReq) (*RemoveRunResp, error)
}

// SystemPauseGate reads the durable global pause lock. RunActor checks it during admission and
// single-run resume so a pause racing a REST preflight or blob write can never admit work. It is
// an optional capability of OperatorIndex so legacy test doubles keep compiling.
type SystemPauseGate interface {
	GetSystemPauseStatus(ctx context.Context) (*SystemPauseResp, error)
}

// SchedulingAdmissionGate serializes fresh RunActor side-effect admission with the global pause
// lock commit. It is an optional add-on capability of OperatorIndex; legacy doubles fall back to
// the durable status read.
type SchedulingAdmissionGate interface {
	BeginSchedulingAdmission(ctx context.Context, req *BeginSchedulingAdmissionReq) (*BeginSchedulingAdmissionResp, error)
	EndSchedulingAdmission(ctx context.Context, req *EndSchedulingAdmissionReq) (*EndSchedulingAdmissionResp, error)
}

// ConfigManager resolves credential references and cleans up Run-scoped config on deletion.
type ConfigManager interface {
	ResolveForNode(ctx context.Context, req *config.ResolveForNodeReq) (*config.ResolveForNodeResp, error)
	DeleteRunScope(ctx context.Context, req *config.DeleteRunScopeReq) (*config.DeleteRunScopeResp, error)
}

// EventPublisher emits lifecycle events to a pubsub topic.
type EventPublisher interface {
	PublishEvent(ctx context.Context, pubsubName, topic string, data any) error
}

// ReminderScheduler registers and removes RunActor reconciliation reminders. Per-step
// reminders park `trap "timer"` after steps without occupying any worker slot.
type ReminderScheduler interface {
	EnsureReconcileReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
	UnregisterReconcileReminder(ctx context.Context, actorType, actorID, reminderName string) error
	EnsureStepReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime time.Duration) error
	UnregisterStepReminder(ctx context.Context, actorType, actorID, reminderName string) error
	// EnsurePeriodicStepReminder registers a repeating per-step reminder used to drive
	// polling trap after steps at their `poll_interval` cadence.
	EnsurePeriodicStepReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
	// EnsureDeleteReminder arms the deterministic retry reminder of an async DeleteRun.
	EnsureDeleteReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error
	// UnregisterDeleteReminder removes the async DeleteRun retry reminder.
	UnregisterDeleteReminder(ctx context.Context, actorType, actorID, reminderName string) error
}

// RunReconciler wakes active RunActors during OperatorActor recovery.
type RunReconciler interface {
	Reconcile(ctx context.Context, runID string, req *ReconcileReq) (*ReconcileResp, error)
}

// ProcessLister enumerates registered worker processes from ProcessRegistryActor.
type ProcessLister interface {
	ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error)
}

// AfterSlotManager is deprecated and intentionally empty. After chains are zero-slot and never
// claim or release ProcessRegistryActor slots; the type remains only so pre-213d callers compile
// until their wiring is removed in a later slice.
type AfterSlotManager interface{}

// NewDaprAfterSlotManager is retained for pre-213d caller compatibility only. Zero-slot after
// chains never interact with ProcessRegistryActor, so the returned value is intentionally nil.
func NewDaprAfterSlotManager(_ func() daprclient.Client) AfterSlotManager {
	return nil
}

// WorkerBundleCleaner invokes worker-side run bundle cleanup ("cleanup_run").
type WorkerBundleCleaner interface {
	CleanupRun(ctx context.Context, appID string, req runner.CleanupRunRequest) (runner.CleanupRunResponse, error)
}

// WorkerActionDispatcher invokes a worker's "execute_action" endpoint for one after chain step.
type WorkerActionDispatcher interface {
	ExecuteAction(ctx context.Context, appID string, req runner.ExecuteActionRequest) (runner.ExecuteActionResponse, error)
	// PollTrap invokes a worker's "poll_trap" endpoint for exactly one poll attempt of a
	// polling trap after step.
	PollTrap(ctx context.Context, appID string, req runner.PollTrapRequest) (runner.PollTrapResponse, error)
}

// RunClient provides a lossless client facade over RunActor (both direct and Dapr-backed).
type RunClient interface {
	StartRun(ctx context.Context, req *StartRunReq) (*StartRunResp, error)
	PauseRun(ctx context.Context, req *PauseRunReq) (*PauseRunResp, error)
	ResumeRun(ctx context.Context, req *ResumeRunReq) (*ResumeRunResp, error)
	RerunNode(ctx context.Context, req *RerunNodeReq) (*RerunNodeResp, error)
	ResumeFailedNode(ctx context.Context, req *ResumeFailedNodeReq) (*ResumeFailedNodeResp, error)
	ForceSucceedNode(ctx context.Context, req *ForceSucceedNodeReq) (*ForceSucceedNodeResp, error)
	DeleteRun(ctx context.Context, req *DeleteRunReq) (*DeleteRunResp, error)
	GetRunState(ctx context.Context, req *GetRunStateReq) (*GetRunStateResp, error)
	ListDecisions(ctx context.Context, req *ListDecisionsReq) (*ListDecisionsResp, error)
	SubmitTrapDecision(ctx context.Context, req *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error)
}

// ControlPreconditionClient is the optional client extension for the authoritative precondition
// check. It is intentionally separate from RunClient so existing fakes stay compatible.
type ControlPreconditionClient interface {
	CheckControlPreconditions(ctx context.Context, req *ControlPreconditionReq) (*ControlPreconditionResp, error)
}

// DivergeAdmissionClient is the optional client extension for the RunActor-owned diverge
// admission fence. Begin reserves the source snapshot atomically with the precondition check,
// Commit re-validates and enters the committing phase, and Release drops the reservation.
type DivergeAdmissionClient interface {
	BeginDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error)
	CommitDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error)
	ReleaseDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error)
	SettleDivergeAdmission(ctx context.Context, req *DivergeAdmissionSettleReq) (*DivergeAdmissionSettleResp, error)
}

// OperatorClientStub wraps Dapr Actor RPCs for OperatorActor("global").
type OperatorClientStub struct {
	ActorID                      string
	UpsertRun                    func(context.Context, *UpsertRunReq) (*UpsertRunResp, error)
	GetRunSummary                func(context.Context, *GetRunSummaryReq) (*GetRunSummaryResp, error)
	ListRuns                     func(context.Context, *ListRunsReq) (*ListRunsResp, error)
	RemoveRun                    func(context.Context, *RemoveRunReq) (*RemoveRunResp, error)
	RecoverActiveRuns            func(context.Context, *RecoverActiveRunsReq) (*RecoverActiveRunsResp, error)
	GetSystemPause               func(context.Context, *GetSystemPauseReq) (*SystemPauseResp, error)
	SystemPause                  func(context.Context, *SystemPauseReq) (*SystemPauseResp, error)
	SystemResume                 func(context.Context, *SystemResumeReq) (*SystemPauseResp, error)
	SystemEmergencyStop          func(context.Context, *SystemEmergencyStopReq) (*SystemPauseResp, error)
	RecordSystemTransitionResult func(context.Context, *RecordSystemTransitionResultReq) (*RecordSystemTransitionResultResp, error)
	RecordWorkerEstopOutcomes    func(context.Context, *RecordWorkerEstopOutcomesReq) (*RecordWorkerEstopOutcomesResp, error)
	BeginSchedulingAdmission     func(context.Context, *BeginSchedulingAdmissionReq) (*BeginSchedulingAdmissionResp, error)
	EndSchedulingAdmission       func(context.Context, *EndSchedulingAdmissionReq) (*EndSchedulingAdmissionResp, error)
	ReserveDivergeOperation      func(context.Context, *ReserveDivergeOperationReq) (*ReserveDivergeOperationResp, error)
	CompleteDivergeOperation     func(context.Context, *CompleteDivergeOperationReq) (*CompleteDivergeOperationResp, error)
	FailDivergeOperation         func(context.Context, *FailDivergeOperationReq) (*FailDivergeOperationResp, error)
	GetDivergeOperation          func(context.Context, *GetDivergeOperationReq) (*GetDivergeOperationResp, error)
}

// SystemRunController lets the OperatorActor orchestrate per-Run pause/resume without owning the
// RunActor transport. The production implementation wraps Dapr RunActor clients.
type SystemRunController interface {
	PauseRun(ctx context.Context, runID string, req *PauseRunReq) (*PauseRunResp, error)
	ResumeRun(ctx context.Context, runID string, req *ResumeRunReq) (*ResumeRunResp, error)
}

type daprSystemRunController struct {
	clientProvider func() daprclient.Client
}

// NewDaprSystemRunController builds the production SystemRunController from a Dapr client provider.
func NewDaprSystemRunController(clientProvider func() daprclient.Client) SystemRunController {
	return &daprSystemRunController{clientProvider: clientProvider}
}

func (c *daprSystemRunController) client() (daprclient.Client, error) {
	if c.clientProvider == nil {
		return nil, errors.New("run: dapr client provider is nil")
	}
	cl := c.clientProvider()
	if cl == nil {
		return nil, errors.New("run: dapr client is unavailable")
	}
	return cl, nil
}

func (c *daprSystemRunController) PauseRun(ctx context.Context, runID string, req *PauseRunReq) (*PauseRunResp, error) {
	cl, err := c.client()
	if err != nil {
		return nil, err
	}
	rc, err := NewDaprRunClient(runID, cl)
	if err != nil {
		return nil, err
	}
	return rc.PauseRun(ctx, req)
}

func (c *daprSystemRunController) ResumeRun(ctx context.Context, runID string, req *ResumeRunReq) (*ResumeRunResp, error) {
	cl, err := c.client()
	if err != nil {
		return nil, err
	}
	rc, err := NewDaprRunClient(runID, cl)
	if err != nil {
		return nil, err
	}
	return rc.ResumeRun(ctx, req)
}

func (c *OperatorClientStub) Type() string { return OperatorActorType }
func (c *OperatorClientStub) ID() string   { return c.ActorID }

// NewOperatorClientStub constructs an OperatorActor client stub bound to client.
func NewOperatorClientStub(client daprclient.Client) *OperatorClientStub {
	stub := &OperatorClientStub{ActorID: GlobalOperatorActorID}
	if client != nil {
		client.ImplActorClientStub(stub)
	}
	return stub
}

// RunClientStub wraps Dapr Actor RPCs for RunActor(<run_id>).
type RunClientStub struct {
	ActorID                   string
	StartRun                  func(context.Context, *StartRunReq) (*StartRunResp, error)
	Reconcile                 func(context.Context, *ReconcileReq) (*ReconcileResp, error)
	RegisterManagedBranch     func(context.Context, *RegisterManagedBranchReq) (*RegisterManagedBranchResp, error)
	OnNodeEvent               func(context.Context, *NodeEventNotification) (*OnNodeEventResp, error)
	OnMergeCandidateResult    func(context.Context, *mergeapi.MergeCandidateNotification) (*OnMergeCandidateResultResp, error)
	PauseRun                  func(context.Context, *PauseRunReq) (*PauseRunResp, error)
	ResumeRun                 func(context.Context, *ResumeRunReq) (*ResumeRunResp, error)
	RerunNode                 func(context.Context, *RerunNodeReq) (*RerunNodeResp, error)
	ResumeFailedNode          func(context.Context, *ResumeFailedNodeReq) (*ResumeFailedNodeResp, error)
	ForceSucceedNode          func(context.Context, *ForceSucceedNodeReq) (*ForceSucceedNodeResp, error)
	DeleteRun                 func(context.Context, *DeleteRunReq) (*DeleteRunResp, error)
	GetRunState               func(context.Context, *GetRunStateReq) (*GetRunStateResp, error)
	ListDecisions             func(context.Context, *ListDecisionsReq) (*ListDecisionsResp, error)
	SubmitTrapDecision        func(context.Context, *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error)
	CheckControlPreconditions func(context.Context, *ControlPreconditionReq) (*ControlPreconditionResp, error)
	BeginDivergeAdmission     func(context.Context, *DivergeAdmissionReq) (*DivergeAdmissionResp, error)
	CommitDivergeAdmission    func(context.Context, *DivergeAdmissionReq) (*DivergeAdmissionResp, error)
	ReleaseDivergeAdmission   func(context.Context, *DivergeAdmissionReq) (*DivergeAdmissionResp, error)
	SettleDivergeAdmission    func(context.Context, *DivergeAdmissionSettleReq) (*DivergeAdmissionSettleResp, error)
	OnGitTaskResult           func(context.Context, *GitTaskResultReq) (*GitTaskResultResp, error)
	OnAfterStepResult         func(context.Context, *AfterStepResultNotification) (*OnAfterStepResultResp, error)
	OnTrapPollResult          func(context.Context, *TrapPollResultReq) (*TrapPollResultResp, error)
}

func (c *RunClientStub) Type() string { return RunActorType }
func (c *RunClientStub) ID() string   { return c.ActorID }

// NewRunClientStub constructs a RunActor client stub for runID bound to client.
func NewRunClientStub(runID string, client daprclient.Client) *RunClientStub {
	stub := &RunClientStub{ActorID: runID}
	if client != nil {
		client.ImplActorClientStub(stub)
	}
	return stub
}

type directRunClient struct {
	actor *RunActor
}

// NewDirectRunClient wraps an in-process RunActor with lossless domain error translation.
func NewDirectRunClient(a *RunActor) RunClient {
	return &directRunClient{actor: a}
}

func (c *directRunClient) StartRun(ctx context.Context, req *StartRunReq) (*StartRunResp, error) {
	resp, err := c.actor.StartRun(ctx, req)
	if err != nil {
		return nil, err
	}
	if decErr := DecodeStartRunError(resp, nil); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) PauseRun(ctx context.Context, req *PauseRunReq) (*PauseRunResp, error) {
	resp, err := c.actor.PauseRun(ctx, req)
	if decErr := DecodePauseRunError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) ResumeRun(ctx context.Context, req *ResumeRunReq) (*ResumeRunResp, error) {
	resp, err := c.actor.ResumeRun(ctx, req)
	if decErr := DecodeResumeRunError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) RerunNode(ctx context.Context, req *RerunNodeReq) (*RerunNodeResp, error) {
	resp, err := c.actor.RerunNode(ctx, req)
	if decErr := DecodeRerunNodeError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) ResumeFailedNode(ctx context.Context, req *ResumeFailedNodeReq) (*ResumeFailedNodeResp, error) {
	resp, err := c.actor.ResumeFailedNode(ctx, req)
	if decErr := DecodeResumeFailedNodeError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) ForceSucceedNode(ctx context.Context, req *ForceSucceedNodeReq) (*ForceSucceedNodeResp, error) {
	resp, err := c.actor.ForceSucceedNode(ctx, req)
	if decErr := DecodeForceSucceedNodeError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) DeleteRun(ctx context.Context, req *DeleteRunReq) (*DeleteRunResp, error) {
	resp, err := c.actor.DeleteRun(ctx, req)
	if decErr := DecodeDeleteRunError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) GetRunState(ctx context.Context, req *GetRunStateReq) (*GetRunStateResp, error) {
	resp, err := c.actor.GetRunState(ctx, req)
	if decErr := DecodeRunStateError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) ListDecisions(ctx context.Context, req *ListDecisionsReq) (*ListDecisionsResp, error) {
	resp, err := c.actor.ListDecisions(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp != nil && resp.ErrorCode != "" {
		return resp, mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	return resp, nil
}

func (c *directRunClient) SubmitTrapDecision(ctx context.Context, req *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error) {
	resp, err := c.actor.SubmitTrapDecision(ctx, req)
	if decErr := DecodeSubmitTrapDecisionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) CheckControlPreconditions(ctx context.Context, req *ControlPreconditionReq) (*ControlPreconditionResp, error) {
	resp, err := c.actor.CheckControlPreconditions(ctx, req)
	if decErr := DecodeControlPreconditionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) BeginDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error) {
	resp, err := c.actor.BeginDivergeAdmission(ctx, req)
	if decErr := DecodeDivergeAdmissionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) CommitDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error) {
	resp, err := c.actor.CommitDivergeAdmission(ctx, req)
	if decErr := DecodeDivergeAdmissionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) ReleaseDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error) {
	resp, err := c.actor.ReleaseDivergeAdmission(ctx, req)
	if decErr := DecodeDivergeAdmissionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *directRunClient) SettleDivergeAdmission(ctx context.Context, req *DivergeAdmissionSettleReq) (*DivergeAdmissionSettleResp, error) {
	return c.actor.SettleDivergeAdmission(ctx, req)
}

type daprRunClient struct {
	stub *RunClientStub
}

// NewDaprRunClient wraps a RunActor Dapr ClientStub with lossless domain error translation.
func NewDaprRunClient(runID string, client daprclient.Client) (RunClient, error) {
	if client == nil {
		return nil, errors.New("run: dapr client is required")
	}
	if strings.TrimSpace(runID) == "" {
		return nil, errors.New("run: run_id is required")
	}
	return &daprRunClient{stub: NewRunClientStub(runID, client)}, nil
}

func (c *daprRunClient) StartRun(ctx context.Context, req *StartRunReq) (*StartRunResp, error) {
	resp, err := c.stub.StartRun(ctx, req)
	if err != nil {
		return nil, err
	}
	if decErr := DecodeStartRunError(resp, nil); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) PauseRun(ctx context.Context, req *PauseRunReq) (*PauseRunResp, error) {
	resp, err := c.stub.PauseRun(ctx, req)
	if decErr := DecodePauseRunError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) ResumeRun(ctx context.Context, req *ResumeRunReq) (*ResumeRunResp, error) {
	resp, err := c.stub.ResumeRun(ctx, req)
	if decErr := DecodeResumeRunError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) RerunNode(ctx context.Context, req *RerunNodeReq) (*RerunNodeResp, error) {
	resp, err := c.stub.RerunNode(ctx, req)
	if decErr := DecodeRerunNodeError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) ResumeFailedNode(ctx context.Context, req *ResumeFailedNodeReq) (*ResumeFailedNodeResp, error) {
	resp, err := c.stub.ResumeFailedNode(ctx, req)
	if decErr := DecodeResumeFailedNodeError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) ForceSucceedNode(ctx context.Context, req *ForceSucceedNodeReq) (*ForceSucceedNodeResp, error) {
	resp, err := c.stub.ForceSucceedNode(ctx, req)
	if decErr := DecodeForceSucceedNodeError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) DeleteRun(ctx context.Context, req *DeleteRunReq) (*DeleteRunResp, error) {
	resp, err := c.stub.DeleteRun(ctx, req)
	if decErr := DecodeDeleteRunError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) GetRunState(ctx context.Context, req *GetRunStateReq) (*GetRunStateResp, error) {
	resp, err := c.stub.GetRunState(ctx, req)
	if decErr := DecodeRunStateError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) ListDecisions(ctx context.Context, req *ListDecisionsReq) (*ListDecisionsResp, error) {
	resp, err := c.stub.ListDecisions(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp != nil && resp.ErrorCode != "" {
		return resp, mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	return resp, nil
}

func (c *daprRunClient) SubmitTrapDecision(ctx context.Context, req *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error) {
	resp, err := c.stub.SubmitTrapDecision(ctx, req)
	if decErr := DecodeSubmitTrapDecisionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) CheckControlPreconditions(ctx context.Context, req *ControlPreconditionReq) (*ControlPreconditionResp, error) {
	resp, err := c.stub.CheckControlPreconditions(ctx, req)
	if decErr := DecodeControlPreconditionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) BeginDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error) {
	resp, err := c.stub.BeginDivergeAdmission(ctx, req)
	if decErr := DecodeDivergeAdmissionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) CommitDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error) {
	resp, err := c.stub.CommitDivergeAdmission(ctx, req)
	if decErr := DecodeDivergeAdmissionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) ReleaseDivergeAdmission(ctx context.Context, req *DivergeAdmissionReq) (*DivergeAdmissionResp, error) {
	resp, err := c.stub.ReleaseDivergeAdmission(ctx, req)
	if decErr := DecodeDivergeAdmissionError(resp, err); decErr != nil {
		return resp, decErr
	}
	return resp, nil
}

func (c *daprRunClient) SettleDivergeAdmission(ctx context.Context, req *DivergeAdmissionSettleReq) (*DivergeAdmissionSettleResp, error) {
	resp, err := c.stub.SettleDivergeAdmission(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp != nil && resp.ErrorCode != "" {
		return resp, mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	return resp, nil
}

// Dapr-backed adapters for cross-actor communication.

type daprNodeController struct {
	clientProvider func() daprclient.Client
}

// NewDaprNodeController constructs a NodeController backed by Dapr actor invocations.
func NewDaprNodeController(clientProvider func() daprclient.Client) NodeController {
	return &daprNodeController{clientProvider: clientProvider}
}

func (n *daprNodeController) stub(runID, canonicalNodeAddr string) (*ClientStub, error) {
	c := n.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	return NewClientStubForNode(runID, canonicalNodeAddr, c)
}

func (n *daprNodeController) StartOrResume(ctx context.Context, runID, canonicalNodeAddr string, req *StartOrResumeReq) (*StartOrResumeResp, error) {
	stub, err := n.stub(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return stub.StartOrResume(ctx, req)
}

func (n *daprNodeController) PauseNode(ctx context.Context, runID, canonicalNodeAddr string, req *PauseNodeReq) (*PauseNodeResp, error) {
	stub, err := n.stub(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return stub.PauseNode(ctx, req)
}

func (n *daprNodeController) AdvanceForRework(ctx context.Context, runID, canonicalNodeAddr string, req *AdvanceForReworkReq) (*AdvanceForReworkResp, error) {
	stub, err := n.stub(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return stub.AdvanceForRework(ctx, req)
}

func (n *daprNodeController) ResetForRerun(ctx context.Context, runID, canonicalNodeAddr string, req *ResetForRerunReq) (*ResetForRerunResp, error) {
	stub, err := n.stub(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return stub.ResetForRerun(ctx, req)
}

func (n *daprNodeController) EnqueueInterjection(ctx context.Context, runID, canonicalNodeAddr string, req *EnqueueInterjectionReq) (*EnqueueInterjectionResp, error) {
	stub, err := n.stub(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return stub.EnqueueInterjection(ctx, req)
}

func (n *daprNodeController) SeedReusedNode(ctx context.Context, runID, canonicalNodeAddr string, req *SeedReusedNodeReq) (*SeedReusedNodeResp, error) {
	stub, err := n.stub(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return stub.SeedReusedNode(ctx, req)
}

func (n *daprNodeController) GetNodeState(ctx context.Context, runID, canonicalNodeAddr string) (*GetNodeStateResp, error) {
	stub, err := n.stub(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return stub.GetState(ctx, &GetNodeStateReq{})
}

func (n *daprNodeController) RecordAfterSteps(ctx context.Context, runID, canonicalNodeAddr string, req *RecordAfterStepsReq) (*RecordAfterStepsResp, error) {
	stub, err := n.stub(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return stub.RecordAfterSteps(ctx, req)
}

func (n *daprNodeController) RaiseTrapDecision(ctx context.Context, runID, canonicalNodeAddr string, req *RaiseTrapDecisionReq) (*RaiseTrapDecisionResp, error) {
	stub, err := n.stub(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return stub.RaiseTrapDecision(ctx, req)
}

type daprWorkerActionDispatcher struct {
	clientProvider func() daprclient.Client
}

// NewDaprWorkerActionDispatcher constructs a WorkerActionDispatcher backed by Dapr service invocation.
func NewDaprWorkerActionDispatcher(clientProvider func() daprclient.Client) WorkerActionDispatcher {
	return &daprWorkerActionDispatcher{clientProvider: clientProvider}
}

func (d *daprWorkerActionDispatcher) ExecuteAction(ctx context.Context, appID string, req runner.ExecuteActionRequest) (runner.ExecuteActionResponse, error) {
	c := d.clientProvider()
	if c == nil {
		return runner.ExecuteActionResponse{}, errors.New("run: dapr client unavailable for Worker execute_action")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return runner.ExecuteActionResponse{}, err
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "execute_action", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return runner.ExecuteActionResponse{}, err
	}
	var resp runner.ExecuteActionResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return runner.ExecuteActionResponse{}, fmt.Errorf("decode execute_action response: %w", err)
	}
	return resp, nil
}

func (d *daprWorkerActionDispatcher) PollTrap(ctx context.Context, appID string, req runner.PollTrapRequest) (runner.PollTrapResponse, error) {
	c := d.clientProvider()
	if c == nil {
		return runner.PollTrapResponse{}, errors.New("run: dapr client unavailable for Worker poll_trap")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return runner.PollTrapResponse{}, err
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "poll_trap", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return runner.PollTrapResponse{}, err
	}
	var resp runner.PollTrapResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return runner.PollTrapResponse{}, fmt.Errorf("decode poll_trap response: %w", err)
	}
	return resp, nil
}

type daprMergeController struct {
	clientProvider func() daprclient.Client
}

// NewDaprMergeController constructs a MergeController backed by Dapr actor invocations.
func NewDaprMergeController(clientProvider func() daprclient.Client) MergeController {
	return &daprMergeController{clientProvider: clientProvider}
}

func (m *daprMergeController) client(repoURL, effectiveTargetBranch string) (*mergeapi.Client, error) {
	c := m.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	return mergeapi.NewClientForTarget(repoURL, effectiveTargetBranch, c)
}

func (m *daprMergeController) EnqueueCandidate(ctx context.Context, repoURL, effectiveTargetBranch string, req *mergeapi.EnqueueCandidateReq) (*mergeapi.EnqueueCandidateResp, error) {
	stub, err := m.client(repoURL, effectiveTargetBranch)
	if err != nil {
		return nil, err
	}
	return stub.EnqueueCandidate(ctx, req)
}

func (m *daprMergeController) CancelByRun(ctx context.Context, repoURL, effectiveTargetBranch string, req *mergeapi.CancelByRunReq) (*mergeapi.CancelByRunResp, error) {
	stub, err := m.client(repoURL, effectiveTargetBranch)
	if err != nil {
		return nil, err
	}
	return stub.CancelByRun(ctx, req)
}

func (m *daprMergeController) GetMergeState(ctx context.Context, repoURL, effectiveTargetBranch string) (*mergeapi.GetMergeStateResp, error) {
	stub, err := m.client(repoURL, effectiveTargetBranch)
	if err != nil {
		return nil, err
	}
	return stub.GetState(ctx, &mergeapi.GetMergeStateReq{})
}

func (m *daprMergeController) Recover(ctx context.Context, repoURL, effectiveTargetBranch string, req *mergeapi.RecoverReq) (*mergeapi.RecoverResp, error) {
	stub, err := m.client(repoURL, effectiveTargetBranch)
	if err != nil {
		return nil, err
	}
	return stub.Recover(ctx, req)
}

type daprOperatorIndex struct {
	clientProvider func() daprclient.Client
}

// NewDaprOperatorIndex constructs an OperatorIndex backed by Dapr actor invocations.
func NewDaprOperatorIndex(clientProvider func() daprclient.Client) OperatorIndex {
	return &daprOperatorIndex{clientProvider: clientProvider}
}

func (o *daprOperatorIndex) UpsertRun(ctx context.Context, req *UpsertRunReq) (*UpsertRunResp, error) {
	c := o.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	return NewOperatorClientStub(c).UpsertRun(ctx, req)
}

func (o *daprOperatorIndex) RemoveRun(ctx context.Context, req *RemoveRunReq) (*RemoveRunResp, error) {
	c := o.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	return NewOperatorClientStub(c).RemoveRun(ctx, req)
}

func (o *daprOperatorIndex) GetSystemPauseStatus(ctx context.Context) (*SystemPauseResp, error) {
	c := o.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	return NewOperatorClientStub(c).GetSystemPause(ctx, &GetSystemPauseReq{})
}

func (o *daprOperatorIndex) BeginSchedulingAdmission(ctx context.Context, req *BeginSchedulingAdmissionReq) (*BeginSchedulingAdmissionResp, error) {
	c := o.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	return NewOperatorClientStub(c).BeginSchedulingAdmission(ctx, req)
}

func (o *daprOperatorIndex) EndSchedulingAdmission(ctx context.Context, req *EndSchedulingAdmissionReq) (*EndSchedulingAdmissionResp, error) {
	c := o.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	return NewOperatorClientStub(c).EndSchedulingAdmission(ctx, req)
}

type daprConfigManager struct {
	clientProvider func() daprclient.Client
}

// NewDaprConfigManager constructs a ConfigManager backed by ConfigActor("global") Dapr RPCs.
func NewDaprConfigManager(clientProvider func() daprclient.Client) ConfigManager {
	return &daprConfigManager{clientProvider: clientProvider}
}

func (cm *daprConfigManager) ResolveForNode(ctx context.Context, req *config.ResolveForNodeReq) (*config.ResolveForNodeResp, error) {
	c := cm.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	resp, err := c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: config.ActorType,
		ActorID:   config.GlobalActorID,
		Method:    "ResolveForNode",
		Data:      data,
	})
	if err != nil {
		return nil, err
	}
	var out config.ResolveForNodeResp
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &out); err != nil {
			return nil, fmt.Errorf("decode config ResolveForNode response: %w", err)
		}
	}
	return &out, nil
}

func (cm *daprConfigManager) DeleteRunScope(ctx context.Context, req *config.DeleteRunScopeReq) (*config.DeleteRunScopeResp, error) {
	c := cm.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	resp, err := c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: config.ActorType,
		ActorID:   config.GlobalActorID,
		Method:    "DeleteRunScope",
		Data:      data,
	})
	if err != nil {
		return nil, err
	}
	var out config.DeleteRunScopeResp
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, &out); err != nil {
			return nil, fmt.Errorf("decode config DeleteRunScope response: %w", err)
		}
	}
	return &out, nil
}

type daprEventPublisher struct {
	clientProvider func() daprclient.Client
}

// NewDaprEventPublisher constructs an EventPublisher backed by Dapr PublishEvent.
func NewDaprEventPublisher(clientProvider func() daprclient.Client) EventPublisher {
	return &daprEventPublisher{clientProvider: clientProvider}
}

func (p *daprEventPublisher) PublishEvent(ctx context.Context, pubsubName, topic string, data any) error {
	c := p.clientProvider()
	if c == nil {
		return nil
	}
	if strings.TrimSpace(pubsubName) == "" {
		pubsubName = DefaultPubSubName
	}
	if strings.TrimSpace(topic) == "" {
		topic = DefaultRunEventsTopic
	}
	return c.PublishEvent(ctx, pubsubName, topic, data)
}

type daprReminderScheduler struct {
	clientProvider func() daprclient.Client
}

// NewDaprReminderScheduler constructs a ReminderScheduler backed by Dapr actor reminders.
func NewDaprReminderScheduler(clientProvider func() daprclient.Client) ReminderScheduler {
	return &daprReminderScheduler{clientProvider: clientProvider}
}

func (r *daprReminderScheduler) EnsureReconcileReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	c := r.clientProvider()
	if c == nil {
		return errors.New("run: dapr client unavailable")
	}
	return c.RegisterActorReminder(ctx, &daprclient.RegisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
		DueTime:   dueTime.String(),
		Period:    period.String(),
	})
}

func (r *daprReminderScheduler) UnregisterReconcileReminder(ctx context.Context, actorType, actorID, reminderName string) error {
	c := r.clientProvider()
	if c == nil {
		return errors.New("run: dapr client unavailable")
	}
	return c.UnregisterActorReminder(ctx, &daprclient.UnregisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
	})
}

func (r *daprReminderScheduler) EnsureDeleteReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	c := r.clientProvider()
	if c == nil {
		return errors.New("run: dapr client unavailable")
	}
	if dueTime < 0 {
		dueTime = 0
	}
	if period < 0 {
		period = 0
	}
	return c.RegisterActorReminder(ctx, &daprclient.RegisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
		DueTime:   dueTime.String(),
		Period:    period.String(),
	})
}

func (r *daprReminderScheduler) UnregisterDeleteReminder(ctx context.Context, actorType, actorID, reminderName string) error {
	c := r.clientProvider()
	if c == nil {
		return errors.New("run: dapr client unavailable")
	}
	return c.UnregisterActorReminder(ctx, &daprclient.UnregisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
	})
}

// EnsureStepReminder arms a one-shot per-step reminder used by `trap "timer"` after steps.
func (r *daprReminderScheduler) EnsureStepReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime time.Duration) error {
	c := r.clientProvider()
	if c == nil {
		return errors.New("run: dapr client unavailable")
	}
	if dueTime < 0 {
		dueTime = 0
	}
	return c.RegisterActorReminder(ctx, &daprclient.RegisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
		DueTime:   dueTime.String(),
		Period:    "",
	})
}

func (r *daprReminderScheduler) UnregisterStepReminder(ctx context.Context, actorType, actorID, reminderName string) error {
	c := r.clientProvider()
	if c == nil {
		return errors.New("run: dapr client unavailable")
	}
	return c.UnregisterActorReminder(ctx, &daprclient.UnregisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
	})
}

// EnsurePeriodicStepReminder arms a repeating per-step reminder used to drive polling trap
// after steps at their `poll_interval` cadence.
func (r *daprReminderScheduler) EnsurePeriodicStepReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	c := r.clientProvider()
	if c == nil {
		return errors.New("run: dapr client unavailable")
	}
	if dueTime < 0 {
		dueTime = 0
	}
	if period < 0 {
		period = 0
	}
	return c.RegisterActorReminder(ctx, &daprclient.RegisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
		DueTime:   dueTime.String(),
		Period:    period.String(),
	})
}

type daprRunReconciler struct {
	clientProvider func() daprclient.Client
}

// NewDaprRunReconciler constructs a RunReconciler backed by RunActor.Reconcile Dapr invocations.
func NewDaprRunReconciler(clientProvider func() daprclient.Client) RunReconciler {
	return &daprRunReconciler{clientProvider: clientProvider}
}

func (r *daprRunReconciler) Reconcile(ctx context.Context, runID string, req *ReconcileReq) (*ReconcileResp, error) {
	c := r.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	if req == nil {
		req = &ReconcileReq{}
	}
	return NewRunClientStub(runID, c).Reconcile(ctx, req)
}

type daprProcessLister struct {
	clientProvider func() daprclient.Client
}

// NewDaprProcessLister constructs a ProcessLister backed by ProcessRegistryActor("global").
func NewDaprProcessLister(clientProvider func() daprclient.Client) ProcessLister {
	return &daprProcessLister{clientProvider: clientProvider}
}

func (l *daprProcessLister) ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	c := l.clientProvider()
	if c == nil {
		return nil, errors.New("run: dapr client unavailable")
	}
	if req == nil {
		req = &registry.ListProcessesReq{}
	}
	return registry.NewClientStub(c).ListProcesses(ctx, req)
}

type daprWorkerBundleCleaner struct {
	clientProvider func() daprclient.Client
}

// NewDaprWorkerBundleCleaner constructs a WorkerBundleCleaner backed by Dapr Service Invocation.
func NewDaprWorkerBundleCleaner(clientProvider func() daprclient.Client) WorkerBundleCleaner {
	return &daprWorkerBundleCleaner{clientProvider: clientProvider}
}

func (w *daprWorkerBundleCleaner) CleanupRun(ctx context.Context, appID string, req runner.CleanupRunRequest) (runner.CleanupRunResponse, error) {
	c := w.clientProvider()
	if c == nil {
		return runner.CleanupRunResponse{}, errors.New("run: dapr client unavailable")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return runner.CleanupRunResponse{}, err
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "cleanup_run", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return runner.CleanupRunResponse{}, err
	}
	var resp runner.CleanupRunResponse
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &resp); err != nil {
			return runner.CleanupRunResponse{}, fmt.Errorf("decode cleanup_run response: %w", err)
		}
	}
	return resp, nil
}
