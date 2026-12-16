package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	serverproto "github.com/lonegunmanb/sofa-harness-codex/internal/serverproto"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

// Control-socket opcodes shared by the MCP stdio bridge and the hook bridge.
const (
	opListTools   = "list_tools"
	opCallTool    = "call_tool"
	opPreToolUse  = "pre_tool_use"
	opPostToolUse = "post_tool_use"
)

// controlRequest and controlResponse are the control-socket wire types.
type controlRequest = serverproto.Request

type controlTool = serverproto.Tool

type controlResponse = serverproto.Response

// broker serves bridge requests over a unix domain socket.
type broker struct {
	path string
	ln   net.Listener
	sess *session

	tempDir string
	mu      sync.Mutex
	closed  bool
}

// maxUnixSocketPath keeps a margin below the kernel's 108-byte sun_path limit.
const maxUnixSocketPath = 100

// startBroker creates the control socket for a session.
func startBroker(ctx context.Context, sess *session, dir string) (*broker, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create bridge dir: %w", err)
	}
	path := filepath.Join(dir, "control.sock")
	// The kernel limits unix socket paths to 108 bytes, and host-mounted filesystems
	// (e.g. Windows/WSL2 9p or virtiofs session stores) often reject AF_UNIX bind().
	// Fall back to a short-lived local temp directory in either case.
	listen := func(path string) (net.Listener, error) {
		return (&net.ListenConfig{}).Listen(ctx, "unix", path)
	}
	var tempDir string
	var ln net.Listener
	var err error
	if len(path) <= maxUnixSocketPath {
		ln, err = listen(path)
	}
	if ln == nil {
		short, mkErr := os.MkdirTemp("", "sofa-codex-")
		if mkErr != nil {
			if err != nil {
				return nil, fmt.Errorf("listen control socket: %w (fallback temp dir: %w)", err, mkErr)
			}
			return nil, fmt.Errorf("create short socket dir: %w", mkErr)
		}
		tempDir = short
		path = filepath.Join(short, "c.sock")
		ln, err = listen(path)
		if err != nil {
			_ = os.RemoveAll(tempDir)
			return nil, fmt.Errorf("listen control socket: %w", err)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, fmt.Errorf("chmod control socket: %w", err)
	}
	b := &broker{path: path, ln: ln, sess: sess, tempDir: tempDir}
	go b.serve()
	return b, nil
}

// Path returns the control socket path.
func (b *broker) Path() string { return b.path }

func (b *broker) serve() {
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			b.mu.Lock()
			closed := b.closed
			b.mu.Unlock()
			if closed {
				return
			}
			return
		}
		go b.handle(conn)
	}
}

func (b *broker) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(24 * time.Hour))
	reader := bufio.NewReaderSize(conn, 1<<20)
	writer := bufio.NewWriter(conn)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			return
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			resp := b.dispatch([]byte(trimmed))
			payload, marshalErr := json.Marshal(resp)
			if marshalErr != nil {
				return
			}
			if _, writeErr := writer.Write(append(payload, '\n')); writeErr != nil {
				return
			}
			if flushErr := writer.Flush(); flushErr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (b *broker) dispatch(raw []byte) controlResponse {
	var req controlRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return controlResponse{Error: "invalid control frame: " + err.Error()}
	}
	switch req.Op {
	case opListTools:
		return controlResponse{Tools: b.sess.hostToolList()}
	case opCallTool:
		return b.sess.callHostTool(req)
	case opPreToolUse:
		return b.sess.gateTool(ctxBackground, req)
	case opPostToolUse:
		return b.sess.afterTool(ctxBackground, req)
	default:
		return controlResponse{Error: "unknown op " + req.Op}
	}
}

// Close stops accepting connections and removes the socket.
func (b *broker) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.mu.Unlock()
	err := b.ln.Close()
	_ = os.Remove(b.path)
	if b.tempDir != "" {
		_ = os.RemoveAll(b.tempDir)
	}
	return err
}

// ctxBackground is used for bridge dispatches; the per-call timeout is applied
// by the session using its own context.
var ctxBackground = context.Background()

// hostToolPrefix is codex's MCP namespacing for the sofa bridge server.
const hostToolPrefix = "mcp__sofa__"

// isHostTool reports whether toolName addresses a host tool through the sofa
// MCP bridge. Host tools bypass PreToolUse/PostToolUse by contract.
func isHostTool(toolName string) bool {
	return strings.HasPrefix(toolName, hostToolPrefix)
}

func toolCategoryFromControl(raw string) harnessv1.ToolCategory {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case serverproto.ToolCategoryRead:
		return harnessv1.ToolCategory_TOOL_CATEGORY_READ
	case serverproto.ToolCategoryWrite:
		return harnessv1.ToolCategory_TOOL_CATEGORY_WRITE
	case serverproto.ToolCategoryExec:
		return harnessv1.ToolCategory_TOOL_CATEGORY_EXEC
	default:
		return harnessv1.ToolCategory_TOOL_CATEGORY_UNSPECIFIED
	}
}
