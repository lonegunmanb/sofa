// Package sofahooks is sofa's implementation of the generic Run orchestrator's host seam. It is
// the only place where the orchestrator's product-specific dependencies (the Git CLI boundary, the
// diverge HCL merger and the generated Publication state machine) are bound together, so
// internal/actor/run itself stays domain-agnostic.
package sofahooks

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/dapr/go-sdk/actor"
	"github.com/hashicorp/hcl/v2"
	"github.com/zclconf/go-cty/cty"

	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/gen/publication"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/diverge"
	"github.com/lonegunmanb/sofa/internal/git"
	mergespec "github.com/lonegunmanb/sofa/internal/merge/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

// SofaRunHooks implements run.RunHooks with sofa's Git CLI boundary, frozen diverge merger and
// generated Publication controller. Plan evaluation, domain node kinds and output projection stay
// on the orchestrator's built-in path, exactly as before the seam existed.
type SofaRunHooks struct{}

var _ run.RunHooks = SofaRunHooks{}

// NewGitAdapter returns the Git CLI boundary the orchestrator used to construct for itself.
func (SofaRunHooks) NewGitAdapter() git.GitAdapter {
	return git.NewCLIAdapter(git.CLIAdapterOptions{})
}

// ApplyNodeOverride merges one operator overlay into the immutable planned origin source through the
// frozen diverge merger. The plan is never mutated: the result is the effective configuration of one
// dispatch only.
func (SofaRunHooks) ApplyNodeOverride(req run.NodeOverrideRequest) (run.NodeOverrideResult, error) {
	inherited := workerspec.ResolveInheritedWorkerDefaults(req.EvalCtx)
	result := diverge.ApplyHCLOverride(diverge.ApplyHCLOverrideRequest{
		NodeAddr:     req.NodeAddr,
		Kind:         req.Kind,
		ShortName:    req.ShortName,
		ModulePrefix: req.ModulePrefix,
		OriginalHCL:  req.OriginalHCL,
		Override:     req.OverlayHCL,
		Mode:         req.Mode,
		EvalCtx:      req.EvalCtx,
		Self:         req.Self,
		Inherited:    inherited,
	})
	out := run.NodeOverrideResult{
		MergedHCL:   result.MergedHCL,
		Diagnostics: result.Diagnostics,
	}
	if result.Worker != nil {
		out.Worker = workerConfigFromSpec(*result.Worker)
	}
	if len(result.DynamicWorkers) > 0 {
		out.DynamicWorkers = make([]run.NodeOverrideDynamicWorker, 0, len(result.DynamicWorkers))
		for _, item := range result.DynamicWorkers {
			out.DynamicWorkers = append(out.DynamicWorkers, run.NodeOverrideDynamicWorker{
				Name:   item.Name,
				Config: workerConfigFromSpec(item.Config),
			})
		}
	}
	if result.Merge != nil {
		out.Merge = mergePolicyFromConfig(*result.Merge)
	}
	return out, nil
}

// DispatchDomainNode leaves every plan node to the orchestrator's generic dispatch: sofa owns no
// node kind outside the generic worker/merge/action/trap vocabulary.
func (SofaRunHooks) DispatchDomainNode(context.Context, run.DomainNodeRequest) (run.DomainNodeDecision, error) {
	return run.DomainNodeDecision{}, nil
}

// CleanupRunResources has no host-owned resources to release: deleting the branches the orchestrator
// owns is the whole cleanup.
func (SofaRunHooks) CleanupRunResources(_ context.Context, req run.CleanupRunResourcesRequest) (run.CleanupRunResourcesResult, error) {
	return run.CleanupRunResourcesResult{DeletedTargets: req.DeletedTargets}, nil
}

// BuildNodeOutputValue defers to the orchestrator's generic wire-value decoding.
func (SofaRunHooks) BuildNodeOutputValue(context.Context, run.NodeOutputValueRequest) (run.NodeOutputValues, error) {
	return run.NodeOutputValues{}, nil
}

