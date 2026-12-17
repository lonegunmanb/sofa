package minimaldomain

import (
	"context"
	"encoding/json"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/zclconf/go-cty/cty"
)

const (
	// miniRepoURL is a deterministic, non-fetchable repository identity. The example never opens a
	// Git repository; the substrate only requires a stable (repo, ref, sha) triple it can fence.
	miniRepoURL = "https://mini-research.invalid/workspace.git"
	// miniBaseSHA and miniCommitSHA are valid full lowercase commit ids for the substrate's promotion
	// seam. The stub Git boundary treats them as opaque tokens.
	miniBaseSHA   = "1111111111111111111111111111111111111111"
	miniCommitSHA = "2222222222222222222222222222222222222222"
)

// miniNodeConfig is the domain payload the executor receives in ExecuteNodeRequest.Worker.
type miniNodeConfig struct {
	Address  string `json:"address"`
	Topic    string `json:"topic"`
	Question string `json:"question"`
}

// miniHooks is the entire product-specific seam of the generic RunActor. It evaluates no HCL at
// runtime because the example planner already froze every node input into the archive.
type miniHooks struct {
	run.NoopRunHooks
}

// BuildEvalContext returns an empty Apply-time context. The minimal plan has no locals, variables or
// cross-node expressions.
func (miniHooks) BuildEvalContext(context.Context, run.BuildEvalContextRequest) (*hcl.EvalContext, error) {
	return &hcl.EvalContext{}, nil
}

// EvalReadyWorker materializes the pinned upstream of one research worker. UpstreamSHA is already
// full-length, so the orchestrator never asks the host to resolve a branch.
func (miniHooks) EvalReadyWorker(_ context.Context, req run.EvalWorkerRequest) (run.WorkerConfig, error) {
	cfg := miniNodeConfig{
		Address:  req.Node.Address,
		Topic:    configString(req.Node.Config, "topic"),
		Question: configString(req.Node.Config, "question"),
	}
	return run.WorkerConfig{
		// The nib worker bridge carries the standard worker-config JSON; the example's own
		// values ride in the standard prompt fields so they survive the bridge unchanged.
		Raw:          json.RawMessage(`{}`),
		SourceURL:    miniRepoURL,
		UpstreamRef:  "main",
		UpstreamSHA:  miniBaseSHA,
		SystemPrompt: cty.StringVal(cfg.Question),
		Prompt:       cty.StringVal(cfg.Topic),
	}, nil
}

// EvalAfterChain answers the orchestrator's `after` seam. The minimal research worker declares
// no host-owned follow-up steps, so it always reports an empty chain instead of the NoopRunHooks
// "no evaluator configured" sentinel.
func (miniHooks) EvalAfterChain(context.Context, run.EvalAfterChainRequest) ([]run.AfterStepSpec, error) {
	return nil, nil
}

// EvalPlanOutputs projects the frozen plan outputs into the run snapshot.
func (miniHooks) EvalPlanOutputs(_ context.Context, req run.EvalPlanOutputsRequest) (map[string]cty.Value, error) {
	if req.Plan == nil {
		return nil, nil
	}
	out := make(map[string]cty.Value, len(req.Plan.Outputs()))
	for name, spec := range req.Plan.Outputs() {
		out[name] = spec.Value
	}
	return out, nil
}

func configString(value cty.Value, name string) string {
	if value == cty.NilVal || value.IsNull() || !value.IsKnown() || !value.Type().IsObjectType() {
		return ""
	}
	attr, ok := value.AsValueMap()[name]
	if !ok || attr.IsNull() || !attr.IsKnown() || !attr.Type().Equals(cty.String) {
		return ""
	}
	return attr.AsString()
}
