package server

import (
	"net/http"

	"github.com/lonegunmanb/sofa/nib/actor/run"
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

// WriteJSON writes payload as a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, payload any) { writeJSON(w, status, payload) }

// WriteJSONError writes the canonical {"error": msg} body with the given status code.
func WriteJSONError(w http.ResponseWriter, status int, msg string) { writeJSONError(w, status, msg) }

// DecodeNodeIDParam returns the decoded `node_id` path parameter.
func DecodeNodeIDParam(r *http.Request) string { return decodeNodeIDParam(r) }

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
