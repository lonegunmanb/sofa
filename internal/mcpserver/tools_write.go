package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	sofasession "github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/nib/session"
)

// Tool names of the eleven control-plane write tools.
const (
	ToolMintPlanUpload         = "sofa_mint_plan_upload"
	ToolForkRun                = "sofa_fork_run"
	ToolPauseRun               = "sofa_pause_run"
	ToolResumeRun              = "sofa_resume_run"
	ToolSystemPause            = "sofa_system_pause"
	ToolSystemEmergencyStop    = "sofa_system_emergency_stop"
	ToolSystemResume           = "sofa_system_resume"
	ToolDeleteRun              = "sofa_delete_run"
	ToolRerunNode              = "sofa_rerun_node"
	ToolResumeFailedNode       = "sofa_resume_failed_node"
	ToolForceSucceedNode       = "sofa_force_succeed_node"
	ToolDivergeNode            = "sofa_diverge_node"
	ToolPostBoardMessage       = "sofa_post_board_message"
	ToolRespondDecision        = "sofa_respond_decision"
	ToolGrantNodeWritablePaths = "sofa_grant_node_writable_paths"
	ToolUpsertVars             = "sofa_upsert_vars"
	ToolDeleteVar              = "sofa_delete_var"
	ToolSystemPauseStatus      = "sofa_system_pause_status"
	ToolUpdateWorkerTaints     = "sofa_update_worker_taints"
)

// registerWriteTools installs the eleven control-plane write tools. Every handler delegates to the
// Service port, which internal/server implements on top of the same orchestration the REST handlers
// use, so the MCP surface can never drift away from the dashboard.
func registerWriteTools(server *mcp.Server, h *Handler) {
	registerRunWriteTools(server, h)
	registerNodeWriteTools(server, h)
	registerVarAndWorkerWriteTools(server, h)
}

func registerRunWriteTools(server *mcp.Server, h *Handler) {
	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolMintPlanUpload,
		Title: "Mint plan upload ticket",
		Description: "Mint a single-use, 5-minute HMAC ticket with a pre-allocated run id, then POST the " +
			"`.sofaplan` bytes to the returned upload_url. Subject to the opt-in MCP runaway fuses.",
		Annotations: openWorldAnnotations("Mint plan upload ticket"),
	}, h.mintPlanUploadTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolForkRun,
		Title: "Fork run",
		Description: "Fork a run with variable overrides. The namespace is inherited and no variable is " +
			"persisted. Overriding a sensitive variable is refused with JSON-RPC -32024.",
		Annotations: writeAnnotations("Fork run"),
	}, h.forkRunTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:        ToolPauseRun,
		Title:       "Pause run",
		Description: "Pause a run. Running sessions are asked to hand in their work (sofa_pause) before the run settles into PAUSED. Optional grace_seconds (positive) forces termination after the timeout; immediate=true terminates right away without waiting. The two options are mutually exclusive.",
		Annotations: idempotentAnnotations("Pause run"),
	}, h.pauseRunTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:        ToolResumeRun,
		Title:       "Resume run",
		Description: "Resume a paused run.",
		Annotations: idempotentAnnotations("Resume run"),
	}, h.resumeRunTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolSystemPause,
		Title: "Pause system",
		Description: "Globally pause the control plane: new runs are refused with SYSTEM_PAUSED and every " +
			"non-terminal, non-manually-paused run is parked with pause_source=global. Already manually " +
			"paused runs and FAILED/SUCCEEDED runs are left untouched. Optional grace_seconds or immediate " +
			"control how aggressively sessions are terminated; the two are mutually exclusive.",
		Annotations: idempotentAnnotations("Pause system"),
	}, h.systemPauseTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolSystemEmergencyStop,
		Title: "Emergency stop system",
		Description: "HIGH-RISK DESTRUCTIVE: immediately force-kill every worker workload and Agent Harness " +
			"process tree without checkpointing or cooperative sofa_pause, close LLM proxy sessions, and " +
			"latch a durable global E-Stop lock that blocks all scheduling until an explicit system resume. " +
			"Manually paused and terminal runs are untouched; unreachable workers self-clean on reconnect.",
		Annotations: destructiveAnnotations("Emergency stop system"),
	}, h.systemEmergencyStopTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolSystemResume,
		Title: "Resume system",
		Description: "Clear the durable global pause lock and resume ONLY runs with pause_source=global. " +
			"Manually paused runs stay PAUSED and FAILED runs are never retried.",
		Annotations: idempotentAnnotations("Resume system"),
	}, h.systemResumeTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:        ToolDeleteRun,
		Title:       "Delete run",
		Description: "Delete a run and release its resources. This cannot be undone.",
		Annotations: destructiveAnnotations("Delete run"),
	}, h.deleteRunTool)
}

