package executor

import (
	"context"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	gitpkg "github.com/lonegunmanb/sofa/internal/git"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	nibblob "github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/zclconf/go-cty/cty"
)

type (
	AuthConfig                 = gitpkg.AuthConfig
	RebaseOutcome              = gitpkg.RebaseOutcome
	MergeStrategy              = gitpkg.MergeStrategy
	GitAdapter                 = gitpkg.GitAdapter
	Adapter                    = gitpkg.GitAdapter
	ContainerRunRequest        = actionruntime.ContainerRunRequest
	ContainerRunResult         = actionruntime.ContainerRunResult
	ContainerRunner            = actionruntime.ContainerRunner
	TrapRework                 = trapspec.TrapRework
	ActionNodeAddress          = runner.ActionNodeAddress
	ActionWireValue            = runner.ActionWireValue
	ActionRetry                = runner.ActionRetry
	SourceCredential           = runner.SourceCredential
	ExecuteActionRequest       = runner.ExecuteActionRequest
	ExecuteActionResult        = runner.ExecuteActionResult
	ActionExecutor             = runner.ActionExecutor
	ExecuteNodeRequest         = runner.ExecuteNodeRequest
	ExecuteNodeResult          = runner.ExecuteNodeResult
	NodeExecutor               = runner.NodeExecutor
	PluginResolveConfig        = runner.PluginResolveConfig
	ExternalToolEnvConfig      = runner.ExternalToolEnvConfig
	ExecutionEnv               = runner.ExecutionEnv
	OutcomeStatus              = runner.OutcomeStatus
	NodeOutcome                = runner.NodeOutcome
	ArbitrationDecisionPayload = runner.ArbitrationDecisionPayload
	ArbitrationDirectiveAction = runner.ArbitrationDirectiveAction
	ArbitrationResumeDirective = runner.ArbitrationResumeDirective
	PollTrapRequest            = runner.PollTrapRequest
	PollTrapResult             = runner.PollTrapResult
	TrapPoller                 = runner.TrapPoller
	MergeStatus                = runner.MergeStatus
	MergeCandidateRequest      = runner.MergeCandidateRequest
	MergeCandidateResult       = runner.MergeCandidateResult
	MergeExecutor              = runner.MergeExecutor
	LiveSessionRecord          = runner.LiveSessionRecord
	LiveSessionRegistry        = runner.LiveSessionRegistry
	SidecarSession             = runner.SidecarSessionHandle
	SidecarOpener              = runner.SidecarOpener
	SidecarSessionRegistrar    = runner.SidecarSessionRegistrar
	SidecarHook                = runner.SidecarHook
	NodeStateStore             = runner.NodeStateStore
	NodeControlPlane           = runner.NodeControlPlane
	MigrationStartBinder       = runner.MigrationStartBinder
	SessionBootstrap           = runner.SessionBootstrap
	BoardPostResult            = runner.BoardPostResult
)

const (
	StrategyRebase                       = gitpkg.StrategyRebase
	StrategyMerge                        = gitpkg.StrategyMerge
	StrategySquash                       = gitpkg.StrategySquash
	StatusSucceeded                      = runner.StatusSucceeded
	StatusWaitingHuman                   = runner.StatusWaitingHuman
	StatusPaused                         = runner.StatusPaused
	StatusFallbackTriggered              = runner.StatusFallbackTriggered
	StatusFailed                         = runner.StatusFailed
	ArbitrationDirectiveApproveE2        = runner.ArbitrationDirectiveApproveE2
	ArbitrationDirectiveAdoptExpert1     = runner.ArbitrationDirectiveAdoptExpert1
	ArbitrationDirectiveAdoptExpert2     = runner.ArbitrationDirectiveAdoptExpert2
	ArbitrationDirectiveClarifyAndRework = runner.ArbitrationDirectiveClarifyAndRework
	ArbitrationDirectiveFail             = runner.ArbitrationDirectiveFail
	MergeStatusSucceeded                 = runner.MergeStatusSucceeded
	MergeStatusReworkSource              = runner.MergeStatusReworkSource
	SidecarRoleWork                      = runner.SidecarRoleWork
	SidecarRoleQC                        = runner.SidecarRoleQC
)

var (
	ErrSidecarSessionNotFound = runner.ErrSidecarSessionNotFound
	ErrSidecarUnsupported     = runner.ErrSidecarUnsupported
)

func NormalizeMergeStrategy(raw string) MergeStrategy { return gitpkg.NormalizeMergeStrategy(raw) }

func ValidCommitSHA(sha string) bool { return runner.ValidCommitSHA(sha) }

func NormalizeSidecarRole(role string) string { return runner.NormalizeSidecarRole(role) }

func IsSidecarRole(role string) bool { return runner.IsSidecarRole(role) }

func NewLiveSessionRegistry() *LiveSessionRegistry { return runner.NewLiveSessionRegistry() }

func NewScrubbingNodeControlPlane(cp NodeControlPlane, r *redact.Redactor) NodeControlPlane {
	return runner.NewScrubbingNodeControlPlane(cp, r)
}

func EncodeActionWireValue(val cty.Value) (ActionWireValue, error) {
	return runner.EncodeActionWireValue(val)
}

func WithSecretRedactor(ctx context.Context, r *redact.Redactor) context.Context {
	return runner.WithSecretRedactor(ctx, r)
}

func SecretRedactorFromContext(ctx context.Context) *redact.Redactor {
	return runner.SecretRedactorFromContext(ctx)
}

func WithTaskBlobStore(ctx context.Context, store nibblob.Store) context.Context {
	return runner.WithTaskBlobStore(ctx, store)
}

func TaskBlobStoreFromContext(ctx context.Context) (nibblob.Store, bool) {
	return runner.TaskBlobStoreFromContext(ctx)
}
