package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// This file is the stdio bridge of slice 120. It is deliberately a frame-level JSON-RPC proxy
// instead of an `mcp.Server`: the control plane serves `events/*` outside the SDK method table and
// owns the whole 18-tool catalogue, so re-registering a second SDK server here would have to
// duplicate both and would silently drift. Forwarding raw frames keeps the surface 1:1.

const (
	// bridgeNotifyBuffer is the depth of the diagnostics channel. Diagnostics are advisory, so a
	// slow stderr consumer must never block protocol forwarding.
	bridgeNotifyBuffer = 16
	// maxRelayBodyBytes bounds a single non-streaming response body. It matches the largest payload
	// the control plane can produce for tools/list plus a generous margin.
	maxRelayBodyBytes = 32 << 20
	// remoteConnectTimeout bounds a single remote handshake attempt. A refused connection fails
	// immediately, so this only ever caps a black-holed address.
	remoteConnectTimeout = 5 * time.Second
	// internalErrorCode is the standard JSON-RPC internal-error code.
	internalErrorCode = -32603
)

// LocalTool describes one bridge-local MCP tool that is merged into the remote catalogue.
type LocalTool struct {
	Name        string
	Title       string
	Description string
	InputSchema map[string]any
	ReadOnly    bool
}

// LocalToolResult is the outcome of a local tool call. IsError becomes the MCP `isError` flag, so a
// validation failure is reported as a well-formed tool result carrying diagnostics instead of a
// transport-level JSON-RPC error the model cannot read.
type LocalToolResult struct {
	Payload any
	IsError bool
}

// RemoteCaller lets a local tool call back into the remote MCP session, for instance to mint the
// single-use `.sofaplan` upload ticket that `sofa_local_apply` streams to.
type RemoteCaller interface {
	CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error)
}

// LocalToolProvider supplies and executes the bridge-local tools.
type LocalToolProvider interface {
	LocalTools() []LocalTool
	CallLocalTool(ctx context.Context, name string, args json.RawMessage, remote RemoteCaller) (LocalToolResult, error)
}

// InvalidParamsError marks a local tool failure that must surface as JSON-RPC -32602. The workspace
// path fence uses it so an escape attempt is never mistaken for an operational tool failure.
type InvalidParamsError struct {
	Message string
}

func (e *InvalidParamsError) Error() string {
	if e == nil {
		return "invalid params"
	}
	return e.Message
}

// NewInvalidParamsError builds a -32602 marker for the local tool bridge.
func NewInvalidParamsError(format string, args ...any) *InvalidParamsError {
	return &InvalidParamsError{Message: fmt.Sprintf(format, args...)}
}

// StdioBridgeConfig configures a `sofa mcp stdio` bridge.
type StdioBridgeConfig struct {
	// Endpoint is the absolute remote Streamable HTTP URL, including the /mcp path.
	Endpoint string
	// Token is the optional bearer credential sent with every forwarded request.
	Token string
	// HTTPClient defaults to a client with no overall timeout, so long-lived event streams are not
	// severed mid-flight.
	HTTPClient *http.Client
	In         io.Reader
	Out        io.Writer
	Err        io.Writer
	// LocalAuthoring registers the provider's tools and degrades a missing remote to a local only
	// handshake instead of failing startup.
	LocalAuthoring bool
	Provider       LocalToolProvider
}

// StdioBridge forwards newline-delimited JSON-RPC frames between a local stdio transport and the
// remote `/mcp` endpoint over Streamable HTTP.
type StdioBridge struct {
	endpoint   string
	authHeader string
	client     *http.Client
	in         io.Reader
	out        io.Writer
	errOut     io.Writer

	localAuthoring bool
	provider       LocalToolProvider

	outMu sync.Mutex

	remoteMu       sync.Mutex
	remoteReady    bool
	sessionID      string
	protocolVer    string
	initParams     json.RawMessage
	nextID         atomic.Int64
	clientInitSeen bool

	notify chan string
	wg     sync.WaitGroup
}

