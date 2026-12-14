package minimaldomain

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
)

// miniBackend is the nib/server Backend SPI over the in-process RunActor/NodeActor pair. A
// distributed deployment swaps it for server.NewDaprBackend; the REST shell above is identical.
type miniBackend struct {
	runActor  *run.RunActor
	nodeActor *node.NodeActor
}

func (b *miniBackend) ListRuns(ctx context.Context, req *run.ListRunsReq) (*run.ListRunsResp, error) {
	st, err := b.GetRunState(ctx, b.runActor.ID())
	if err != nil || st == nil || st.RunID == "" {
		// The example run either does not exist yet or was read before StartRun; both are a
		// legitimate empty listing rather than an API failure.
		return &run.ListRunsResp{}, nil //nolint:nilerr // empty listing is the intended graceful fallback
	}
	if req != nil && req.Status != "" && req.Status != st.Status {
		return &run.ListRunsResp{}, nil
	}
	return &run.ListRunsResp{Runs: []run.RunSummary{{
		RunID:       st.RunID,
		Namespace:   st.Namespace,
		Status:      st.Status,
		PlanBlobKey: st.PlanBlobKey,
		PlanSHA256:  st.PlanSHA256,
		CreatedAt:   st.CreatedAt,
		UpdatedAt:   st.UpdatedAt,
		CreatedBy:   st.CreatedBy,
	}}}, nil
}

func (b *miniBackend) StartRun(ctx context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	return b.runActor.StartRun(ctx, req)
}

func (b *miniBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	if runID != "" && runID != b.runActor.ID() {
		return nil, run.ErrRunNotFound
	}
	return b.runActor.GetRunState(ctx, &run.GetRunStateReq{})
}

func (b *miniBackend) PauseRun(ctx context.Context, _ string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	return b.runActor.PauseRun(ctx, req)
}

func (b *miniBackend) ResumeRun(ctx context.Context, _ string) (*run.ResumeRunResp, error) {
	return b.runActor.ResumeRun(ctx, &run.ResumeRunReq{})
}

func (b *miniBackend) DeleteRun(ctx context.Context, _ string, noWait bool) (*run.DeleteRunResp, error) {
	return b.runActor.DeleteRun(ctx, &run.DeleteRunReq{NoWait: noWait})
}

func (b *miniBackend) RerunNode(ctx context.Context, _ string, req *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	return b.runActor.RerunNode(ctx, req)
}

func (b *miniBackend) ListDecisions(ctx context.Context, _ string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return b.runActor.ListDecisions(ctx, req)
}

func (b *miniBackend) ListNodeTrapDecisions(_ context.Context, runID, _ string) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{RunID: runID}, nil
}

func (b *miniBackend) GetNodeState(ctx context.Context, runID, nodeAddr string) (*node.GetNodeStateResp, error) {
	if runID != "" && runID != b.runActor.ID() {
		return nil, run.ErrRunNotFound
	}
	return b.nodeActor.GetState(ctx, &node.GetNodeStateReq{})
}

func (b *miniBackend) EnqueueInterjection(ctx context.Context, _ string, _ string, req *node.EnqueueInterjectionReq) (*node.EnqueueInterjectionResp, error) {
	return b.nodeActor.EnqueueInterjection(ctx, req)
}

func (b *miniBackend) SubmitDecision(ctx context.Context, _ string, _ string, req *node.SubmitDecisionReq) (*node.SubmitDecisionResp, error) {
	return b.nodeActor.SubmitDecision(ctx, req)
}

func (b *miniBackend) SubmitTrapDecision(ctx context.Context, _ string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	return b.runActor.SubmitTrapDecision(ctx, req)
}

func (b *miniBackend) PreflightCheck(_ context.Context, req *config.PreflightCheckReq) (*config.PreflightCheckResp, error) {
	resp := &config.PreflightCheckResp{OK: true}
	if req == nil {
		return resp, nil
	}
	for _, key := range req.RequiredKeys {
		if _, ok := req.RunOverrides[key]; !ok {
			resp.MissingKeys = append(resp.MissingKeys, key)
		}
	}
	resp.OK = len(resp.MissingKeys) == 0
	return resp, nil
}

func (b *miniBackend) UpsertConfig(_ context.Context, req *config.UpsertEntriesReq) (*config.UpsertEntriesResp, error) {
	resp := &config.UpsertEntriesResp{}
	if req != nil {
		for _, entry := range req.Entries {
			resp.Updated = append(resp.Updated, entry.Name)
		}
	}
	return resp, nil
}

func (b *miniBackend) DeleteConfig(context.Context, *config.DeleteEntryReq) (*config.DeleteEntryResp, error) {
	return &config.DeleteEntryResp{Deleted: false}, nil
}

func (b *miniBackend) ListConfig(context.Context, *config.ListMetadataReq) (*config.ListMetadataResp, error) {
	return &config.ListMetadataResp{}, nil
}

func (b *miniBackend) DeleteRunScope(context.Context, string) (*config.DeleteRunScopeResp, error) {
	return &config.DeleteRunScopeResp{}, nil
}

func (b *miniBackend) ListVars(context.Context, *config.ListVarsReq) (*config.ListVarsResp, error) {
	return &config.ListVarsResp{}, nil
}

func (b *miniBackend) UpsertVars(context.Context, *config.UpsertVarsReq) (*config.UpsertVarsResp, error) {
	return &config.UpsertVarsResp{}, nil
}

func (b *miniBackend) DeleteVar(context.Context, *config.DeleteVarReq) (*config.DeleteVarResp, error) {
	return &config.DeleteVarResp{Deleted: false}, nil
}

func (b *miniBackend) ResolveVarsForPlan(context.Context, *config.ResolveVarsForPlanReq) (*config.ResolveVarsForPlanResp, error) {
	return &config.ResolveVarsForPlanResp{}, nil
}

func (b *miniBackend) SidecarAsk(context.Context, string, daemon.SidecarAskRequest) (daemon.SidecarAskResponse, error) {
	return daemon.SidecarAskResponse{ErrorCode: "SIDECAR_UNAVAILABLE", Error: "minimal example has no live harness session"}, nil
}

func (b *miniBackend) SidecarGet(context.Context, string, daemon.SidecarGetRequest) (daemon.SidecarGetResponse, error) {
	return daemon.SidecarGetResponse{Supported: false, ErrorCode: "SIDECAR_UNAVAILABLE", Error: "minimal example has no live harness session"}, nil
}

func (b *miniBackend) SidecarReset(context.Context, string, daemon.SidecarResetRequest) (daemon.SidecarResetResponse, error) {
	return daemon.SidecarResetResponse{ErrorCode: "SIDECAR_UNAVAILABLE", Error: "minimal example has no live harness session"}, nil
}
