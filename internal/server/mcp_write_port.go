package server

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	sofasession "github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/session"
)

// sensitiveVarWriteError marks a write that would expose a variable the caller may not read. The MCP
// port turns it into a top-level JSON-RPC `-32024 Forbidden`; the REST handlers never construct it.
type sensitiveVarWriteError struct {
	Name string
}

func (e *sensitiveVarWriteError) Error() string {
	return fmt.Sprintf("sensitive variable %q cannot be written over MCP", e.Name)
}

// sensitiveVarScopeError marks a cross-scope shadowing attempt: the variable is already sensitive in
// one scope, so writing it in another scope with `sensitive = false` would silently downgrade it.
type sensitiveVarScopeError struct {
	Name           string
	SensitiveScope string
	TargetScope    string
}

func (e *sensitiveVarScopeError) Error() string {
	return fmt.Sprintf(
		"variable %q is sensitive in scope %q and cannot be written in scope %q over MCP",
		e.Name, e.SensitiveScope, e.TargetScope)
}

// callerSourceFromIdentity converts the handshake-derived identity into the trusted provenance that
// board messages, decision answers and derived Runs record. An empty kind can only originate from a
// direct Service call, so it is treated as MCP rather than silently downgrading to a human.
func callerSourceFromIdentity(identity mcpserver.CallerIdentity) session.CallerSource {
	kind := identity.Kind
	if kind == "" {
		kind = session.CallerKindMCP
	}
	return session.CallerSource{Kind: kind, ClientName: identity.ClientName}.Normalize()
}

// mcpBackendError maps a backend failure onto the MCP surface. Ordinary failures are returned as-is so
// the SDK renders them as a business `IsError` tool result; only protocol-level refusals become
// `*jsonrpc.Error`.
func mcpBackendError(err error) error {
	if err == nil {
		return nil
	}
	var protocolErr *mcpserver.ProtocolError
	if errors.As(err, &protocolErr) {
		return protocolErr
	}
	if errors.Is(err, run.ErrSystemPaused) {
		return mcpserver.NewSystemPausedError(systemPausedReason(err))
	}
	return err
}

// newSystemPausedErrorFromMessage preserves a backend's full refusal message while keeping the
// structured MCP SYSTEM_PAUSED error shape.
func newSystemPausedErrorFromMessage(message string) *mcpserver.ProtocolError {
	protocolErr := mcpserver.NewSystemPausedError("")
	if msg := strings.TrimSpace(message); msg != "" {
		protocolErr.Message = msg
		protocolErr.Data["error"] = msg
	}
	return protocolErr
}

// systemPausedReason extracts the configured pause reason from a typed admission error.
func systemPausedReason(err error) string {
	var admission *systemPausedAdmissionError
	if errors.As(err, &admission) && admission != nil && admission.Resp != nil {
		return admission.Resp.Reason
	}
	return ""
}

// mcpWriteError maps a shared-orchestration `*apiError` onto the MCP surface. The typed `Cause` is
// what distinguishes a protocol-level refusal (sensitive variable, tripped fuse) from a business
// failure that must stay a readable tool error.
func mcpWriteError(apiErr *apiError) error {
	if apiErr == nil {
		return nil
	}
	if apiErr.Cause != nil {
		var quotaErr *MCPQuotaExceededError
		if errors.As(apiErr.Cause, &quotaErr) {
			return mcpserver.NewFuseError(quotaErr.Limit, quotaErr.Max, quotaErr.Current)
		}
		var scopeErr *sensitiveVarScopeError
		if errors.As(apiErr.Cause, &scopeErr) {
			return mcpserver.NewForbiddenScopeError(scopeErr.Name, scopeErr.SensitiveScope, scopeErr.TargetScope)
		}
		if errors.Is(apiErr.Cause, run.ErrSystemPaused) {
			return mcpserver.NewSystemPausedError(systemPausedReason(apiErr.Cause))
		}
		var sensitiveErr *sensitiveVarWriteError
		if errors.As(apiErr.Cause, &sensitiveErr) {
			return mcpserver.NewForbiddenError("variable", sensitiveErr.Name)
		}
	}
	return fmt.Errorf("%s", payloadMessage(apiErr.Payload))
}

// payloadMessage renders an `*apiError` payload as a single line suitable for a tool error text.
func payloadMessage(payload any) string {
	switch v := payload.(type) {
	case nil:
		return "request failed"
	case string:
		return v
	case map[string]any:
		if msg, ok := v["error"].(string); ok && msg != "" {
			if missing, ok := v["missing_keys"].([]string); ok && len(missing) > 0 {
				return fmt.Sprintf("%s: %s", msg, strings.Join(missing, ", "))
			}
			return msg
		}
	}
	return fmt.Sprintf("%v", payload)
}

