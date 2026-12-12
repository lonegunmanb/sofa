// Package server implements the sofa control-plane REST and WebSocket surface.
package server

import (
	"github.com/lonegunmanb/sofa/nib/actor/run"
	"github.com/lonegunmanb/sofa/nib/plan"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
)

// The shell owns the canonical transport primitives; the domain handlers below reuse them through
// these aliases so `sofa` answers in exactly the same wire shape as the substrate (slice 191).
type (
	// apiError is a transport-neutral HTTP-shaped failure of a shared orchestration entry.
	apiError = nibserver.APIError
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
	// hostSandboxRejection is the frozen admission message for a refused host sandbox.
	hostSandboxRejection = nibserver.HostSandboxRejection
)

// ErrInvalidUploadTicket re-exports the shell's upload-ticket rejection sentinel.
var ErrInvalidUploadTicket = nibserver.ErrInvalidUploadTicket
