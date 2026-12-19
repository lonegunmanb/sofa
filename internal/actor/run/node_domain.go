package run

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	substrate "github.com/lonegunmanb/sofa/internal/git/substrate"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

// RefKind classifies the lifecycle role of one managed reference. It aliases the Git
// substrate branch kind so managed refs and ledger entries share one wire type.
type RefKind = substrate.BranchKind

const (
	// RefKindWork is the node's long-lived work branch.
	RefKindWork RefKind = substrate.KindWorkBranch
	// RefKindCheckpoint is a per-epoch checkpoint branch.
	RefKindCheckpoint RefKind = substrate.KindCheckpointBranch
	// RefKindMerge is a Run-owned merge branch.
	RefKindMerge RefKind = substrate.KindMergeBranch
	// RefKindCandidate is a per-epoch worker publication ref.
	RefKindCandidate RefKind = substrate.KindCandidateBranch
	// RefKindBase anchors an already published commit.
	RefKindBase RefKind = substrate.KindBaseBranch
)

var (
	// ErrInvalidRevision reports a revision that is not a 40-character lowercase hex SHA.
	ErrInvalidRevision = errors.New("base_sha must be a 40-character lowercase hex SHA")
	// ErrProtectedSourceRef reports an attempt to mutate a protected source ref.
	ErrProtectedSourceRef = errors.New("cannot register protected source branch")
	// ErrRefOwnershipConflict reports two owners claiming the same managed ref.
	ErrRefOwnershipConflict = errors.New("branch ownership conflict")
)

// Wire error codes a domain failure may map onto. They are part of the NodeActor RPC contract.
const (
	ErrorCodeInvalidRevision       = "INVALID_BASE_SHA"
	ErrorCodeProtectedSourceRef    = "PROTECTED_SOURCE_BRANCH"
	ErrorCodeRefOwnershipConflict  = "BRANCH_OWNERSHIP_CONFLICT"
	ErrorCodeRefRegistrationFailed = "INVALID_INPUT"
)

// DomainError is a classified domain failure that carries the wire error code it maps to. The
// injected sofa hooks return it so the substrate can report a faithful error code without
// importing any host-side package.
type DomainError struct {
	Code string
	Err  error
}

// NewDomainError classifies err with the wire error code the NodeActor must report.
func NewDomainError(code string, err error) *DomainError {
	return &DomainError{Code: code, Err: err}
}

