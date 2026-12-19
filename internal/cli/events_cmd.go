package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/spf13/cobra"
)

// SEP-3415 event names. They are duplicated here on purpose: the CLI is a wire client and must not
// import the server-side mcpserver package (or its MCP SDK) just to share string constants.
const (
	eventRunStateChanged   = "sofa.run.state_changed"
	eventDecisionRequested = "sofa.decision.requested"
	eventDecisionResolved  = "sofa.decision.resolved"
	eventQCVerdict         = "sofa.qc.verdict"
	eventNodeAttention     = "sofa.node.attention_needed"
	eventNodeBoardReplied  = "sofa.node.board_replied"
	eventNodeStateChanged  = "sofa.node.state_changed"
	eventClusterCapacity   = "sofa.cluster.capacity_alert"
	eventControlAggregate  = "sofa.control.event"

	// Worker lifecycle events (slice 149). All four carry process_id, and the taint projection lets
	// `--worker` and `--tainted-only` narrow the subscription server-side.
	eventWorkerTaskStarted     = "sofa.worker.task_started"
	eventWorkerDrained         = "sofa.worker.drained"
	eventWorkerTaintsCleared   = "sofa.worker.taints_cleared"
	eventWorkerLivenessChanged = "sofa.worker.liveness_changed"
)

func knownEventName(name string) bool {
	switch name {
	case eventRunStateChanged, eventDecisionRequested, eventDecisionResolved,
		eventQCVerdict, eventNodeAttention, eventNodeBoardReplied, eventNodeStateChanged,
		eventClusterCapacity, eventControlAggregate,
		eventWorkerTaskStarted, eventWorkerDrained, eventWorkerTaintsCleared, eventWorkerLivenessChanged:
		return true
	}
	return false
}

// workerLifecycleEventNames is the subset whose payload can change a drain decision. The drain wait
// subscribes to exactly these three.
func workerLifecycleEventNames() []string {
	return []string{eventWorkerDrained, eventWorkerTaintsCleared, eventWorkerLivenessChanged}
}

// workerEventNames is the whole worker-scoped catalogue accepted alongside `--worker`.
func workerEventNames() []string {
	return []string{
		eventWorkerTaskStarted,
		eventWorkerDrained,
		eventWorkerTaintsCleared,
		eventWorkerLivenessChanged,
	}
}

type pollResult struct {
	ResultType string            `json:"resultType"`
	Events     []eventOccurrence `json:"events"`
	Cursor     string            `json:"cursor"`
	Truncated  bool              `json:"truncated"`
	HasMore    bool              `json:"hasMore"`
	NextPollMs int               `json:"nextPollMs"`
}

// eventOccurrence is one SEP-3415 event. Cursor is present on stream frames; poll results carry the
// shared page cursor, which the client attaches to each occurrence.
type eventOccurrence struct {
	EventID   string          `json:"eventId"`
	Name      string          `json:"name"`
	Timestamp time.Time       `json:"timestamp"`
	Cursor    string          `json:"cursor"`
	Data      json.RawMessage `json:"data"`
}

type eventRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type eventRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *eventRPCError  `json:"error"`
}

// JSON-RPC codes the frozen /mcp events handler can answer with. A refusal is not a transport
// failure: the response is a well-formed JSON-RPC error carried by an HTTP 200.
const (
	rpcInvalidParamsCode      = -32602
	rpcInvalidRequestCode     = -32600
	rpcHeaderMismatchCode     = -32020
	rpcMethodNotFoundCode     = -32601
	rpcInternalErrorCode      = -32603
	rpcServiceUnavailableCode = -32000
)

// eventProtocolError is a JSON-RPC level refusal of an events/* call. Fatal marks refusals that can
// never succeed by retrying the same request (a malformed cursor, a mismatched MCP header), so the
// caller must report them instead of looping or falling back.
type eventProtocolError struct {
	Method  string
	Code    int
	Message string
	Fatal   bool
}

func (e *eventProtocolError) Error() string {
	return fmt.Sprintf("%s refused (%d): %s", e.Method, e.Code, e.Message)
}

// handlerError marks an error raised by the caller's own event handler. It must propagate instead of
// being mistaken for a transport failure and retried or downgraded to polling.
type handlerError struct {
	err error
}

func (e *handlerError) Error() string { return e.err.Error() }

func (e *handlerError) Unwrap() error { return e.err }

func wrapHandlerError(err error) error {
	if err == nil {
		return nil
	}
	return &handlerError{err: err}
}

// requestIDFallback is only consulted when the system entropy source fails; the counter keeps two
// clients in the same process from deriving the same fallback seed.
var requestIDFallback atomic.Int64

// newRequestIDSeed seeds one client's JSON-RPC request ids with 62 random bits. Sessionless calls
// admit events/stream under the key (session="", requestID), so a per-process counter or a
// per-process random base would let concurrent CLI invocations collide; the frozen server answers
// such a collision with an HTTP 200 JSON-RPC refusal that looks like a clean disconnect.
func newRequestIDSeed() int64 {
	var seed [8]byte
	if _, err := rand.Read(seed[:]); err == nil {
		return int64(binary.BigEndian.Uint64(seed[:]) & (1<<62 - 1))
	}
	return (time.Now().UnixNano() & 0x3fffffffffffffff) ^ (requestIDFallback.Add(1) << 20)
}

