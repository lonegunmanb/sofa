// Package serverproto holds the control-socket wire types shared by the
// harness server and its bridge helper processes.
package serverproto

import "encoding/json"

// Request is a bridge-to-plugin control message.
type Request struct {
	Op        string          `json:"op"`
	Tool      string          `json:"tool,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	HookID    string          `json:"hook_id,omitempty"`
	Args      json.RawMessage `json:"args,omitempty"`
	Succeeded *bool           `json:"succeeded,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// Tool describes a host tool for MCP discovery.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// Response is a plugin-to-bridge control reply.
type Response struct {
	Tools       []Tool          `json:"tools,omitempty"`
	ResultType  int32           `json:"result_type,omitempty"`
	Text        string          `json:"text,omitempty"`
	HandlerErr  string          `json:"handler_error,omitempty"`
	Allow       bool            `json:"allow,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	Context     string          `json:"additional_context,omitempty"`
	UpdatedArgs json.RawMessage `json:"updated_args,omitempty"`
	OK          bool            `json:"ok,omitempty"`
	Error       string          `json:"error,omitempty"`
}