func registerNodeWriteTools(server *mcp.Server, h *Handler) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        ToolRerunNode,
		Title:       "Rerun node",
		Description: "Re-execute one node in a new epoch.",
		Annotations: writeAnnotations("Rerun node"),
	}, h.rerunNodeTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolResumeFailedNode,
		Title: "Resume failed node",
		Description: "Resume one FAILED worker node from its latest persisted checkpoint without resetting its " +
			"epoch lineage. Resets the QC round budget (optional reset_qc_rounds=false keeps it; extra_qc_rounds " +
			"grants additional rounds) and optionally posts an operator guidance message on the node board.",
		Annotations: writeAnnotations("Resume failed node"),
	}, h.resumeFailedNodeTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolForceSucceedNode,
		Title: "Force succeed node",
		Description: "HIGH-IMPACT: force-accept a FAILED worker node's latest valid checkpoint as SUCCEEDED, " +
			"promoting that checkpoint commit to the node's work branch and waking all downstream nodes. " +
			"A non-empty `reason` is required and recorded in the audit trail. Refuses checkpoints whose " +
			"gatekeeper verification marker is missing or mismatched unless `allow_unverified_gatekeeper` " +
			"is true. Refused with SYSTEM_PAUSED while the system is globally paused.",
		Annotations: highImpactAnnotations("Force succeed node"),
	}, h.forceSucceedNodeTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolDivergeNode,
		Title: "Diverge node",
		Description: "Branch the run into a self-contained clone that re-executes the selected node and " +
			"its downstream subgraph. `override_mode` is `merge` (default) or `replace`; `base_mode` is " +
			"`base` (default) or `work_head`. Subject to the opt-in MCP runaway fuses.",
		Annotations: writeAnnotations("Diverge node"),
	}, h.divergeNodeTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolPostBoardMessage,
		Title: "Post board message",
		Description: "Post a message onto a node's board conversation. The message is recorded as " +
			"MCP-authored and fenced in the worker prompt. A node holding a pending decision card must be " +
			"answered with sofa_respond_decision instead.",
		Annotations: writeAnnotations("Post board message"),
	}, h.postBoardMessageTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolRespondDecision,
		Title: "Respond decision",
		Description: "Answer any decision card: request_decision, pause_for_human, a worker trap or a " +
			"merge trap. `node_addr` may be omitted; the owning node is resolved from the card. " +
			"Multi-question cards accept `answers` keyed by question id. Optionally grant temporary " +
			"writable_paths via `grant_writable_paths` when answering a request_decision card.",
		Annotations: writeAnnotations("Respond decision"),
	}, h.respondDecisionTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolGrantNodeWritablePaths,
		Title: "Grant node writable paths",
		Description: "OPERATOR-ONLY: temporarily widen one node's mounted writable_paths scope by " +
			"granting workspace-relative path globs. Persists the cumulative grant and, when the node " +
			"is RUNNING and its mount set widens, requests a cooperative checkpoint-preserving pause " +
			"and new-generation resume. Requires an authenticated operator principal.",
		Annotations: writeAnnotations("Grant node writable paths"),
	}, h.grantNodeWritablePathsTool)
}

func registerVarAndWorkerWriteTools(server *mcp.Server, h *Handler) {
	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolUpsertVars,
		Title: "Upsert variables",
		Description: "Write Input Variables at the `global` or `namespace` scope. Writing a variable that " +
			"is sensitive in either scope is refused with JSON-RPC -32024.",
		Annotations: writeAnnotations("Upsert variables"),
	}, h.upsertVarsTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolDeleteVar,
		Title: "Delete variable",
		Description: "Delete one Input Variable at the `global` or `namespace` scope. Deleting a variable " +
			"that is sensitive in either scope is refused with JSON-RPC -32024.",
		Annotations: destructiveAnnotations("Delete variable"),
	}, h.deleteVarTool)

	mcp.AddTool(server, &mcp.Tool{
		Name:  ToolUpdateWorkerTaints,
		Title: "Update worker taints",
		Description: "Replace, add or remove a worker's scheduling taints. `mode` is `set` (default), " +
			"`add` or `remove`; `set` with an empty list clears every taint. Tasks must tolerate a " +
			"worker's taints, so a tainted idle worker stops receiving new work.",
		Annotations: idempotentAnnotations("Update worker taints"),
	}, h.updateWorkerTaintsTool)
}

// writeAnnotations marks a mutating tool. ReadOnlyHint must be false so a client never auto-approves it
// as an observation.
func writeAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: false}
}

