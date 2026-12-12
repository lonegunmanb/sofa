// Package sofaorchestrator is sofa's implementation of the generic Run orchestrator's host seam. It is
// the only place where the orchestrator's product-specific dependencies (the Git CLI boundary, the
// diverge HCL merger and the generated Publication state machine) are bound together, so
// internal/actor/run itself stays domain-agnostic.
package sofaorchestrator

import (
	"context"
	"errors"

	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/internal/actor/gen/publication"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/diverge"
	"github.com/lonegunmanb/sofa/internal/git"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// SofaRunHooks implements run.RunHooks with sofa's Git CLI boundary, frozen diverge merger and
// generated Publication controller. Plan evaluation, domain node kinds and output projection stay
// on the orchestrator's built-in path, exactly as before the seam existed.
type SofaRunHooks struct{}

var _ run.RunHooks = SofaRunHooks{}

// NewGitAdapter returns the Git CLI boundary the orchestrator used to construct for itself.
func (SofaRunHooks) NewGitAdapter() nibexecutor.GitAdapter {
	return git.NewCLIAdapter(git.CLIAdapterOptions{})
}

// ApplyNodeOverride merges one operator overlay into the immutable planned origin source through the
// frozen diverge merger. The plan is never mutated: the result is the effective configuration of one
// dispatch only.
func (SofaRunHooks) ApplyNodeOverride(req run.NodeOverrideRequest) (run.NodeOverrideResult, error) {
	inherited, _ := req.Inherited.(workerspec.InheritedWorkerDefaults)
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
		out.Worker = *result.Worker
	}
	if len(result.DynamicWorkers) > 0 {
		out.DynamicWorkers = make([]run.NodeOverrideDynamicWorker, 0, len(result.DynamicWorkers))
		for _, item := range result.DynamicWorkers {
			out.DynamicWorkers = append(out.DynamicWorkers, run.NodeOverrideDynamicWorker{
				Name:   item.Name,
				Config: item.Config,
			})
		}
	}
	if result.Merge != nil {
		out.Merge = result.Merge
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

// NewPublicationControllerFactory wires the production publication adapter to one Git boundary. The
// worker pushes its squashed work branch before reporting success, so the controller verifies the
// remote instead of pushing again.
func NewPublicationControllerFactory(gitAdapter nibexecutor.GitAdapter) run.PublicationControllerFactory {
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
