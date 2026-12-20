package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// runMCPTurn drives the sofa MCP bridge the plugin advertises through
// CODEX_HOME/config.toml, then reports the tool result as the turn text. This
// keeps the deterministic harness honest: the sofa host tools must arrive over
// the documented namespaced MCP stdio command, not a test-only shortcut.
func (c *conn) runMCPTurn() string {
	// Surface the -c payload so tests can assert host-mode overrides (rogue MCP
	// disabling, hook bridge) reached the CLI without rewriting config.toml.
	diagnostic("cfg=" + strings.Join(c.cfgOverrides, ";"))
	tool, argsJSON := c.mcpCall()
	// Only the write-capable Work phase edits the tree; QC runs read-only.
	if tool != "sofa_qc_submit_verdict" {
		writeScriptedFiles()
	}
	command, args, err := bundledMCPCommand()
	if err != nil {
		return "mcp: " + err.Error()
	}
	client, err := startMCPClient(command, args)
	if err != nil {
		return "mcp start: " + err.Error()
	}
	defer client.close()

	if err := client.initialize(); err != nil {
		return "mcp initialize: " + err.Error()
	}
	tools, err := client.listTools()
	if err != nil {
		return "mcp tools/list: " + err.Error()
	}
	if !containsString(tools, tool) {
		return fmt.Sprintf("mcp: tool %q missing from %v", tool, tools)
	}
	text, err := client.callTool(tool, argsJSON)
	if err != nil {
		diagnostic(fmt.Sprintf("tools=%v tool=%s call error: %v", tools, tool, err))
		return "mcp tools/call: " + err.Error()
	}
	diagnostic(fmt.Sprintf("tools=%v tool=%s text=%q", tools, tool, text))
	return "tools=" + strings.Join(tools, ",") + " " + tool + "=" + text
}

// diagnostic records a trace when SOFA_FAKE_DUMP names a writable file, which
// makes protocol failures observable from pipelines that swallow turn text.
func diagnostic(message string) {
	path := strings.TrimSpace(os.Getenv("SOFA_FAKE_DUMP"))
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	fmt.Fprintln(file, message)
}

// mcpCall picks the protocol tool the current prompt advertises. A Work prompt
// names sofa_complete_work and a QC prompt names sofa_qc_submit_verdict, so the
// deterministic harness ends each phase through the real sofa protocol instead
// of a hardcoded tool.
func (c *conn) mcpCall() (string, string) {
	c.mu.Lock()
	prompt := c.turnText
	c.mu.Unlock()
	tool := strings.TrimSpace(os.Getenv("SOFA_FAKE_MCP_TOOL"))
	args := strings.TrimSpace(os.Getenv("SOFA_FAKE_MCP_ARGS"))
	if tool != "" {
		if args == "" {
			args = `{}`
		}
		return tool, args
	}
	if strings.Contains(prompt, "sofa_qc_submit_verdict") {
		return "sofa_qc_submit_verdict", `{"decision":"pass","summary":"no open issues"}`
	}
	return "sofa_complete_work", `{"summary":"scripted work complete"}`
}

// bundledMCPCommand reads the plugin's MCP bridge server section from the
// active CODEX_HOME config without assuming a particular namespace name.
func bundledMCPCommand() (string, []string, error) {
	home := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if home == "" {
		return "", nil, fmt.Errorf("CODEX_HOME is not set")
	}
	raw, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		return "", nil, fmt.Errorf("read config.toml: %w", err)
	}
	type serverSection struct {
		command string
		args    []string
	}
	sections := map[string]*serverSection{}
	var current *serverSection
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			current = nil
			if strings.HasPrefix(line, "[mcp_servers.") && strings.HasSuffix(line, "]") && !strings.HasPrefix(line, "[[") {
				key := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "[mcp_servers."), "]"))
				current = &serverSection{}
				sections[key] = current
			}
			continue
		}
		if current == nil || line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "command":
			current.command = unquote(strings.TrimSpace(value))
		case "args":
			current.args = parseStringArray(strings.TrimSpace(value))
		}
	}
	for _, section := range sections {
		if section.command != "" && containsString(section.args, "--mcp-stdio-bridge") {
			return section.command, section.args, nil
		}
	}
	return "", nil, fmt.Errorf("config.toml has no MCP bridge server command")
}

func unquote(value string) string {
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		return strings.ReplaceAll(value[1:len(value)-1], `\"`, `"`)
	}
	return value
}

// parseStringArray decodes the TOML array of strings the plugin renders.
func parseStringArray(value string) []string {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
		return nil
	}
	value = strings.TrimSpace(value[1 : len(value)-1])
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		out = append(out, unquote(strings.TrimSpace(part)))
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// mcpClient is a minimal line-delimited JSON-RPC MCP client.
type mcpClient struct {
	cmd    *exec.Cmd
	stdin  *bufio.Writer
	stdout *bufio.Scanner
	nextID int
}

func startMCPClient(command string, args []string) (*mcpClient, error) {
	cmd := exec.Command(command, args...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	return &mcpClient{cmd: cmd, stdin: bufio.NewWriter(stdin), stdout: scanner, nextID: 1}, nil
}

func (c *mcpClient) close() {
	_ = c.stdin.Flush()
	_ = c.cmd.Process.Kill()
	_ = c.cmd.Wait()
}

func (c *mcpClient) send(method string, params any) (json.RawMessage, error) {
	id := c.nextID
	c.nextID++
	payload := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if _, err := c.stdin.Write(append(encoded, '\n')); err != nil {
		return nil, err
	}
	if err := c.stdin.Flush(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if !c.stdout.Scan() {
			if err := c.stdout.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("bridge closed stdout")
		}
		var reply struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *rpcError       `json:"error"`
		}
		if err := json.Unmarshal(c.stdout.Bytes(), &reply); err != nil {
			continue
		}
		if len(reply.ID) == 0 {
			continue
		}
		if reply.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, reply.Error.Message)
		}
		return reply.Result, nil
	}
	return nil, fmt.Errorf("%s: timed out", method)
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *mcpClient) initialize() error {
	_, err := c.send("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "fakecodex", "version": fakeVersion},
	})
	if err != nil {
		return err
	}
	notification, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	if err != nil {
		return err
	}
	if _, err := c.stdin.Write(append(notification, '\n')); err != nil {
		return err
	}
	return c.stdin.Flush()
}

func (c *mcpClient) listTools() ([]string, error) {
	raw, err := c.send("tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var payload struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(payload.Tools))
	for _, tool := range payload.Tools {
		names = append(names, tool.Name)
	}
	return names, nil
}

func (c *mcpClient) callTool(name string, argsJSON string) (string, error) {
	var args json.RawMessage
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "", fmt.Errorf("decode SOFA_FAKE_MCP_ARGS: %w", err)
	}
	raw, err := c.send("tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	var payload struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", err
	}
	texts := make([]string, 0, len(payload.Content))
	for _, item := range payload.Content {
		texts = append(texts, item.Text)
	}
	out := strings.Join(texts, " ")
	if payload.IsError {
		return "isError: " + out, nil
	}
	return out, nil
}
