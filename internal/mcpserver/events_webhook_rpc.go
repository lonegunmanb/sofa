package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

const (
	// forbiddenCode is the SEP-3415/MCP authorization failure code (webhook subscriptions require a
	// stamped principal; the anonymous transport is never enough).
	forbiddenCode = -32024
	// callbackEndpointErrorCode reports that the callback endpoint failed the verification handshake.
	callbackEndpointErrorCode = -32027
)

// webhookDeliveryParams is the `delivery` object of events/subscribe and events/unsubscribe.
type webhookDeliveryParams struct {
	Mode   string `json:"mode"`
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

// serveEventsSubscribe registers (or renews) one webhook subscription. Verification runs in this
// goroutine and outside the dispatcher lock, so a slow endpoint delays only its own caller.
func (h *Handler) serveEventsSubscribe(w http.ResponseWriter, r *http.Request, req eventsRPCRequest, params eventsRPCParams) {
	if h.webhooks == nil {
		writeEventsRPCError(w, http.StatusOK, req.ID, -32000, "webhook delivery is not configured")
		return
	}
	principal := PrincipalFromContext(r.Context())
	if strings.TrimSpace(principal) == "" {
		writeEventsRPCError(w, http.StatusOK, req.ID, forbiddenCode,
			"Forbidden: webhook subscriptions require an authenticated principal")
		return
	}
	if params.Delivery == nil {
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidParamsCode, "Invalid params: delivery is required")
		return
	}
	if mode := strings.TrimSpace(params.Delivery.Mode); mode != "webhook" {
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidParamsCode,
			`Invalid params: delivery.mode must be "webhook"`)
		return
	}
	ttlNull, ttl, ok := parseTTLMs(params.TTLMs)
	if !ok {
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidParamsCode, "Invalid params: ttlMs must be a number or null")
		return
	}
	result, err := h.webhooks.Subscribe(r.Context(), WebhookSubscribeRequest{
		Principal: principal,
		Name:      params.Name,
		Arguments: params.Arguments,
		URL:       params.Delivery.URL,
		Secret:    params.Delivery.Secret,
		Cursor:    params.Cursor,
		MaxAgeMs:  params.MaxAgeMs,
		TTLMs:     ttl,
		TTLNull:   ttlNull,
	})
	if err != nil {
		writeWebhookRPCError(w, req.ID, err)
		return
	}
	writeEventsRPCResult(w, http.StatusOK, req.ID, struct {
		ResultType string `json:"resultType"`
		*WebhookSubscribeResult
	}{ResultType: "complete", WebhookSubscribeResult: result})
}

// serveEventsUnsubscribe removes the subscription identified by (name, arguments?, delivery.url). An
// `id` is never read as a key: the only accepted identity is the same tuple subscribe used, and any
// other member — `id` above all — is rejected before the table is touched (FR-016).
func (h *Handler) serveEventsUnsubscribe(w http.ResponseWriter, r *http.Request, req eventsRPCRequest, _ eventsRPCParams) {
	if h.webhooks == nil {
		writeEventsRPCError(w, http.StatusOK, req.ID, -32000, "webhook delivery is not configured")
		return
	}
	principal := PrincipalFromContext(r.Context())
	if strings.TrimSpace(principal) == "" {
		writeEventsRPCError(w, http.StatusOK, req.ID, forbiddenCode,
			"Forbidden: webhook subscriptions require an authenticated principal")
		return
	}
	params, err := decodeWebhookUnsubscribeParams(req.Params)
	if err != nil {
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidParamsCode, "Invalid params: "+err.Error())
		return
	}
	if strings.TrimSpace(params.Delivery.URL) == "" {
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidParamsCode, "Invalid params: delivery.url is required")
		return
	}
	h.webhooks.Unsubscribe(WebhookUnsubscribeRequest{
		Principal: principal,
		Name:      params.Name,
		Arguments: params.Arguments,
		URL:       params.Delivery.URL,
	})
	writeEventsRPCResult(w, http.StatusOK, req.ID, map[string]any{"resultType": "complete"})
}

// webhookUnsubscribeParams is the frozen events/unsubscribe parameter shape: name, optional arguments
// and delivery.url. Nothing else is accepted.
type webhookUnsubscribeParams struct {
	Name      string                 `json:"name"`
	Arguments map[string]any         `json:"arguments"`
	Delivery  *webhookDeliveryTarget `json:"delivery"`
}

// webhookDeliveryTarget is the unsubscribe `delivery` object, which must carry only the url.
type webhookDeliveryTarget struct {
	URL string `json:"url"`
}

// decodeWebhookUnsubscribeParams decodes the unsubscribe parameters strictly. encoding/json ignores
// unknown members by default, which would silently accept the `id` shortcut the contract forbids, so
// the raw object is checked member by member before any state changes.
func decodeWebhookUnsubscribeParams(raw json.RawMessage) (*webhookUnsubscribeParams, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("delivery.url is required")
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return nil, err
	}
	if _, ok := members["id"]; ok {
		return nil, errors.New("events/unsubscribe does not accept id; identify the subscription by name, arguments and delivery.url")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var params webhookUnsubscribeParams
	if err := decoder.Decode(&params); err != nil {
		return nil, err
	}
	if params.Delivery == nil {
		return nil, errors.New("delivery.url is required")
	}
	return &params, nil
}

// parseTTLMs distinguishes an omitted ttlMs (nil, default 15m) from an explicit ttlMs: null (30m) and
// from a numeric value (clamped later). Only the raw JSON can express that difference.
func parseTTLMs(raw json.RawMessage) (isNull bool, value *int64, ok bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return false, nil, true
	}
	if trimmed == "null" {
		return true, nil, true
	}
	var ttl int64
	if err := json.Unmarshal(raw, &ttl); err != nil {
		return false, nil, false
	}
	return false, &ttl, true
}

// writeWebhookRPCError renders a WebhookRPCError, preserving the -32027 data.reason enumeration.
func writeWebhookRPCError(w http.ResponseWriter, id json.RawMessage, err error) {
	var rpcErr *WebhookRPCError
	if !errors.As(err, &rpcErr) {
		rpcErr = &WebhookRPCError{Code: -32603, Message: err.Error()}
	}
	_ = writeJSONRaw(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(idOrNull(id)),
		"error":   eventsRPCError{Code: rpcErr.Code, Message: rpcErr.Message, Data: rpcErr.Data()},
	})
}