// --------------------------------------------------------------------------- sofa_mint_plan_upload

// MCPMintPlanUpload mints a single-use `.sofaplan` upload ticket. The ticket fuses are checked before
// minting so a client cannot pile up tickets against the active-run fuse.
func (s *Server) MCPMintPlanUpload(ctx context.Context, q mcpserver.MintUploadQuery) (*mcpserver.MintUploadResult, error) {
	caller := callerSourceFromIdentity(q.Caller)
	if err := s.CheckMCPRunQuota(ctx, 1); err != nil {
		var quotaErr *MCPQuotaExceededError
		if errors.As(err, &quotaErr) {
			return nil, mcpserver.NewFuseError(quotaErr.Limit, quotaErr.Max, quotaErr.Current)
		}
		return nil, err
	}
	ticket, claims, expiresAt, err := s.MintPlanUploadTicket(config.NormalizeNamespace(q.Namespace), caller.ClientName)
	if err != nil {
		return nil, err
	}
	return &mcpserver.MintUploadResult{
		UploadURL: s.planUploadTicketURL(ticket),
		RunID:     claims.RunID,
		ExpiresAt: expiresAt,
	}, nil
}

// planUploadTicketURL builds the absolute ticket redemption URL. A relative path is returned when the
// server has no bound or configured public address yet, which keeps an in-process test usable.
func (s *Server) planUploadTicketURL(ticket string) string {
	path := "/api/v1/runs/upload-tickets/" + url.PathEscape(ticket)
	addr := strings.TrimRight(strings.TrimSpace(s.PublicAddr()), "/")
	if addr == "" {
		return path
	}
	return addr + path
}

// --------------------------------------------------------------------------- sofa_fork_run

// MCPForkRun forks a Run from the MCP surface. The namespace is always inherited and no override is
// persisted, so an external client can never mutate the namespace/global tiers as a side effect of a
// fork.
func (s *Server) MCPForkRun(ctx context.Context, q mcpserver.ForkRunQuery) (*mcpserver.ForkRunResult, error) {
	runID := strings.TrimSpace(q.RunID)
	if runID == "" {
		return nil, invalidParamsError("run_id is required")
	}
	pausedResp, paused, err := s.rejectIfSystemPaused(ctx)
	if err != nil {
		return nil, mcpBackendError(err)
	}
	if paused {
		return nil, mcpserver.NewSystemPausedError(pausedResp.Reason)
	}
	if s.cfg.ForkRun == nil {
		return nil, errors.New("fork orchestration unavailable")
	}
	if s.cfg.Backend == nil || s.cfg.BlobStore == nil {
		return nil, errors.New("server backend or blob store unavailable")
	}
	state, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil {
		return nil, mcpBackendError(err)
	}
	outcome, apiErr := s.cfg.ForkRun(ctx, ForkRunInput{
		RunID:            runID,
		Body:             ForkRunRequest{Vars: q.Vars},
		Caller:           callerSourceFromIdentity(q.Caller),
		NextLineageDepth: state.MCPLineageDepth + 1,
		LockNamespace:    true,
		SkipPersist:      true,
	})
	if apiErr != nil {
		return nil, mcpWriteError(apiErr)
	}
	return &mcpserver.ForkRunResult{
		RunID:      outcome.RunID,
		Namespace:  outcome.Namespace,
		Status:     outcome.Status,
		PlanSHA256: outcome.PlanSHA256,
	}, nil
}

// --------------------------------------------------------------------------- run lifecycle

// MCPPauseRun requests a cooperative pause, optionally bounded by a grace period, or an immediate pause.
func (s *Server) MCPPauseRun(ctx context.Context, q mcpserver.RunLifecycleQuery) (*mcpserver.RunLifecycleResult, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	resp, err := s.cfg.Backend.PauseRun(ctx, runID, &run.PauseRunReq{
		GraceSeconds: q.GraceSeconds,
		Immediate:    q.Immediate,
	})
	if err != nil {
		return nil, mcpBackendError(err)
	}
	if resp != nil && resp.ErrorMessage != "" {
		return nil, errors.New(resp.ErrorMessage)
	}
	result := &mcpserver.RunLifecycleResult{RunID: runID}
	if resp != nil {
		result.Status = resp.Status
	}
	return result, nil
}

