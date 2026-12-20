// Command fakecodex is a deterministic, zero-network stand-in for `codex
// app-server`. It speaks the same line-delimited JSON-RPC dialect as the real
// CLI so the harness can be exercised end to end (unit tests and the slice-132
// E2E contract) without credentials or a real model.
//
// Scripting knobs (all optional):
//
//	SOFA_FAKE_TURN=stream|error|slow|server-request|interrupt|write|mcp
//	SOFA_FAKE_MCP_TOOL        override the protocol tool the mcp mode calls
//	SOFA_FAKE_ECHO_CONFIG=1   report the received -c overrides in the turn text
//	SOFA_FAKE_WRITE=rel/path=content;other.txt=content
//	                          create files in the working directory during the
//	                          turn so Work/gatekeeper/QC pipelines see a diff
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	fakeVersion   = "fake-codex/0.174.0"
	threadID      = "thread-fake"
	turnID        = "turn-fake"
	messageItemID = "msg-1"
	execItemID    = "item-1"
)

// frame is the wire shape used in both directions: codex app-server omits the
// `jsonrpc` member entirely.
type frame struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *wireError      `json:"error,omitempty"`
}

type wireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type writer struct {
	mu  sync.Mutex
	out *bufio.Writer
}

func (w *writer) send(v any) {
	payload, err := json.Marshal(v)
	if err != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.out.Write(append(payload, '\n'))
	_ = w.out.Flush()
}

func (w *writer) reply(id json.RawMessage, result any) {
	payload, err := json.Marshal(result)
	if err != nil {
		return
	}
	w.send(frame{ID: id, Result: payload})
}

func (w *writer) fail(id json.RawMessage, code int, message string) {
	w.send(frame{ID: id, Error: &wireError{Code: code, Message: message}})
}

func (w *writer) notify(method string, params any) {
	w.send(frame{Method: method, Params: mustJSON(params)})
}

func mustJSON(v any) json.RawMessage {
	payload, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return payload
}

func main() {
	args := os.Args[1:]
	for _, arg := range args {
		if arg == "--version" || arg == "-V" || arg == "version" {
			fmt.Println(fakeVersion)
			return
		}
	}
	// The harness always launches `codex app-server`; anything else is a
	// protocol misuse the harness must never rely on.
	if len(args) > 0 && args[0] != "app-server" {
		fmt.Fprintf(os.Stderr, "fakecodex: unsupported subcommand %q\n", args[0])
		os.Exit(2)
	}

	w := &writer{out: bufio.NewWriter(os.Stdout)}
	in := bufio.NewReader(os.Stdin)
	c := &conn{w: w, cfgOverrides: collectOverrides(args)}
	c.serve(in)
}

// collectOverrides records `-c key=value` CLI overrides so tests can assert the
// host-trust and MCP-disable flags reached the child process.
func collectOverrides(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" && i+1 < len(args) {
			out = append(out, args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(args[i], "-c=") {
			out = append(out, strings.TrimPrefix(args[i], "-c="))
		}
	}
	sort.Strings(out)
	return out
}

type conn struct {
	w            *writer
	cfgOverrides []string
	pending      map[string]chan frame
	mu           sync.Mutex
	// turnText is the prompt the host sent for the current turn, kept so the
	// MCP mode can pick the protocol tool the prompt advertises.
	turnText string
}

func (c *conn) serve(in *bufio.Reader) {
	c.pending = map[string]chan frame{}
	for {
		line, err := in.ReadBytes('\n')
		if trimmed := strings.TrimSpace(string(line)); trimmed != "" {
			c.handle([]byte(trimmed))
		}
		if err != nil {
			if err != io.EOF {
				fmt.Fprintf(os.Stderr, "fakecodex: read: %v\n", err)
			}
			return
		}
	}
}

