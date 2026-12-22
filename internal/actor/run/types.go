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
	ErrCodeResumeTransient         = "RESUME_LOOKUP_TRANSIENT"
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
	// ErrResumeLookupTransient indicates checkpoint lookup failed transiently and may be retried.
	ErrResumeLookupTransient = errors.New("run: checkpoint lookup temporarily unavailable")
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
	TaskID         string                       `json:"task_id,omitempty"`
	Generation     uint64                       `json:"generation,omitempty"`
	ControlVersion uint64                       `json:"control_version,omitempty"`
	WorkBranch     string                       `json:"work_branch,omitempty"`
	CommitSHA      string                       `json:"commit_sha,omitempty"`
	Artifacts      []artifact.PublishedArtifact `json:"artifacts,omitempty"`    //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	DynamicKeys    []string                     `json:"dynamic_keys,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	ErrorMessage   string                       `json:"error_message,omitempty"`
	AfterSteps     []AfterStepRecord            `json:"after_steps,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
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
	InheritedCheckpointSeq     uint64 `json:"inherited_checkpoint_seq,omitempty"`      //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	InheritedCheckpointDigest  string `json:"inherited_checkpoint_digest,omitempty"`   //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	InheritedCheckpointBlobKey string `json:"inherited_checkpoint_blob_key,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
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
	ArmedAt time.Time `json:"armed_at,omitempty"`
	// PollInterval is the normalized poll cadence of a polling trap step.
	PollInterval time.Duration `json:"poll_interval,omitempty"`
	// PollLastAt is the time of the last accepted poll result.
	PollLastAt time.Time `json:"poll_last_at,omitempty"`
	// PollInFlight reports whether a dispatched poll has not been applied yet.
	PollInFlight bool `json:"poll_in_flight,omitempty"`
	// PollStartedAt is the in-flight token of the outstanding poll dispatch.
	PollStartedAt time.Time `json:"poll_started_at,omitempty"`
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
	DispatchStartedAt time.Time `json:"dispatch_started_at,omitempty"`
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
}

// UpsertRunResp returns the normalized stored RunSummary.
type UpsertRunResp struct {
	OK      bool       `json:"ok"`
	Summary RunSummary `json:"summary"`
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
}