// MCPResumeRun resumes a manually paused Run.
func (s *Server) MCPResumeRun(ctx context.Context, q mcpserver.RunLifecycleQuery) (*mcpserver.RunLifecycleResult, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	pausedResp, paused, err := s.rejectIfSystemPaused(ctx)
	if err != nil {
		return nil, mcpBackendError(err)
	}
	if paused {
		return nil, mcpserver.NewSystemPausedError(pausedResp.Reason)
	}
	resp, err := s.cfg.Backend.ResumeRun(ctx, runID)
	if err != nil {
		return nil, mcpBackendError(err)
	}
	if resp != nil && resp.ErrorCode == run.ErrCodeSystemPaused {
		return nil, newSystemPausedErrorFromMessage(resp.ErrorMessage)
	}
	result := &mcpserver.RunLifecycleResult{RunID: runID}
	if resp != nil {
		result.Status = resp.Status
		result.Queued = resp.Queued
	}
	return result, nil
}

// MCPSystemPauseStatus reports the durable global pause lock and run counts.
func (s *Server) MCPSystemPauseStatus(ctx context.Context) (*run.SystemPauseResp, error) {
	if s.cfg.Backend == nil {
		return nil, errors.New("server backend unavailable")
	}
	resp, err := s.cfg.Backend.GetSystemPauseStatus(ctx)
	if err != nil {
		return nil, mcpBackendError(err)
	}
	return resp, nil
}

// MCPSystemPause globally pauses the control plane, preserving manually paused and failed runs.
func (s *Server) MCPSystemPause(ctx context.Context, q mcpserver.SystemPauseQuery) (*run.SystemPauseResp, error) {
	if s.cfg.Backend == nil {
		return nil, errors.New("server backend unavailable")
	}
	resp, err := s.cfg.Backend.SystemPause(ctx, &run.SystemPauseReq{
		Reason:       strings.TrimSpace(q.Reason),
		GraceSeconds: q.GraceSeconds,
		Immediate:    q.Immediate,
	})
	if err != nil {
		return nil, mcpBackendError(err)
	}
	if resp != nil && resp.ErrorCode != "" {
		return nil, errors.New(resp.ErrorMessage)
	}
	s.publishSystemPauseChanged(resp)
	return resp, nil
}

// MCPSystemResume clears the durable global pause lock and resumes only globally paused runs.
func (s *Server) MCPSystemResume(ctx context.Context) (*run.SystemPauseResp, error) {
	if s.cfg.Backend == nil {
		return nil, errors.New("server backend unavailable")
	}
	resp, err := s.cfg.Backend.SystemResume(ctx, &run.SystemResumeReq{})
	if err != nil {
		return nil, mcpBackendError(err)
	}
	var generation uint64
	if resp != nil {
		generation = resp.Generation
	}
	s.reconcileRegistryEmergencyStop(ctx, false, "", generation, resp)
	s.publishSystemPauseChanged(resp)
	return resp, nil
}

// MCPSystemEmergencyStop commits the durable global E-Stop lock and fans out the harness-first
// hard kill to every registered worker.
func (s *Server) MCPSystemEmergencyStop(ctx context.Context, q mcpserver.SystemEmergencyStopQuery) (*run.SystemPauseResp, error) {
	if s.cfg.Backend == nil {
		return nil, errors.New("server backend unavailable")
	}
	reason := strings.TrimSpace(q.Reason)
	resp, err := s.cfg.Backend.SystemEmergencyStop(ctx, &run.SystemEmergencyStopReq{Reason: reason})
	if err != nil {
		return nil, mcpBackendError(err)
	}
	if resp != nil && resp.ErrorCode != "" {
		return nil, errors.New(resp.ErrorMessage)
	}
	if resp == nil {
		resp = &run.SystemPauseResp{}
	}
	s.reconcileRegistryEmergencyStop(ctx, true, reason, resp.Generation, resp)
	s.fanOutEmergencyStop(ctx, reason, resp.Generation, resp)
	s.publishSystemPauseChanged(resp)
	return resp, nil
}

// MCPDeleteRun deletes a Run and releases its resources.
func (s *Server) MCPDeleteRun(ctx context.Context, q mcpserver.RunLifecycleQuery) (*mcpserver.RunLifecycleResult, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	resp, err := s.cfg.Backend.DeleteRun(ctx, runID, q.NoWait)
	if err != nil {
		return nil, mcpBackendError(err)
	}
	result := &mcpserver.RunLifecycleResult{RunID: runID, Status: run.RunStatusDeleted}
	if resp != nil && resp.Status != "" {
		result.Status = resp.Status
	}
	return result, nil
}

