package bridge

import (
	"bufio"
	"encoding/json"
	"fmt"
	nibsdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	"io"
	"strings"
)

// mcpProtocolVersion is the MCP revision the bridge advertises.
const mcpProtocolVersion = "2024-11-05"

// rpcRequest is an inbound JSON-RPC frame from codex.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// rpcError is a JSON-RPC error object.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// RunMCPStdio serves the sofa host tools as an MCP stdio server for codex.
func RunMCPStdio(socket string, in io.Reader, out io.Writer) error {
	return RunMCPStdioWithNamespace(socket, "", in, out)
}

func RunMCPStdioWithNamespace(socket, namespace string, in io.Reader, out io.Writer) error {
	reader := bufio.NewReaderSize(in, 1<<20)
	writer := bufio.NewWriter(out)
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			if handleErr := handleMCPLine(socket, namespace, []byte(trimmed), writer); handleErr != nil {
				return handleErr
			}
			if flushErr := writer.Flush(); flushErr != nil {
				return flushErr
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func handleMCPLine(socket, namespace string, line []byte, out *bufio.Writer) error {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return writeRPCError(out, nil, -32700, "parse error: "+err.Error())
	}
	if len(req.ID) == 0 {
		// Notification (e.g. notifications/initialized); nothing to answer.
		return nil
	}
	switch req.Method {
	case "initialize":
		return writeRPCResult(out, req.ID, map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": nibsdk.ResolveHostToolNamespace(namespace).Name(), "version": "1.0.0"},
		})
	case "ping":
		return writeRPCResult(out, req.ID, map[string]any{})
	case "tools/list":
		resp, err := call(socket, controlRequest{Op: "list_tools"})
		if err != nil {
			return writeRPCError(out, req.ID, -32603, err.Error())
		}
		tools := make([]map[string]any, 0)
		if resp.Tools != nil {
			tools = make([]map[string]any, 0, len(*resp.Tools))
			for _, tool := range *resp.Tools {
				schema := tool.InputSchema
				if len(schema) == 0 {
					schema = json.RawMessage(`{"type":"object","properties":{}}`)
				}
				tools = append(tools, map[string]any{
					"name":        tool.Name,
					"description": tool.Description,
					"inputSchema": schema,
				})
			}
		}
		return writeRPCResult(out, req.ID, map[string]any{"tools": tools})
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return writeRPCError(out, req.ID, -32602, "invalid tools/call params: "+err.Error())
		}
		resp, err := call(socket, controlRequest{Op: "call_tool", Tool: params.Name, Args: params.Arguments})
		if err != nil {
			return writeRPCResult(out, req.ID, map[string]any{
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
				"isError": true,
			})
		}
		text := decodeToolText(resp.Text)
		isError := resp.ResultType == 2 || resp.HandlerErr != ""
		if resp.HandlerErr != "" {
			text = resp.HandlerErr
		}
		return writeRPCResult(out, req.ID, map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isError,
		})
	case "resources/list":
		return writeRPCResult(out, req.ID, map[string]any{"resources": []any{}})
	case "prompts/list":
		return writeRPCResult(out, req.ID, map[string]any{"prompts": []any{}})
	default:
		return writeRPCError(out, req.ID, -32601, "method not found: "+req.Method)
	}
}

// decodeToolText unwraps the {"text": ...} envelope produced by the server.
func decodeToolText(raw string) string {
	if raw == "" {
		return ""
	}
	var envelope struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err == nil && envelope.Text != "" {
		return envelope.Text
	}
	return raw
}

func writeRPCResult(out *bufio.Writer, id json.RawMessage, result any) error {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	if err != nil {
		return err
	}
	_, err = out.Write(append(payload, '\n'))
	return err
}

func writeRPCError(out *bufio.Writer, id json.RawMessage, code int, message string) error {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   rpcError{Code: code, Message: message},
	})
	if err != nil {
		return err
	}
	if _, err := out.Write(append(payload, '\n')); err != nil {
		return fmt.Errorf("write mcp frame: %w", err)
	}
	return nil
}