type eventStreamClient struct {
	api          *apiClient
	streamClient *http.Client
	nextID       atomic.Int64
}

func newEventStreamClient(api *apiClient) *eventStreamClient {
	// Phase 4 of the wait protocol is an open-ended SSE response, so it cannot share the
	// apiClient's 30s timeout; cancellation comes from the command context.
	client := &eventStreamClient{api: api, streamClient: &http.Client{Timeout: 0}}
	client.nextID.Store(newRequestIDSeed())
	return client
}

func (c *eventStreamClient) requestID() int64 {
	return c.nextID.Add(1)
}

// isFatalEventsRefusal reports whether an events/* JSON-RPC refusal can never succeed on retry.
func isFatalEventsRefusal(code int) bool {
	switch code {
	case rpcInvalidParamsCode, rpcHeaderMismatchCode:
		return true
	}
	return false
}

// poll calls events/poll. A nil cursor anchors the current journal tail without replaying history.
// A positive maxEvents bounds the page so its single cursor belongs to the last returned event.
func (c *eventStreamClient) poll(
	ctx context.Context,
	name string,
	args map[string]any,
	cursor *string,
	maxEvents int,
) (*pollResult, error) {
	params := map[string]any{
		"name":      name,
		"arguments": args,
		"cursor":    cursor, // nil marshals to null, which is the tail anchor
	}
	if maxEvents > 0 {
		params["maxEvents"] = maxEvents
	}
	body := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.requestID(),
		"method":  "events/poll",
		"params":  params,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode events/poll request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.api.baseURL+"/mcp", bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("build events/poll request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	c.api.applyAuth(req.Header)

	resp, err := c.api.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, decodeHTTPError(resp)
	}
	var envelope eventRPCResponse
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("decode events/poll response: %w", err)
	}
	if envelope.Error != nil {
		return nil, &eventProtocolError{
			Method:  "events/poll",
			Code:    envelope.Error.Code,
			Message: envelope.Error.Message,
			Fatal:   isFatalEventsRefusal(envelope.Error.Code),
		}
	}
	var result pollResult
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		return nil, fmt.Errorf("decode events/poll result: %w", err)
	}
	if result.Events == nil {
		result.Events = []eventOccurrence{}
	}
	return &result, nil
}

// tail anchors the current journal tail for a filtered subscription.
func (c *eventStreamClient) tail(ctx context.Context, name string, args map[string]any) (string, error) {
	result, err := c.poll(ctx, name, args, nil, 0)
	if err != nil {
		return "", err
	}
	return result.Cursor, nil
}

func (c *eventStreamClient) openStream(ctx context.Context, name string, args map[string]any, cursor string) (*http.Response, error) {
	params := map[string]any{
		"name":      name,
		"arguments": args,
	}
	if strings.TrimSpace(cursor) == "" {
		params["cursor"] = nil
	} else {
		params["cursor"] = cursor
	}
	body := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.requestID(),
		"method":  "events/stream",
		"params":  params,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode events/stream request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.api.baseURL+"/mcp", bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("build events/stream request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Name", name)
	c.api.applyAuth(req.Header)
	return c.streamClient.Do(req)
}

func isEventStreamContentType(header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, "text/event-stream")
}

// decodeEventStreamRefusal turns a non-SSE events/stream response into a classified error. The
// frozen handler answers a refused admission, a malformed cursor or a header mismatch with an
// HTTP 200 JSON-RPC error, so the body has to be read rather than skipped.
func decodeEventStreamRefusal(resp *http.Response) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("read events/stream response: %w", err)
	}
	var envelope eventRPCResponse
	if json.Unmarshal(body, &envelope) == nil && envelope.Error != nil {
		return &eventProtocolError{
			Method:  "events/stream",
			Code:    envelope.Error.Code,
			Message: envelope.Error.Message,
			Fatal:   isFatalEventsRefusal(envelope.Error.Code),
		}
	}
	return fmt.Errorf("events/stream answered %q instead of text/event-stream",
		resp.Header.Get("Content-Type"))
}

type eventHandlers struct {
	onEvent    func(eventOccurrence) (stop bool, err error)
	onProgress func(cursor string, truncated bool) (stop bool, err error)
}

// consume follows one SEP-3415 subscription. It keeps a single contiguous cursor across reconnects
// and falls back to events/poll when the stream endpoint is unavailable.
func (c *eventStreamClient) consume(
	ctx context.Context,
	name string,
	args map[string]any,
	cursor string,
	handlers eventHandlers,
) error {
	pollOnly := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !pollOnly {
			done, fallback, err := c.consumeStreamAttempt(ctx, name, args, &cursor, handlers)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
			if !fallback {
				continue
			}
			pollOnly = true
		}
		done, more, err := c.consumePollAttempt(ctx, name, args, &cursor, handlers)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if more {
			continue
		}
		if !sleepContext(ctx, pollInterval) {
			return ctx.Err()
		}
	}
}

