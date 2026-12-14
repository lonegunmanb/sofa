package server

import (
	"net/http"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/session"
)

// The generic transport helpers below stay unexported inside the shell so their semantics cannot
// leak into the substrate API by accident. Products that mount their own domain routes still need
// to answer in the identical wire shape, so each helper is re-exported through a thin bridge
// instead of being duplicated (slice 191).

// APIError is a transport-neutral HTTP-shaped failure produced by a shared orchestration entry.
type APIError = apiError

// DecisionCardView is the projected decision card served to REST clients and the MCP port.
type DecisionCardView = decisionCardView

// SidecarTarget is the resolved (run, node, role) target of a sidecar conversation.
type SidecarTarget = sidecarTarget

// SensitiveVarWriteError marks a write that would expose a variable the caller may not read.
type SensitiveVarWriteError = sensitiveVarWriteError

// WriteJSON writes payload as a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, payload any) { writeJSON(w, status, payload) }

// WriteJSONError writes the canonical {"error": msg} body with the given status code.
func WriteJSONError(w http.ResponseWriter, status int, msg string) { writeJSONError(w, status, msg) }

// DecodeNodeIDParam returns the decoded `node_id` path parameter.
func DecodeNodeIDParam(r *http.Request) string { return decodeNodeIDParam(r) }

// PlanHasHostSandbox reports whether the plan, or any nested module plan, declares a host sandbox.
func PlanHasHostSandbox(planned *plan.Plan) bool { return planHasHostSandbox(planned) }

// Sha256HexFile returns the lowercase hex SHA-256 digest of the file at filePath.
func Sha256HexFile(filePath string) (string, error) { return sha256HexFile(filePath) }

// FindNodeSummary returns the summary of the addressed node, or nil when it is absent.
func FindNodeSummary(st *run.GetRunStateResp, nodeAddr string) *run.NodeRunSummary {
	return findNodeSummary(st, nodeAddr)
}

// DecodeRunBackendError maps a backend failure onto the REST contract and writes it.
func DecodeRunBackendError(w http.ResponseWriter, err error) { decodeRunBackendError(w, err) }

// RunBackendAPIError maps a run backend failure onto the REST contract, preserving the typed cause.
func RunBackendAPIError(err error) *APIError { return runBackendAPIError(err) }

// VarsBackendAPIError maps a variable backend failure onto the REST contract, preserving the cause.
func VarsBackendAPIError(err error) *APIError { return varsBackendAPIError(err) }

// ErrorPayload is the canonical {"error": msg} JSON body.
func ErrorPayload(msg string) map[string]any { return errorPayload(msg) }

// MCPQuotaPayload renders an MCP quota rejection payload.
func MCPQuotaPayload(err error) map[string]any { return mcpQuotaPayload(err) }

// CallerSourceFromIdentity maps the MCP caller identity onto the session provenance source.
func CallerSourceFromIdentity(identity mcpserver.CallerIdentity) session.CallerSource {
	return callerSourceFromIdentity(identity)
}

// MCPBackendError maps an actor failure onto the MCP error contract.
func MCPBackendError(err error) error { return mcpBackendError(err) }

// MCPWriteError maps a shared orchestration failure onto the MCP error contract.
func MCPWriteError(apiErr *APIError) error { return mcpWriteError(apiErr) }

// MCPRunID validates and trims a MCP `run_id` argument.
func MCPRunID(raw string) (string, error) { return mcpRunID(raw) }

// InvalidParamsError builds a JSON-RPC invalid-params error.
func InvalidParamsError(message string) error { return invalidParamsError(message) }

// HostSandboxAllowed reports whether this control plane accepts `runtime = "host"` sandboxes.
func (s *Server) HostSandboxAllowed() bool { return s.hostSandboxAllowed() }

// HostSandboxRejection is the single frozen admission message for a host sandbox the control plane
// was not explicitly configured to accept.
const HostSandboxRejection = hostSandboxRejection