// Error implements error.
func (e *DomainError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// Unwrap exposes the classified failure.
func (e *DomainError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// SourceRef identifies a protected source repository branch.
type SourceRef struct {
	URL    string `json:"url"`
	Branch string `json:"branch"`
}

// RefEntry records ownership and base lineage of one managed reference.
type RefEntry struct {
	RepoURL    string  `json:"repo_url"`
	Branch     string  `json:"branch"`
	BaseSHA    string  `json:"base_sha"`
	Kind       RefKind `json:"kind"`
	OwnerNode  string  `json:"owner_node"`
	Epoch      uint64  `json:"epoch"`
	Registered bool    `json:"registered"`
}

// RefRegistration is the domain-checkable description of one managed ref registration.
type RefRegistration struct {
	RunID            string
	NodeAddr         string
	Epoch            uint64
	RepoURL          string
	Name             string
	Revision         string
	Kind             RefKind
	ProtectedSources []SourceRef
}

// CheckpointRef is the opaque checkpoint identity a host validates before it is persisted.
type CheckpointRef struct {
	Revision      string          `json:"revision"`
	WorkspaceRef  string          `json:"workspace_ref,omitempty"`
	BlobKeys      []string        `json:"blob_keys,omitempty"`
	DomainPayload json.RawMessage `json:"domain_payload,omitempty"`
}

// StartNodeRequest is the opaque dispatch validation payload of one node start.
type StartNodeRequest struct {
	RunID            string
	NodeAddr         string
	Epoch            uint64
	RepoURL          string
	Branch           string
	BaseSHA          string
	CommitSHA        string
	ProtectedSources []SourceRef
	Ref              *RefRegistration
}

// NodeState is the opaque node state a host projects a start domain payload from.
type NodeState struct {
	RunID      string
	NodeAddr   string
	Epoch      uint64
	WorkerPlan json.RawMessage
}

// PublishPayload is the opaque terminal publication a host validates before it is accepted.
type PublishPayload struct {
	RunID    string
	NodeAddr string
	Epoch    uint64
	Ref      CheckpointRef
}

// NodeHooks is the domain seam the host injects to vet state transitions. Every method is
// advisory from the substrate's point of view: a nil implementation accepts everything.
type NodeHooks interface {
	// ValidateStart vets a node start before any state mutation happens.
	ValidateStart(ctx context.Context, req StartNodeRequest) error
	// ValidateCheckpoint vets one checkpoint write at the given epoch.
	ValidateCheckpoint(ctx context.Context, epoch uint64, ref CheckpointRef) error
	// ValidatePublish vets the terminal publication at the given epoch.
	ValidatePublish(ctx context.Context, epoch uint64, pub PublishPayload) error
	// BuildStartDomainPayload projects the opaque domain payload handed back to the worker daemon.
	BuildStartDomainPayload(ctx context.Context, state NodeState) (json.RawMessage, error)
}

// NodeDomain is the host's ref-naming and worker-plan projection implementation. The substrate
// stores worker plans as opaque JSON and delegates every interpretation of them here.
type NodeDomain interface {
	// NormalizeRef canonicalizes a ref name, rejecting empty and unpushable names.
	NormalizeRef(name string) (string, error)
	// ValidRevision reports whether rev is a pushable commit revision.
	ValidRevision(rev string) bool
	// IsCandidateRef reports whether name belongs to the candidate publication namespace.
	IsCandidateRef(name string) bool
	// OwnedRef returns the ref name the substrate must own for kind/run/node/epoch.
	OwnedRef(kind RefKind, runID, nodeAddr string, epoch uint64) (string, error)
	// NormalizeRepoURL canonicalizes a repository URL for ownership comparison.
	NormalizeRepoURL(repoURL string) string
	// ClassifyError maps a host error surfaced by an injected collaborator (the run notifier, a git
	// adapter) onto the substrate wire error code, or "" when the error carries no domain class.
	ClassifyError(err error) string
	// ValidateRefRegistration enforces protected-source and ownership invariants.
	ValidateRefRegistration(ctx context.Context, reg RefRegistration) error
	// ResetLedgerState validates one opaque domain ledger snapshot and rewinds the one-shot
	// arbitration flags a same-base rework must clear while preserving history and monotonic
	// sequencing. Returning an error means the snapshot is corrupt: the substrate keeps the
	// original bytes byte-identical and never fails the rework RPC.
	ResetLedgerState(raw []byte) ([]byte, error)
	// WorkerPlanEmpty reports whether plan carries no effective worker configuration.
	WorkerPlanEmpty(plan json.RawMessage) bool
	// PromptSensitive reports whether the planned prompts carry sensitivity marks.
	PromptSensitive(plan json.RawMessage) (systemPrompt, prompt bool)
	// RequiresHostSandbox reports whether the plan needs the host device namespace.
	RequiresHostSandbox(catalog map[string]sandboxspec.SandboxConfig, plan json.RawMessage) bool
	// SandboxDemand projects the scheduler demand of the plan's sandbox.
	SandboxDemand(catalog map[string]sandboxspec.SandboxConfig, plan json.RawMessage) sandboxspec.SchedulerDemand
	// Tolerations projects the plan's worker taints tolerations.
	Tolerations(plan json.RawMessage) []string
	// WorkerConfigSummary projects the sanitized configuration summary of a dispatch.
	WorkerConfigSummary(dispatch *DispatchSpec) *WorkerConfigSummary
	// SessionSummaries projects the worker and QC session identities of a dispatch.
	SessionSummaries(dispatch *DispatchSpec) (*SessionConfigSummary, *SessionConfigSummary)
}

// NoopNodeHooks is the hook-free default: the substrate runs with no domain vetting at all.
type NoopNodeHooks struct{}

func (NoopNodeHooks) ValidateStart(context.Context, StartNodeRequest) error { return nil }

func (NoopNodeHooks) ValidateCheckpoint(context.Context, uint64, CheckpointRef) error {
	return nil
}

func (NoopNodeHooks) ValidatePublish(context.Context, uint64, PublishPayload) error {
	return nil
}

func (NoopNodeHooks) BuildStartDomainPayload(_ context.Context, state NodeState) (json.RawMessage, error) {
	return state.WorkerPlan, nil
}

// NoopNodeDomain is the host-free default. It accepts every ref name and never projects a plan,
// so a bare substrate still persists opaque bytes without inventing host semantics.
type NoopNodeDomain struct{}

func (NoopNodeDomain) NormalizeRef(name string) (string, error) { return strings.TrimSpace(name), nil }

func (NoopNodeDomain) ValidRevision(rev string) bool { return strings.TrimSpace(rev) != "" }

func (NoopNodeDomain) IsCandidateRef(string) bool { return false }

func (NoopNodeDomain) OwnedRef(RefKind, string, string, uint64) (string, error) {
	return "", errors.New("node: no ref domain is configured")
}

func (NoopNodeDomain) NormalizeRepoURL(repoURL string) string { return strings.TrimSpace(repoURL) }

func (NoopNodeDomain) ClassifyError(error) string { return "" }

func (NoopNodeDomain) ValidateRefRegistration(context.Context, RefRegistration) error { return nil }

func (NoopNodeDomain) ResetLedgerState(raw []byte) ([]byte, error) { return raw, nil }

func (NoopNodeDomain) WorkerPlanEmpty(plan json.RawMessage) bool {
	return len(strings.TrimSpace(string(plan))) == 0
}

func (NoopNodeDomain) PromptSensitive(json.RawMessage) (bool, bool) { return false, false }

func (NoopNodeDomain) RequiresHostSandbox(map[string]sandboxspec.SandboxConfig, json.RawMessage) bool {
	return false
}

func (NoopNodeDomain) SandboxDemand(map[string]sandboxspec.SandboxConfig, json.RawMessage) sandboxspec.SchedulerDemand {
	return sandboxspec.SchedulerDemand{}
}

func (NoopNodeDomain) Tolerations(json.RawMessage) []string { return nil }

func (NoopNodeDomain) WorkerConfigSummary(*DispatchSpec) *WorkerConfigSummary { return nil }

func (NoopNodeDomain) SessionSummaries(*DispatchSpec) (*SessionConfigSummary, *SessionConfigSummary) {
	return nil, nil
}