// MCPRerunNode re-executes one node in a new epoch.
func (s *Server) MCPRerunNode(ctx context.Context, q mcpserver.RerunNodeQuery) (*mcpserver.RerunNodeResult, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	nodeAddr := strings.TrimSpace(q.NodeAddr)
	if nodeAddr == "" {
		return nil, invalidParamsError("node_addr is required")
	}
	pausedResp, paused, err := s.rejectIfSystemPaused(ctx)
	if err != nil {
		return nil, mcpBackendError(err)
	}
	if paused {
		return nil, mcpserver.NewSystemPausedError(pausedResp.Reason)
	}
	resp, err := s.cfg.Backend.RerunNode(ctx, runID, &run.RerunNodeReq{
		NodeAddr: nodeAddr,
		Reason:   "requested over MCP",
	})
	if err != nil {
		return nil, mcpBackendError(err)
	}
	if resp != nil && resp.ErrorCode == run.ErrCodeSystemPaused {
		return nil, newSystemPausedErrorFromMessage(resp.ErrorMessage)
	}
	if resp != nil && !resp.Accepted {
		msg := resp.ErrorMessage
		if msg == "" {
			msg = fmt.Sprintf("node %q cannot be rerun in status %s", nodeAddr, resp.RunStatus)
		}
		return nil, errors.New(msg)
	}
	result := &mcpserver.RerunNodeResult{RunID: runID, NodeAddr: nodeAddr, Status: "accepted"}
	if resp != nil {
		result.Status = string(resp.RunStatus)
	}
	return result, nil
}

// --------------------------------------------------------------------------- sofa_diverge_node

// MCPResumeFailedNode resumes a FAILED worker node from its latest persisted checkpoint.
func (s *Server) MCPResumeFailedNode(ctx context.Context, q mcpserver.ResumeFailedNodeQuery) (*mcpserver.ResumeFailedNodeResult, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	nodeAddr := strings.TrimSpace(q.NodeAddr)
	if nodeAddr == "" {
		return nil, invalidParamsError("node_addr is required")
	}
	if q.ExtraQCRounds < 0 {
		return nil, invalidParamsError("extra_qc_rounds must be >= 0")
	}
	resp, err := s.resumeFailedNodeAndRecordBoard(ctx, runID, &run.ResumeFailedNodeReq{
		NodeAddr:      nodeAddr,
		ResetQCRounds: q.ResetQCRounds,
		ExtraQCRounds: q.ExtraQCRounds,
		Message:       q.Message,
	}, callerSourceFromIdentity(q.Caller))
	if err != nil {
		return nil, mcpBackendError(err)
	}
	result := &mcpserver.ResumeFailedNodeResult{
		Resumed:  true,
		RunID:    runID,
		NodeAddr: nodeAddr,
		Status:   string(run.StatusQueuedSlot),
	}
	if resp != nil {
		if resp.RunID != "" {
			result.RunID = resp.RunID
		}
		if resp.NodeAddr != "" {
			result.NodeAddr = resp.NodeAddr
		}
		if resp.Status != "" {
			result.Status = string(resp.Status)
		}
		result.Generation = resp.Generation
		result.QCRoundBudget = resp.QCRoundBudget
		result.CheckpointRef = resp.CheckpointRef
		result.GuidanceID = resp.GuidanceID
	}
	return result, nil
}

