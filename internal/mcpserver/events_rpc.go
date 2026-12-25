package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
)

const (
	// EventsExtension is the SEP-3415 extension identifier.
	EventsExtension = "io.modelcontextprotocol/events"
	// eventsNameHeader is the optional Streamable HTTP header naming the subscribed event.
	eventsNameHeader = "Mcp-Name"
	// headerMismatchCode is the JSON-RPC error code the design mandates for header mismatches.
	headerMismatchCode = -32020
	// invalidParamsCode is the standard JSON-RPC invalid-params error code.
	invalidParamsCode = -32602
	// invalidRequestCode is the standard JSON-RPC invalid-request error code, used to refuse a
	// duplicate events/stream for a request id that is already pending on this session.
	invalidRequestCode = -32600
	// methodNotFoundCode is the standard JSON-RPC unknown-method error code.
	methodNotFoundCode = -32601
	// defaultHeartbeatMs is the SEP-3415 stream heartbeat interval.
	defaultHeartbeatMs = 30000
	// minHeartbeatMs and maxHeartbeatMs clamp client requests.
	minHeartbeatMs = 5000
	maxHeartbeatMs = 60000
	// maxEventsRequestBodyBytes bounds the pre-transport body read.
	maxEventsRequestBodyBytes = 4 << 20
	// streamPollInterval is how often an open stream checks the ledger for new events.
	streamPollInterval = 200 * time.Millisecond
	// streamDrainTimeout bounds how long Handler.Close waits for a final write.
	streamDrainTimeout = 80 * time.Millisecond
)

// eventDescriptor is one entry of events/list.
type eventDescriptor struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
	Delivery    []string       `json:"delivery"`
}

// eventsCatalog is the SEP-3415 catalogue: the Stage 8 control-plane names, the cluster capacity
// alert, the four Stage 9 Track E worker lifecycle events, and the aggregate stream last.
func eventsCatalog() []eventDescriptor {
	builder := newEventSchemaBuilder()
	out := builder.runEventDescriptors()
	out = append(out, builder.decisionEventDescriptors()...)
	out = append(out, builder.nodeEventDescriptors()...)
	out = append(out, builder.workerEventDescriptors()...)
	out = append(out, builder.qcVerdictEventDescriptor())
	out = append(out, builder.aggregateEventDescriptor())
	return out
}

// eventSchemaBuilder shares the small JSON-schema fragments across catalogue entries.
type eventSchemaBuilder struct {
	push    []string
	str     map[string]any
	strList map[string]any
	boolean map[string]any
}

func newEventSchemaBuilder() eventSchemaBuilder {
	return eventSchemaBuilder{
		push:    []string{"poll", "push", "webhook"},
		str:     map[string]any{"type": "string"},
		strList: map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		boolean: map[string]any{"type": "boolean"},
	}
}

func (b eventSchemaBuilder) filter(properties map[string]any) map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
}

func (b eventSchemaBuilder) runEventDescriptors() []eventDescriptor {
	return []eventDescriptor{
		{
			Name:        EventRunStateChanged,
			Description: "A run transitioned to a new lifecycle state.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"namespace":     b.str,
				"run_id":        b.str,
				"target_states": b.strList,
			}),
		},
	}
}

func (b eventSchemaBuilder) decisionEventDescriptors() []eventDescriptor {
	return []eventDescriptor{
		{
			Name:        EventDecisionRequested,
			Description: "A human decision card became pending.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"namespace":      b.str,
				"run_id":         b.str,
				"categories":     b.strList,
				"decision_kinds": b.strList,
			}),
		},
		{
			Name:        EventDecisionResolved,
			Description: "A pending decision card was answered or invalidated.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"namespace": b.str,
				"run_id":    b.str,
			}),
		},
	}
}

func (b eventSchemaBuilder) nodeEventDescriptors() []eventDescriptor {
	return []eventDescriptor{
		{
			Name:        EventNodeAttention,
			Description: "A node failed, triggered a fallback, or started a rework epoch.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"namespace": b.str,
				"run_id":    b.str,
				"reasons":   b.strList,
			}),
		},
		{
			Name:        EventNodeBoardReplied,
			Description: "An agent posted a board message on a node.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"namespace": b.str,
				"run_id":    b.str,
				"node_addr": b.str,
			}),
		},
		{
			Name:        EventNodeStateChanged,
			Description: "A node transitioned to a new status, including its rework epoch.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"namespace":     b.str,
				"run_id":        b.str,
				"node_addr":     b.str,
				"target_states": b.strList,
			}),
		},
	}
}

