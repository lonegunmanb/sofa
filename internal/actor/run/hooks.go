package run

import (
	"context"
	"errors"

	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/hcloverride"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/brand"
)

// runBranchNamespaces is the branch-naming policy the orchestrator applies to the repositories it
// drives. It carries no product state: the default is the sofa namespace prefix, and every call site
// threads it explicitly so a host can substitute its own layout without editing the orchestrator.
var runBranchNamespaces = gitx.NamespacesFor(brand.DefaultSofa())

// RunHooks is the single host seam of the generic Run orchestrator. Every product-specific
// dependency the orchestrator needs — branch naming side effects, the operator override merger, the
// publication controller, plan evaluation and domain-owned node kinds — enters through this
// interface instead of a direct import, so the orchestrator stays domain-agnostic.
//
// Payload fields typed `any` carry host-owned values the orchestrator never inspects: it stores
// them, passes them back and hands the resulting value to the worker boundary unchanged.
type RunHooks interface {
	// NewGitAdapter builds the Git boundary the orchestrator uses when the caller supplied none.
	NewGitAdapter() nibexecutor.GitAdapter
	// ApplyNodeOverride merges one operator overlay into the immutable planned HCL of one node.
	ApplyNodeOverride(req NodeOverrideRequest) (NodeOverrideResult, error)
	// DispatchDomainNode reports whether the host itself dispatched a plan node it owns. A handled
	// node is skipped by the orchestrator's generic dispatch.
	DispatchDomainNode(ctx context.Context, req DomainNodeRequest) (DomainNodeDecision, error)
	// CleanupRunResources releases host-owned resources of a deleted Run after the orchestrator
	// deleted every branch it owned.
	CleanupRunResources(ctx context.Context, req CleanupRunResourcesRequest) (CleanupRunResourcesResult, error)
	// BuildNodeOutputValue projects one succeeded node's recorded outputs into the HCL value space.
	// handled=false falls back to the orchestrator's generic wire-value decoding.
	BuildNodeOutputValue(ctx context.Context, req NodeOutputValueRequest) (NodeOutputValues, error)
	// EvalDynamicExpansion expands one dynamic block into its concrete worker instances.
	EvalDynamicExpansion(ctx context.Context, req DynamicExpansionRequest) (DynamicExpansionResult, error)
	// EvalAfterConfig evaluates one `after` step or poll-trap configuration at dispatch time.
	EvalAfterConfig(ctx context.Context, req AfterConfigRequest) (AfterConfigResult, error)
	// BuildEvalContext projects the completed runtime state into one Apply-time HCL context.
	BuildEvalContext(ctx context.Context, req BuildEvalContextRequest) (*hcl.EvalContext, error)
	// EvalReadyWorker materializes one ready worker declaration.
	EvalReadyWorker(ctx context.Context, req EvalWorkerRequest) (WorkerConfig, error)
	// EvalDynamicWorkerList expands one dynamic_worker declaration.
	EvalDynamicWorkerList(ctx context.Context, req EvalDynamicWorkerRequest) ([]DynamicWorkerItem, error)
	// EvalSerializedWorker materializes one serialized_worker declaration.
	EvalSerializedWorker(ctx context.Context, req EvalSerializedWorkerRequest) (SerializedWorkerEval, error)
	// EvalSerializedWorkerSlice materializes one ready serialized slice.
	EvalSerializedWorkerSlice(ctx context.Context, req EvalSerializedWorkerSliceRequest) (WorkerConfig, bool, error)
	// EvalMergeBase materializes one merge declaration.
	EvalMergeBase(ctx context.Context, req EvalMergeRequest) (MergePolicy, error)
	// EvalModuleInputs evaluates one child module's runtime inputs.
	EvalModuleInputs(ctx context.Context, req EvalModuleRequest) (BoundModule, error)
	// EvalPlanOutputs evaluates the outputs of a plan in one scope.
	EvalPlanOutputs(ctx context.Context, req EvalPlanOutputsRequest) (map[string]cty.Value, error)
	// EvalAfterChain resolves one host's ordered after chain.
	EvalAfterChain(ctx context.Context, req EvalAfterChainRequest) ([]AfterStepSpec, error)
	// EvalAfterStepConfig evaluates one after step's configuration.
	EvalAfterStepConfig(ctx context.Context, req EvalAfterStepRequest) (cty.Value, error)
	// EvalAfterActionTolerations evaluates one action step's dynamic tolerations.
	EvalAfterActionTolerations(ctx context.Context, req EvalAfterStepRequest) ([]string, error)
	// EvalPollTrapConfig evaluates one polling trap's configuration.
	EvalPollTrapConfig(ctx context.Context, req EvalPollTrapRequest) (TrapConfig, error)
	// EvalPollTrapTolerations evaluates one polling trap's dynamic tolerations.
	EvalPollTrapTolerations(ctx context.Context, req EvalPollTrapRequest) ([]string, error)
	// OverrideEffectiveEnvKeys recomputes the credential set of an overridden worker.
	OverrideEffectiveEnvKeys(ctx context.Context, req EffectiveEnvKeysRequest) []string
	// HandleDomainCallback lets the host consume a callback it owns before the orchestrator's
	// built-in protocol transition runs. handled=false keeps the built-in behaviour.
	HandleDomainCallback(ctx context.Context, req DomainCallbackRequest) (DomainCallbackResult, error)
}