// MCPForceSucceedNode force-accepts a FAILED worker node's latest valid checkpoint as SUCCEEDED.
func (s *Server) MCPForceSucceedNode(ctx context.Context, q mcpserver.ForceSucceedNodeQuery) (*mcpserver.ForceSucceedNodeResult, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	nodeAddr := strings.TrimSpace(q.NodeAddr)
	if nodeAddr == "" {
		return nil, invalidParamsError("node_addr is required")
	}
	reason := strings.TrimSpace(q.Reason)
	if reason == "" {
		return nil, invalidParamsError("reason is required")
	}
	resp, err := s.cfg.Backend.ForceSucceedNode(ctx, runID, &run.ForceSucceedNodeReq{
		NodeAddr:                  nodeAddr,
		Reason:                    reason,
		AllowUnverifiedGatekeeper: q.AllowUnverifiedGatekeeper,
		ExpectedCheckpointSHA:     strings.TrimSpace(q.ExpectedCheckpointSHA),
		Source:                    callerSourceFromIdentity(q.Caller),
	})
	if err != nil {
		return nil, mcpForceSucceedError(err)
	}
	if resp != nil && resp.ErrorCode != "" {
		return nil, mcpForceSucceedError(run.DecodeForceSucceedNodeError(resp, nil))
	}
	result := &mcpserver.ForceSucceedNodeResult{
		Succeeded:     true,
		ForceAccepted: true,
		RunID:         runID,
		NodeAddr:      nodeAddr,
		Status:        string(run.StatusSucceeded),
	}
	if resp != nil {
		result.Succeeded = resp.Succeeded
		result.Pending = resp.Pending
		result.ForceAccepted = resp.ForceAccepted
		result.AlreadySucceeded = resp.AlreadySucceeded
		if resp.RunID != "" {
			result.RunID = resp.RunID
		}
		if resp.NodeAddr != "" {
			result.NodeAddr = resp.NodeAddr
		}
		if resp.Status != "" {
			result.Status = string(resp.Status)
		}
		result.WorkBranch = resp.WorkBranch
		result.CommitSHA = resp.CommitSHA
		result.AwakenedDownstream = resp.AwakenedDownstream
		result.RunStatus = string(resp.RunStatus)
		result.CheckpointSeq = resp.CheckpointSeq
		result.CheckpointSHA = resp.CheckpointSHA
		result.GatekeeperVerified = resp.GatekeeperVerified
	}
	return result, nil
}

func mcpForceSucceedError(err error) error {
	if errors.Is(err, run.ErrSystemPaused) {
		return newSystemPausedErrorFromMessage(err.Error())
	}
	return mcpBackendError(err)
}

// MCPDivergeNode branches one node into a self-contained clone, enforcing the lineage fuse before any
// expensive overlay work happens.
func (s *Server) MCPDivergeNode(ctx context.Context, q mcpserver.DivergeNodeQuery) (*mcpserver.DivergeNodeResult, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	nodeAddr := strings.TrimSpace(q.NodeAddr)
	if nodeAddr == "" {
		return nil, invalidParamsError("node_addr is required")
	}
	pausedResp, paused, err := s.rejectIfSystemPaused(ctx)
	if err != nil {
		return nil, mcpBackendError(err)
	}
	if paused {
		return nil, mcpserver.NewSystemPausedError(pausedResp.Reason)
	}
	if s.cfg.DivergeNode == nil {
		return nil, errors.New("diverge orchestration unavailable")
	}
	if s.cfg.Backend == nil {
		return nil, errors.New("server backend unavailable")
	}
	state, err := s.cfg.Backend.GetRunState(ctx, runID)
	if err != nil {
		return nil, mcpBackendError(err)
	}
	resp, apiErr := s.cfg.DivergeNode(ctx, DivergeInput{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Body: run.DivergeRunRequest{
			BaseMode:     q.BaseMode,
			OverrideMode: q.OverrideMode,
			InlineHCL:    q.HCLOverride,
		},
		Caller:           callerSourceFromIdentity(q.Caller),
		NextLineageDepth: state.MCPLineageDepth + 1,
	})
	if apiErr != nil {
		return nil, mcpWriteError(apiErr)
	}
	return &mcpserver.DivergeNodeResult{
		RunID:            resp.RunID,
		ParentRunID:      resp.ParentRunID,
		DivergedFromNode: resp.DivergedFromNode,
		BaseMode:         resp.BaseMode,
		Namespace:        resp.Namespace,
		Status:           resp.Status,
	}, nil
}

// --------------------------------------------------------------------------- sofa_post_board_message