// NewStdioBridge validates the configuration and returns a bridge ready to Run.
func NewStdioBridge(cfg StdioBridgeConfig) (*StdioBridge, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		return nil, errors.New("mcpserver: stdio bridge endpoint is required")
	}
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		return nil, fmt.Errorf("mcpserver: stdio bridge endpoint %q must be an absolute http(s) URL", endpoint)
	}
	if cfg.In == nil {
		return nil, errors.New("mcpserver: stdio bridge input is required")
	}
	if cfg.Out == nil {
		return nil, errors.New("mcpserver: stdio bridge output is required")
	}
	if cfg.LocalAuthoring && cfg.Provider == nil {
		return nil, errors.New("mcpserver: stdio bridge local authoring requires a tool provider")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Transport: http.DefaultTransport}
	}
	errOut := cfg.Err
	if errOut == nil {
		errOut = io.Discard
	}
	b := &StdioBridge{
		endpoint:       endpoint,
		client:         client,
		in:             cfg.In,
		out:            cfg.Out,
		errOut:         errOut,
		localAuthoring: cfg.LocalAuthoring,
		provider:       cfg.Provider,
		notify:         make(chan string, bridgeNotifyBuffer),
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		b.authHeader = "Bearer " + token
	}
	return b, nil
}

// Run pumps frames until the local transport reaches EOF or ctx is cancelled.
func (b *StdioBridge) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	if !b.localAuthoring {
		if err := b.probe(runCtx); err != nil {
			b.drainNotifications()
			return err
		}
	}

	notifyDone := make(chan struct{})
	go func() {
		defer close(notifyDone)
		for {
			select {
			case <-runCtx.Done():
				return
			case line, ok := <-b.notify:
				if !ok {
					return
				}
				_, _ = fmt.Fprintln(b.errOut, line)
			}
		}
	}()

	reader := bufio.NewReaderSize(b.in, 64<<10)
	for {
		line, readErr := readBridgeLine(reader)
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			b.dispatch(runCtx, trimmed)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			cancel()
			close(b.notify)
			<-notifyDone
			return fmt.Errorf("read stdio frame: %w", readErr)
		}
	}

	// Cancelling is what terminates the long-lived event streams a client never closed explicitly.
	cancel()
	close(b.notify)
	b.waitForwarders(2 * time.Second)
	<-notifyDone
	return nil
}

// waitForwarders gives in-flight relays a bounded window to finish their final write.
func (b *StdioBridge) waitForwarders(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (b *StdioBridge) drainNotifications() {
	for {
		select {
		case line := <-b.notify:
			_, _ = fmt.Fprintln(b.errOut, line)
		default:
			return
		}
	}
}

func (b *StdioBridge) logf(format string, args ...any) {
	select {
	case b.notify <- fmt.Sprintf(format, args...):
	default:
	}
}

// readBridgeLine reads one newline-delimited frame without imposing a line length limit, since a
// tools/list response easily exceeds a default scanner buffer.
func readBridgeLine(reader *bufio.Reader) ([]byte, error) {
	var buf bytes.Buffer
	for {
		chunk, err := reader.ReadBytes('\n')
		if len(chunk) > 0 {
			buf.Write(chunk)
		}
		if err != nil {
			return buf.Bytes(), err
		}
		if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
			return buf.Bytes(), nil
		}
	}
}

type bridgeFrame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (b *StdioBridge) dispatch(ctx context.Context, frame []byte) {
	var req bridgeFrame
	if err := json.Unmarshal(frame, &req); err != nil {
		b.writeError(nil, invalidRequestCode, "Invalid Request: malformed JSON-RPC frame")
		return
	}
	if strings.TrimSpace(req.Method) == "" {
		// A client-to-server response for a server-initiated request is opaque to the bridge.
		b.forwardAsync(ctx, frame, req.ID, true)
		return
	}
	switch {
	case req.Method == "initialize":
		b.handleInitialize(ctx, frame, req)
	case b.localAuthoring && req.Method == "notifications/initialized":
		// The remote session, when it exists, already received the bridge's own notification.
		b.clientInitSeen = true
	case b.localAuthoring && req.Method == "tools/list":
		b.handleToolsList(ctx, req.ID)
	case b.localAuthoring && req.Method == "tools/call" && isLocalToolName(localToolName(req.Params)):
		b.handleLocalToolCall(ctx, req.ID, req.Params)
	default:
		b.forwardAsync(ctx, frame, req.ID, req.ID != nil)
	}
}

func localToolName(params json.RawMessage) string {
	var p struct {
		Name string `json:"name"`
	}
	if len(params) == 0 {
		return ""
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return ""
	}
	return p.Name
}

func isLocalToolName(name string) bool {
	return strings.HasPrefix(name, "sofa_local_")
}