// idempotentAnnotations marks a mutating tool that converges on the same state when repeated.
func idempotentAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: false, IdempotentHint: true}
}

// openWorldAnnotations marks a tool that calls an external endpoint (the upload URL).
func openWorldAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: false, OpenWorldHint: annotationBool(true)}
}

// destructiveAnnotations marks a tool that removes state.
func destructiveAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: false, DestructiveHint: annotationBool(true)}
}

// highImpactAnnotations marks a destructive yet idempotent high-impact mutation.
func highImpactAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		DestructiveHint: annotationBool(true),
		IdempotentHint:  true,
	}
}

func annotationBool(value bool) *bool { return &value }

// invalidParams builds the JSON-RPC InvalidParams error a schema-level refusal must surface as. The
// SDK's typed tool wrapper passes a `*jsonrpc.Error` through unchanged, so validation failures do not
// degrade into a successful `CallToolResult{IsError:true}`.
func invalidParams(format string, args ...any) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

// callerIdentity derives the trusted caller provenance from the MCP handshake. The client name is the
// same sanitized value slice 116 bound to the session, so an MCP-authored record is always fenced.
func callerIdentity(request *mcp.CallToolRequest) CallerIdentity {
	source := session.CallerSource{Kind: session.CallerKindMCP}
	if request != nil && request.Session != nil {
		if params := request.Session.InitializeParams(); params != nil && params.ClientInfo != nil {
			source.ClientName = params.ClientInfo.Name
		}
	}
	normalized := source.Normalize()
	return CallerIdentity{Kind: normalized.Kind, ClientName: normalized.ClientName}
}

func requiredID(raw, field string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", invalidParams("%s is required", field)
	}
	return trimmed, nil
}

// --------------------------------------------------------------------------- sofa_mint_plan_upload