func (b eventSchemaBuilder) workerEventDescriptors() []eventDescriptor {
	return []eventDescriptor{
		{
			Name:        EventClusterCapacity,
			Description: "Worker capacity degraded or the pending queue is blocked.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"alert_kinds": b.strList,
			}),
		},
		{
			Name:        EventWorkerTaskStarted,
			Description: "A worker allocated a slot for a new task.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"process_id":   b.str,
				"run_id":       b.str,
				"task_kinds":   b.strList,
				"tainted_only": b.boolean,
			}),
		},
		{
			Name:        EventWorkerDrained,
			Description: "A worker drained its last task or was tainted while idle.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"process_id":   b.str,
				"reasons":      b.strList,
				"tainted_only": b.boolean,
			}),
		},
		{
			Name:        EventWorkerTaintsCleared,
			Description: "Every taint was removed from a live worker.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"process_id": b.str,
			}),
		},
		{
			Name:        EventWorkerLivenessChanged,
			Description: "A worker transitioned between HEALTHY, SUSPECT and DEAD.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"process_id":      b.str,
				"target_statuses": b.strList,
			}),
		},
		{
			Name:        EventWorkerShutdownRequested,
			Description: "A worker requested graceful shutdown and began draining.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"process_id": b.str,
			}),
		},
		{
			Name:        EventWorkerShutdownCompleted,
			Description: "A worker finished draining and completed graceful shutdown.",
			Delivery:    b.push,
			InputSchema: b.filter(map[string]any{
				"process_id": b.str,
			}),
		},
	}
}

func (b eventSchemaBuilder) qcVerdictEventDescriptor() eventDescriptor {
	return eventDescriptor{
		Name:        EventQCVerdict,
		Description: "A QC round completed with a pass or revise verdict.",
		Delivery:    b.push,
		InputSchema: b.filter(map[string]any{
			"namespace": b.str,
			"run_id":    b.str,
			"node_addr": b.str,
			"decision":  b.str,
		}),
	}
}

func (b eventSchemaBuilder) aggregateEventDescriptor() eventDescriptor {
	return eventDescriptor{
		Name:        EventControlAggregate,
		Description: "Every control-plane event on one shared cursor.",
		Delivery:    b.push,
		InputSchema: b.filter(map[string]any{
			"event_names":   b.strList,
			"namespace":     b.str,
			"run_id":        b.str,
			"node_addr":     b.str,
			"target_states": b.strList,
			"process_id":    b.str,
			"tainted_only":  b.boolean,
		}),
	}
}

// eventsExtensionSettings is the handshake settings object. Delivery modes live on descriptors.
func eventsExtensionSettings() map[string]any {
	return map[string]any{"listChanged": false}
}

type eventsRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type eventsRPCParams struct {
	Name        string                 `json:"name"`
	Arguments   map[string]any         `json:"arguments"`
	Cursor      *string                `json:"cursor"`
	MaxAgeMs    int64                  `json:"maxAgeMs"`
	MaxEvents   int                    `json:"maxEvents"`
	HeartbeatMs int                    `json:"heartbeatMs"`
	Delivery    *webhookDeliveryParams `json:"delivery"`
	// TTLMs stays raw so events/subscribe can tell an omitted ttlMs (15m default) from an explicit
	// ttlMs: null (30m grant).
	TTLMs json.RawMessage `json:"ttlMs"`
}

type eventsRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	// Data carries the -32027 reason enumeration. No other error populates it.
	Data map[string]any `json:"data,omitempty"`
}

var (
	// errStreamAdmissionClosed reports that the handler stopped accepting work before this stream
	// could join the drain set.
	errStreamAdmissionClosed = errors.New("mcpserver: event stream admission refused during shutdown")
	// errDuplicateEventStream reports that another live stream already owns this session and
	// request id. JSON-RPC forbids reusing a pending id, and admitting a second stream would orphan
	// the first: it would stay running outside the drain set and never receive its final frame.
	errDuplicateEventStream = errors.New("mcpserver: duplicate event stream for request id")
)

