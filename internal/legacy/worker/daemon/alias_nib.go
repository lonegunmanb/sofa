package daemon

import (
	"context"

	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	nibspec "github.com/lonegunmanb/sofa/internal/spec"
	nibblob "github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/zclconf/go-cty/cty"
)

// Slice 185: the daemon consumes the substrate-agnostic worker executor SPI directly and keeps
// the historical names as deprecated aliases so existing call sites and tests keep compiling
// until slice 191 removes them.
type (
	// NodeExecutor executes a single worker node request through an injected adapter.
	NodeExecutor = nibexecutor.NodeExecutor
	// ActionExecutor executes a single `after` action through an injected adapter.
	ActionExecutor = nibexecutor.ActionExecutor
	// TrapPoller executes a single trap poll through an injected adapter.
	TrapPoller = nibexecutor.TrapPoller
	// MergeExecutor executes a single merge candidate check through an injected adapter.
	MergeExecutor = nibexecutor.MergeExecutor

	// NodeExecutionRequest is the node task payload handed to a NodeExecutor.
	NodeExecutionRequest = nibexecutor.ExecuteNodeRequest
	// StartNodeRequest is the start_node Dapr RPC payload; identical to NodeExecutionRequest.
	StartNodeRequest = nibexecutor.ExecuteNodeRequest
	// ExecutionEnv carries the host-owned collaborators a substrate executor needs.
	ExecutionEnv = nibexecutor.ExecutionEnv
	// PluginResolveConfig carries JSON-serializable harness plugin resolution settings.
	PluginResolveConfig = nibexecutor.PluginResolveConfig
	// ExternalToolEnvConfig holds optional runtime env/env_refs/timeout overrides.
	ExternalToolEnvConfig = nibexecutor.ExternalToolEnvConfig

	// NodeOutcome is the terminal result of a node execution.
	NodeOutcome   = nibexecutor.NodeOutcome
	OutcomeStatus = nibexecutor.OutcomeStatus

	ArbitrationResumeDirective = nibexecutor.ArbitrationResumeDirective

	// MergeCandidateRequest is the merge candidate payload handed to a MergeExecutor.
	MergeCandidateRequest = nibexecutor.MergeCandidateRequest
	// MergeCandidateResult is the merge candidate outcome.
	MergeCandidateResult = nibexecutor.MergeCandidateResult
	MergeStatus          = nibexecutor.MergeStatus

	ExecuteActionRequest = nibexecutor.ExecuteActionRequest
	ExecuteActionResult  = nibexecutor.ExecuteActionResult
	PollTrapRequest      = nibexecutor.PollTrapRequest
	PollTrapResult       = nibexecutor.PollTrapResult

	ActionNodeAddress = nibexecutor.ActionNodeAddress
	ActionWireValue   = nibexecutor.ActionWireValue
	ActionRetry       = nibexecutor.ActionRetry
	SourceCredential  = nibexecutor.SourceCredential

	// GitAdapter is the git SPI the daemon hands to injected executors.
	GitAdapter = nibexecutor.GitAdapter
	AuthConfig = nibexecutor.AuthConfig

	// ContainerRunner executes one-shot action tool containers.
	ContainerRunner     = nibexecutor.ContainerRunner
	ContainerRunRequest = nibexecutor.ContainerRunRequest
	ContainerRunResult  = nibexecutor.ContainerRunResult

	// NodeControlPlane is the Dapr Actor-backed callback surface the runner uses.
	NodeControlPlane     = nibexecutor.NodeControlPlane
	NodeStateStore       = nibexecutor.NodeStateStore
	SessionBootstrap     = nibexecutor.SessionBootstrap
	MigrationStartBinder = nibexecutor.MigrationStartBinder
	BoardPostResult      = nibexecutor.BoardPostResult

	LiveSessionRegistry = nibexecutor.LiveSessionRegistry
	LiveSessionRecord   = nibexecutor.LiveSessionRecord
	SidecarSession      = nibexecutor.SidecarSession
	SidecarOpener       = nibexecutor.SidecarOpener

	// GatekeeperConfig is re-exported so RunMergeCandidateRequest avoids a worker-spec import.
	GatekeeperConfig = nibspec.GatekeeperConfig
)

const (
	StatusSucceeded         = nibexecutor.StatusSucceeded
	StatusWaitingHuman      = nibexecutor.StatusWaitingHuman
	StatusPaused            = nibexecutor.StatusPaused
	StatusFallbackTriggered = nibexecutor.StatusFallbackTriggered
	StatusFailed            = nibexecutor.StatusFailed

	MergeStatusSucceeded    = nibexecutor.MergeStatusSucceeded
	MergeStatusReworkSource = nibexecutor.MergeStatusReworkSource

	SidecarRoleWork = nibexecutor.SidecarRoleWork
	SidecarRoleQC   = nibexecutor.SidecarRoleQC
)

// NewLiveSessionRegistry returns an empty live session registry.
func NewLiveSessionRegistry() *LiveSessionRegistry { return nibexecutor.NewLiveSessionRegistry() }

// NormalizeMergeStrategy normalizes a merge strategy name, defaulting to rebase.
func NormalizeMergeStrategy(raw string) nibexecutor.MergeStrategy {
	return nibexecutor.NormalizeMergeStrategy(raw)
}

// EncodeActionWireValue encodes a cty value for the action/trap Dapr wire.
func EncodeActionWireValue(v cty.Value) (ActionWireValue, error) {
	return nibexecutor.EncodeActionWireValue(v)
}

// NewScrubbingNodeControlPlane wraps cp so PostBoardMessage text is scrubbed.
func NewScrubbingNodeControlPlane(cp NodeControlPlane, r *redact.Redactor) NodeControlPlane {
	return nibexecutor.NewScrubbingNodeControlPlane(cp, r)
}

// WithSecretRedactor attaches the request's redactor to ctx.
func WithSecretRedactor(ctx context.Context, r *redact.Redactor) context.Context {
	return nibexecutor.WithSecretRedactor(ctx, r)
}

// SecretRedactorFromContext returns the redactor attached by WithSecretRedactor, if any.
func SecretRedactorFromContext(ctx context.Context) *redact.Redactor {
	return nibexecutor.SecretRedactorFromContext(ctx)
}

// WithTaskBlobStore attaches the per-task blob store to ctx.
func WithTaskBlobStore(ctx context.Context, store nibblob.Store) context.Context {
	return nibexecutor.WithTaskBlobStore(ctx, store)
}

// TaskBlobStoreFromContext returns the per-task blob store attached to ctx, if any.
func TaskBlobStoreFromContext(ctx context.Context) (nibblob.Store, bool) {
	return nibexecutor.TaskBlobStoreFromContext(ctx)
}