// MCPPostBoardMessage posts human-visible guidance onto a node board. A node that owes an answer is
// refused: a message must never be used as a proxy for answering the card that gates it.
func (s *Server) MCPPostBoardMessage(ctx context.Context, q mcpserver.BoardMessageQuery) (*mcpserver.BoardMessageResult, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	nodeAddr := strings.TrimSpace(q.NodeAddr)
	if nodeAddr == "" {
		return nil, invalidParamsError("node_addr is required")
	}
	message := strings.TrimSpace(q.Message)
	if message == "" {
		return nil, invalidParamsError("message is required")
	}
	target, err := sofasession.NormalizeInterjectionTarget(q.Target)
	if err != nil {
		return nil, invalidParamsError(err.Error())
	}

	runState, err := s.getRunStateWithRetryOnMiss(ctx, runID, func(st *run.GetRunStateResp) bool {
		return findNodeSummary(st, nodeAddr) != nil
	})
	if err != nil {
		return nil, mcpBackendError(err)
	}
	summary := findNodeSummary(runState, nodeAddr)
	if summary == nil {
		return nil, fmt.Errorf("node %q not found in run %q", nodeAddr, runID)
	}
	canonical := summary.CanonicalAddress
	if canonical == "" {
		canonical = nodeAddr
	}

	if card, ok := s.pendingRunOwnedTrap(ctx, runID, canonical); ok {
		return nil, boardBlockedByDecision(nodeAddr, string(card.Kind), card.CardID)
	}
	if card, ok := s.pendingNodeDecision(ctx, runID, canonical); ok {
		return nil, boardBlockedByDecision(nodeAddr, string(card.Kind), card.CardID)
	}

	resp, err := s.cfg.Backend.EnqueueInterjection(ctx, runID, canonical, &run.EnqueueInterjectionReq{
		Message:             message,
		Target:              target,
		WaitForConfirmation: q.WaitForConfirmation,
		RunPaused:           runState.ManualPaused,
		Source:              callerSourceFromIdentity(q.Caller),
	})
	if err != nil {
		return nil, mcpBackendError(err)
	}
	result := &mcpserver.BoardMessageResult{}
	if resp != nil {
		result.ID = resp.ID
		result.Target = resp.Target
		result.Status = string(resp.Status)
		result.Epoch = resp.Epoch
		result.AutoResumed = resp.AutoResumed
	}
	return result, nil
}

// boardBlockedByDecision renders the refusal that points the client at the answering tool instead of
// letting it post guidance onto a gated node.
func boardBlockedByDecision(nodeAddr, kind, cardID string) error {
	return fmt.Errorf(
		"node %s has a pending %s decision %s that must be answered with %s before posting a board message",
		nodeAddr, kind, cardID, mcpserver.ToolRespondDecision)
}

// pendingNodeDecision reports whether a NodeActor still owns a live pending decision card for the
// node, ignoring already-persisted ghost PENDING cards whose owning node left WAITING_HUMAN.
func (s *Server) pendingNodeDecision(ctx context.Context, runID, nodeAddr string) (run.DecisionCard, bool) {
	st, err := s.cfg.Backend.GetNodeState(ctx, runID, nodeAddr)
	if err != nil || st == nil {
		return run.DecisionCard{}, false
	}
	var runState *run.GetRunStateResp
	if s.cfg.Backend != nil {
		if rs, rErr := s.cfg.Backend.GetRunState(ctx, runID); rErr == nil {
			runState = rs
		}
	}
	for _, card := range st.DecisionCards {
		if card.Status != run.DecisionStatusPending {
			continue
		}
		if decisionCardIsGhostPendingWithNodeStatus(runState, card, st.Status) {
			continue
		}
		return card, true
	}
	return run.DecisionCard{}, false
}

// --------------------------------------------------------------------------- sofa_respond_decision

// MCPRespondDecision routes one answer to the Actor that owns the card, resolving the owning node from
// the card when the client does not know it.
func (s *Server) MCPRespondDecision(ctx context.Context, q mcpserver.RespondDecisionQuery) (*mcpserver.DecisionResolutionView, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	cardID := strings.TrimSpace(q.CardID)
	if cardID == "" {
		return nil, invalidParamsError("card_id is required")
	}

	nodeAddr := strings.TrimSpace(q.NodeAddr)
	if nodeAddr == "" {
		card, found, lookupErr := s.lookupDecisionCard(ctx, cardID, runID, "")
		if lookupErr != nil {
			return nil, mcpBackendError(lookupErr)
		}
		if !found || card == nil {
			return nil, fmt.Errorf("decision card %q not found in run %q", cardID, runID)
		}
		nodeAddr = strings.TrimSpace(card.NodeAddr)
		if nodeAddr == "" {
			return nil, fmt.Errorf("decision card %q has no owning node", cardID)
		}
	}

	resolution, err := s.RespondDecision(ctx, RespondDecisionRequest{
		RunID:              runID,
		NodeAddr:           nodeAddr,
		CardID:             cardID,
		SelectedOption:     q.SelectedOption,
		AnswerText:         q.AnswerText,
		Answers:            q.Answers,
		GrantWritablePaths: q.GrantWritablePaths,
		Source:             callerSourceFromIdentity(q.Caller),
	})
	if err != nil {
		return nil, mcpBackendError(err)
	}
	return &mcpserver.DecisionResolutionView{
		RunID:    resolution.RunID,
		NodeAddr: resolution.NodeAddr,
		Target:   string(resolution.Target),
		Payload:  resolution.Payload,
	}, nil
}