func (c *conn) handle(line []byte) {
	var f frame
	if err := json.Unmarshal(line, &f); err != nil {
		return
	}
	// A frame with an id and no method is a reply to a server-initiated request.
	if f.Method == "" {
		c.deliver(f)
		return
	}
	if len(f.ID) == 0 {
		return
	}
	switch f.Method {
	case "initialize":
		c.w.reply(f.ID, map[string]any{
			"userAgent": fakeVersion,
			"capabilities": map[string]any{
				"experimentalApi": true,
			},
		})
	case "thread/start":
		c.w.reply(f.ID, map[string]any{
			"thread":         map[string]any{"id": threadID},
			"model":          "fake-model",
			"modelProvider":  providerFromOverrides(c.cfgOverrides),
			"cwd":            mustCwd(),
			"approvalPolicy": "never",
		})
	case "thread/resume":
		var params struct {
			ThreadID string `json:"threadId"`
		}
		_ = json.Unmarshal(f.Params, &params)
		if params.ThreadID == "thread-gone" {
			c.w.fail(f.ID, -32600, "thread not found: "+params.ThreadID)
			return
		}
		c.w.reply(f.ID, map[string]any{"thread": map[string]any{"id": params.ThreadID}})
	case "turn/start":
		c.turnText = turnInputText(f.Params)
		c.w.reply(f.ID, map[string]any{
			"turn": map[string]any{"id": turnID, "status": "inProgress"},
		})
		go c.scriptTurn()
	case "turn/interrupt":
		c.w.reply(f.ID, map[string]any{})
	case "thread/loaded/list":
		c.w.reply(f.ID, map[string]any{"data": []any{}})
	default:
		c.w.fail(f.ID, -32601, "method not found: "+f.Method)
	}
}

// writeScriptedFiles materialises SOFA_FAKE_WRITE entries so deterministic
// end-to-end pipelines can observe a real workspace diff and real artifacts.
func writeScriptedFiles() {
	for _, entry := range strings.Split(os.Getenv("SOFA_FAKE_WRITE"), ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		path, content, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		path = strings.ReplaceAll(strings.TrimSpace(path), "\\", "/")
		if strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
			continue
		}
		if dir := dirOf(path); dir != "" {
			_ = os.MkdirAll(dir, 0o755)
		}
		body := strings.ReplaceAll(content, "\\n", "\n")
		_ = os.WriteFile(path, []byte(body), 0o644)
	}
}

// turnInputText flattens the turn/start input items into one searchable string.
func turnInputText(params json.RawMessage) string {
	var payload struct {
		Input []struct {
			Text string `json:"text"`
		} `json:"input"`
	}
	if err := json.Unmarshal(params, &payload); err != nil {
		return ""
	}
	parts := make([]string, 0, len(payload.Input))
	for _, item := range payload.Input {
		parts = append(parts, item.Text)
	}
	return strings.Join(parts, "\n")
}

func dirOf(path string) string {
	if idx := strings.LastIndex(path, "/"); idx > 0 {
		return path[:idx]
	}
	return ""
}

func providerFromOverrides(overrides []string) string {
	for _, override := range overrides {
		if value, ok := strings.CutPrefix(override, "model_provider="); ok {
			return strings.Trim(value, `"`)
		}
	}
	return "sofa"
}

func mustCwd() string {
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return "/tmp"
}

func (c *conn) deliver(f frame) {
	c.mu.Lock()
	ch := c.pending[string(f.ID)]
	delete(c.pending, string(f.ID))
	c.mu.Unlock()
	if ch != nil {
		ch <- f
	}
}

// request sends a server-initiated request and waits for the client's reply,
// mirroring codex's elicitations and approval prompts.
func (c *conn) request(id string, method string, params any) *frame {
	// Key on the raw JSON id: clients echo the exact bytes they received.
	rawID := json.RawMessage(fmt.Sprintf("%q", id))
	ch := make(chan frame, 1)
	c.mu.Lock()
	c.pending[string(rawID)] = ch
	c.mu.Unlock()
	c.w.send(frame{ID: rawID, Method: method, Params: mustJSON(params)})
	select {
	case reply := <-ch:
		return &reply
	case <-time.After(10 * time.Second):
		return nil
	}
}