// eventStreamKey scopes a stream to its owning MCP session. Two clients that both use JSON-RPC id
// 7 are different requests, so a cancellation must match the pair, never the id alone.
type eventStreamKey struct {
	sessionID string
	requestID string
}

type eventStream struct {
	// subscriptionID mirrors the JSON-RPC request id for the _meta subscription hint.
	subscriptionID string
	sessionID      string
	requestID      string
	cancel         context.CancelFunc
	done           chan struct{}

	reasonMu sync.Mutex
	reason   string
}

// endReason records why the stream is being torn down so the final StreamEventsResult does not
// claim a server shutdown for a client-driven cancellation.
func (s *eventStream) endReason(reason string) {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	if s.reason == "server_shutdown" {
		return
	}
	s.reason = reason
}

func (s *eventStream) finalReason() string {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	if s.reason == "" {
		return "client_disconnected"
	}
	return s.reason
}

// sseWriteTimeout bounds one SSE write. Without it a stalled client blocks the writer forever and
// the stream can never observe cancellation to reach its final frame.
const sseWriteTimeout = 5 * time.Second

// handleEventsRequest intercepts the SEP-3415 methods before the Streamable HTTP transport sees
// them. It reports whether the request was consumed.
func (h *Handler) handleEventsRequest(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost || h.events == nil {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxEventsRequestBodyBytes))
	if err != nil {
		return false
	}
	// Every non-events request must reach the SDK untouched, so the body is restored first and the
	// method check is the only thing that can consume it.
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))

	var req eventsRPCRequest
	if len(body) == 0 || json.Unmarshal(body, &req) != nil {
		return false
	}
	// notifications/cancelled is the standard way a client tears down one long-running request. It
	// is only consumed when it names a live event stream, so a non-events cancellation still reaches
	// the SDK untouched.
	if req.Method == "notifications/cancelled" {
		var cancelParams struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &cancelParams); err != nil {
				return false
			}
		}
		if !h.cancelEventStream(requestSessionID(r), canonicalRequestID(cancelParams.RequestID)) {
			return false
		}
		w.WriteHeader(http.StatusAccepted)
		return true
	}
	if !strings.HasPrefix(req.Method, "events/") {
		return false
	}

	var params eventsRPCParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeEventsRPCError(w, http.StatusBadRequest, req.ID, invalidParamsCode, "Invalid params: "+err.Error())
			return true
		}
	}
	if header := strings.TrimSpace(r.Header.Get(eventsNameHeader)); header != "" && header != params.Name {
		writeEventsRPCError(w, http.StatusBadRequest, req.ID, headerMismatchCode,
			fmt.Sprintf("HeaderMismatch: Mcp-Name %q does not match params.name %q", header, params.Name))
		return true
	}

	switch req.Method {
	case "events/list":
		result := map[string]any{"resultType": "complete", "events": eventsCatalog()}
		writeEventsRPCResult(w, http.StatusOK, req.ID, result)
		return true
	case "events/poll":
		h.serveEventsPoll(w, req, params)
		return true
	case "events/stream":
		h.serveEventsStream(w, r, req, params)
		return true
	case "events/subscribe":
		h.serveEventsSubscribe(w, r, req, params)
		return true
	case "events/unsubscribe":
		h.serveEventsUnsubscribe(w, r, req, params)
		return true
	default:
		writeEventsRPCError(w, http.StatusOK, req.ID, methodNotFoundCode,
			fmt.Sprintf("Method not found: %s", req.Method))
		return true
	}
}