// consumeStreamAttempt returns done=true when the subscription settled. fallback=true means the
// stream is unavailable for a recoverable reason and the same cursor must continue on events/poll.
func (c *eventStreamClient) consumeStreamAttempt(
	ctx context.Context,
	name string,
	args map[string]any,
	cursor *string,
	handlers eventHandlers,
) (done bool, fallback bool, err error) {
	stop, next, streamErr := c.streamOnce(ctx, name, args, *cursor, handlers)
	// Adopt the cursor the transport reached before any decision: it is the last event the handler
	// actually saw, and dropping it would replay delivered events or skip the ones queued during
	// the disconnect.
	if next != "" {
		*cursor = next
	}
	if streamErr == nil {
		if stop {
			return true, false, nil
		}
		// The stream closed cleanly. Reconnect from the last cursor so events published in the
		// disconnect window are replayed exactly once.
		if !sleepContext(ctx, 25*time.Millisecond) {
			return true, false, ctx.Err()
		}
		return false, false, nil
	}
	if terminal, fallback := classifyEventStreamError(ctx, streamErr); !fallback {
		return true, false, terminal
	}
	return false, true, nil
}

func (c *eventStreamClient) consumePollAttempt(
	ctx context.Context,
	name string,
	args map[string]any,
	cursor *string,
	handlers eventHandlers,
) (done bool, more bool, err error) {
	stop, next, hasMore, pollErr := c.pollOnce(ctx, name, args, *cursor, handlers)
	if next != "" {
		*cursor = next
	}
	if pollErr != nil {
		return false, false, classifyEventPollError(ctx, pollErr)
	}
	return stop, hasMore, nil
}

func classifyEventStreamError(ctx context.Context, err error) (terminal error, fallback bool) {
	var handlerFailure *handlerError
	if errors.As(err, &handlerFailure) {
		return handlerFailure.err, false
	}
	var refusal *eventProtocolError
	if errors.As(err, &refusal) && refusal.Fatal {
		// A malformed cursor or a mismatched MCP header fails identically on every retry, so report
		// it instead of looping or silently degrading to polling.
		return refusal, false
	}
	if ctx.Err() != nil {
		return ctx.Err(), false
	}
	return nil, true
}

func classifyEventPollError(ctx context.Context, err error) error {
	var handlerFailure *handlerError
	if errors.As(err, &handlerFailure) {
		return handlerFailure.err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (c *eventStreamClient) streamOnce(
	ctx context.Context,
	name string,
	args map[string]any,
	cursor string,
	handlers eventHandlers,
) (bool, string, error) {
	resp, err := c.openStream(ctx, name, args, cursor)
	if err != nil {
		return false, cursor, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return false, cursor, decodeHTTPError(resp)
	}
	// A refused stream is answered with an HTTP 200 JSON-RPC error instead of an event-stream
	// body. Such a body has no `data:` line, so scanning it would look like a clean close and the
	// caller would reconnect forever; the refusal has to be decoded and classified here.
	if !isEventStreamContentType(resp.Header.Get("Content-Type")) {
		return false, cursor, decodeEventStreamRefusal(resp)
	}
	next := cursor
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		stop, updated, err := applyEventStreamPayload(payload, next, handlers)
		if updated != "" {
			next = updated
		}
		if err != nil {
			return false, next, err
		}
		if stop {
			return true, next, nil
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return false, next, ctx.Err()
		}
		return false, next, err
	}
	return false, next, nil
}

type eventStreamFrame struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
}

func applyEventStreamPayload(payload, next string, handlers eventHandlers) (bool, string, error) {
	var frame eventStreamFrame
	if !decodeEventStreamJSON([]byte(payload), &frame) {
		return false, next, nil
	}
	switch frame.Method {
	case "notifications/events/event":
		return applyEventNotification(frame.Params, next, handlers)
	case "notifications/events/active", "notifications/events/heartbeat":
		return applyEventProgress(frame.Method, frame.Params, next, handlers)
	default:
		return applyEventFinal(frame.Result, next, handlers)
	}
}

func applyEventNotification(params json.RawMessage, next string, handlers eventHandlers) (bool, string, error) {
	var occurrence eventOccurrence
	if !decodeEventStreamJSON(params, &occurrence) {
		return false, next, nil
	}
	if occurrence.Cursor != "" {
		next = occurrence.Cursor
	}
	if handlers.onEvent == nil {
		return false, next, nil
	}
	stop, err := handlers.onEvent(occurrence)
	if err != nil {
		return false, next, wrapHandlerError(err)
	}
	return stop, next, nil
}