// DivergeLineage records which parent Run and node a diverged Run was cloned from.
type DivergeLineage struct {
	ParentRunID      string `json:"parent_run_id"`
	DivergedFromNode string `json:"diverged_from_node"`
	// BaseMode is "base" for the original pinned base or "work_head" for the parent's head.
	BaseMode string `json:"base_mode"`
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
	// InlineHCL overrides the target node itself. OverrideFile is a server-side path holding the
	// same content. Overrides maps a canonical node address of the reset subgraph to its overlay.
	InlineHCL    string            `json:"inline_hcl,omitempty"`
	OverrideFile string            `json:"override_file,omitempty"`
	Overrides    map[string]string `json:"overrides,omitempty"`
	Envs         map[string]string `json:"envs,omitempty"`
	Secrets      map[string]string `json:"secrets,omitempty"`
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

// DivergeBaseModeBase and DivergeBaseModeWorkHead are the accepted `base_mode` values.
const (
	DivergeBaseModeBase     = "base"
	DivergeBaseModeWorkHead = "work_head"
)

// StartRunResp reports whether StartRun was accepted and the resulting RunStatus.
type StartRunResp struct {
	Accepted     bool      `json:"accepted"`
	RunID        string    `json:"run_id"`
	Status       RunStatus `json:"status"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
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
	RunID        string    `json:"run_id"`
	NodeAddr     string    `json:"node_addr"`
	Kind         GitOpKind `json:"kind"`
	Token        string    `json:"token"`
	Ref          string    `json:"ref,omitempty"`
	BaseSHA      string    `json:"base_sha,omitempty"`
	ResolvedSHA  string    `json:"resolved_sha,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
	OccurredAt   time.Time `json:"occurred_at"`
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
	ObservedAt      time.Time              `json:"observed_at,omitempty"`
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

// PauseRunReq transitions a Run into PAUSING (running sessions are asked to hand in their work)
// or PAUSED (nothing in flight). GraceSeconds is optional and must be positive: nil means no forced
// termination, a positive value forces termination of stragglers after that many seconds.
// Immediate skips the cooperative hand-in and force-terminates right away; it is mutually exclusive
// with GraceSeconds.
type PauseRunReq struct {
	Reason       string `json:"reason,omitempty"`
	GraceSeconds *int   `json:"grace_seconds,omitempty"`
	Immediate    bool   `json:"immediate,omitempty"`
}

// PauseRunResp reports the Run status after PauseRun.
type PauseRunResp struct {
	Paused       bool      `json:"paused"`
	RunID        string    `json:"run_id"`
	Status       RunStatus `json:"status"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
}

// ResumeRunReq clears manual pause and resumes orchestration.
type ResumeRunReq struct{}

// ResumeRunResp reports the Run status after ResumeRun.
type ResumeRunResp struct {
	Resumed      bool      `json:"resumed"`
	RunID        string    `json:"run_id"`
	Status       RunStatus `json:"status"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
	// Queued is true when the run was still PAUSING: the resume intent is persisted and applies
	// automatically once the run reaches PAUSED.
	Queued bool `json:"queued,omitempty"`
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
	Accepted     bool      `json:"accepted"`
	RunStatus    RunStatus `json:"run_status"`
	ErrorCode    string    `json:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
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
	ErrorMessage  string     `json:"error_message,omitempty"`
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
	ErrorMessage string     `json:"error_message,omitempty"`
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
	ErrorMessage    string              `json:"error_message,omitempty"`
	// Warning reports a degraded acknowledgement: the delete is running but one supporting
	// mechanism (such as the durable retry reminder) could not be armed. It is never an error
	// because the requested cleanup is still in progress.
	Warning string `json:"warning,omitempty"`
}

// GetRunStateReq queries the authoritative snapshot of a RunActor.
type GetRunStateReq struct{}

// GetRunStateResp contains the full authoritative Run state, nodes, outputs, and ledger.
type GetRunStateResp struct {
	RunID        string                     `json:"run_id"`
	Namespace    string                     `json:"namespace"`
	Status       RunStatus                  `json:"status"`
	ManualPaused bool                       `json:"manual_paused"`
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
	// TrapDecisions exposes the RunActor-owned trap cards parked on hosts without a NodeActor
	// (merge hosts), so the decision center can list every pending gate from one projection.
	TrapDecisions []DecisionCard `json:"trap_decisions,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// PublishedArtifacts projects the artifacts seeded or published by the Run, keyed by ID.
	PublishedArtifacts map[string]artifact.PublishedArtifact `json:"published_artifacts,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// Lineage exposes the parent Run a diverged Run was cloned from.
	Lineage *DivergeLineage `json:"lineage,omitempty"`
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
	ErrorMessage string       `json:"error_message,omitempty"`
}

// DecodeResumeFailedNodeError translates ResumeFailedNodeResp domain codes back into Go sentinel errors.
func DecodeResumeFailedNodeError(resp *ResumeFailedNodeResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil ResumeFailedNode response")
	}
	if resp.ErrorCode != "" {
		return mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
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
	if resp.ErrorCode != "" {
		return mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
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
	if resp.ErrorCode != "" {
		return mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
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
	if resp.ErrorCode == "" {
		return nil
	}
	if resp.ErrorCode == ErrCodeInvalidInput {
		if resp.ErrorMessage != "" {
			return fmt.Errorf("%w: %s", ErrInvalidDecision, resp.ErrorMessage)
		}
		return ErrInvalidDecision
	}
	return mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
}

// DecodePauseRunError translates PauseRunResp error fields into Go sentinel errors.
func DecodePauseRunError(resp *PauseRunResp, err error) error {
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("run: nil PauseRun response")
	}
	if resp.ErrorCode != "" {
		return mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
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
	if resp.ErrorCode != "" {
		return mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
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
	if resp.ErrorCode != "" {
		return mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
	}
	return nil
}

func mapRunErrorCode(code, msg string) error {
	wrap := func(sentinel error) error {
		if msg != "" {
			return fmt.Errorf("%w: %s", sentinel, msg)
		}
		return sentinel
	}
	switch code {
	case ErrCodeNotFound:
		if strings.Contains(strings.ToLower(msg), "node") {
			return wrap(ErrNodeNotFound)
		}
		return wrap(ErrRunNotFound)
	case ErrCodeConflict:
		return wrap(ErrRunConflict)
	case ErrCodeProtectedSourceBranch:
		return wrap(gitx.ErrProtectedSourceBranch)
	case ErrCodeBranchOwnershipConflict:
		return wrap(gitx.ErrBranchOwnershipConflict)
	case ErrCodeInvalidBaseSHA:
		return wrap(gitx.ErrInvalidBaseSHA)
	case ErrCodeNoCheckpoint:
		return wrap(ErrNoCheckpoint)
	case ErrCodeResumeTransient:
		return wrap(ErrResumeLookupTransient)
	default:
		if msg != "" {
			return errors.New(msg)
		}
		return fmt.Errorf("run: error %s", code)
	}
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
	DeleteRun(ctx context.Context, req *DeleteRunReq) (*DeleteRunResp, error)
	GetRunState(ctx context.Context, req *GetRunStateReq) (*GetRunStateResp, error)
	ListDecisions(ctx context.Context, req *ListDecisionsReq) (*ListDecisionsResp, error)
	SubmitTrapDecision(ctx context.Context, req *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error)
}

// OperatorClientStub wraps Dapr Actor RPCs for OperatorActor("global").
type OperatorClientStub struct {
	ActorID           string
	UpsertRun         func(context.Context, *UpsertRunReq) (*UpsertRunResp, error)
	GetRunSummary     func(context.Context, *GetRunSummaryReq) (*GetRunSummaryResp, error)
	ListRuns          func(context.Context, *ListRunsReq) (*ListRunsResp, error)
	RemoveRun         func(context.Context, *RemoveRunReq) (*RemoveRunResp, error)
	RecoverActiveRuns func(context.Context, *RecoverActiveRunsReq) (*RecoverActiveRunsResp, error)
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
	ActorID                string
	StartRun               func(context.Context, *StartRunReq) (*StartRunResp, error)
	Reconcile              func(context.Context, *ReconcileReq) (*ReconcileResp, error)
	RegisterManagedBranch  func(context.Context, *RegisterManagedBranchReq) (*RegisterManagedBranchResp, error)
	OnNodeEvent            func(context.Context, *NodeEventNotification) (*OnNodeEventResp, error)
	OnMergeCandidateResult func(context.Context, *mergeapi.MergeCandidateNotification) (*OnMergeCandidateResultResp, error)
	PauseRun               func(context.Context, *PauseRunReq) (*PauseRunResp, error)
	ResumeRun              func(context.Context, *ResumeRunReq) (*ResumeRunResp, error)
	RerunNode              func(context.Context, *RerunNodeReq) (*RerunNodeResp, error)
	ResumeFailedNode       func(context.Context, *ResumeFailedNodeReq) (*ResumeFailedNodeResp, error)
	DeleteRun              func(context.Context, *DeleteRunReq) (*DeleteRunResp, error)
	GetRunState            func(context.Context, *GetRunStateReq) (*GetRunStateResp, error)
	ListDecisions          func(context.Context, *ListDecisionsReq) (*ListDecisionsResp, error)
	SubmitTrapDecision     func(context.Context, *SubmitTrapDecisionReq) (*SubmitTrapDecisionResp, error)
	OnGitTaskResult        func(context.Context, *GitTaskResultReq) (*GitTaskResultResp, error)
	OnAfterStepResult      func(context.Context, *AfterStepResultNotification) (*OnAfterStepResultResp, error)
	OnTrapPollResult       func(context.Context, *TrapPollResultReq) (*TrapPollResultResp, error)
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
	if resp != nil && resp.ErrorCode != "" {
		return resp, mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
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
	if resp != nil && resp.ErrorCode != "" {
		return resp, mapRunErrorCode(resp.ErrorCode, resp.ErrorMessage)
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