func (h *Handler) serveEventsPoll(w http.ResponseWriter, req eventsRPCRequest, params eventsRPCParams) {
	if !knownEventName(params.Name) {
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidParamsCode,
			fmt.Sprintf("Invalid params: unknown event name %q", params.Name))
		return
	}
	result, err := h.events.Poll(context.Background(), PollRequest{
		Name:      params.Name,
		Arguments: params.Arguments,
		Cursor:    params.Cursor,
		MaxAgeMs:  params.MaxAgeMs,
		MaxEvents: params.MaxEvents,
	})
	if err != nil {
		// A syntactically damaged cursor is a client error; an expired one is not (it is reported
		// through truncated instead).
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidParamsCode, "Invalid params: "+err.Error())
		return
	}
	nextPollMs := 30000
	if h.events.HasActiveRuns() {
		nextPollMs = 5000
	}
	writeEventsRPCResult(w, http.StatusOK, req.ID, map[string]any{
		"resultType": "complete",
		"events":     result.Events,
		"cursor":     result.Cursor,
		"truncated":  result.Truncated,
		"hasMore":    result.HasMore,
		"nextPollMs": nextPollMs,
	})
}

func (h *Handler) serveEventsStream(w http.ResponseWriter, r *http.Request, req eventsRPCRequest, params eventsRPCParams) {
	if !knownEventName(params.Name) {
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidParamsCode,
			fmt.Sprintf("Invalid params: unknown event name %q", params.Name))
		return
	}
	heartbeatMs := clampHeartbeatMs(params.HeartbeatMs)
	initialCursor := initialStreamCursor(params)
	cursor, truncated, err := h.events.ResolveCursor(r.Context(), initialCursor)
	if err != nil {
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidParamsCode, "Invalid params: "+err.Error())
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeEventsRPCError(w, http.StatusInternalServerError, req.ID, -32603, "streaming is unsupported")
		return
	}

	subscriptionID := subscriptionIDFor(req.ID)
	streamCtx, cancel := context.WithCancel(r.Context())
	stream := &eventStream{
		subscriptionID: subscriptionID,
		sessionID:      requestSessionID(r),
		requestID:      canonicalRequestID(req.ID),
		cancel:         cancel,
		done:           make(chan struct{}),
	}
	streamKey := eventStreamKey{sessionID: stream.sessionID, requestID: stream.requestID}
	if !h.admitStreamForRequest(w, req, stream, cancel, subscriptionID) {
		return
	}

	writer := newSSEWriter(w, flusher)
	meta := map[string]string{"io.modelcontextprotocol/subscriptionId": subscriptionID}
	send := func(method string, params map[string]any) error {
		params["_meta"] = meta
		return writer.notify(method, params)
	}

	defer func() {
		h.unregisterEventStream(streamKey, stream)
		cancel()
		writeStreamCompletion(writer, req.ID, stream, cursor, truncated)
		close(stream.done)
	}()

	writeSSEStreamHeaders(w, stream.sessionID)
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	if err := send("notifications/events/active", map[string]any{
		"cursor":      cursor,
		"truncated":   truncated,
		"heartbeatMs": heartbeatMs,
	}); err != nil {
		return
	}

	h.runEventStreamLoop(streamCtx, stream, send, params, heartbeatMs, &cursor, &truncated)
}

func clampHeartbeatMs(heartbeatMs int) int {
	if heartbeatMs <= 0 {
		heartbeatMs = defaultHeartbeatMs
	}
	if heartbeatMs < minHeartbeatMs {
		heartbeatMs = minHeartbeatMs
	}
	if heartbeatMs > maxHeartbeatMs {
		heartbeatMs = maxHeartbeatMs
	}
	return heartbeatMs
}

func initialStreamCursor(params eventsRPCParams) string {
	if params.Cursor != nil {
		return strings.TrimSpace(*params.Cursor)
	}
	return ""
}

// admitStreamForRequest joins the drain set under the same lock Close takes. A stream admitted
// after the drain snapshot would otherwise never receive its final frame.
func (h *Handler) admitStreamForRequest(
	w http.ResponseWriter,
	req eventsRPCRequest,
	stream *eventStream,
	cancel context.CancelFunc,
	subscriptionID string,
) bool {
	admitErr := h.admitEventStream(eventStreamKey{sessionID: stream.sessionID, requestID: stream.requestID}, stream)
	switch {
	case admitErr == nil:
		return true
	case errors.Is(admitErr, errDuplicateEventStream):
		// Refuse before any SSE header is written, so the caller gets a well-formed JSON-RPC error
		// and no second event-stream body. The already-admitted stream stays registered and remains
		// reachable by StopPublic drain, notifications/cancelled and disconnect.
		cancel()
		writeEventsRPCError(w, http.StatusOK, req.ID, invalidRequestCode,
			fmt.Sprintf("Invalid Request: request id %s already has an open events/stream on this session", subscriptionID))
		return false
	default:
		cancel()
		writeEventsRPCError(w, http.StatusServiceUnavailable, req.ID, -32000, "Server is shutting down")
		return false
	}
}