func applyEventProgress(method string, params json.RawMessage, next string, handlers eventHandlers) (bool, string, error) {
	var progress struct {
		Cursor    string `json:"cursor"`
		Truncated bool   `json:"truncated"`
	}
	if !decodeEventStreamJSON(params, &progress) {
		return false, next, nil
	}
	if progress.Cursor != "" {
		next = progress.Cursor
	}
	// The active frame only announces the resumed position, so it is not a reconciliation trigger
	// by itself; a heartbeat or a truncation notice is (blueprint step 3).
	isHeartbeat := method == "notifications/events/heartbeat"
	if !isHeartbeat && !progress.Truncated {
		return false, next, nil
	}
	stop, err := handleProgress(handlers, next, progress.Truncated)
	if err != nil {
		return false, next, wrapHandlerError(err)
	}
	return stop, next, nil
}

func applyEventFinal(result json.RawMessage, next string, handlers eventHandlers) (bool, string, error) {
	if len(result) == 0 {
		return false, next, nil
	}
	var final struct {
		Cursor    string `json:"cursor"`
		Truncated bool   `json:"truncated"`
	}
	if !decodeEventStreamJSON(result, &final) {
		return false, next, nil
	}
	if final.Cursor != "" {
		next = final.Cursor
	}
	if !final.Truncated {
		return false, next, nil
	}
	stop, err := handleProgress(handlers, next, true)
	if err != nil {
		return false, next, wrapHandlerError(err)
	}
	return stop, next, nil
}

func decodeEventStreamJSON(data []byte, out any) bool {
	return json.Unmarshal(data, out) == nil
}

func handleProgress(handlers eventHandlers, cursor string, truncated bool) (bool, error) {
	if handlers.onProgress == nil {
		return false, nil
	}
	return handlers.onProgress(cursor, truncated)
}

func (c *eventStreamClient) pollOnce(
	ctx context.Context,
	name string,
	args map[string]any,
	cursor string,
	handlers eventHandlers,
) (stop bool, next string, hasMore bool, err error) {
	var cursorPtr *string
	if strings.TrimSpace(cursor) != "" {
		cursorPtr = &cursor
	}
	// One event per page: events/poll publishes only a page-level cursor, so a multi-event page
	// would let the client stamp a checkpoint past events it never emitted. With maxEvents=1 the
	// returned cursor is exactly the cursor of the single event in the page.
	result, err := c.poll(ctx, name, args, cursorPtr, 1)
	if err != nil {
		return false, cursor, false, err
	}
	next = result.Cursor
	if next == "" {
		next = cursor
	}
	if result.Truncated {
		stop, hErr := handleProgress(handlers, next, true)
		if hErr != nil {
			return false, next, false, wrapHandlerError(hErr)
		}
		if stop {
			return true, next, false, nil
		}
	}
	for _, occurrence := range result.Events {
		if occurrence.Cursor == "" {
			occurrence.Cursor = next
		}
		if handlers.onEvent == nil {
			continue
		}
		stop, hErr := handlers.onEvent(occurrence)
		if hErr != nil {
			return false, next, false, wrapHandlerError(hErr)
		}
		if stop {
			return true, next, false, nil
		}
	}
	if len(result.Events) == 0 {
		if stop, hErr := handleProgress(handlers, next, false); hErr != nil || stop {
			return stop, next, false, wrapHandlerError(hErr)
		}
	}
	return false, next, result.HasMore, nil
}

// pollInterval is the idle backoff of the events/poll fallback. A page that reports hasMore is
// drained immediately so catch-up speed is not limited by this backoff.
const pollInterval = 500 * time.Millisecond

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func isTerminalRunStatus(status run.RunStatus) bool {
	return status == run.RunStatusSucceeded || status == run.RunStatusFailed || status == run.RunStatusDeleted
}

func isAPINotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// fetchRunSnapshot reads GET /api/v1/runs/{run_id} with Cache-Control: no-cache so the server
// invalidates its two-second projection and the CLI observes the authoritative state.
func fetchRunSnapshot(ctx context.Context, client *apiClient, runID string, reveal bool) (*server.RunDetailResponse, error) {
	path := "/api/v1/runs/" + url.PathEscape(runID)
	if reveal {
		path += "?reveal_sensitive=true"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, client.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build run snapshot request: %w", err)
	}
	req.Header.Set("Cache-Control", "no-cache")
	client.applyAuth(req.Header)

	resp, err := client.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, decodeHTTPError(resp)
	}
	var detail server.RunDetailResponse
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		return nil, fmt.Errorf("decode run snapshot: %w", err)
	}
	return &detail, nil
}

func resolveWaitRunID(command *cobra.Command, args []string) (string, error) {
	raw := ""
	if len(args) > 0 {
		raw = strings.TrimSpace(args[0])
	}
	if raw == "" || raw == "-" {
		raw = firstNonEmptyLine(command.InOrStdin())
	}
	if raw == "" {
		return "", &usageError{err: errors.New("run_id is required: pass <run_id> or pipe it on stdin")}
	}
	if strings.HasPrefix(raw, "{") {
		var payload struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			return "", &usageError{err: fmt.Errorf("invalid run_id JSON on stdin: %w", err)}
		}
		raw = strings.TrimSpace(payload.RunID)
	}
	if raw == "" {
		return "", &usageError{err: errors.New("run_id on stdin is empty")}
	}
	return raw, nil
}