// EvalDynamicExpansion defers to the orchestrator's built-in expansion.
func (SofaRunHooks) EvalDynamicExpansion(context.Context, run.DynamicExpansionRequest) (run.DynamicExpansionResult, error) {
	return run.DynamicExpansionResult{}, nil
}

// EvalAfterConfig defers to the orchestrator's built-in `after` evaluation.
func (SofaRunHooks) EvalAfterConfig(context.Context, run.AfterConfigRequest) (run.AfterConfigResult, error) {
	return run.AfterConfigResult{}, nil
}

// HandleDomainCallback keeps the orchestrator's built-in protocol transition.
func (SofaRunHooks) HandleDomainCallback(context.Context, run.DomainCallbackRequest) (run.DomainCallbackResult, error) {
	return run.DomainCallbackResult{}, nil
}

// BuildEvalContext projects the runtime state through sofa's Apply-time evaluator.
func (SofaRunHooks) BuildEvalContext(_ context.Context, req run.BuildEvalContextRequest) (*hcl.EvalContext, error) {
	return applyeval.BuildEvalContext(req.Plan, runtimeStateToApplyeval(req.State),
		applyeval.WithPlan(req.Plan), applyeval.WithParentPlans(req.Parents...))
}

// EvalReadyWorker materializes one worker declaration.
func (SofaRunHooks) EvalReadyWorker(_ context.Context, req run.EvalWorkerRequest) (run.WorkerConfig, error) {
	mat, err := applyeval.EvalReadyWorker(req.EvalCtx, req.Node, evalOptions(req.Scope)...)
	if err != nil {
		return run.WorkerConfig{}, err
	}
	return workerConfigFromSpec(mat), nil
}

// EvalDynamicWorkerList expands one dynamic_worker declaration.
func (SofaRunHooks) EvalDynamicWorkerList(_ context.Context, req run.EvalDynamicWorkerRequest) ([]run.DynamicWorkerItem, error) {
	items, err := applyeval.EvalDynamicWorkerList(req.EvalCtx, req.Node,
		workerspec.ResolveInheritedWorkerDefaults(req.EvalCtx), evalOptions(req.Scope)...)
	if err != nil {
		return nil, err
	}
	out := make([]run.DynamicWorkerItem, 0, len(items))
	for _, item := range items {
		out = append(out, run.DynamicWorkerItem{Name: item.Name, Config: workerConfigFromSpec(item.Config), Value: item.Value})
	}
	return out, nil
}

// EvalSerializedWorker materializes one serialized_worker declaration.
func (SofaRunHooks) EvalSerializedWorker(_ context.Context, req run.EvalSerializedWorkerRequest) (run.SerializedWorkerEval, error) {
	ev, err := applyeval.EvalSerializedWorker(req.EvalCtx, req.Node,
		workerspec.ResolveInheritedWorkerDefaults(req.EvalCtx), evalOptions(req.Scope)...)
	if err != nil {
		return run.SerializedWorkerEval{}, err
	}
	out := run.SerializedWorkerEval{
		Address:   ev.Address,
		Name:      ev.Name,
		URL:       ev.URL,
		Ref:       ev.Ref,
		CommitSHA: ev.CommitSHA,
		Unknown:   ev.Unknown,
	}
	for _, worker := range ev.Workers {
		out.Workers = append(out.Workers, run.DynamicWorkerItem{Name: worker.Name, Config: workerConfigFromSpec(worker.Config)})
	}
	return out, nil
}

// EvalSerializedWorkerSlice materializes one ready serialized slice.
func (SofaRunHooks) EvalSerializedWorkerSlice(_ context.Context, req run.EvalSerializedWorkerSliceRequest) (run.WorkerConfig, bool, error) {
	cfg, unknown, err := applyeval.EvalSerializedWorkerSlice(req.EvalCtx, req.Node, req.Name,
		workerspec.ResolveInheritedWorkerDefaults(req.EvalCtx), evalOptions(req.Scope)...)
	if err != nil {
		return run.WorkerConfig{}, unknown, err
	}
	return workerConfigFromSpec(cfg), unknown, nil
}