// handleInitialize answers the handshake. In transparent mode the frame is relayed verbatim so the
// remote session captures the real `clientInfo`; in local-authoring mode the handshake is synthesized
// locally and the remote session (when it is reachable at all) is established lazily with the very
// same params, which is what preserves `clientInfo.name` end to end.
func (b *StdioBridge) handleInitialize(ctx context.Context, frame []byte, req bridgeFrame) {
	if !b.localAuthoring {
		if err := b.forwardSync(ctx, frame, req.ID); err != nil {
			b.writeError(req.ID, internalErrorCode, err.Error())
		}
		return
	}
	if len(req.Params) > 0 {
		b.initParams = append(json.RawMessage(nil), req.Params...)
	}
	result := map[string]any{
		"protocolVersion": requestedProtocolVersion(req.Params),
		"capabilities": map[string]any{
			"tools":      map[string]any{"listChanged": false},
			"extensions": map[string]any{EventsExtension: eventsExtensionSettings()},
			"experimental": map[string]any{
				EventsExtension: eventsExtensionSettings(),
			},
		},
		"serverInfo": map[string]any{
			"name":    ServerName + "-local-authoring",
			"title":   "sofa local authoring bridge",
			"version": Version,
		},
		"instructions": "Local authoring tools compile the workspace with the same planner as `sofa plan`. " +
			"Every path argument is confined to the configured workspace root.",
	}
	b.writeResult(req.ID, result)
}

func requestedProtocolVersion(params json.RawMessage) string {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(params) > 0 && json.Unmarshal(params, &p) == nil && strings.TrimSpace(p.ProtocolVersion) != "" {
		return strings.TrimSpace(p.ProtocolVersion)
	}
	return "2025-06-18"
}

// handleToolsList merges the remote catalogue with the local descriptors. Offline, only the three
// pure-local tools are advertised: `sofa_local_apply` cannot work without a remote ticket.
func (b *StdioBridge) handleToolsList(ctx context.Context, id json.RawMessage) {
	tools := make([]map[string]any, 0, 22)
	remoteOK := false
	if err := b.ensureRemote(ctx); err != nil {
		b.logf("sofa mcp stdio: remote MCP endpoint unavailable, serving local tools only: %v", err)
	} else if remoteTools, err := b.remoteTools(ctx); err != nil {
		b.logf("sofa mcp stdio: remote tools/list failed, serving local tools only: %v", err)
	} else {
		remoteOK = true
		tools = append(tools, remoteTools...)
	}
	for _, tool := range b.provider.LocalTools() {
		if !remoteOK && tool.Name == "sofa_local_apply" {
			continue
		}
		tools = append(tools, toolDescriptor(tool))
	}
	b.writeResult(id, map[string]any{"tools": tools})
}

func toolDescriptor(tool LocalTool) map[string]any {
	schema := tool.InputSchema
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
	}
	return map[string]any{
		"name":        tool.Name,
		"title":       tool.Title,
		"description": tool.Description,
		"inputSchema": schema,
		"annotations": map[string]any{"readOnlyHint": tool.ReadOnly},
	}
}

// remoteTools proxies `tools/list` on the bridge-owned remote session and returns its raw catalogue.
func (b *StdioBridge) remoteTools(ctx context.Context) ([]map[string]any, error) {
	result, err := b.callRemote(ctx, "tools/list", nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(result, &payload); err != nil {
		return nil, fmt.Errorf("decode remote tools/list: %w", err)
	}
	return payload.Tools, nil
}

func (b *StdioBridge) handleLocalToolCall(ctx context.Context, id, params json.RawMessage) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		b.writeError(id, invalidParamsCode, "Invalid params: malformed tools/call params")
		return
	}
	args := p.Arguments
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	// A local tool may take a while (compile, upload), so it must not block the frame reader.
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		result, err := b.provider.CallLocalTool(ctx, p.Name, args, b)
		if err != nil {
			var invalid *InvalidParamsError
			if errors.As(err, &invalid) {
				b.writeError(id, invalidParamsCode, "Invalid params: "+invalid.Error())
				return
			}
			if errors.Is(err, context.Canceled) {
				b.writeError(id, internalErrorCode, err.Error())
				return
			}
			b.writeToolResult(id, LocalToolResult{Payload: map[string]any{"error": err.Error()}, IsError: true})
			return
		}
		b.writeToolResult(id, result)
	}()
}