type mintPlanUploadIn struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"target namespace; defaults to the server default namespace"`
}

func (h *Handler) mintPlanUploadTool(ctx context.Context, request *mcp.CallToolRequest, in mintPlanUploadIn) (*mcp.CallToolResult, MintUploadResult, error) {
	result, err := h.svc.MCPMintPlanUpload(ctx, MintUploadQuery{
		Namespace: strings.TrimSpace(in.Namespace),
		Caller:    callerIdentity(request),
	})
	if err != nil {
		return nil, MintUploadResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// --------------------------------------------------------------------------- sofa_fork_run

type forkRunIn struct {
	RunID string         `json:"run_id" jsonschema:"parent run id"`
	Vars  map[string]any `json:"vars,omitempty" jsonschema:"variable overrides keyed by variable name; JSON values"`
}

func (h *Handler) forkRunTool(ctx context.Context, request *mcp.CallToolRequest, in forkRunIn) (*mcp.CallToolResult, ForkRunResult, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, ForkRunResult{}, err
	}
	vars, err := encodeVariableOverrides(in.Vars)
	if err != nil {
		return nil, ForkRunResult{}, err
	}
	result, err := h.svc.MCPForkRun(ctx, ForkRunQuery{
		RunID:  runID,
		Vars:   vars,
		Caller: callerIdentity(request),
	})
	if err != nil {
		return nil, ForkRunResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// encodeVariableOverrides converts the schema-friendly JSON values into the raw envelopes the variable
// engine consumes. An explicit null is preserved: the engine validates it like any other override.
func encodeVariableOverrides(in map[string]any) (map[string]json.RawMessage, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for _, name := range slices.Sorted(maps.Keys(in)) {
		value := in[name]
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return nil, invalidParams("variable name must not be empty")
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, invalidParams("variable %q is not valid JSON: %v", name, err)
		}
		out[trimmed] = raw
	}
	return out, nil
}

// --------------------------------------------------------------------------- pause / resume / delete

type runLifecycleIn struct {
	RunID  string `json:"run_id" jsonschema:"run id"`
	NoWait bool   `json:"no_wait,omitempty" jsonschema:"return immediately after marking the run DELETING; cleanup continues in the background"`
}

type pauseRunIn struct {
	RunID        string `json:"run_id" jsonschema:"run id"`
	GraceSeconds *int   `json:"grace_seconds,omitempty" jsonschema:"optional: force-terminate sessions that have not handed in their work after this many seconds (must be > 0); omit for no timeout"`
	Immediate    bool   `json:"immediate,omitempty" jsonschema:"force-terminate right away without waiting for sessions to hand in; mutually exclusive with grace_seconds"`
}

func (h *Handler) pauseRunTool(ctx context.Context, request *mcp.CallToolRequest, in pauseRunIn) (*mcp.CallToolResult, RunLifecycleResult, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, RunLifecycleResult{}, err
	}
	if in.GraceSeconds != nil && *in.GraceSeconds <= 0 {
		return nil, RunLifecycleResult{}, invalidParams("invalid grace_seconds %d (must be > 0)", *in.GraceSeconds)
	}
	if in.Immediate && in.GraceSeconds != nil {
		return nil, RunLifecycleResult{}, invalidParams("immediate and grace_seconds are mutually exclusive")
	}
	result, err := h.svc.MCPPauseRun(ctx, RunLifecycleQuery{
		RunID:        runID,
		GraceSeconds: in.GraceSeconds,
		Immediate:    in.Immediate,
		Caller:       callerIdentity(request),
	})
	if err != nil {
		return nil, RunLifecycleResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

func (h *Handler) resumeRunTool(ctx context.Context, request *mcp.CallToolRequest, in runLifecycleIn) (*mcp.CallToolResult, RunLifecycleResult, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, RunLifecycleResult{}, err
	}
	result, err := h.svc.MCPResumeRun(ctx, RunLifecycleQuery{RunID: runID, Caller: callerIdentity(request)})
	if err != nil {
		return nil, RunLifecycleResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

type systemPauseIn struct {
	Reason       string `json:"reason,omitempty" jsonschema:"optional human-readable reason for the global pause"`
	GraceSeconds *int   `json:"grace_seconds,omitempty" jsonschema:"optional: force-terminate sessions that have not handed in their work after this many seconds (must be > 0)"`
	Immediate    bool   `json:"immediate,omitempty" jsonschema:"force-terminate right away without waiting; mutually exclusive with grace_seconds"`
}

func (h *Handler) systemPauseTool(ctx context.Context, request *mcp.CallToolRequest, in systemPauseIn) (*mcp.CallToolResult, run.SystemPauseResp, error) {
	if err := h.requireService(); err != nil {
		return nil, run.SystemPauseResp{}, err
	}
	if in.GraceSeconds != nil && *in.GraceSeconds <= 0 {
		return nil, run.SystemPauseResp{}, invalidParams("invalid grace_seconds %d (must be > 0)", *in.GraceSeconds)
	}
	if in.Immediate && in.GraceSeconds != nil {
		return nil, run.SystemPauseResp{}, invalidParams("immediate and grace_seconds are mutually exclusive")
	}
	resp, err := h.svc.MCPSystemPause(ctx, SystemPauseQuery{
		Reason:       in.Reason,
		GraceSeconds: in.GraceSeconds,
		Immediate:    in.Immediate,
		Caller:       callerIdentity(request),
	})
	if err != nil {
		return nil, run.SystemPauseResp{}, toJSONRPCError(err)
	}
	if resp == nil {
		return nil, run.SystemPauseResp{}, nil
	}
	return nil, *resp, nil
}

type systemEmergencyStopIn struct {
	Reason string `json:"reason,omitempty" jsonschema:"optional human-readable reason for the emergency stop"`
}

func (h *Handler) systemEmergencyStopTool(ctx context.Context, request *mcp.CallToolRequest, in systemEmergencyStopIn) (*mcp.CallToolResult, run.SystemPauseResp, error) {
	if err := h.requireService(); err != nil {
		return nil, run.SystemPauseResp{}, err
	}
	resp, err := h.svc.MCPSystemEmergencyStop(ctx, SystemEmergencyStopQuery{
		Reason: in.Reason,
		Caller: callerIdentity(request),
	})
	if err != nil {
		return nil, run.SystemPauseResp{}, toJSONRPCError(err)
	}
	if resp == nil {
		return nil, run.SystemPauseResp{}, nil
	}
	return nil, *resp, nil
}

func (h *Handler) systemResumeTool(ctx context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, run.SystemPauseResp, error) {
	if err := h.requireService(); err != nil {
		return nil, run.SystemPauseResp{}, err
	}
	_ = request
	resp, err := h.svc.MCPSystemResume(ctx)
	if err != nil {
		return nil, run.SystemPauseResp{}, toJSONRPCError(err)
	}
	if resp == nil {
		return nil, run.SystemPauseResp{}, nil
	}
	return nil, *resp, nil
}

func (h *Handler) deleteRunTool(ctx context.Context, request *mcp.CallToolRequest, in runLifecycleIn) (*mcp.CallToolResult, RunLifecycleResult, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, RunLifecycleResult{}, err
	}
	result, err := h.svc.MCPDeleteRun(ctx, RunLifecycleQuery{RunID: runID, NoWait: in.NoWait, Caller: callerIdentity(request)})
	if err != nil {
		return nil, RunLifecycleResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// --------------------------------------------------------------------------- sofa_rerun_node

type rerunNodeIn struct {
	RunID    string `json:"run_id" jsonschema:"run id"`
	NodeAddr string `json:"node_addr" jsonschema:"canonical node address, for example worker.impl"`
}

func (h *Handler) rerunNodeTool(ctx context.Context, request *mcp.CallToolRequest, in rerunNodeIn) (*mcp.CallToolResult, RerunNodeResult, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, RerunNodeResult{}, err
	}
	nodeAddr, err := requiredID(in.NodeAddr, "node_addr")
	if err != nil {
		return nil, RerunNodeResult{}, err
	}
	result, err := h.svc.MCPRerunNode(ctx, RerunNodeQuery{RunID: runID, NodeAddr: nodeAddr, Caller: callerIdentity(request)})
	if err != nil {
		return nil, RerunNodeResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// --------------------------------------------------------------------------- sofa_resume_failed_node

type resumeFailedNodeIn struct {
	RunID         string `json:"run_id" jsonschema:"run id"`
	NodeAddr      string `json:"node_addr" jsonschema:"canonical node address of a FAILED worker node"`
	ResetQCRounds *bool  `json:"reset_qc_rounds,omitempty" jsonschema:"reset the QC round budget (default true)"`
	ExtraQCRounds int    `json:"extra_qc_rounds,omitempty" jsonschema:"additional QC rounds to grant (must be >= 0)"`
	Message       string `json:"message,omitempty" jsonschema:"optional operator guidance message queued on the node board"`
}

func (h *Handler) resumeFailedNodeTool(ctx context.Context, request *mcp.CallToolRequest, in resumeFailedNodeIn) (*mcp.CallToolResult, ResumeFailedNodeResult, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, ResumeFailedNodeResult{}, err
	}
	nodeAddr, err := requiredID(in.NodeAddr, "node_addr")
	if err != nil {
		return nil, ResumeFailedNodeResult{}, err
	}
	if in.ExtraQCRounds < 0 {
		return nil, ResumeFailedNodeResult{}, invalidParams("extra_qc_rounds must be >= 0")
	}
	result, err := h.svc.MCPResumeFailedNode(ctx, ResumeFailedNodeQuery{
		RunID:         runID,
		NodeAddr:      nodeAddr,
		ResetQCRounds: in.ResetQCRounds,
		ExtraQCRounds: in.ExtraQCRounds,
		Message:       in.Message,
		Caller:        callerIdentity(request),
	})
	if err != nil {
		return nil, ResumeFailedNodeResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// --------------------------------------------------------------------------- sofa_force_succeed_node

type forceSucceedNodeIn struct {
	RunID                     string `json:"run_id" jsonschema:"run id"`
	NodeAddr                  string `json:"node_addr" jsonschema:"canonical node address of a FAILED worker node"`
	Reason                    string `json:"reason" jsonschema:"required operator audit reason for force-accepting the checkpoint"`
	AllowUnverifiedGatekeeper bool   `json:"allow_unverified_gatekeeper,omitempty" jsonschema:"acknowledge and allow promotion when the gatekeeper did not verify the checkpoint"`
	ExpectedCheckpointSHA     string `json:"expected_checkpoint_sha,omitempty" jsonschema:"checkpoint commit identity the caller confirmed; a differing selection is rejected as conflict"`
}

func (h *Handler) forceSucceedNodeTool(ctx context.Context, request *mcp.CallToolRequest, in forceSucceedNodeIn) (*mcp.CallToolResult, ForceSucceedNodeResult, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, ForceSucceedNodeResult{}, err
	}
	nodeAddr, err := requiredID(in.NodeAddr, "node_addr")
	if err != nil {
		return nil, ForceSucceedNodeResult{}, err
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return nil, ForceSucceedNodeResult{}, invalidParams("reason is required")
	}
	result, err := h.svc.MCPForceSucceedNode(ctx, ForceSucceedNodeQuery{
		RunID:                     runID,
		NodeAddr:                  nodeAddr,
		Reason:                    reason,
		AllowUnverifiedGatekeeper: in.AllowUnverifiedGatekeeper,
		ExpectedCheckpointSHA:     strings.TrimSpace(in.ExpectedCheckpointSHA),
		Caller:                    callerIdentity(request),
	})
	if err != nil {
		return nil, ForceSucceedNodeResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// --------------------------------------------------------------------------- sofa_diverge_node

type divergeNodeIn struct {
	RunID        string `json:"run_id" jsonschema:"run id"`
	NodeAddr     string `json:"node_addr" jsonschema:"node address to diverge from"`
	OverrideMode string `json:"override_mode,omitempty" jsonschema:"how the override is applied: merge (default) or replace"`
	HCLOverride  string `json:"hcl_override,omitempty" jsonschema:"HCL override body for the diverged node"`
	BaseMode     string `json:"base_mode,omitempty" jsonschema:"execution baseline: base (default) or work_head"`
}

func (h *Handler) divergeNodeTool(ctx context.Context, request *mcp.CallToolRequest, in divergeNodeIn) (*mcp.CallToolResult, DivergeNodeResult, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, DivergeNodeResult{}, err
	}
	nodeAddr, err := requiredID(in.NodeAddr, "node_addr")
	if err != nil {
		return nil, DivergeNodeResult{}, err
	}
	overrideMode := strings.ToLower(strings.TrimSpace(in.OverrideMode))
	switch overrideMode {
	case "":
		overrideMode = "merge"
	case "merge", "replace":
	default:
		return nil, DivergeNodeResult{}, invalidParams("invalid override_mode %q: expected \"merge\" or \"replace\"", in.OverrideMode)
	}
	baseMode := strings.ToLower(strings.TrimSpace(in.BaseMode))
	switch baseMode {
	case "":
		baseMode = run.DivergeBaseModeBase
	case run.DivergeBaseModeBase, run.DivergeBaseModeWorkHead:
	default:
		// "original_base" is not a value of the frozen domain enum.
		return nil, DivergeNodeResult{}, invalidParams("invalid base_mode %q: expected %q or %q",
			in.BaseMode, run.DivergeBaseModeBase, run.DivergeBaseModeWorkHead)
	}
	result, err := h.svc.MCPDivergeNode(ctx, DivergeNodeQuery{
		RunID:        runID,
		NodeAddr:     nodeAddr,
		OverrideMode: overrideMode,
		HCLOverride:  in.HCLOverride,
		BaseMode:     baseMode,
		Caller:       callerIdentity(request),
	})
	if err != nil {
		return nil, DivergeNodeResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// --------------------------------------------------------------------------- sofa_post_board_message

type postBoardMessageIn struct {
	RunID               string `json:"run_id" jsonschema:"run id"`
	NodeAddr            string `json:"node_addr" jsonschema:"target node address"`
	Message             string `json:"message" jsonschema:"message text for the node"`
	Target              string `json:"target,omitempty" jsonschema:"consuming session role: worker (default), qc, or both"`
	WaitForConfirmation bool   `json:"wait_for_confirmation,omitempty" jsonschema:"hold the message until the node confirms it"`
}

func (h *Handler) postBoardMessageTool(ctx context.Context, request *mcp.CallToolRequest, in postBoardMessageIn) (*mcp.CallToolResult, BoardMessageResult, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, BoardMessageResult{}, err
	}
	nodeAddr, err := requiredID(in.NodeAddr, "node_addr")
	if err != nil {
		return nil, BoardMessageResult{}, err
	}
	message := strings.TrimSpace(in.Message)
	if message == "" {
		return nil, BoardMessageResult{}, invalidParams("message is required")
	}
	target, err := sofasession.NormalizeInterjectionTarget(in.Target)
	if err != nil {
		return nil, BoardMessageResult{}, invalidParams("%s", err.Error())
	}
	result, err := h.svc.MCPPostBoardMessage(ctx, BoardMessageQuery{
		RunID:               runID,
		NodeAddr:            nodeAddr,
		Message:             message,
		Target:              target,
		WaitForConfirmation: in.WaitForConfirmation,
		Caller:              callerIdentity(request),
	})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "sofa_respond_decision") {
			return nil, BoardMessageResult{}, err
		}
		return nil, BoardMessageResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// --------------------------------------------------------------------------- sofa_respond_decision

type respondDecisionIn struct {
	RunID              string                        `json:"run_id" jsonschema:"run id"`
	CardID             string                        `json:"card_id" jsonschema:"decision card id"`
	NodeAddr           string                        `json:"node_addr,omitempty" jsonschema:"node address; resolved from the card when omitted"`
	SelectedOption     string                        `json:"selected_option,omitempty" jsonschema:"single-choice selection"`
	AnswerText         string                        `json:"answer_text,omitempty" jsonschema:"free-form answer text"`
	Answers            map[string]run.DecisionAnswer `json:"answers,omitempty" jsonschema:"per-question answers keyed by question id"`
	GrantWritablePaths any                           `json:"grant_writable_paths,omitempty" jsonschema:"optional array of workspace-relative path globs to grant temporarily before answering"`
}

func (h *Handler) respondDecisionTool(ctx context.Context, request *mcp.CallToolRequest, in respondDecisionIn) (*mcp.CallToolResult, DecisionResolutionView, error) {
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, DecisionResolutionView{}, err
	}
	cardID, err := requiredID(in.CardID, "card_id")
	if err != nil {
		return nil, DecisionResolutionView{}, err
	}
	if strings.TrimSpace(in.SelectedOption) == "" && strings.TrimSpace(in.AnswerText) == "" && len(in.Answers) == 0 {
		return nil, DecisionResolutionView{}, invalidParams("one of selected_option, answer_text or answers is required")
	}
	grantPaths, err := writablePathGrantInput(in.GrantWritablePaths, "grant_writable_paths", false)
	if err != nil {
		return nil, DecisionResolutionView{}, err
	}
	result, err := h.svc.MCPRespondDecision(ctx, RespondDecisionQuery{
		RunID:              runID,
		CardID:             cardID,
		NodeAddr:           strings.TrimSpace(in.NodeAddr),
		SelectedOption:     in.SelectedOption,
		AnswerText:         in.AnswerText,
		Answers:            in.Answers,
		GrantWritablePaths: grantPaths,
		Caller:             callerIdentity(request),
	})
	if err != nil {
		return nil, DecisionResolutionView{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// --------------------------------------------------------------------------- sofa_grant_node_writable_paths

type grantNodeWritablePathsIn struct {
	RunID    string `json:"run_id" jsonschema:"run id"`
	NodeAddr string `json:"node_addr" jsonschema:"canonical node address"`
	Paths    any    `json:"paths" jsonschema:"array of workspace-relative writable path globs to grant"`
	Reason   string `json:"reason,omitempty" jsonschema:"optional audit reason for the grant"`
}

func (h *Handler) grantNodeWritablePathsTool(ctx context.Context, request *mcp.CallToolRequest, in grantNodeWritablePathsIn) (*mcp.CallToolResult, GrantNodeWritablePathsResult, error) {
	if strings.TrimSpace(PrincipalFromContext(ctx)) == "" {
		return nil, GrantNodeWritablePathsResult{}, toJSONRPCError(NewOperatorOnlyError(ToolGrantNodeWritablePaths))
	}
	runID, err := requiredID(in.RunID, "run_id")
	if err != nil {
		return nil, GrantNodeWritablePathsResult{}, err
	}
	nodeAddr, err := requiredID(in.NodeAddr, "node_addr")
	if err != nil {
		return nil, GrantNodeWritablePathsResult{}, err
	}
	paths, err := writablePathGrantInput(in.Paths, "paths", true)
	if err != nil {
		return nil, GrantNodeWritablePathsResult{}, err
	}
	result, err := h.svc.MCPGrantNodeWritablePaths(ctx, GrantNodeWritablePathsQuery{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Paths:    paths,
		Reason:   strings.TrimSpace(in.Reason),
		Caller:   callerIdentity(request),
	})
	if err != nil {
		return nil, GrantNodeWritablePathsResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// writablePathGrantInput validates a JSON-typed writable path grant list manually so a wrong JSON
// type (for example a bare string instead of an array) becomes a JSON-RPC InvalidParams error
// instead of the SDK's schema-validation CallToolResult{IsError:true}.
func writablePathGrantInput(value any, field string, required bool) ([]string, error) {
	if value == nil {
		if required {
			return nil, invalidParams("%s is required", field)
		}
		return nil, nil
	}
	var raw []string
	switch typed := value.(type) {
	case []any:
		raw = make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, invalidParams("%s must be an array of strings", field)
			}
			raw = append(raw, text)
		}
	case []string:
		raw = typed
	default:
		return nil, invalidParams("%s must be an array of strings", field)
	}
	if len(raw) == 0 {
		if required {
			return nil, invalidParams("%s must not be empty", field)
		}
		return nil, nil
	}
	if _, err := sofasession.ValidateWritablePathGrant(raw); err != nil {
		return nil, invalidParams("%v", err)
	}
	return raw, nil
}

// --------------------------------------------------------------------------- sofa_upsert_vars / sofa_delete_var

type upsertVarsEntryIn struct {
	Name      string `json:"name" jsonschema:"variable name"`
	Value     any    `json:"value" jsonschema:"variable value; a JSON value of the declared type"`
	Sensitive bool   `json:"sensitive,omitempty" jsonschema:"mark the variable sensitive; refused by this tool"`
}

type upsertVarsIn struct {
	Scope     string              `json:"scope" jsonschema:"global or namespace"`
	Namespace string              `json:"namespace,omitempty" jsonschema:"namespace, required when scope is namespace"`
	Entries   []upsertVarsEntryIn `json:"entries" jsonschema:"variables to write"`
}

func (h *Handler) upsertVarsTool(ctx context.Context, request *mcp.CallToolRequest, in upsertVarsIn) (*mcp.CallToolResult, VarsWriteResult, error) {
	scope, namespace, err := writableVarScope(in.Scope, in.Namespace)
	if err != nil {
		return nil, VarsWriteResult{}, err
	}
	if len(in.Entries) == 0 {
		return nil, VarsWriteResult{}, invalidParams("entries must not be empty")
	}
	entries := make([]VarWriteEntry, 0, len(in.Entries))
	for _, entry := range in.Entries {
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			return nil, VarsWriteResult{}, invalidParams("entry name is required")
		}
		raw, marshalErr := json.Marshal(entry.Value)
		if marshalErr != nil {
			return nil, VarsWriteResult{}, invalidParams("variable %q is not valid JSON: %v", name, marshalErr)
		}
		entries = append(entries, VarWriteEntry{Name: name, Value: raw, Sensitive: entry.Sensitive})
	}
	result, err := h.svc.MCPUpsertVars(ctx, UpsertVarsQuery{
		Scope:     scope,
		Namespace: namespace,
		Entries:   entries,
		Caller:    callerIdentity(request),
	})
	if err != nil {
		return nil, VarsWriteResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

type deleteVarIn struct {
	Scope     string `json:"scope" jsonschema:"global or namespace"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace, required when scope is namespace"`
	Name      string `json:"name" jsonschema:"variable name"`
}

