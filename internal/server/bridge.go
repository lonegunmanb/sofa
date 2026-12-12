package server

import (
	"github.com/lonegunmanb/sofa/nib/actor/run"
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
)

var (
	// writeJSON writes payload as a JSON response with the given status code.
	writeJSON = nibserver.WriteJSON
	// writeJSONError writes the canonical {"error": msg} body with the given status code.
	writeJSONError = nibserver.WriteJSONError
	// decodeNodeIDParam returns the decoded `node_id` path parameter.
	decodeNodeIDParam = nibserver.DecodeNodeIDParam
)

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