func (b *StdioBridge) writeToolResult(id json.RawMessage, result LocalToolResult) {
	payload := result.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		b.writeError(id, internalErrorCode, fmt.Sprintf("encode tool result: %v", err))
		return
	}
	_ = b.writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(bridgeIDOrNull(id)),
		"result": map[string]any{
			"content":           []map[string]any{{"type": "text", "text": string(encoded)}},
			"structuredContent": payload,
			"isError":           result.IsError,
		},
	})
}

// probe fails startup when the remote endpoint is unreachable in transparent mode.
func (b *StdioBridge) probe(ctx context.Context) error {
	probeCtx, cancel := context.WithTimeout(ctx, remoteConnectTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodHead, b.endpoint, nil)
	if err != nil {
		return fmt.Errorf("build remote MCP probe: %w", err)
	}
	b.applyHeaders(req)
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("connect to remote MCP endpoint %s: %w", b.endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("connect to remote MCP endpoint %s: endpoint not found (404)", b.endpoint)
	}
	return nil
}

func (b *StdioBridge) applyHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	// Every request advertises both media types: any of them may answer with an event stream.
	req.Header.Set("Accept", "application/json, text/event-stream")
	if b.authHeader != "" {
		req.Header.Set("Authorization", b.authHeader)
	}
	b.remoteMu.Lock()
	session := b.sessionID
	version := b.protocolVer
	b.remoteMu.Unlock()
	if session != "" {
		req.Header.Set(sessionIDHeader, session)
	}
	if version != "" {
		req.Header.Set("MCP-Protocol-Version", version)
	}
}

func (b *StdioBridge) currentSession() string {
	b.remoteMu.Lock()
	defer b.remoteMu.Unlock()
	return b.sessionID
}

// captureSession records the session id and negotiated protocol version a response revealed.
func (b *StdioBridge) captureSession(resp *http.Response, body []byte) {
	if resp == nil {
		return
	}
	b.remoteMu.Lock()
	defer b.remoteMu.Unlock()
	if id := strings.TrimSpace(resp.Header.Get(sessionIDHeader)); id != "" && id != b.sessionID {
		b.sessionID = id
	}
	if version := negotiatedVersion(body); version != "" {
		b.protocolVer = version
	}
}

func negotiatedVersion(body []byte) string {
	var envelope struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if len(body) == 0 || json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	return strings.TrimSpace(envelope.Result.ProtocolVersion)
}

// ensureRemote establishes the bridge-owned remote session exactly once. In transparent mode the
// client already performed the handshake, so this only reports whether it completed.
func (b *StdioBridge) ensureRemote(ctx context.Context) error {
	if !b.localAuthoring {
		if b.currentSession() == "" {
			return fmt.Errorf("remote MCP session is not initialized")
		}
		return nil
	}
	b.remoteMu.Lock()
	defer b.remoteMu.Unlock()
	if b.remoteReady {
		return nil
	}
	params := b.initParams
	if len(params) == 0 {
		params = json.RawMessage(fmt.Sprintf(
			`{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":%q,"version":%q}}`,
			ServerName, Version))
	}
	connectCtx, cancel := context.WithTimeout(ctx, remoteConnectTimeout)
	defer cancel()
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      b.nextBridgeID(),
		"method":  "initialize",
		"params":  json.RawMessage(params),
	})
	if err != nil {
		return fmt.Errorf("encode remote initialize: %w", err)
	}
	req, err := http.NewRequestWithContext(connectCtx, http.MethodPost, b.endpoint, bytes.NewReader(frame)) //nolint:tmgocheck // remoteMu intentionally serializes one-shot MCP session initialization handshake
	if err != nil {
		return fmt.Errorf("build remote initialize: %w", err)
	}
	b.applyHeadersLocked(req)
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("connect to remote MCP endpoint %s: %w", b.endpoint, err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRelayBodyBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("read remote initialize: %w", readErr)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("remote MCP initialize failed: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if id := strings.TrimSpace(resp.Header.Get(sessionIDHeader)); id != "" {
		b.sessionID = id
	}
	if version := negotiatedVersion(body); version != "" {
		b.protocolVer = version
	}
	if b.sessionID == "" {
		return fmt.Errorf("remote MCP initialize returned no %s header", sessionIDHeader)
	}
	initialized := []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	req, err = http.NewRequestWithContext(connectCtx, http.MethodPost, b.endpoint, bytes.NewReader(initialized)) //nolint:tmgocheck // remoteMu intentionally serializes one-shot MCP session initialization handshake
	if err != nil {
		return fmt.Errorf("build remote initialized notification: %w", err)
	}
	b.applyHeadersLocked(req)
	resp, err = b.client.Do(req)
	if err != nil {
		return fmt.Errorf("send remote initialized notification: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	b.remoteReady = true
	return nil
}

// applyHeadersLocked is applyHeaders for a caller already holding remoteMu.
func (b *StdioBridge) applyHeadersLocked(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if b.authHeader != "" {
		req.Header.Set("Authorization", b.authHeader)
	}
	if b.sessionID != "" {
		req.Header.Set(sessionIDHeader, b.sessionID)
	}
	if b.protocolVer != "" {
		req.Header.Set("MCP-Protocol-Version", b.protocolVer)
	}
}

func (b *StdioBridge) nextBridgeID() string {
	return fmt.Sprintf("sofa-bridge-%d", b.nextID.Add(1))
}

// CallTool performs one bridge-owned tool call on the remote session and returns its structured
// payload. It is the RemoteCaller handed to local tools, so `sofa_local_apply` mints its upload
// ticket on the very same session the client is using.
func (b *StdioBridge) CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("mcpserver: tool name is required")
	}
	if err := b.ensureRemote(ctx); err != nil {
		return nil, err
	}
	arguments := args
	if arguments == nil {
		arguments = map[string]any{}
	}
	return b.callRemote(ctx, "tools/call", map[string]any{"name": name, "arguments": arguments})
}

