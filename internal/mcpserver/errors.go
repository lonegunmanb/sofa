package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// CodeForbidden is the JSON-RPC application code of a refused write. It matches the MCP design's
	// `-32024 Forbidden`, which a client can distinguish from a generic InvalidParams failure.
	CodeForbidden int64 = -32024
	// CodeResourceExhausted is the JSON-RPC application code of a tripped opt-in runaway fuse.
	CodeResourceExhausted int64 = -32025
)

// ProtocolError is a write refusal that must reach the client as a top-level JSON-RPC `error` object
// with structured `data`, not as a `CallToolResult{IsError:true}` business text. The SDK's typed tool
// wrapper turns an ordinary handler error into a successful JSON-RPC response, so every write tool
// converts this carrier through [toJSONRPCError] at its return site.
type ProtocolError struct {
	Code    int64
	Message string
	Data    map[string]any
}

// Error implements error.
func (e *ProtocolError) Error() string {
	if e == nil {
		return "mcpserver: protocol error"
	}
	return e.Message
}

// NewForbiddenError reports a write that would cross the MCP capability ceiling, for example
// overwriting a variable that is sensitive at the global or namespace tier.
func NewForbiddenError(kind, name string) *ProtocolError {
	return &ProtocolError{
		Code:    CodeForbidden,
		Message: fmt.Sprintf("sensitive %s %q cannot be written over MCP", kind, name),
		Data:    map[string]any{"kind": kind, "name": name},
	}
}

// NewOperatorOnlyError reports a write tool that requires an authenticated operator principal.
func NewOperatorOnlyError(tool string) *ProtocolError {
	return &ProtocolError{
		Code:    CodeForbidden,
		Message: fmt.Sprintf("tool %q requires an authenticated operator session", tool),
		Data:    map[string]any{"kind": "operator", "tool": tool},
	}
}

// NewForbiddenScopeError reports a cross-scope sensitive shadowing attempt, naming both the scope
// that already declares the variable sensitive and the scope the caller tried to write.
func NewForbiddenScopeError(name, sensitiveScope, targetScope string) *ProtocolError {
	return &ProtocolError{
		Code: CodeForbidden,
		Message: fmt.Sprintf(
			"variable %q is sensitive in scope %q and cannot be written in scope %q over MCP",
			name, sensitiveScope, targetScope),
		Data: map[string]any{
			"kind":            "variable",
			"name":            name,
			"sensitive_scope": sensitiveScope,
			"target_scope":    targetScope,
		},
	}
}

// NewSystemPausedError reports a refused mutation because the durable global pause lock is active.
func NewSystemPausedError(reason string) *ProtocolError {
	message := "system is globally paused; resume the system before starting or resuming runs"
	if reason != "" {
		message = fmt.Sprintf("system is globally paused (%s); resume the system first", reason)
	}
	return &ProtocolError{
		Code:    CodeForbidden,
		Message: message,
		Data:    map[string]any{"error_code": "SYSTEM_PAUSED", "error": message},
	}
}

// NewFuseError reports a tripped opt-in runaway fuse. The payload field names are frozen by the
// Stage 8 contract (`limit`, `max`, `current`).
func NewFuseError(limit string, max, current int) *ProtocolError {
	return &ProtocolError{
		Code:    CodeResourceExhausted,
		Message: fmt.Sprintf("mcp fuse %s exceeded (max %d, current %d)", limit, max, current),
		Data: map[string]any{
			"error":   fmt.Sprintf("server: mcp fuse %s exceeded (max %d, current %d)", limit, max, current),
			"limit":   limit,
			"max":     max,
			"current": current,
		},
	}
}

// toJSONRPCError converts a [*ProtocolError] into the SDK wire error. Every other error is returned
// untouched so ordinary handler failures keep their existing treatment.
func toJSONRPCError(err error) error {
	var protocolErr *ProtocolError
	if !errors.As(err, &protocolErr) || protocolErr == nil {
		return err
	}
	wire := &jsonrpc.Error{Code: protocolErr.Code, Message: protocolErr.Message}
	if len(protocolErr.Data) > 0 {
		if raw, marshalErr := json.Marshal(protocolErr.Data); marshalErr == nil {
			wire.Data = raw
		}
	}
	return wire
}

// protocolErrorMiddleware maps any [*ProtocolError] escaping a method handler onto a top-level
// JSON-RPC error. Tool handlers already convert at their return site because the SDK's typed tool
// wrapper would otherwise hide the sentinel inside a successful `CallToolResult`; this middleware is
// the safety net for every other method and for any future handler that forgets to convert.
func protocolErrorMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if err == nil {
			return res, nil
		}
		var protocolErr *ProtocolError
		if errors.As(err, &protocolErr) && protocolErr != nil {
			return nil, toJSONRPCError(err)
		}
		return res, err
	}
}