// writeStreamCompletion emits the final result: the only signal a client gets that shutdown
// closed the stream cleanly. It is written even after the context was cancelled.
func writeStreamCompletion(writer *sseWriter, requestID json.RawMessage, stream *eventStream, cursor string, truncated bool) {
	payload, mErr := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(idOrNull(requestID)),
		"result": map[string]any{
			"resultType":         "complete",
			"StreamEventsResult": true,
			"reason":             stream.finalReason(),
			"cursor":             cursor,
			"truncated":          truncated,
		},
	})
	if mErr == nil {
		_ = writer.writeRaw(payload, streamDrainTimeout)
	}
}

func writeSSEStreamHeaders(w http.ResponseWriter, sessionID string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	if sessionID != "" {
		w.Header().Set(sessionIDHeader, sessionID)
	}
}

func (h *Handler) runEventStreamLoop(
	streamCtx context.Context,
	stream *eventStream,
	send func(string, map[string]any) error,
	params eventsRPCParams,
	heartbeatMs int,
	cursor *string,
	truncated *bool,
) {
	pollTicker := time.NewTicker(streamPollInterval)
	defer pollTicker.Stop()
	heartbeatInterval := time.Duration(heartbeatMs) * time.Millisecond
	if h.heartbeatTickOverride > 0 {
		heartbeatInterval = h.heartbeatTickOverride
	}
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()

	for {
		select {
		case <-streamCtx.Done():
			return
		case <-heartbeat.C:
			// The ticker *is* the silence guard: events and heartbeats share one writer, so an
			// unconditional tick keeps a quiet stream alive exactly every heartbeatMs.
			if err := send("notifications/events/heartbeat", map[string]any{"cursor": *cursor}); err != nil {
				return
			}
		case <-pollTicker.C:
			result, err := h.events.Poll(streamCtx, PollRequest{
				Name:      params.Name,
				Arguments: params.Arguments,
				Cursor:    cursor,
				MaxAgeMs:  params.MaxAgeMs,
				MaxEvents: 200,
			})
			if err != nil {
				return
			}
			if !forwardStreamPoll(send, result, heartbeatMs, cursor, truncated) {
				return
			}
		}
	}
}

func forwardStreamPoll(
	send func(string, map[string]any) error,
	result *PollResult,
	heartbeatMs int,
	cursor *string,
	truncated *bool,
) bool {
	if result.Truncated {
		if err := send("notifications/events/active", map[string]any{
			"cursor":      result.Cursor,
			"truncated":   true,
			"heartbeatMs": heartbeatMs,
		}); err != nil {
			return false
		}
		*truncated = true
	}
	for _, event := range result.Events {
		if err := send("notifications/events/event", map[string]any{
			"eventId":   event.EventID,
			"name":      event.Name,
			"timestamp": event.Timestamp,
			"data":      event.Data,
			"cursor":    event.Cursor,
		}); err != nil {
			return false
		}
		*cursor = event.Cursor
	}
	if len(result.Events) == 0 && result.Cursor != "" {
		*cursor = result.Cursor
	}
	return true
}

// sseWriter bounds every SSE write so a stalled client fails out instead of pinning the stream.
type sseWriter struct {
	w          http.ResponseWriter
	flusher    http.Flusher
	controller *http.ResponseController
}

func newSSEWriter(w http.ResponseWriter, flusher http.Flusher) *sseWriter {
	return &sseWriter{w: w, flusher: flusher, controller: http.NewResponseController(w)}
}

func (s *sseWriter) notify(method string, params map[string]any) error {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	return s.writeRaw(payload, sseWriteTimeout)
}

