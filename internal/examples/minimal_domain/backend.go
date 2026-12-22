package minimaldomain

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

// miniBackend is the nib/server Backend SPI over the in-process RunActor/NodeActor pair. A
// distributed deployment swaps it for server.NewDaprBackend; the REST shell above is identical.
type miniBackend struct {
	runActor  *run.RunActor
	nodeActor *nodeActor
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

func (b *miniBackend) GetSystemPauseStatus(ctx context.Context) (*run.SystemPauseResp, error) {
	st, err := b.GetRunState(ctx, "")
	if err != nil {
		return &run.SystemPauseResp{}, nil //nolint:nilerr // the example run may not exist yet
	}
	resp := &run.SystemPauseResp{}
	if st != nil && st.ManualPaused {
		if st.PauseSource == run.PauseSourceGlobal || st.PauseSource == run.PauseSourceEstop {
			resp.Paused = true
			resp.GlobalPausedCount = 1
			resp.EStop = st.PauseSource == run.PauseSourceEstop
			resp.PauseSource = st.PauseSource
		} else {
			resp.ManualPausedCount = 1
		}
	}
	return resp, nil
}

func (b *miniBackend) SystemPause(ctx context.Context, req *run.SystemPauseReq) (*run.SystemPauseResp, error) {
	if req == nil {
		req = &run.SystemPauseReq{}
	}
	pauseReq := &run.PauseRunReq{
		GraceSeconds: req.GraceSeconds,
		Immediate:    req.Immediate,
		PauseSource:  run.PauseSourceGlobal,
	}
	paused, err := b.runActor.PauseRun(ctx, pauseReq)
	if err != nil {
		return nil, err
	}
	resp := &run.SystemPauseResp{Paused: true, Reason: req.Reason}
	if paused != nil && paused.Skipped {
		resp.GlobalPausedCount = 0
		resp.ManualPausedCount = 1
		return resp, nil
	}
	resp.GlobalPausedCount = 1
	if paused != nil {
		resp.AffectedRunIDs = []string{paused.RunID}
	}
	return resp, nil
}

func (b *miniBackend) SystemEmergencyStop(ctx context.Context, req *run.SystemEmergencyStopReq) (*run.SystemPauseResp, error) {
	if req == nil {
		req = &run.SystemEmergencyStopReq{}
	}
	paused, err := b.runActor.PauseRun(ctx, &run.PauseRunReq{
		Reason:      req.Reason,
		Immediate:   true,
		PauseSource: run.PauseSourceEstop,
	})
	if err != nil {
		return nil, err
	}
	resp := &run.SystemPauseResp{
		Paused:      true,
		EStop:       true,
		PauseSource: run.PauseSourceEstop,
		Reason:      req.Reason,
		Immediate:   true,
	}
	if paused != nil && !paused.Skipped {
		resp.GlobalPausedCount = 1
		resp.AffectedRunIDs = []string{paused.RunID}
		return resp, nil
	}
	if st, _ := b.GetRunState(ctx, ""); st != nil && st.ManualPaused &&
		st.PauseSource != run.PauseSourceGlobal && st.PauseSource != run.PauseSourceEstop {
		resp.ManualPausedCount = 1
	}
	return resp, nil
}

func (b *miniBackend) SystemResume(ctx context.Context, _ *run.SystemResumeReq) (*run.SystemPauseResp, error) {
	resumed, err := b.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceGlobal})
	if err != nil {
		return nil, err
	}
	resp := &run.SystemPauseResp{}
	if resumed != nil && !resumed.Skipped && resumed.PauseSource == run.PauseSourceEstop {
		resp.PauseSource = run.PauseSourceEstop
	}
	if resumed != nil && !resumed.Skipped {
		resp.ResumedRunIDs = []string{resumed.RunID}
		resp.AffectedRunIDs = []string{resumed.RunID}
	}
	return resp, nil
}

func (b *miniBackend) DeleteRun(ctx context.Context, _ string, noWait bool) (*run.DeleteRunResp, error) {
	return b.runActor.DeleteRun(ctx, &run.DeleteRunReq{NoWait: noWait})
}

func (b *miniBackend) RerunNode(ctx context.Context, _ string, req *run.RerunNodeReq) (*run.RerunNodeResp, error) {
	return b.runActor.RerunNode(ctx, req)
}

func (b *miniBackend) ResumeFailedNode(ctx context.Context, _ string, req *run.ResumeFailedNodeReq) (*run.ResumeFailedNodeResp, error) {
	return b.runActor.ResumeFailedNode(ctx, req)
}

func (b *miniBackend) ForceSucceedNode(ctx context.Context, _ string, req *run.ForceSucceedNodeReq) (*run.ForceSucceedNodeResp, error) {
	return b.runActor.ForceSucceedNode(ctx, req)
}

func (b *miniBackend) ListDecisions(ctx context.Context, _ string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return b.runActor.ListDecisions(ctx, req)
}

func (b *miniBackend) ListNodeTrapDecisions(_ context.Context, runID, _ string) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{RunID: runID}, nil
}

func (b *miniBackend) GetNodeState(ctx context.Context, runID, nodeAddr string) (*run.GetNodeStateResp, error) {
	if runID != "" && runID != b.runActor.ID() {
		return nil, run.ErrRunNotFound
	}
	return b.nodeActor.GetState(ctx, &run.GetNodeStateReq{})
}

func (b *miniBackend) EnqueueInterjection(ctx context.Context, _ string, _ string, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	return b.nodeActor.EnqueueInterjection(ctx, req)
}

func (b *miniBackend) SubmitDecision(ctx context.Context, _ string, _ string, req *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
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

func (b *miniBackend) SidecarAsk(context.Context, string, runner.SidecarAskRequest) (runner.SidecarAskResponse, error) {
	return runner.SidecarAskResponse{ErrorCode: "SIDECAR_UNAVAILABLE", Error: "minimal example has no live harness session"}, nil
}

func (b *miniBackend) SidecarGet(context.Context, string, runner.SidecarGetRequest) (runner.SidecarGetResponse, error) {
	return runner.SidecarGetResponse{Supported: false, ErrorCode: "SIDECAR_UNAVAILABLE", Error: "minimal example has no live harness session"}, nil
}

func (b *miniBackend) SidecarReset(context.Context, string, runner.SidecarResetRequest) (runner.SidecarResetResponse, error) {
	return runner.SidecarResetResponse{ErrorCode: "SIDECAR_UNAVAILABLE", Error: "minimal example has no live harness session"}, nil
}
