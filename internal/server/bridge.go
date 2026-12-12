package server

import (
	"github.com/lonegunmanb/sofa/nib/actor/run"
	"github.com/lonegunmanb/sofa/nib/mcpserver"
	"github.com/lonegunmanb/sofa/nib/plan"
	"github.com/lonegunmanb/sofa/nib/session"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
)

// The shell owns the canonical transport primitives; the domain handlers below reuse them through
// these aliases so `sofa` answers in exactly the same wire shape as the substrate (slice 191).
type (
	// apiError is a transport-neutral HTTP-shaped failure of a shared orchestration entry.
	apiError = nibserver.APIError
	// decisionCardView is the projected decision card payload.
	decisionCardView = nibserver.DecisionCardView
	// sidecarTarget is the resolved (run, node, role) target of a sidecar conversation.
	sidecarTarget = nibserver.SidecarTarget
	// sensitiveVarWriteError marks a write that would expose a variable the caller may not read.
	sensitiveVarWriteError = nibserver.SensitiveVarWriteError
)

var (
	// writeJSON writes payload as a JSON response with the given status code.
	writeJSON = nibserver.WriteJSON
	// writeJSONError writes the canonical {"error": msg} body with the given status code.
	writeJSONError = nibserver.WriteJSONError
	// decodeNodeIDParam returns the decoded `node_id` path parameter.
	decodeNodeIDParam = nibserver.DecodeNodeIDParam
)

// planHasHostSandbox reports whether the plan, or any nested module plan, declares a host sandbox.
func planHasHostSandbox(planned *plan.Plan) bool { return nibserver.PlanHasHostSandbox(planned) }

// sha256HexFile returns the lowercase hex SHA-256 digest of the file at filePath.
func sha256HexFile(filePath string) (string, error) { return nibserver.Sha256HexFile(filePath) }

// hostSandboxAllowed reports whether this control plane accepts `runtime = "host"` sandboxes.
func (s *Server) hostSandboxAllowed() bool { return s.HostSandboxAllowed() }

// findNodeSummary returns the summary of the addressed node, or nil when it is absent.
func findNodeSummary(st *run.GetRunStateResp, nodeAddr string) *run.NodeRunSummary {
	return nibserver.FindNodeSummary(st, nodeAddr)
}

var (
	// decodeRunBackendError maps a backend failure onto the REST contract and writes it.
	decodeRunBackendError = nibserver.DecodeRunBackendError
	// varsBackendAPIError maps a variable backend failure onto the REST contract.
	varsBackendAPIError = nibserver.VarsBackendAPIError
)

// runBackendAPIError maps a run backend failure onto the REST contract, preserving the cause.
func runBackendAPIError(err error) *apiError { return nibserver.RunBackendAPIError(err) }

// errorPayload is the canonical {"error": msg} JSON body.
func errorPayload(msg string) map[string]any { return nibserver.ErrorPayload(msg) }

// mcpQuotaPayload renders an MCP quota rejection payload.
func mcpQuotaPayload(err error) map[string]any { return nibserver.MCPQuotaPayload(err) }

var (
	// invalidParamsError builds a JSON-RPC invalid-params error.
	invalidParamsError = nibserver.InvalidParamsError
	// mcpBackendError maps an actor failure onto the MCP error contract.
	mcpBackendError = nibserver.MCPBackendError
	// mcpWriteError maps a shared orchestration failure onto the MCP error contract.
	mcpWriteError = nibserver.MCPWriteError
	// mcpRunID validates and trims a MCP `run_id` argument.
	mcpRunID = nibserver.MCPRunID

	// hostSandboxRejection is the frozen admission message for a refused host sandbox.
	hostSandboxRejection = nibserver.HostSandboxRejection
)

// callerSourceFromIdentity maps the MCP caller identity onto the session provenance source.
func callerSourceFromIdentity(identity mcpserver.CallerIdentity) session.CallerSource {
	return nibserver.CallerSourceFromIdentity(identity)
}

// ErrInvalidUploadTicket re-exports the shell's upload-ticket rejection sentinel.
var ErrInvalidUploadTicket = nibserver.ErrInvalidUploadTicket