func firstNonEmptyLine(reader io.Reader) string {
	if reader == nil {
		return ""
	}
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		if line := strings.TrimSpace(scanner.Text()); line != "" {
			return line
		}
	}
	return ""
}

// runRunsWait implements the linearizable Subscribe-Before-Snapshot wait protocol. Unless
// ignoreWaitingHuman is set, a run already parked in WAITING_HUMAN (or that transitions there) ends
// the wait with ExitWaitingHuman after its settled snapshot is written to stdout.
func runRunsWait(
	command *cobra.Command,
	opts Options,
	cf clientFlags,
	output string,
	reveal bool,
	timeout time.Duration,
	ignoreWaitingHuman bool,
) error {
	output, err := normalizeRunWaitOutput(output)
	if err != nil {
		return err
	}

	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}
	runID, err := resolveWaitRunID(command, command.Flags().Args())
	if err != nil {
		return err
	}

	ctx := command.Context()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	timeoutErr := newRunWaitTimeoutError(ctx, timeout, runID)

	events := newEventStreamClient(client)
	// A human intervention is announced twice - by the pending decision card and by the run status
	// flip - and their order is not guaranteed, so both are observed on one contiguous aggregate
	// cursor. The decision card alone is not authoritative: its event is reconciled against the
	// run projection before it can settle the wait.
	subscriptionName, subscription := eventSubscription(
		[]string{eventRunStateChanged, eventDecisionRequested}, "", runID, "", "", false, nil)

	tail, err := events.tail(ctx, subscriptionName, subscription)
	if err != nil {
		return timeoutErr(err)
	}

	detail, err := fetchRunSnapshot(ctx, client, runID, reveal)
	if err != nil {
		if isAPINotFound(err) {
			return fmt.Errorf("run %s not found", runID)
		}
		return timeoutErr(err)
	}
	if isTerminalRunStatus(detail.Status) {
		return settleRunWait(command.OutOrStdout(), output, runID, detail, false)
	}
	if detail.Status == run.RunStatusWaitingHuman && !ignoreWaitingHuman {
		// Already parked before the subscription opened: report the settled snapshot immediately
		// instead of blocking for a transition that will never come.
		return settleRunWait(command.OutOrStdout(), output, runID, detail, false)
	}

	tracker := &runWaitTracker{
		ctx:                ctx,
		client:             client,
		runID:              runID,
		reveal:             reveal,
		ignoreWaitingHuman: ignoreWaitingHuman,
	}
	err = events.consume(ctx, subscriptionName, subscription, tail, eventHandlers{
		onEvent:    tracker.onEvent,
		onProgress: tracker.onProgress,
	})
	if err != nil {
		return timeoutErr(err)
	}
	terminal, deleted, err := tracker.finalize()
	if err != nil {
		return timeoutErr(err)
	}
	return settleRunWait(command.OutOrStdout(), output, runID, terminal, deleted)
}

func normalizeRunWaitOutput(output string) (string, error) {
	output = strings.ToLower(strings.TrimSpace(output))
	if output == "" {
		return "json", nil
	}
	if output != "json" && output != "outputs" {
		return "", &usageError{err: fmt.Errorf("invalid --output %q (expected json or outputs)", output)}
	}
	return output, nil
}

func newRunWaitTimeoutError(ctx context.Context, timeout time.Duration, runID string) func(error) error {
	return func(err error) error {
		if err == nil {
			return nil
		}
		if timeout > 0 && (errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)) {
			return &timeoutError{err: fmt.Errorf("timed out after %s waiting for run %s", timeout, runID)}
		}
		return err
	}
}

type runWaitTracker struct {
	ctx                context.Context
	client             *apiClient
	runID              string
	reveal             bool
	ignoreWaitingHuman bool
	// terminal holds the settled snapshot; deleted marks a run removed while waiting.
	terminal *server.RunDetailResponse
	deleted  bool
	// observed holds the status reported by the settling event, used when the final read races with
	// a projection that has not caught up yet.
	observed run.RunStatus
}

// checkSnapshot re-reads the run with no-cache: a mid-wait 404 means DeleteRun removed it, and a
// terminal or WAITING_HUMAN status settles the wait even when the settling event was lost.
func (t *runWaitTracker) checkSnapshot() (bool, error) {
	current, err := fetchRunSnapshot(t.ctx, t.client, t.runID, t.reveal)
	if err != nil {
		if isAPINotFound(err) {
			t.deleted = true
			return true, nil
		}
		return false, err
	}
	if isTerminalRunStatus(current.Status) {
		t.terminal = current
		return true, nil
	}
	if current.Status == run.RunStatusWaitingHuman && !t.ignoreWaitingHuman {
		t.terminal = current
		return true, nil
	}
	return false, nil
}