// NodeOverrideRequest is one operator overlay applied to one immutable planned node.
type NodeOverrideRequest struct {
	NodeAddr     string
	Kind         string
	ShortName    string
	ModulePrefix string
	OriginalHCL  string
	OverlayHCL   string
	Mode         hcloverride.OverrideMode
	EvalCtx      *hcl.EvalContext
	// Self is the plan-derived `self` snapshot; NilVal asks the merger to rebuild it from the origin.
	Self cty.Value
	// Inherited is the host's resolved inherited worker defaults for this evaluation scope.
	Inherited any
}

// NodeOverrideResult is one merged override. Worker and DynamicWorkers[].Config are host worker
// configurations handed straight back to the dispatch path.
type NodeOverrideResult struct {
	Worker         any
	DynamicWorkers []NodeOverrideDynamicWorker
	// Merge is the effective merge configuration the overlay produced, if the node is a merge node.
	Merge any
	// MergedHCL is the audited effective source the override derived from.
	MergedHCL   string
	Diagnostics []HclDiagnostic
}

// NodeOverrideDynamicWorker is one dynamic instance the merged override produced.
type NodeOverrideDynamicWorker struct {
	Name   string
	Config any
}

// DomainNodeRequest identifies one ready plan node the orchestrator is about to dispatch.
type DomainNodeRequest struct {
	RunID      string
	NodeAddr   string
	Kind       string
	ModulePath string
}

// DomainNodeDecision reports whether the host dispatched the node itself.
type DomainNodeDecision struct {
	Handled bool
	Detail  string
}

// CleanupRunResourcesRequest reports the branches the orchestrator already deleted.
type CleanupRunResourcesRequest struct {
	RunID          string
	DeletedTargets []gitx.BranchTarget
}

// CleanupRunResourcesResult is the host's cleanup outcome.
type CleanupRunResourcesResult struct {
	DeletedTargets []gitx.BranchTarget
}

// NodeOutputValueRequest carries one succeeded node's recorded outputs.
type NodeOutputValueRequest struct {
	NodeAddr string
	Kind     string
	Outputs  map[string]EvaluatedOutput
}

// NodeOutputValues is the projection of those outputs into the HCL value space. handled=false asks
// the orchestrator to run its generic wire-value decoding.
type NodeOutputValues struct {
	Values  map[string]cty.Value
	Handled bool
}

// DynamicExpansionRequest is one dynamic block to expand. Node, Inherited and Options are host
// evaluation payloads returned unchanged to the evaluator.
type DynamicExpansionRequest struct {
	EvalCtx   *hcl.EvalContext
	Node      any
	Inherited any
	Options   []any
}

// DynamicExpansionItem is one expanded instance.
type DynamicExpansionItem struct {
	Name   string
	Config any
	Value  cty.Value
}

// DynamicExpansionResult is the expansion of one dynamic block, in declaration order.
type DynamicExpansionResult struct {
	Items []DynamicExpansionItem
}

// AfterConfigRequest is one dispatch-time `after` evaluation. Kind selects the evaluated family
// ("after_step" or "poll_trap"); Host, Plan, Step, Caller and Predecessors are host payloads.
type AfterConfigRequest struct {
	EvalCtx      *hcl.EvalContext
	Kind         string
	Host         any
	Plan         any
	Step         any
	Caller       any
	Predecessors []any
}

// AfterConfigResult is the evaluated step configuration and any tolerations it declared.
type AfterConfigResult struct {
	Config      any
	Tolerations []string
}

// DomainCallbackRequest identifies one host-domain callback delivered to the Run.
type DomainCallbackRequest struct {
	RunID    string
	NodeAddr string
	Kind     string
	Status   string
}

// DomainCallbackResult reports whether the host consumed the callback.
type DomainCallbackResult struct {
	Handled bool
	Detail  string
}

// NoopRunHooks is the behaviour-preserving default: every hook defers to the orchestrator's
// built-in generic path, so a RunActor built without a host adapter behaves exactly as before.
type NoopRunHooks struct{}

// NewGitAdapter returns nil: a caller that wants the default Git boundary must supply a host.
func (NoopRunHooks) NewGitAdapter() nibexecutor.GitAdapter { return nil }

// ApplyNodeOverride reports that no override merger is available.
func (NoopRunHooks) ApplyNodeOverride(NodeOverrideRequest) (NodeOverrideResult, error) {
	return NodeOverrideResult{}, errNoOverrideMerger
}

// DispatchDomainNode reports that the orchestrator owns the node.
func (NoopRunHooks) DispatchDomainNode(context.Context, DomainNodeRequest) (DomainNodeDecision, error) {
	return DomainNodeDecision{}, nil
}

// CleanupRunResources has no host resources to release.
func (NoopRunHooks) CleanupRunResources(context.Context, CleanupRunResourcesRequest) (CleanupRunResourcesResult, error) {
	return CleanupRunResourcesResult{}, nil
}