// EvalMergeBase materializes one merge declaration.
func (SofaRunHooks) EvalMergeBase(_ context.Context, req run.EvalMergeRequest) (run.MergePolicy, error) {
	mat, err := applyeval.EvalMergeBase(req.EvalCtx, req.Node, evalOptions(req.Scope)...)
	if err != nil {
		return run.MergePolicy{}, err
	}
	return run.MergePolicy{
		Name:             mat.Name,
		Upstream:         run.ResolvedUpstream{URL: mat.Upstream.URL, Ref: mat.Upstream.Ref, CommitSHA: mat.Upstream.CommitSHA, SourceAddr: mat.Upstream.SourceAddr},
		SourceURL:        mat.SourceURL,
		Sources:          mat.Sources,
		SourcesKnown:     mat.SourcesKnown,
		BranchCount:      mat.BranchCount,
		BranchCountKnown: mat.BranchCountKnown,
		Strategy:         mat.Strategy,
		MaxReworks:       mat.MaxReworks,
		MaxReworksSet:    mat.MaxReworksSet,
		Sandbox:          mat.Sandbox,
		Gatekeepers:      mat.Gatekeepers,
		Tolerations:      mat.Tolerations,
	}, nil
}

// EvalModuleInputs evaluates one child module's runtime inputs.
func (SofaRunHooks) EvalModuleInputs(_ context.Context, req run.EvalModuleRequest) (run.BoundModule, error) {
	bound, err := applyeval.EvalModuleInputsAndValidate(req.EvalCtx, req.Node, evalOptions(req.Scope)...)
	if err != nil {
		return run.BoundModule{}, err
	}
	return run.BoundModule{Plan: bound.Plan, Inputs: bound.Inputs}, nil
}

// EvalPlanOutputs evaluates the outputs of a plan in one scope.
func (SofaRunHooks) EvalPlanOutputs(_ context.Context, req run.EvalPlanOutputsRequest) (map[string]cty.Value, error) {
	return applyeval.EvalPlanOutputs(req.Plan, req.EvalCtx)
}

// EvalAfterChain resolves one host's ordered after chain.
func (SofaRunHooks) EvalAfterChain(_ context.Context, req run.EvalAfterChainRequest) ([]run.AfterStepSpec, error) {
	steps, err := applyeval.EvalAfterChain(req.EvalCtx, applyeval.AfterHost{
		Node: req.Host.Node, Instance: req.Host.Instance, AfterExpr: req.Host.AfterExpr,
	})
	if err != nil {
		return nil, err
	}
	out := make([]run.AfterStepSpec, 0, len(steps))
	for _, step := range steps {
		out = append(out, run.AfterStepSpec{Index: step.Index, Kind: step.Kind, Address: step.Address})
	}
	return out, nil
}

// EvalAfterStepConfig evaluates one after step's configuration.
func (SofaRunHooks) EvalAfterStepConfig(_ context.Context, req run.EvalAfterStepRequest) (cty.Value, error) {
	return applyeval.EvalAfterStepConfig(req.EvalCtx, scopePlan(req.Scope), afterStepSpec(req.Step),
		callerStateToApplyeval(req.Caller), afterOutputsToApplyeval(req.Predecessors))
}

// EvalAfterActionTolerations evaluates one action step's dynamic tolerations.
func (SofaRunHooks) EvalAfterActionTolerations(_ context.Context, req run.EvalAfterStepRequest) ([]string, error) {
	return applyeval.EvalAfterActionTolerations(req.EvalCtx, scopePlan(req.Scope), afterStepSpec(req.Step),
		callerStateToApplyeval(req.Caller), afterOutputsToApplyeval(req.Predecessors))
}