func (t *runWaitTracker) onEvent(occurrence eventOccurrence) (bool, error) {
	if occurrence.Name == eventDecisionRequested {
		if t.ignoreWaitingHuman {
			return false, nil
		}
		// The card is pending, but RunActor may not have published the status flip yet, so the run's
		// own projection decides whether this is a human intervention to report.
		return t.checkSnapshot()
	}
	var data struct {
		Status run.RunStatus `json:"status"`
	}
	if json.Unmarshal(occurrence.Data, &data) != nil {
		//nolint:nilerr // a malformed event payload cannot settle the wait and is ignored.
		return false, nil
	}
	if !isTerminalRunStatus(data.Status) && data.Status != run.RunStatusWaitingHuman {
		return false, nil
	}
	if data.Status == run.RunStatusWaitingHuman && t.ignoreWaitingHuman {
		return false, nil
	}
	// The event settles the wait; the single final read below completes Outputs. Reading the
	// snapshot here would issue a second GET and could not report a deadline as 124.
	t.observed = data.Status
	return true, nil
}

func (t *runWaitTracker) onProgress(string, bool) (bool, error) {
	// A heartbeat or a truncation notice is a cheap excuse to re-read the run: it turns a missed
	// terminal event into a bounded delay rather than an indefinite wait.
	return t.checkSnapshot()
}

func (t *runWaitTracker) finalize() (*server.RunDetailResponse, bool, error) {
	if t.terminal != nil || t.deleted {
		return t.terminal, t.deleted, nil
	}
	if t.observed == "" {
		return nil, false, context.DeadlineExceeded
	}
	// Exactly one final no-cache read after the settling event, so Outputs are the settled ones.
	final, readErr := fetchRunSnapshot(t.ctx, t.client, t.runID, t.reveal)
	switch {
	case readErr == nil:
		if !isTerminalRunStatus(final.Status) {
			// The projection has not caught up with the event that already settled the run; the
			// event status is authoritative and no outputs exist to print yet.
			final.Status = t.observed
		}
		return final, false, nil
	case isAPINotFound(readErr):
		return nil, true, nil
	default:
		return nil, false, readErr
	}
}

// deletedRunWaitResult is the compact document for a run removed while waiting. A synthetic result
// has no namespace, plan hash or timestamps, so marshalling a zero RunDetailResponse would emit a
// document that never appears on the wire.
type deletedRunWaitResult struct {
	RunID  string        `json:"run_id"`
	Status run.RunStatus `json:"status"`
}

func settleRunWait(
	w io.Writer,
	output string,
	runID string,
	detail *server.RunDetailResponse,
	deleted bool,
) error {
	var status run.RunStatus
	var payload any
	switch {
	case deleted:
		status = run.RunStatusDeleted
		if output == "outputs" {
			payload = map[string]server.RunOutputView{}
		} else {
			payload = deletedRunWaitResult{RunID: runID, Status: run.RunStatusDeleted}
		}
	case output == "outputs":
		status = detail.Status
		outputs := detail.Outputs
		if outputs == nil {
			outputs = map[string]server.RunOutputView{}
		}
		payload = outputs
	default:
		status = detail.Status
		payload = detail
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode run result: %w", err)
	}
	if _, err := fmt.Fprintf(w, "%s\n", encoded); err != nil {
		return fmt.Errorf("write run result: %w", err)
	}

	switch status {
	case run.RunStatusSucceeded:
		return nil
	case run.RunStatusFailed:
		if detail != nil {
			if message := strings.TrimSpace(detail.ErrorMessage); message != "" {
				return fmt.Errorf("run %s FAILED: %s", runID, message)
			}
		}
		return fmt.Errorf("run %s FAILED", runID)
	case run.RunStatusDeleted:
		return fmt.Errorf("run %s was deleted", runID)
	case run.RunStatusWaitingHuman:
		// The settled snapshot is already on stdout; the exit code carries the "needs a human"
		// outcome so it is never confused with a failure.
		return &waitingHumanError{runID: runID}
	default:
		return fmt.Errorf("run %s ended in unexpected status %s", runID, status)
	}
}

type watchOptions struct {
	events       []string
	namespace    string
	runID        string
	nodeAddr     string
	worker       string
	taintedOnly  bool
	targetStates []string
	cursor       string
	once         bool
	count        int
	timeout      time.Duration
}

func newEventsCommand(opts Options) *cobra.Command {
	eventsCmd := &cobra.Command{
		Use:   "events",
		Short: "Stream control-plane events over SEP-3415",
		Args:  usageArgs(cobra.NoArgs),
	}

	var (
		cf clientFlags
		wo watchOptions
	)
	watchCmd := &cobra.Command{
		Use:   "watch",
		Short: "Follow control-plane events as cursor-tagged NDJSON",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return runEventsWatch(command, opts, cf, wo)
		},
	}
	bindClientFlags(watchCmd, &cf)
	watchCmd.Flags().StringArrayVar(&wo.events, "event", nil, "event name (repeatable or comma-separated)")
	watchCmd.Flags().StringVar(&wo.namespace, "namespace", "", "filter by namespace")
	watchCmd.Flags().StringVar(&wo.runID, "run", "", "filter by run_id")
	watchCmd.Flags().StringVar(&wo.nodeAddr, "node", "", "filter by node address (node-scoped events only)")
	watchCmd.Flags().StringVar(&wo.worker, "worker", "", "filter by worker process_id (worker events only)")
	watchCmd.Flags().BoolVar(&wo.taintedOnly, "tainted-only", false,
		"filter worker events down to workers that currently carry a taint")
	watchCmd.Flags().StringArrayVar(&wo.targetStates, "target-state", nil,
		"filter state changes by target status (run status, or node status for node transitions)")
	watchCmd.Flags().StringVar(&wo.cursor, "cursor", "", "resume from a v1:<epoch>:<seq> cursor")
	watchCmd.Flags().BoolVar(&wo.once, "once", false, "exit after the first matching event (same as --count 1)")
	watchCmd.Flags().IntVar(&wo.count, "count", 0, "exit after N matching events (0 = follow forever)")
	watchCmd.Flags().DurationVar(&wo.timeout, "timeout", 0, "maximum time to wait for events (0 = no limit)")

	eventsCmd.AddCommand(watchCmd)
	return eventsCmd
}