// callRemote posts a bridge-owned request and returns its `result` object.
func (b *StdioBridge) callRemote(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	id := b.nextBridgeID()
	frame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		frame["params"] = params
	}
	payload, err := json.Marshal(frame)
	if err != nil {
		return nil, fmt.Errorf("encode remote %s: %w", method, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build remote %s: %w", method, err)
	}
	b.applyHeaders(req)
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call remote MCP %s on %s: %w", method, b.endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		result, sseErr := readStreamResult(resp.Body, id)
		return result, sseErr
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRelayBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read remote %s response: %w", method, err)
	}
	b.captureSession(resp, body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("remote MCP %s failed: %s: %s", method, resp.Status, strings.TrimSpace(string(body)))
	}
	return decodeRPCResult(method, body)
}

// readStreamResult drains an event stream until the response frame for id arrives.
func readStreamResult(body io.Reader, id string) (json.RawMessage, error) {
	reader := bufio.NewReader(body)
	var data bytes.Buffer
	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case trimmed == "":
			if data.Len() > 0 {
				payload := append([]byte(nil), data.Bytes()...)
				data.Reset()
				if matchesResponseID(payload, id) {
					return decodeRPCResult("stream response", payload)
				}
			}
		case strings.HasPrefix(trimmed, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
		}
		if err != nil {
			if data.Len() > 0 {
				payload := append([]byte(nil), data.Bytes()...)
				if matchesResponseID(payload, id) {
					return decodeRPCResult("stream response", payload)
				}
			}
			return nil, fmt.Errorf("remote MCP stream ended before the %s response arrived", id)
		}
	}
}

func matchesResponseID(payload []byte, id string) bool {
	var envelope struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(payload, &envelope) != nil || len(envelope.ID) == 0 {
		return false
	}
	var got string
	if json.Unmarshal(envelope.ID, &got) != nil {
		return false
	}
	return got == id
}

func decodeRPCResult(label string, body []byte) (json.RawMessage, error) {
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode remote %s response: %w", label, err)
	}
	if envelope.Error != nil {
		if envelope.Error.Message == "" {
			return nil, fmt.Errorf("remote %s failed with JSON-RPC error %d", label, envelope.Error.Code)
		}
		return nil, fmt.Errorf("remote %s failed: %s", label, envelope.Error.Message)
	}
	if len(envelope.Result) == 0 {
		return nil, fmt.Errorf("remote %s returned no result", label)
	}
	var result struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		return envelope.Result, nil //nolint:nilerr // unstructured remote results are returned raw by design
	}
	if result.IsError {
		text := "remote tool call failed"
		if len(result.Content) > 0 && strings.TrimSpace(result.Content[0].Text) != "" {
			text = result.Content[0].Text
		}
		return nil, errors.New(text)
	}
	if len(result.StructuredContent) > 0 && string(result.StructuredContent) != "null" {
		return result.StructuredContent, nil
	}
	if len(result.Content) > 0 && json.Valid([]byte(result.Content[0].Text)) {
		return json.RawMessage(result.Content[0].Text), nil
	}
	return envelope.Result, nil
}