// BuildNodeOutputValue defers to generic wire-value decoding.
func (NoopRunHooks) BuildNodeOutputValue(context.Context, NodeOutputValueRequest) (NodeOutputValues, error) {
	return NodeOutputValues{}, nil
}

// EvalDynamicExpansion has no evaluator.
func (NoopRunHooks) EvalDynamicExpansion(context.Context, DynamicExpansionRequest) (DynamicExpansionResult, error) {
	return DynamicExpansionResult{}, errNoEvaluator
}

// EvalAfterConfig has no evaluator.
func (NoopRunHooks) EvalAfterConfig(context.Context, AfterConfigRequest) (AfterConfigResult, error) {
	return AfterConfigResult{}, errNoEvaluator
}

// HandleDomainCallback keeps the orchestrator's built-in protocol transition.
func (NoopRunHooks) HandleDomainCallback(context.Context, DomainCallbackRequest) (DomainCallbackResult, error) {
	return DomainCallbackResult{}, nil
}

// BuildEvalContext reports that no evaluator is configured.
func (NoopRunHooks) BuildEvalContext(context.Context, BuildEvalContextRequest) (*hcl.EvalContext, error) {
	return nil, errNoEvaluator
}

// EvalReadyWorker reports that no evaluator is configured.
func (NoopRunHooks) EvalReadyWorker(context.Context, EvalWorkerRequest) (WorkerConfig, error) {
	return WorkerConfig{}, errNoEvaluator
}

// EvalDynamicWorkerList reports that no evaluator is configured.
func (NoopRunHooks) EvalDynamicWorkerList(context.Context, EvalDynamicWorkerRequest) ([]DynamicWorkerItem, error) {
	return nil, errNoEvaluator
}

// EvalSerializedWorker reports that no evaluator is configured.
func (NoopRunHooks) EvalSerializedWorker(context.Context, EvalSerializedWorkerRequest) (SerializedWorkerEval, error) {
	return SerializedWorkerEval{}, errNoEvaluator
}

// EvalSerializedWorkerSlice reports that no evaluator is configured.
func (NoopRunHooks) EvalSerializedWorkerSlice(context.Context, EvalSerializedWorkerSliceRequest) (WorkerConfig, bool, error) {
	return WorkerConfig{}, false, errNoEvaluator
}

// EvalMergeBase reports that no evaluator is configured.
func (NoopRunHooks) EvalMergeBase(context.Context, EvalMergeRequest) (MergePolicy, error) {
	return MergePolicy{}, errNoEvaluator
}

// EvalModuleInputs reports that no evaluator is configured.
func (NoopRunHooks) EvalModuleInputs(context.Context, EvalModuleRequest) (BoundModule, error) {
	return BoundModule{}, errNoEvaluator
}

// EvalPlanOutputs reports that no evaluator is configured.
func (NoopRunHooks) EvalPlanOutputs(context.Context, EvalPlanOutputsRequest) (map[string]cty.Value, error) {
	return nil, errNoEvaluator
}

// EvalAfterChain reports that no evaluator is configured.
func (NoopRunHooks) EvalAfterChain(context.Context, EvalAfterChainRequest) ([]AfterStepSpec, error) {
	return nil, errNoEvaluator
}

// EvalAfterStepConfig reports that no evaluator is configured.
func (NoopRunHooks) EvalAfterStepConfig(context.Context, EvalAfterStepRequest) (cty.Value, error) {
	return cty.NilVal, errNoEvaluator
}

// EvalAfterActionTolerations reports that no evaluator is configured.
func (NoopRunHooks) EvalAfterActionTolerations(context.Context, EvalAfterStepRequest) ([]string, error) {
	return nil, errNoEvaluator
}

// EvalPollTrapConfig reports that no evaluator is configured.
func (NoopRunHooks) EvalPollTrapConfig(context.Context, EvalPollTrapRequest) (TrapConfig, error) {
	return TrapConfig{}, errNoEvaluator
}

// EvalPollTrapTolerations reports that no evaluator is configured.
func (NoopRunHooks) EvalPollTrapTolerations(context.Context, EvalPollTrapRequest) ([]string, error) {
	return nil, errNoEvaluator
}

// OverrideEffectiveEnvKeys keeps the plan-derived credential set.
func (NoopRunHooks) OverrideEffectiveEnvKeys(context.Context, EffectiveEnvKeysRequest) []string {
	return nil
}

// runHooks returns the host seam of this actor, defaulting to the behaviour-preserving no-op.
func (a *RunActor) runHooks() RunHooks {
	if a != nil && a.opts.Hooks != nil {
		return a.opts.Hooks
	}
	return NoopRunHooks{}
}

// inPackage runHookErrors live here so the orchestrator never imports a host error vocabulary.
var (
	errNoOverrideMerger = errors.New("run: no node override merger configured")
	errNoEvaluator      = errors.New("run: no plan evaluator configured")
)

// hooks returns the host seam of these options, defaulting to the behaviour-preserving no-op.
func (o RunOptions) hooks() RunHooks {
	if o.Hooks != nil {
		return o.Hooks
	}
	return NoopRunHooks{}
}