func runEventsWatch(command *cobra.Command, opts Options, cf clientFlags, wo watchOptions) error {
	names, err := normalizeEventNames(command, wo.events)
	if err != nil {
		return err
	}
	targetStates, err := splitList(command, "target-state", wo.targetStates)
	if err != nil {
		return err
	}
	nodeAddr, err := nodeFilter(command, wo.nodeAddr)
	if err != nil {
		return err
	}
	worker, err := workerFilter(command, wo.worker)
	if err != nil {
		return err
	}
	if err := validateWatchFilters(names, nodeAddr, worker, wo.taintedOnly, targetStates); err != nil {
		return err
	}
	if nodeAddr != "" && len(names) == 0 {
		// A node filter cannot match a run-level or decision event (their payload has no node_addr),
		// so an unfiltered watch is narrowed to the node-scoped catalogue instead of silently
		// subscribing to events it can never receive.
		names = nodeScopedEventNames()
	}
	if wo.count < 0 {
		return &usageError{err: errors.New("--count must be >= 0")}
	}
	limit := wo.count
	if wo.once && (limit == 0 || limit > 1) {
		limit = 1
	}

	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}

	ctx := command.Context()
	if wo.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wo.timeout)
		defer cancel()
	}

	name, arguments := eventSubscription(
		names, strings.TrimSpace(wo.namespace), strings.TrimSpace(wo.runID), nodeAddr, worker,
		wo.taintedOnly, targetStates)
	events := newEventStreamClient(client)
	emitted := 0
	err = events.consume(ctx, name, arguments, strings.TrimSpace(wo.cursor), eventHandlers{
		onEvent: func(occurrence eventOccurrence) (bool, error) {
			line := struct {
				EventID   string          `json:"eventId"`
				Name      string          `json:"name"`
				Timestamp time.Time       `json:"timestamp"`
				Cursor    string          `json:"cursor"`
				Data      json.RawMessage `json:"data"`
			}{
				EventID:   occurrence.EventID,
				Name:      occurrence.Name,
				Timestamp: occurrence.Timestamp,
				Cursor:    occurrence.Cursor,
				Data:      occurrence.Data,
			}
			encoded, err := json.Marshal(line)
			if err != nil {
				return false, fmt.Errorf("encode event: %w", err)
			}
			if _, err := fmt.Fprintf(command.OutOrStdout(), "%s\n", encoded); err != nil {
				return false, fmt.Errorf("write event: %w", err)
			}
			emitted++
			return limit > 0 && emitted >= limit, nil
		},
	})
	if err != nil {
		if wo.timeout > 0 && (errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)) {
			return &timeoutError{err: fmt.Errorf("timed out after %s waiting for events", wo.timeout)}
		}
		return err
	}
	return nil
}

// normalizeEventNames validates every --event value before any network call. An explicitly supplied
// empty value (--event=, --event=,) is rejected rather than dropped: dropping it would silently turn
// a filtered subscription into the unfiltered aggregate stream.
func normalizeEventNames(command *cobra.Command, raw []string) ([]string, error) {
	names, err := splitList(command, "event", raw)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if !knownEventName(name) {
			return nil, &usageError{err: fmt.Errorf("unknown event %q", name)}
		}
	}
	return names, nil
}

// splitList splits repeatable/comma-separated flag values. Empty elements are only tolerated when
// the flag was not supplied at all, so an explicit empty selection is a usage error.
func splitList(command *cobra.Command, flagName string, raw []string) ([]string, error) {
	supplied := command.Flags().Changed(flagName)
	var out []string
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				if supplied {
					return nil, &usageError{err: fmt.Errorf("invalid --%s value %q", flagName, item)}
				}
				continue
			}
			out = append(out, part)
		}
	}
	return out, nil
}

// nodeFilter validates --node. An explicitly empty value is rejected for the same reason an empty
// --event is: it would silently widen a filtered watch into an unfiltered one.
func nodeFilter(command *cobra.Command, raw string) (string, error) {
	nodeAddr := strings.TrimSpace(raw)
	if nodeAddr == "" && command.Flags().Changed("node") {
		return "", &usageError{err: errors.New("invalid --node value: must not be empty")}
	}
	return nodeAddr, nil
}