// forwardSync relays a frame and waits for its response, so the session id is known before the next
// frame is dispatched.
func (b *StdioBridge) forwardSync(ctx context.Context, frame []byte, id json.RawMessage) error {
	return b.relay(ctx, frame, id, true)
}

// forwardAsync relays a frame in its own goroutine. This is what lets two `events/stream` requests
// stay open concurrently while multiplexing over the single stdout writer.
func (b *StdioBridge) forwardAsync(ctx context.Context, frame []byte, id json.RawMessage, expectResponse bool) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		if err := b.relay(ctx, frame, id, expectResponse); err != nil && ctx.Err() == nil && expectResponse {
			b.writeError(id, internalErrorCode, err.Error())
		}
	}()
}

func (b *StdioBridge) relay(ctx context.Context, frame []byte, id json.RawMessage, expectResponse bool) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.endpoint, bytes.NewReader(frame))
	if err != nil {
		return fmt.Errorf("build request for %s: %w", b.endpoint, err)
	}
	b.applyHeaders(req)
	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("forward to remote MCP endpoint %s: %w", b.endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		if session := strings.TrimSpace(resp.Header.Get(sessionIDHeader)); session != "" {
			b.captureSession(resp, nil)
		}
		return b.relayStream(ctx, resp.Body)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRelayBodyBytes))
	if readErr != nil {
		return fmt.Errorf("read remote response: %w", readErr)
	}
	b.captureSession(resp, body)
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		if resp.StatusCode >= 400 && expectResponse {
			return fmt.Errorf("remote MCP endpoint returned %s", resp.Status)
		}
		return nil
	}
	if json.Valid(trimmed) {
		return b.writeFrame(trimmed)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("remote MCP endpoint returned %s: %s", resp.Status, truncateForError(trimmed))
	}
	return fmt.Errorf("remote MCP endpoint returned a non JSON-RPC body: %s", truncateForError(trimmed))
}

func truncateForError(body []byte) string {
	const limit = 512
	if len(body) <= limit {
		return string(body)
	}
	return string(body[:limit]) + "..."
}

// relayStream forwards each SSE event payload as its own newline-delimited frame, preserving the
// `_meta["io.modelcontextprotocol/subscriptionId"]` the control plane already attached.
func (b *StdioBridge) relayStream(ctx context.Context, body io.Reader) error {
	reader := bufio.NewReader(body)
	var data bytes.Buffer
	flush := func() error {
		if data.Len() == 0 {
			return nil
		}
		payload := append([]byte(nil), data.Bytes()...)
		data.Reset()
		if !json.Valid(payload) {
			b.logf("sofa mcp stdio: dropped a non JSON stream payload")
			return nil
		}
		return b.writeFrame(payload)
	}
	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case trimmed == "":
			if flushErr := flush(); flushErr != nil {
				return flushErr
			}
		case strings.HasPrefix(trimmed, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
		}
		if err != nil {
			_ = flush()
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil //nolint:nilerr // EOF and context cancellation are the normal stream shutdown path
			}
			return fmt.Errorf("read remote event stream: %w", err)
		}
	}
}

// writeFrame serializes a single protocol frame. Every write goes through one mutex so concurrent
// streams can never interleave bytes on stdout.
func (b *StdioBridge) writeFrame(payload any) error {
	var raw []byte
	switch typed := payload.(type) {
	case []byte:
		raw = typed
	case json.RawMessage:
		raw = typed
	default:
		encoded, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode stdio frame: %w", err)
		}
		raw = encoded
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return fmt.Errorf("compact stdio frame: %w", err)
	}
	line := append(compact.Bytes(), '\n')
	b.outMu.Lock()
	defer b.outMu.Unlock()
	_, err := b.out.Write(line)
	return err
}

func (b *StdioBridge) writeResult(id json.RawMessage, result any) {
	_ = b.writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(bridgeIDOrNull(id)),
		"result":  result,
	})
}

func (b *StdioBridge) writeError(id json.RawMessage, code int, message string) {
	_ = b.writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(bridgeIDOrNull(id)),
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func bridgeIDOrNull(id json.RawMessage) string {
	trimmed := bytes.TrimSpace(id)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return "null"
	}
	return string(trimmed)
}