// MCPGrantNodeWritablePaths persists a temporary writable_paths grant for one node through the same
// orchestration the REST endpoint uses, including cooperative refresh pause/resume on RUNNING nodes.
func (s *Server) MCPGrantNodeWritablePaths(ctx context.Context, q mcpserver.GrantNodeWritablePathsQuery) (*mcpserver.GrantNodeWritablePathsResult, error) {
	runID, err := mcpRunID(q.RunID)
	if err != nil {
		return nil, err
	}
	nodeAddr := strings.TrimSpace(q.NodeAddr)
	if nodeAddr == "" {
		return nil, invalidParamsError("node_addr is required")
	}
	resp, apiErr := s.grantNodeWritablePaths(
		ctx, runID, nodeAddr, q.Paths, q.Reason, string(callerSourceFromIdentity(q.Caller).Kind),
	)
	if apiErr != nil {
		return nil, mcpWriteError(apiErr)
	}
	return &mcpserver.GrantNodeWritablePathsResult{
		InitialWritablePaths:   resp.InitialWritablePaths,
		GrantedWritablePaths:   resp.GrantedWritablePaths,
		EffectiveWritablePaths: resp.EffectiveWritablePaths,
	}, nil
}

// --------------------------------------------------------------------------- variable writes

// MCPUpsertVars writes variables at the global or namespace tier. Both tiers are read first so a
// caller can never shadow a sensitive variable in one scope with a plaintext override in the other.
func (s *Server) MCPUpsertVars(ctx context.Context, q mcpserver.UpsertVarsQuery) (*mcpserver.VarsWriteResult, error) {
	scope, namespace, err := mcpVarsScope(q.Scope, q.Namespace)
	if err != nil {
		return nil, err
	}
	if len(q.Entries) == 0 {
		return nil, invalidParamsError("entries must not be empty")
	}
	sensitive, err := s.sensitiveVarScopes(ctx, namespace)
	if err != nil {
		return nil, err
	}
	entries := make([]config.VarInput, 0, len(q.Entries))
	for _, entry := range q.Entries {
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			return nil, invalidParamsError("variable name is required")
		}
		if entry.Sensitive {
			return nil, mcpserver.NewForbiddenError("variable", name)
		}
		if existing, ok := sensitive[name]; ok {
			return nil, mcpserver.NewForbiddenScopeError(name, string(existing), string(scope))
		}
		entries = append(entries, config.VarInput{Name: name, Value: entry.Value})
	}

	req := &config.UpsertVarsReq{Scope: scope, Entries: entries}
	if scope == config.ScopeNamespace {
		req.Namespace = namespace
	}
	if _, err := s.cfg.Backend.UpsertVars(ctx, req); err != nil {
		return nil, mcpBackendError(err)
	}
	return &mcpserver.VarsWriteResult{
		Scope:     string(scope),
		Namespace: namespace,
		Names:     variableNames(entries),
	}, nil
}

// MCPDeleteVar removes one variable. Deleting a sensitive variable is refused for the same reason
// writing it is: removal followed by a plaintext re-create would downgrade it to public.
func (s *Server) MCPDeleteVar(ctx context.Context, q mcpserver.DeleteVarQuery) (*mcpserver.VarsWriteResult, error) {
	scope, namespace, err := mcpVarsScope(q.Scope, q.Namespace)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(q.Name)
	if name == "" {
		return nil, invalidParamsError("name is required")
	}
	sensitive, err := s.sensitiveVarScopes(ctx, namespace)
	if err != nil {
		return nil, err
	}
	if existing, ok := sensitive[name]; ok {
		return nil, mcpserver.NewForbiddenScopeError(name, string(existing), string(scope))
	}

	req := &config.DeleteVarReq{Scope: scope, Name: name}
	if scope == config.ScopeNamespace {
		req.Namespace = namespace
	}
	if _, err := s.cfg.Backend.DeleteVar(ctx, req); err != nil {
		return nil, mcpBackendError(err)
	}
	return &mcpserver.VarsWriteResult{
		Scope:     string(scope),
		Namespace: namespace,
		Names:     []string{name},
	}, nil
}