// nodeScopedEventNames is the catalogue subset whose payload carries a node_addr.
func nodeScopedEventNames() []string {
	return []string{eventNodeStateChanged, eventNodeAttention, eventNodeBoardReplied}
}

// workerFilter validates --worker. An explicitly empty value is rejected for the same reason an empty
// --node is: it would silently widen a filtered watch into an unfiltered one.
func workerFilter(command *cobra.Command, raw string) (string, error) {
	processID := strings.TrimSpace(raw)
	if processID == "" && command.Flags().Changed("worker") {
		return "", &usageError{err: errors.New("invalid --worker value: must not be empty")}
	}
	return processID, nil
}

// validateWatchFilters rejects filter combinations that cannot match anything. All of them are
// detected before the first network call so a bad flag exits 2 instead of streaming nothing.
func validateWatchFilters(
	names []string,
	nodeAddr string,
	worker string,
	taintedOnly bool,
	targetStates []string,
) error {
	if len(names) == 0 {
		return nil
	}
	if nodeAddr != "" {
		// --node narrows node-scoped events and the aggregate; the server drops every other name's
		// occurrences. The selection is validated as a whole, so a mixed selection that still
		// carries one node-scoped event (or the aggregate, which can carry one) stays usable.
		accepted := append([]string{eventControlAggregate}, nodeScopedEventNames()...)
		if !selectionMatches(names, accepted) {
			return &usageError{err: fmt.Errorf(
				"invalid --node with events %s: --node requires %s or a node-scoped event (%s)",
				strings.Join(names, ","), eventControlAggregate, strings.Join(nodeScopedEventNames(), ", "))}
		}
	}
	if worker != "" || taintedOnly {
		// --worker and --tainted-only only match worker lifecycle occurrences, whose payload carries
		// process_id (and, for the taint-aware ones, a taint projection). The aggregate can carry
		// them too, so it stays accepted.
		accepted := append([]string{eventControlAggregate}, workerEventNames()...)
		if !selectionMatches(names, accepted) {
			flag := "--worker"
			if worker == "" {
				flag = "--tainted-only"
			}
			return &usageError{err: fmt.Errorf(
				"invalid %s with events %s: it requires %s or a worker event (%s)",
				flag, strings.Join(names, ","), eventControlAggregate,
				strings.Join(workerEventNames(), ", "))}
		}
	}
	if len(targetStates) > 0 {
		accepted := []string{eventControlAggregate, eventRunStateChanged, eventNodeStateChanged}
		if !selectionMatches(names, accepted) {
			return &usageError{err: fmt.Errorf(
				"invalid --target-state with events %s: it requires %s, %s or %s",
				strings.Join(names, ","), eventRunStateChanged, eventNodeStateChanged, eventControlAggregate)}
		}
	}
	return nil
}

// selectionMatches reports whether the selection as a whole includes at least one accepted name.
func selectionMatches(names, accepted []string) bool {
	for _, name := range names {
		if containsEventName(accepted, name) {
			return true
		}
	}
	return false
}

func containsEventName(names []string, target string) bool {
	for _, name := range names {
		if name == target {
			return true
		}
	}
	return false
}

// eventSubscription picks the single stream that keeps one contiguous cursor: one fine-grained
// event subscribes directly, while the default, multiple names, or a status filter use the
// aggregate sofa.control.event with an event_names filter. Every narrowing filter stays in the
// subscription arguments, so the server (not the client handler) decides what matches.
func eventSubscription(
	names []string,
	namespace, runID, nodeAddr, worker string,
	taintedOnly bool,
	targetStates []string,
) (string, map[string]any) {
	arguments := map[string]any{}
	if namespace != "" {
		arguments["namespace"] = namespace
	}
	if runID != "" {
		arguments["run_id"] = runID
	}
	if nodeAddr != "" {
		arguments["node_addr"] = nodeAddr
	}
	if worker != "" {
		arguments["process_id"] = worker
	}
	if taintedOnly {
		arguments["tainted_only"] = true
	}

	fine := make([]string, 0, len(names))
	for _, name := range names {
		if name != eventControlAggregate {
			fine = append(fine, name)
		}
	}
	// --node can only ever match node-scoped occurrences, so an explicitly selected aggregate is
	// resolved to exactly that catalogue subset. Keeping only the names selected alongside the
	// aggregate would build a subscription the server can never satisfy - it filters every node
	// occurrence out by name - while dropping event_names entirely is just as wrong in the other
	// direction: decision events also carry a node_addr, so an address match would satisfy the watch
	// with an event the contract says --node never selects.
	if nodeAddr != "" && containsEventName(names, eventControlAggregate) {
		fine = nodeScopedEventNames()
	}

	if len(names) == 1 && names[0] != eventControlAggregate && len(targetStates) == 0 {
		return names[0], arguments
	}
	if len(targetStates) > 0 {
		arguments["target_states"] = targetStates
	}
	if len(fine) > 0 {
		arguments["event_names"] = fine
	}
	return eventControlAggregate, arguments
}