// EvalPollTrapConfig evaluates one polling trap's configuration.
func (SofaRunHooks) EvalPollTrapConfig(_ context.Context, req run.EvalPollTrapRequest) (run.TrapConfig, error) {
	cfg, err := applyeval.EvalPollTrapConfig(req.EvalCtx, applyeval.PollTrapEvalInput{
		Planned:      req.TrapNode,
		Step:         afterStepSpec(req.Step),
		Caller:       callerStateToApplyeval(req.Caller),
		Predecessors: afterOutputsToApplyeval(req.Predecessors),
	})
	if err != nil {
		return run.TrapConfig{}, err
	}
	return run.TrapConfig{
		Type:           cfg.Type,
		Name:           cfg.Name,
		Timeout:        cfg.Timeout,
		PollInterval:   cfg.PollInterval,
		EnvRefs:        cfg.EnvRefs,
		PassOn:         cfg.PassOn,
		Reworks:        cfg.Reworks,
		ChecksFailFast: cfg.ChecksFailFast,
		Input:          cfg.Input,
		Tool:           cfg.Tool,
		Sandbox:        cfg.Sandbox,
		Source:         cfg.Source,
		PRNumber:       cfg.PRNumber,
	}, nil
}

// EvalPollTrapTolerations evaluates one polling trap's dynamic tolerations.
func (SofaRunHooks) EvalPollTrapTolerations(_ context.Context, req run.EvalPollTrapRequest) ([]string, error) {
	return applyeval.EvalPollTrapTolerations(req.EvalCtx, scopePlan(req.Scope), afterStepSpec(req.Step),
		callerStateToApplyeval(req.Caller), afterOutputsToApplyeval(req.Predecessors))
}