func (h *Handler) deleteVarTool(ctx context.Context, request *mcp.CallToolRequest, in deleteVarIn) (*mcp.CallToolResult, VarsWriteResult, error) {
	scope, namespace, err := writableVarScope(in.Scope, in.Namespace)
	if err != nil {
		return nil, VarsWriteResult{}, err
	}
	name, err := requiredID(in.Name, "name")
	if err != nil {
		return nil, VarsWriteResult{}, err
	}
	result, err := h.svc.MCPDeleteVar(ctx, DeleteVarQuery{
		Scope:     scope,
		Namespace: namespace,
		Name:      name,
		Caller:    callerIdentity(request),
	})
	if err != nil {
		return nil, VarsWriteResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}

// writableVarScope restricts the MCP variable surface to the two persistent tiers. A run-scoped
// variable is owned by the run lifecycle, never by an external client.
func writableVarScope(rawScope, rawNamespace string) (string, string, error) {
	switch config.Scope(strings.ToLower(strings.TrimSpace(rawScope))) {
	case config.ScopeGlobal:
		return string(config.ScopeGlobal), "", nil
	case config.ScopeNamespace:
		namespace := config.NormalizeNamespace(rawNamespace)
		if strings.TrimSpace(rawNamespace) == "" {
			return "", "", invalidParams("namespace is required when scope is namespace")
		}
		return string(config.ScopeNamespace), namespace, nil
	case config.ScopeRun:
		return "", "", invalidParams("scope run is not writable over MCP: use the run lifecycle tools instead")
	default:
		return "", "", invalidParams("invalid scope %q: expected %q or %q", rawScope, config.ScopeGlobal, config.ScopeNamespace)
	}
}

// --------------------------------------------------------------------------- sofa_update_worker_taints

type updateWorkerTaintsIn struct {
	ProcessID string   `json:"process_id" jsonschema:"registered worker process id"`
	Mode      string   `json:"mode,omitempty" jsonschema:"set (default) replaces, add unions, remove subtracts"`
	Taints    []string `json:"taints,omitempty" jsonschema:"taint tokens; an empty list with mode set clears the worker"`
}

func (h *Handler) updateWorkerTaintsTool(ctx context.Context, request *mcp.CallToolRequest, in updateWorkerTaintsIn) (*mcp.CallToolResult, WorkerTaintsResult, error) {
	processID, err := requiredID(in.ProcessID, "process_id")
	if err != nil {
		return nil, WorkerTaintsResult{}, err
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = "set"
	}
	switch mode {
	case "set", "add", "remove":
	default:
		return nil, WorkerTaintsResult{}, invalidParams("invalid mode %q: must be set, add or remove", in.Mode)
	}
	if mode != "set" && len(in.Taints) == 0 {
		return nil, WorkerTaintsResult{}, invalidParams("taints must not be empty when mode is %s", mode)
	}
	for _, token := range in.Taints {
		if err := spec.ValidateTaintToken(token); err != nil {
			return nil, WorkerTaintsResult{}, invalidParams("%v", err)
		}
	}
	result, err := h.svc.MCPUpdateWorkerTaints(ctx, UpdateWorkerTaintsQuery{
		ProcessID: processID,
		Mode:      mode,
		Taints:    in.Taints,
		Caller:    callerIdentity(request),
	})
	if err != nil {
		return nil, WorkerTaintsResult{}, toJSONRPCError(err)
	}
	return nil, *result, nil
}
