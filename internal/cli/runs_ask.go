package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/spf13/cobra"
)

// The CLI intentionally mirrors the frozen sidecar wire contract instead of importing the worker
// daemon package: `internal/cli` must stay a thin, independently testable consumer of the documented
// REST + WebSocket protocol (see internal/cli/events_cmd.go for the same rationale).
const (
	sidecarEventsTopic = "sofa.node.sidecar"

	sidecarKindTurnStarted    = "sidecar.turn_started"
	sidecarKindDelta          = "sidecar.delta"
	sidecarKindReasoningDelta = "sidecar.reasoning_delta"
	sidecarKindToolStart      = "sidecar.tool_start"
	sidecarKindToolComplete   = "sidecar.tool_complete"
	sidecarKindTurnCompleted  = "sidecar.turn_completed"
	sidecarKindTurnFailed     = "sidecar.turn_failed"
	sidecarKindSessionClosed  = "sidecar.session_closed"

	sidecarRoleWork = "work"
	sidecarRoleQC   = "qc"
)

// sidecarEvent mirrors daemon.SidecarEvent as published on the `sofa.node.sidecar` topic.
type sidecarEvent struct {
	RunID            string `json:"run_id"`
	NodeAddr         string `json:"node_addr"`
	Epoch            uint64 `json:"epoch"`
	SidecarSessionID string `json:"sidecar_session_id"`
	SourceRole       string `json:"source_role"`
	SourceSessionID  string `json:"source_session_id"`
	TurnID           string `json:"turn_id"`
	Kind             string `json:"kind"`
	Text             string `json:"text"`
	ToolCallID       string `json:"tool_call_id"`
	ToolName         string `json:"tool_name"`
	Error            string `json:"error"`
}

// sidecarAskRequest is the POST body of the sidecar-ask endpoint.
type sidecarAskRequest struct {
	Question    string `json:"question"`
	SessionRole string `json:"session_role"`
	Reset       bool   `json:"reset"`
}

// sidecarAskAccepted is the 202 body returned by the sidecar-ask endpoint.
type sidecarAskAccepted struct {
	TurnID           string `json:"turn_id"`
	SidecarSessionID string `json:"sidecar_session_id"`
	SourceRole       string `json:"source_role"`
	SourceSessionID  string `json:"source_session_id"`
}

// sidecarRoleCapability mirrors one entry of the status `roles` projection.
type sidecarRoleCapability struct {
	Role                string `json:"role"`
	SupportsSessionFork bool   `json:"supports_session_fork"`
}

// sidecarActiveSession mirrors the status `active` projection.
type sidecarActiveSession struct {
	SidecarSessionID string `json:"sidecar_session_id"`
	SourceRole       string `json:"source_role"`
	SourceSessionID  string `json:"source_session_id"`
}