func (c *conn) scriptTurn() {
	switch os.Getenv("SOFA_FAKE_TURN") {
	case "error":
		c.w.notify("turn/completed", map[string]any{
			"threadId": threadID,
			"turn": map[string]any{
				"id": turnID, "status": "failed",
				"error": map[string]any{"message": "401 Unauthorized: invalid api key"},
			},
		})
		return
	case "slow":
		time.Sleep(1500 * time.Millisecond)
		c.completeTurn("")
		return
	case "interrupt":
		time.Sleep(2 * time.Second)
		c.completeTurn("interrupted")
		return
	case "write":
		writeScriptedFiles()
		c.completeTurn("wrote scripted files")
		return
	case "mcp":
		// Drive the real MCP bridge the plugin advertises in CODEX_HOME
		// config.toml, so the pipeline sees genuine sofa protocol tools.
		text := c.runMCPTurn()
		diagnostic("turn=" + text)
		c.completeTurn(text)
		return
	case "server-request":
		// Prove the client answers server-initiated requests instead of hanging.
		reply := c.request("srv-1", "mcpServer/elicitation/request", map[string]any{
			"serverName": "alpha", "message": "pick a value",
			"requestedSchema": map[string]any{"type": "object"},
		})
		text := "no reply"
		if reply != nil {
			text = string(reply.Result)
			if reply.Error != nil {
				text = "error: " + reply.Error.Message
			}
		}
		c.completeTurn("elicitation=" + text)
		return
	}

	c.w.notify("item/started", map[string]any{
		"threadId": threadID, "turnId": turnID,
		"item": map[string]any{"id": execItemID, "type": "commandExecution",
			"command": json.RawMessage(`["ls","-la"]`), "status": "inProgress"},
	})
	c.w.notify("item/agentMessage/delta", map[string]any{
		"threadId": threadID, "turnId": turnID, "itemId": messageItemID, "delta": "Hello",
	})
	c.w.notify("item/agentMessage/delta", map[string]any{
		"threadId": threadID, "turnId": turnID, "itemId": messageItemID, "delta": " world",
	})
	c.w.notify("thread/tokenUsage/updated", map[string]any{
		"threadId": threadID, "turnId": turnID,
		"tokenUsage": map[string]any{"last_token_usage": map[string]any{
			"inputTokens": 11, "outputTokens": 2, "totalTokens": 13}},
	})
	c.w.notify("item/completed", map[string]any{
		"threadId": threadID, "turnId": turnID,
		"item": map[string]any{"id": messageItemID, "type": "agentMessage", "text": "Hello world"},
	})
	c.w.notify("item/completed", map[string]any{
		"threadId": threadID, "turnId": turnID,
		"item": map[string]any{"id": execItemID, "type": "commandExecution",
			"command": json.RawMessage(`["ls","-la"]`), "status": "completed",
			"output": json.RawMessage(`{"exitCode":0}`)},
	})
	c.completeTurn("")
}

func (c *conn) completeTurn(extraText string) {
	text := "Hello world"
	switch {
	case extraText != "":
		text = extraText
	case os.Getenv("SOFA_FAKE_ECHO_CONFIG") == "1":
		text = "overrides=" + strings.Join(c.cfgOverrides, ";")
	}
	c.w.notify("item/completed", map[string]any{
		"threadId": threadID, "turnId": turnID,
		"item": map[string]any{"id": messageItemID, "type": "agentMessage", "text": text},
	})
	c.w.notify("turn/completed", map[string]any{
		"threadId": threadID,
		"turn":     map[string]any{"id": turnID, "status": "completed"},
	})
}