// OverrideEffectiveEnvKeys recomputes the credential set of an overridden worker from the effective
// resource addresses the orchestrator carried through the opaque worker configuration.
func (SofaRunHooks) OverrideEffectiveEnvKeys(_ context.Context, req run.EffectiveEnvKeysRequest) []string {
	refs := make(map[string]struct{})
	if req.Plan != nil && strings.TrimSpace(req.CanonicalAddress) != "" {
		if base, err := actorcfg.ExtractNodeEnvRefs(req.Plan, req.CanonicalAddress); err == nil {
			for _, ref := range base {
				refs[ref] = struct{}{}
			}
		}
	}
	effectiveSet := make(map[string]struct{}, len(req.Effective.ResourceAddresses))
	for _, addr := range req.Effective.ResourceAddresses {
		effectiveSet[addr] = struct{}{}
	}
	for _, addr := range req.Original.ResourceAddresses {
		if _, kept := effectiveSet[addr]; kept {
			continue
		}
		replaced, err := actorcfg.ExtractNodeEnvRefs(req.Plan, addr)
		if err != nil {
			continue
		}
		for _, ref := range replaced {
			delete(refs, ref)
		}
	}
	for _, addr := range req.Effective.ResourceAddresses {
		effectiveRefs, err := actorcfg.ExtractNodeEnvRefs(req.Plan, addr)
		if err != nil {
			continue
		}
		for _, ref := range effectiveRefs {
			refs[ref] = struct{}{}
		}
	}
	out := make([]string, 0, len(refs))
	for ref := range refs {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

func evalOptions(scope *run.EvalScope) []applyeval.EvalOption {
	if scope == nil || scope.Plan == nil {
		return nil
	}
	opts := []applyeval.EvalOption{applyeval.WithPlan(scope.Plan), applyeval.WithParentPlans(scope.ParentPlans...)}
	if scope.BaseDir != "" {
		opts = append(opts, applyeval.WithBaseDir(scope.BaseDir))
	}
	return opts
}

func scopePlan(scope *run.EvalScope) *plan.Plan {
	if scope == nil {
		return nil
	}
	return scope.Plan
}

func workerConfigFromSpec(c workerspec.Config) run.WorkerConfig {
	out := run.WorkerConfig{
		SourceURL:    c.SourceURL,
		Upstream:     c.Upstream,
		UpstreamRef:  c.UpstreamRef,
		UpstreamSHA:  c.UpstreamSHA,
		UpstreamURL:  c.UpstreamURL,
		SystemPrompt: c.SystemPrompt,
		Prompt:       c.Prompt,
	}
	if len(c.Imports) > 0 {
		out.Imports = make(map[string]run.WorkerImport, len(c.Imports))
		for name, imp := range c.Imports {
			out.Imports[name] = run.WorkerImport{Path: imp.Path, Sources: imp.Sources}
		}
	}
	if addresses := actorcfg.WorkerConfigResourceAddresses(c.ResourceRefs()); len(addresses) > 0 {
		out.ResourceAddresses = addresses
	}
	if raw, err := json.Marshal(c); err == nil {
		out.Raw = raw
	}
	return out
}

func mergePolicyFromConfig(c mergespec.Config) run.MergePolicy {
	branchCount, branchCountKnown := mergespec.SourceBranchCount(c.Sources)
	return run.MergePolicy{
		Name:             c.Name,
		SourceURL:        c.SourceURL,
		BranchCount:      branchCount,
		BranchCountKnown: branchCountKnown,
		Strategy:         c.Strategy,
		MaxReworks:       c.MaxReworks,
		MaxReworksSet:    c.MaxReworksSet,
		Sandbox:          c.Sandbox,
		Gatekeepers:      c.Gatekeepers,
		Tolerations:      append([]string(nil), c.Tolerations...),
	}
}

func runtimeStateToApplyeval(state run.RuntimeState) applyeval.RuntimeState {
	out := applyeval.RuntimeState{
		Sources:           make(map[string]applyeval.SourceRuntimeState, len(state.Sources)),
		Workers:           make(map[string]applyeval.WorkerRuntimeResult, len(state.Workers)),
		DynamicWorkers:    make(map[string]applyeval.DynamicWorkerRuntimeResult, len(state.DynamicWorkers)),
		SerializedWorkers: make(map[string]applyeval.SerializedWorkerRuntimeResult, len(state.SerializedWorkers)),
		Merges:            make(map[string]applyeval.MergeRuntimeResult, len(state.Merges)),
		Modules:           make(map[string]applyeval.ModuleRuntimeResult, len(state.Modules)),
	}
	for k, v := range state.Sources {
		out.Sources[k] = applyeval.SourceRuntimeState{Address: v.Address, Name: v.Name, URL: v.URL, Branch: v.Branch, CommitSHA: v.CommitSHA}
	}
	for k, v := range state.Workers {
		out.Workers[k] = workerResultToApplyeval(v)
	}
	for k, v := range state.DynamicWorkers {
		instances := make(map[string]applyeval.WorkerRuntimeResult, len(v.Instances))
		for ik, iv := range v.Instances {
			instances[ik] = workerResultToApplyeval(iv)
		}
		out.DynamicWorkers[k] = applyeval.DynamicWorkerRuntimeResult{Address: v.Address, Name: v.Name, Keys: append([]string(nil), v.Keys...), Instances: instances, Partial: v.Partial}
	}
	for k, v := range state.SerializedWorkers {
		workers := make(map[string]applyeval.WorkerRuntimeResult, len(v.Workers))
		for wk, wv := range v.Workers {
			workers[wk] = workerResultToApplyeval(wv)
		}
		out.SerializedWorkers[k] = applyeval.SerializedWorkerRuntimeResult{
			Address: v.Address, Name: v.Name, URL: v.URL, InitialURL: v.InitialURL,
			WorkBranch: v.WorkBranch, CommitSHA: v.CommitSHA,
			WorkBranches: append([]string(nil), v.WorkBranches...), WorkBranchKnown: append([]bool(nil), v.WorkBranchKnown...),
			Workers: workers, Completed: v.Completed,
		}
	}
	for k, v := range state.Merges {
		out.Merges[k] = applyeval.MergeRuntimeResult{Address: v.Address, Name: v.Name, WorkBranch: v.WorkBranch, CommitSHA: v.CommitSHA}
	}
	for k, v := range state.Modules {
		out.Modules[k] = applyeval.ModuleRuntimeResult{Address: v.Address, Outputs: v.Outputs}
	}
	return out
}

func workerResultToApplyeval(v run.WorkerRuntimeResult) applyeval.WorkerRuntimeResult {
	arts := make(map[string]applyeval.ArtifactRuntimeState, len(v.Artifacts))
	for ak, av := range v.Artifacts {
		arts[ak] = applyeval.ArtifactRuntimeState{
			ID: av.ID, Name: av.Name, Type: av.Type, RelPath: av.RelPath,
			ContainerPath: av.ContainerPath, Description: av.Description, Required: av.Required, NonEmpty: av.NonEmpty,
		}
	}
	return applyeval.WorkerRuntimeResult{Address: v.Address, Name: v.Name, WorkBranch: v.WorkBranch, CommitSHA: v.CommitSHA, Result: v.Result, Artifacts: arts}
}

func callerStateToApplyeval(c run.CallerState) applyeval.CallerState {
	arts := make(map[string]applyeval.ArtifactRuntimeState, len(c.Artifacts))
	for k, v := range c.Artifacts {
		arts[k] = applyeval.ArtifactRuntimeState{
			ID: v.ID, Name: v.Name, Type: v.Type, RelPath: v.RelPath,
			ContainerPath: v.ContainerPath, Description: v.Description, Required: v.Required, NonEmpty: v.NonEmpty,
		}
	}
	return applyeval.CallerState{Kind: c.Kind, Name: c.Name, URL: c.URL, WorkBranch: c.WorkBranch, CommitSHA: c.CommitSHA, Result: c.Result, Artifacts: arts}
}

func afterStepSpec(s run.AfterStepSpec) applyeval.AfterStepSpec {
	return applyeval.AfterStepSpec{Index: s.Index, Kind: s.Kind, Address: s.Address}
}

func afterOutputsToApplyeval(in []run.AfterStepOutput) []applyeval.AfterStepOutput {
	if len(in) == 0 {
		return nil
	}
	out := make([]applyeval.AfterStepOutput, 0, len(in))
	for _, item := range in {
		out = append(out, applyeval.AfterStepOutput{Step: afterStepSpec(item.Step), Output: item.Output})
	}
	return out
}

// NewPublicationControllerFactory wires the production publication adapter to one Git boundary. The
// worker pushes its squashed work branch before reporting success, so the controller verifies the
// remote instead of pushing again.
func NewPublicationControllerFactory(gitAdapter git.GitAdapter) run.PublicationControllerFactory {
	return func(sm actor.StateManagerContext, scope string) (run.PublicationController, error) {
		ctrl, err := publication.NewController(publication.ControllerOptions{
			Git:          gitAdapter,
			StateManager: publication.ScopedStateManager(sm, scope),
			ActorID:      "n1",
		})
		if err != nil {
			return nil, err
		}
		return publicationController{ctrl: ctrl}, nil
	}
}

// publicationController adapts the generated publication state machine onto the orchestrator's
// neutral request/result vocabulary.
type publicationController struct {
	ctrl *publication.Controller
}

func (p publicationController) Ensure(ctx context.Context, cand run.PublicationCandidate) (run.PublicationResult, error) {
	res, err := p.ctrl.Ensure(ctx, publication.Candidate{
		RunID:        cand.RunID,
		Node:         cand.Node,
		RepoURL:      cand.RepoURL,
		WorkBranch:   cand.WorkBranch,
		CandidateSHA: cand.CandidateSHA,
		BaseSHA:      cand.BaseSHA,
		Epoch:        cand.Epoch,
		Auth:         cand.Auth,
	})
	if err != nil && errors.Is(err, publication.ErrStaleCandidate) {
		err = run.ErrStalePublicationCandidate
	}
	return run.PublicationResult{
		Confirmed:          res.Confirmed,
		ConfirmedSHA:       res.ConfirmedSHA,
		MergeReleased:      res.MergeReleased,
		DownstreamReleased: res.DownstreamReleased,
		Stale:              res.Stale,
	}, err
}