// sensitiveVarScopes returns every variable that is marked sensitive in the global tier or the target
// namespace, mapped to the scope that declares it. The target namespace tier is always read, even for
// a global write, because that is the cross-scope hijack the fence exists to stop.
func (s *Server) sensitiveVarScopes(ctx context.Context, namespace string) (map[string]config.Scope, error) {
	if s.cfg.Backend == nil {
		return nil, errors.New("server backend unavailable")
	}
	scopes := []struct {
		scope     config.Scope
		namespace string
	}{{scope: config.ScopeGlobal}}
	if namespace != "" {
		scopes = append(scopes, struct {
			scope     config.Scope
			namespace string
		}{scope: config.ScopeNamespace, namespace: namespace})
	}
	sensitive := make(map[string]config.Scope)
	for _, entry := range scopes {
		resp, err := s.cfg.Backend.ListVars(ctx, &config.ListVarsReq{
			Scope:     entry.scope,
			Namespace: entry.namespace,
		})
		if err != nil {
			return nil, mcpBackendError(err)
		}
		if resp == nil {
			continue
		}
		for _, v := range resp.Vars {
			if !v.Sensitive {
				continue
			}
			// The global tier wins a tie so the reported sensitive scope is the most specific
			// authoritative one; a namespace cannot loosen a global secret.
			if _, seen := sensitive[v.Name]; !seen || entry.scope == config.ScopeGlobal {
				sensitive[v.Name] = entry.scope
			}
		}
	}
	return sensitive, nil
}

// mcpVarsScope restricts the MCP variable surface to the two persistent tiers.
func mcpVarsScope(rawScope, rawNamespace string) (config.Scope, string, error) {
	switch config.Scope(strings.ToLower(strings.TrimSpace(rawScope))) {
	case config.ScopeGlobal:
		return config.ScopeGlobal, "", nil
	case config.ScopeNamespace:
		namespace := strings.TrimSpace(rawNamespace)
		if namespace == "" {
			return "", "", invalidParamsError("namespace is required when scope is namespace")
		}
		return config.ScopeNamespace, config.NormalizeNamespace(namespace), nil
	case config.ScopeRun:
		return "", "", invalidParamsError("scope run is not writable over MCP")
	default:
		return "", "", invalidParamsError(fmt.Sprintf(
			"invalid scope %q: expected %q or %q", rawScope, config.ScopeGlobal, config.ScopeNamespace))
	}
}

func variableNames(entries []config.VarInput) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	sort.Strings(names)
	return names
}

// --------------------------------------------------------------------------- shared helpers

// mcpRunID validates the mandatory run identifier of every run-scoped write tool.
func mcpRunID(raw string) (string, error) {
	runID := strings.TrimSpace(raw)
	if runID == "" {
		return "", invalidParamsError("run_id is required")
	}
	return runID, nil
}

// invalidParamsError builds the protocol-level InvalidParams error that the SDK forwards to the client
// as a real JSON-RPC `error` object.
func invalidParamsError(message string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: message}
}

// MCPUpdateWorkerTaints mutates one worker's taint set through the same orchestration the REST
// PUT/PATCH handlers use, so validation and the drained projection stay identical across surfaces.
func (s *Server) MCPUpdateWorkerTaints(ctx context.Context, q mcpserver.UpdateWorkerTaintsQuery) (*mcpserver.WorkerTaintsResult, error) {
	processID := strings.TrimSpace(q.ProcessID)
	if processID == "" {
		return nil, invalidParamsError("process_id is required")
	}
	mode := strings.ToLower(strings.TrimSpace(q.Mode))
	if mode == "" {
		mode = string(registry.TaintUpdateModeSet)
	}
	req := &registry.UpdateTaintsReq{ProcessID: processID}
	switch mode {
	case string(registry.TaintUpdateModeSet):
		req.Mode = registry.TaintUpdateModeSet
		req.Taints = q.Taints
	case string(registry.TaintUpdateModeAdd):
		if len(q.Taints) == 0 {
			return nil, invalidParamsError("taints must not be empty when mode is add")
		}
		req.Mode = registry.TaintUpdateModeAdd
		req.Add = q.Taints
	case string(registry.TaintUpdateModeRemove):
		if len(q.Taints) == 0 {
			return nil, invalidParamsError("taints must not be empty when mode is remove")
		}
		req.Mode = registry.TaintUpdateModeRemove
		req.Remove = q.Taints
	default:
		return nil, invalidParamsError(fmt.Sprintf("invalid mode %q: must be set, add or remove", q.Mode))
	}

	resp, apiErr := s.updateWorkerTaints(ctx, req)
	if apiErr != nil {
		return nil, mcpWriteError(apiErr)
	}
	return &mcpserver.WorkerTaintsResult{
		ProcessID:      resp.ProcessID,
		Status:         resp.Status,
		Taints:         resp.Taints,
		PreviousTaints: resp.PreviousTaints,
		ActiveSlots:    resp.ActiveSlots,
		MaxConcurrency: resp.MaxConcurrency,
		Drained:        resp.Drained,
	}, nil
}