// sidecarTurnRecord mirrors one entry of the status `turns` projection.
type sidecarTurnRecord struct {
	TurnID   string `json:"turn_id"`
	Status   string `json:"status"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Error    string `json:"error"`
}

// sidecarAskStatus mirrors GET /sidecar-ask. Unknown member fields are ignored so the CLI keeps
// working when the daemon adds projection detail.
type sidecarAskStatus struct {
	Running   bool                    `json:"running"`
	Supported bool                    `json:"supported"`
	Roles     []sidecarRoleCapability `json:"roles"`
	Active    *sidecarActiveSession   `json:"active"`
	Turns     []sidecarTurnRecord     `json:"turns"`
}

// sidecarCloseResult mirrors DELETE /sidecar-ask.
type sidecarCloseResult struct {
	Closed bool `json:"closed"`
}

// sidecarFrame couples the decoded event with the untouched payload so `--json` can re-emit the
// daemon's event verbatim as NDJSON without inventing CLI-only fields.
type sidecarFrame struct {
	raw json.RawMessage
	ev  sidecarEvent
}

// runsAskSettings carries the complete flag surface of `sofa runs ask`.
type runsAskSettings struct {
	Role      string
	Reset     bool
	Reasoning bool
	Status    bool
	Close     bool
	JSON      bool
	Timeout   time.Duration
}

func usageErrorf(format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...)}
}

func newRunsAskCommand(opts Options) *cobra.Command {
	var (
		cf clientFlags
		as runsAskSettings
	)
	command := &cobra.Command{
		Use:   "ask <run_id> <node_id> [question]",
		Short: "Ask a read-only sidecar session about one node, streaming the answer",
		Long: "Ask a throwaway, read-only sidecar session a question about a single node. The command " +
			"subscribes to the `sofa.node.sidecar` WebSocket topic before submitting the question, so " +
			"the first streamed delta can never be lost. Use --status to inspect capability/history " +
			"and --close to drop the cached session.",
		Args: usageArgs(cobra.RangeArgs(1, 3)),
		RunE: func(command *cobra.Command, args []string) error {
			return runRunsAsk(command, opts, cf, as, args)
		},
	}
	bindClientFlags(command, &cf)
	command.Flags().StringVar(&as.Role, "role", sidecarRoleWork, "source session role: work or qc")
	command.Flags().BoolVar(&as.Reset, "reset", false, "drop the cached sidecar session before asking")
	command.Flags().BoolVar(&as.Reasoning, "reasoning", false, "mirror the model's reasoning stream to stderr")
	command.Flags().BoolVar(&as.Status, "status", false, "show sidecar capability and turn history instead of asking")
	command.Flags().BoolVar(&as.Close, "close", false, "close the cached sidecar session instead of asking")
	command.Flags().BoolVar(&as.JSON, "json", false, "emit matching events / responses as JSON (NDJSON when streaming)")
	command.Flags().DurationVar(&as.Timeout, "timeout", 0, "maximum time to wait for the turn to complete (0 = no limit)")
	return command
}

func runRunsAsk(command *cobra.Command, opts Options, cf clientFlags, as runsAskSettings, args []string) error {
	mode, err := validateRunsAsk(as, args, command.Flags().Changed)
	if err != nil {
		return err
	}

	client, err := newAPIClient(cf, opts)
	if err != nil {
		return err
	}

	ctx := command.Context()
	if as.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, as.Timeout)
		defer cancel()
	}

	path := sidecarAskPath(args[0], args[1])
	switch mode {
	case runsAskModeStatus:
		return runRunsAskStatus(ctx, client, command.OutOrStdout(), path, as.JSON)
	case runsAskModeClose:
		return runRunsAskClose(ctx, client, command.OutOrStdout(), path, as.JSON)
	default:
		question := strings.TrimSpace(args[2])
		role := strings.ToLower(strings.TrimSpace(as.Role))
		return runRunsAskStream(ctx, client, command, path, args[0], question, role, as)
	}
}

// runsAskMode is the resolved operating mode of the command.
type runsAskMode uint8

const (
	runsAskModeQuestion runsAskMode = iota
	runsAskModeStatus
	runsAskModeClose
)

// validateRunsAsk enforces the strict positional/flag mutual exclusion before any HTTP request is
// issued, so a mis-typed command can never mutate a worker session.
func validateRunsAsk(as runsAskSettings, args []string, changed func(string) bool) (runsAskMode, error) {
	hasQuestion := len(args) == 3
	if as.Status && as.Close {
		return 0, usageErrorf("--status and --close are mutually exclusive")
	}
	if hasQuestion && (as.Status || as.Close) {
		return 0, usageErrorf("a question cannot be combined with --status or --close")
	}
	if (as.Status || as.Close) && changed("reset") {
		return 0, usageErrorf("--reset is only valid when asking a question")
	}
	if (as.Status || as.Close) && changed("role") {
		return 0, usageErrorf("--role is only valid when asking a question")
	}
	switch {
	case as.Status:
		return runsAskModeStatus, nil
	case as.Close:
		return runsAskModeClose, nil
	}
	if !hasQuestion {
		return 0, usageErrorf("a question is required unless --status or --close is set")
	}
	if strings.TrimSpace(args[2]) == "" {
		return 0, usageErrorf("question must not be blank")
	}
	switch strings.ToLower(strings.TrimSpace(as.Role)) {
	case sidecarRoleWork, sidecarRoleQC:
	default:
		return 0, usageErrorf("invalid --role %q (expected work or qc)", as.Role)
	}
	return runsAskModeQuestion, nil
}

func sidecarAskPath(runID, nodeAddr string) string {
	return "/api/v1/runs/" + url.PathEscape(runID) + "/nodes/" + url.PathEscape(nodeAddr) + "/sidecar-ask"
}

func sidecarEventsPath(runID string) string {
	q := url.Values{}
	q.Set("run_id", runID)
	q.Set("topics", sidecarEventsTopic)
	return "/api/v1/ws?" + q.Encode()
}

// runRunsAskStatus renders the sidecar capability/history projection.
func runRunsAskStatus(ctx context.Context, client *apiClient, stdout io.Writer, path string, jsonOutput bool) error {
	raw, err := client.getBytes(ctx, path)
	if err != nil {
		return mapSidecarError(err)
	}
	if jsonOutput {
		return writeJSONDocument(stdout, raw)
	}
	var status sidecarAskStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return fmt.Errorf("decode sidecar status: %w", err)
	}
	_, _ = fmt.Fprintf(stdout, "running=%t\nsupported=%t\n", status.Running, status.Supported)
	for _, role := range status.Roles {
		_, _ = fmt.Fprintf(stdout, "role %s supports_session_fork=%t\n", role.Role, role.SupportsSessionFork)
	}
	if active := status.Active; active != nil {
		_, _ = fmt.Fprintf(stdout, "active sidecar_session_id=%s source_role=%s source_session_id=%s\n",
			active.SidecarSessionID, active.SourceRole, active.SourceSessionID)
	}
	for _, turn := range status.Turns {
		_, _ = fmt.Fprintf(stdout, "turn %s status=%s question=%q\n", turn.TurnID, turn.Status, turn.Question)
		if turn.Answer != "" {
			_, _ = fmt.Fprintf(stdout, "  answer: %s\n", turn.Answer)
		}
		if turn.Error != "" {
			_, _ = fmt.Fprintf(stdout, "  error: %s\n", turn.Error)
		}
	}
	return nil
}

// runRunsAskClose drops the cached sidecar session for one node.
func runRunsAskClose(ctx context.Context, client *apiClient, stdout io.Writer, path string, jsonOutput bool) error {
	var raw json.RawMessage
	if err := client.doJSON(ctx, http.MethodDelete, path, nil, &raw); err != nil {
		return mapSidecarError(err)
	}
	if jsonOutput {
		return writeJSONDocument(stdout, raw)
	}
	var result sidecarCloseResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("decode sidecar close response: %w", err)
	}
	_, _ = fmt.Fprintf(stdout, "closed=%t\n", result.Closed)
	return nil
}

// runRunsAskStream implements the no-race Subscribe-Before-Send ask flow.
func runRunsAskStream(
	ctx context.Context,
	client *apiClient,
	command *cobra.Command,
	path, runID, question, role string,
	as runsAskSettings,
) error {
	stdout := command.OutOrStdout()
	stderr := command.ErrOrStderr()

	wsCtx, wsCancel := context.WithCancel(ctx)
	defer wsCancel()

	frames := make(chan sidecarFrame, 256)
	conn, wsErr := client.dialWS(wsCtx, sidecarEventsPath(runID))
	if wsErr != nil {
		return fmt.Errorf("subscribe to %s before asking: %w", sidecarEventsTopic, wsErr)
	}
	// The command is exiting, so drop the socket without a close handshake: waiting on a peer that is
	// not reading frames would stall the CLI for seconds after the turn already settled.
	defer func() { _ = conn.CloseNow() }()
	go readSidecarFrames(wsCtx, conn, frames)

	var accepted sidecarAskAccepted
	body := sidecarAskRequest{Question: question, SessionRole: role, Reset: as.Reset}
	if err := client.doJSON(ctx, http.MethodPost, path, body, &accepted); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return wrapSidecarContextError(ctxErr)
		}
		return mapSidecarError(err)
	}

	printer := &sidecarPrinter{
		stdout: stdout, stderr: stderr, jsonOutput: as.JSON, reasoning: as.Reasoning,
	}
	for {
		select {
		case <-ctx.Done():
			return wrapSidecarContextError(ctx.Err())
		case frame, ok := <-frames:
			if !ok {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return wrapSidecarContextError(ctxErr)
				}
				return reconcileSidecarTurn(ctx, client, stdout, path, accepted.TurnID, printer)
			}
			if frame.ev.TurnID != accepted.TurnID {
				continue
			}
			done, err := printer.handle(frame)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
		}
	}
}

// readSidecarFrames unwraps the outer server envelope into the sidecar event and forwards matching
// frames into a buffered channel. It must be started before the POST so no first packet can race.
func readSidecarFrames(ctx context.Context, conn *websocket.Conn, frames chan<- sidecarFrame) {
	defer close(frames)
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var envelope server.WSEvent
		if err := json.Unmarshal(data, &envelope); err != nil {
			continue
		}
		if envelope.Topic != "" && envelope.Topic != sidecarEventsTopic {
			continue
		}
		var ev sidecarEvent
		if err := json.Unmarshal(envelope.Payload, &ev); err != nil {
			continue
		}
		select {
		case frames <- sidecarFrame{raw: envelope.Payload, ev: ev}:
		case <-ctx.Done():
			return
		}
	}
}

// sidecarPrinter renders one matching turn's event stream.
type sidecarPrinter struct {
	stdout     io.Writer
	stderr     io.Writer
	jsonOutput bool
	reasoning  bool
	// printed tracks the answer bytes that already reached stdout, so turn_completed can backfill a
	// suffix dropped by backpressure without ever duplicating text.
	printed string
}

// handle renders one event and reports whether the turn reached a terminal state.
func (p *sidecarPrinter) handle(frame sidecarFrame) (bool, error) {
	ev := frame.ev
	if p.jsonOutput {
		if err := writeJSONLine(p.stdout, frame.raw); err != nil {
			return false, err
		}
	} else {
		switch ev.Kind {
		case sidecarKindDelta:
			if err := p.writeDelta(ev.Text); err != nil {
				return false, err
			}
		case sidecarKindReasoningDelta:
			if p.reasoning {
				if _, err := io.WriteString(p.stderr, ev.Text); err != nil {
					return false, err
				}
			}
		case sidecarKindToolStart:
			_, _ = fmt.Fprintf(p.stderr, "[tool] %s started\n", ev.ToolName)
		case sidecarKindToolComplete:
			_, _ = fmt.Fprintf(p.stderr, "[tool] %s finished\n", ev.ToolName)
		}
	}

	switch ev.Kind {
	case sidecarKindTurnCompleted:
		if !p.jsonOutput {
			if err := p.backfill(ev.Text); err != nil {
				return false, err
			}
		}
		return true, nil
	case sidecarKindTurnFailed:
		detail := strings.TrimSpace(ev.Text)
		if detail == "" {
			detail = strings.TrimSpace(ev.Error)
		}
		if detail == "" {
			detail = "no detail reported"
		}
		if !p.jsonOutput {
			_, _ = fmt.Fprintln(p.stderr)
		}
		return false, fmt.Errorf("sidecar turn %s failed: %s", ev.TurnID, detail)
	case sidecarKindSessionClosed:
		if !p.jsonOutput {
			_, _ = fmt.Fprintln(p.stderr)
		}
		return false, fmt.Errorf("sidecar session closed before turn %s completed", ev.TurnID)
	}
	return false, nil
}

func (p *sidecarPrinter) writeDelta(text string) error {
	if text == "" {
		return nil
	}
	if _, err := io.WriteString(p.stdout, text); err != nil {
		return err
	}
	p.printed += text
	return nil
}

// backfill appends the suffix of the authoritative final answer that streamed deltas did not deliver.
func (p *sidecarPrinter) backfill(final string) error {
	switch {
	case final == "" || final == p.printed:
		return nil
	case p.printed == "":
		return p.writeDelta(final)
	case strings.HasPrefix(final, p.printed):
		return p.writeDelta(final[len(p.printed):])
	default:
		// The deltas did not form a prefix of the final answer (a dropped middle chunk). Writing the
		// tail without a known shared prefix would duplicate text, so the authoritative stream wins
		// only when it is strictly longer and the caller can re-run with --json.
		return nil
	}
}

// reconcileSidecarTurn issues exactly one GET after an unexpected WS close and settles from the
// persisted turn record instead of losing the answer.
func reconcileSidecarTurn(
	ctx context.Context,
	client *apiClient,
	stdout io.Writer,
	path, turnID string,
	printer *sidecarPrinter,
) error {
	raw, err := client.getBytes(ctx, path)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return wrapSidecarContextError(ctxErr)
		}
		return fmt.Errorf("sidecar event stream closed before turn %s completed: %w", turnID, mapSidecarError(err))
	}
	var status sidecarAskStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return fmt.Errorf("sidecar event stream closed before turn %s completed and the status response was unreadable: %w", turnID, err)
	}
	for _, turn := range status.Turns {
		if turn.TurnID != turnID {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(turn.Status)) {
		case "completed", "succeeded", "success":
			if printer.jsonOutput {
				return nil
			}
			return printer.backfill(turn.Answer)
		case "failed", "error":
			detail := strings.TrimSpace(turn.Error)
			if detail == "" {
				detail = "no detail reported"
			}
			return fmt.Errorf("sidecar turn %s failed: %s", turnID, detail)
		}
		return fmt.Errorf("sidecar event stream closed while turn %s was still %s", turnID, turn.Status)
	}
	return fmt.Errorf("sidecar event stream closed before turn %s was recorded", turnID)
}

// mapSidecarError converts coded REST rejections into usage errors so scripts can branch on exit
// code 2, while 503 and transport failures stay generic failures.
func mapSidecarError(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
			return &usageError{err: apiErr}
		}
	}
	return err
}

// wrapSidecarContextError maps an expired --timeout to the frozen 124 exit code.
func wrapSidecarContextError(ctxErr error) error {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return &timeoutError{err: fmt.Errorf("timed out waiting for the sidecar turn to complete: %w", ctxErr)}
	}
	return ctxErr
}

func writeJSONDocument(w io.Writer, raw []byte) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		trimmed = "{}"
	}
	_, err := io.WriteString(w, trimmed+"\n")
	return err
}

func writeJSONLine(w io.Writer, raw []byte) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	_, err := io.WriteString(w, trimmed+"\n")
	return err
}