func (s *sseWriter) writeRaw(payload []byte, timeout time.Duration) error {
	if s.controller != nil {
		// ErrNotSupported is expected for in-memory writers; it must not fail the write.
		_ = s.controller.SetWriteDeadline(time.Now().Add(timeout))
	}
	if _, err := fmt.Fprintf(s.w, "event: message\ndata: %s\n\n", payload); err != nil {
		return err
	}
	if s.controller != nil {
		_ = s.controller.SetWriteDeadline(time.Time{})
	}
	s.flusher.Flush()
	return nil
}

// requestSessionID returns the MCP session that owns a request, or "" for a sessionless call.
func requestSessionID(r *http.Request) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Header.Get(sessionIDHeader))
}

// subscriptionIDFor renders a JSON-RPC id as the plain identifier carried in
// _meta["io.modelcontextprotocol/subscriptionId"]. A string id loses its JSON quoting so the
// subscription hint names the logical request id rather than a quoted literal.
func subscriptionIDFor(id json.RawMessage) string {
	trimmed := bytes.TrimSpace(id)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "0"
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err == nil {
		if text = strings.TrimSpace(text); text != "" {
			return text
		}
		return "0"
	}
	return string(trimmed)
}

// canonicalRequestID normalises a JSON-RPC id so numerically identical ids with different spacing
// compare equal. Type is preserved: the string "7" and the number 7 stay distinct requests.
func canonicalRequestID(id json.RawMessage) string {
	trimmed := bytes.TrimSpace(id)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "null"
	}
	return string(trimmed)
}

// ResolveCursor validates a stream's starting cursor and reports truncation without consuming any
// event, so the first notification is always the active frame.
func (i *EventIngestor) ResolveCursor(ctx context.Context, cursor string) (string, bool, error) {
	if strings.TrimSpace(cursor) == "" {
		empty := ""
		result, err := i.Poll(ctx, PollRequest{Cursor: &empty})
		if err != nil {
			return "", false, err
		}
		return result.Cursor, false, nil
	}
	if _, err := mcpjournal.DecodeCursor(cursor); err != nil {
		return "", false, err
	}
	result, err := i.Poll(ctx, PollRequest{Cursor: &cursor, MaxEvents: 1})
	if err != nil {
		return "", false, err
	}
	return cursor, result.Truncated, nil
}

func knownEventName(name string) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	for _, descriptor := range eventsCatalog() {
		if descriptor.Name == name {
			return true
		}
	}
	return false
}

// admitEventStream registers a stream only while the handler is still accepting work, which makes
// admission atomic with Handler.Close. Admission is also exclusive per (session, request id): a
// duplicate would replace the registry entry and orphan the stream already running under that key.
func (h *Handler) admitEventStream(key eventStreamKey, stream *eventStream) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errStreamAdmissionClosed
	}
	if h.streams == nil {
		h.streams = make(map[eventStreamKey]*eventStream)
	}
	if _, exists := h.streams[key]; exists {
		return errDuplicateEventStream
	}
	h.streams[key] = stream
	return nil
}

// unregisterEventStream removes a stream only when it still owns its key, so a retiring stream can
// never delete a different registration that took over the same key.
func (h *Handler) unregisterEventStream(key eventStreamKey, stream *eventStream) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if current, ok := h.streams[key]; ok && current == stream {
		delete(h.streams, key)
	}
}

// cancelEventStream terminates the stream opened by requestID. It reports whether a stream matched
// so the caller can fall through to the SDK for unrelated cancellations.
func (h *Handler) cancelEventStream(sessionID, requestID string) bool {
	if requestID == "" || requestID == "null" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	stream, ok := h.streams[eventStreamKey{sessionID: sessionID, requestID: requestID}]
	if !ok || stream == nil {
		return false
	}
	stream.endReason("client_cancelled")
	stream.cancel()
	return true
}

func writeEventsRPCResult(w http.ResponseWriter, status int, id json.RawMessage, result any) {
	_ = writeJSONRaw(w, status, map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(idOrNull(id)),
		"result":  result,
	})
}

func writeEventsRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	_ = writeJSONRaw(w, status, map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(idOrNull(id)),
		"error":   eventsRPCError{Code: code, Message: message},
	})
}

func writeJSONRaw(w http.ResponseWriter, status int, payload any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = w.Write(raw)
	return err
}

func idOrNull(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	return id
}
