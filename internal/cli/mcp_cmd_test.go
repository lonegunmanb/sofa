package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	mcpStdioTestToken = "stdio-bridge-token"
	mcpStdioTestRunID = "run_120"
	mcpStdioTestNode  = "worker.build"
	// mcpStdioAwaitTimeout bounds every frame wait. It is generous because a cold MCP handshake may
	// need to boot the Streamable HTTP session before the first frame round-trips.
	mcpStdioAwaitTimeout = 30 * time.Second
)

// ---------------------------------------------------------------------------
// Fake control-plane backend
// ---------------------------------------------------------------------------

// stdioFakeBackend implements only the boundary calls the bridge reaches. Embedding the interface
// makes any unexpected call panic instead of silently returning a zero value.
type stdioFakeBackend struct {
	server.Backend

	mu            sync.Mutex
	interjections []run.EnqueueInterjectionReq
	startCalls    []run.StartRunReq
	started       map[string]bool
}

func newStdioFakeBackend() *stdioFakeBackend {
	return &stdioFakeBackend{started: map[string]bool{}}
}

func (b *stdioFakeBackend) ListRuns(context.Context, *run.ListRunsReq) (*run.ListRunsResp, error) {
	return &run.ListRunsResp{}, nil
}

func (b *stdioFakeBackend) GetSystemPauseStatus(context.Context) (*run.SystemPauseResp, error) {
	return &run.SystemPauseResp{Paused: false}, nil
}

func (b *stdioFakeBackend) GetRunState(_ context.Context, runID string) (*run.GetRunStateResp, error) {
	if runID != mcpStdioTestRunID && !b.wasStarted(runID) {
		return nil, run.ErrRunNotFound
	}
	return &run.GetRunStateResp{
		RunID:     runID,
		Namespace: run.DefaultNamespace,
		Status:    run.RunStatusRunning,
		Nodes: []run.NodeRunSummary{{
			Address:          mcpStdioTestNode,
			CanonicalAddress: mcpStdioTestNode,
			Status:           run.StatusRunning,
		}},
	}, nil
}

func (b *stdioFakeBackend) wasStarted(runID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.started[runID]
}

func (b *stdioFakeBackend) GetNodeState(_ context.Context, _, nodeAddr string) (*run.GetNodeStateResp, error) {
	if nodeAddr != mcpStdioTestNode {
		return nil, run.ErrNodeNotFound
	}
	return &run.GetNodeStateResp{NodeAddr: nodeAddr, Status: run.StatusRunning, CurrentEpoch: 1}, nil
}

func (b *stdioFakeBackend) ListDecisions(context.Context, string, *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{}, nil
}

func (b *stdioFakeBackend) ListNodeTrapDecisions(context.Context, string, string) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{}, nil
}

func (b *stdioFakeBackend) EnqueueInterjection(_ context.Context, _, _ string, req *run.EnqueueInterjectionReq) (*run.EnqueueInterjectionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.interjections = append(b.interjections, *req)
	return &run.EnqueueInterjectionResp{
		ID:     fmt.Sprintf("interjection-%d", len(b.interjections)),
		Status: run.InterjectionStatusPending,
		Epoch:  1,
	}, nil
}

func (b *stdioFakeBackend) PreflightCheck(_ context.Context, req *config.PreflightCheckReq) (*config.PreflightCheckResp, error) {
	return &config.PreflightCheckResp{OK: true, MissingKeys: req.RequiredKeys[:0]}, nil
}

func (b *stdioFakeBackend) StartRun(_ context.Context, req *run.StartRunReq) (*run.StartRunResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.startCalls = append(b.startCalls, *req)
	if b.started[req.RunID] {
		return nil, fmt.Errorf("%w: run %q already exists", run.ErrRunConflict, req.RunID)
	}
	b.started[req.RunID] = true
	return &run.StartRunResp{Accepted: true, RunID: req.RunID, Status: run.RunStatusRunning}, nil
}

func (b *stdioFakeBackend) interjectionLog() []run.EnqueueInterjectionReq {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]run.EnqueueInterjectionReq(nil), b.interjections...)
}

func (b *stdioFakeBackend) startLog() []run.StartRunReq {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]run.StartRunReq(nil), b.startCalls...)
}

// ---------------------------------------------------------------------------
// stdio harness
// ---------------------------------------------------------------------------

// syncBuffer is a goroutine-safe writer: the bridge writes frames from several relays while the test
// scans them, so an unsynchronised buffer would be a data race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lines returns every complete newline-terminated frame seen so far. The trailing element is always
// dropped: it is either the empty string after the final newline or a frame still being written.
func (b *syncBuffer) lines() []string {
	raw := b.String()
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\n")
	return parts[:len(parts)-1]
}

// stdioSession drives `sofa mcp stdio` over in-memory pipes, so the transport under test is the real
// newline-delimited stdio stream rather than a method call.
type stdioSession struct {
	t      *testing.T
	out    *syncBuffer
	errOut *syncBuffer
	stdin  *io.PipeWriter
	done   chan struct{}
	code   int

	mu      sync.Mutex
	claimed map[string]bool
}

func newStdioSession(t *testing.T, args []string, opts cli.Options) *stdioSession {
	t.Helper()
	stdinReader, stdinWriter := io.Pipe()
	s := &stdioSession{
		t:       t,
		out:     &syncBuffer{},
		errOut:  &syncBuffer{},
		stdin:   stdinWriter,
		done:    make(chan struct{}),
		claimed: map[string]bool{},
	}
	go func() {
		s.code = cli.Run(t.Context(), args, stdinReader, s.out, s.errOut, opts)
		close(s.done)
	}()
	t.Cleanup(func() { _ = s.stdin.Close() })
	return s
}

// send writes one frame and does not wait for its response.
func (s *stdioSession) send(frame map[string]any) {
	s.t.Helper()
	encoded, err := json.Marshal(frame)
	require.NoError(s.t, err)
	_, err = s.stdin.Write(append(encoded, '\n'))
	require.NoError(s.t, err)
}

// awaitFrame blocks until an unclaimed frame matching pred arrives. Frames are matched on their raw
// JSON text, so two structurally identical notifications are still distinguishable.
func (s *stdioSession) awaitFrame(what string, pred func(map[string]any) bool) map[string]any {
	s.t.Helper()
	deadline := time.Now().Add(mcpStdioAwaitTimeout)
	for {
		s.mu.Lock()
		for _, raw := range s.out.lines() {
			if s.claimed[raw] {
				continue
			}
			var frame map[string]any
			if err := json.Unmarshal([]byte(raw), &frame); err != nil {
				continue
			}
			if !pred(frame) {
				continue
			}
			s.claimed[raw] = true
			s.mu.Unlock()
			return frame
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			s.t.Fatalf("timed out waiting for %s; stderr: %s; stdout: %s", what, s.errOut.String(), s.out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *stdioSession) awaitResponse(id int) map[string]any {
	s.t.Helper()
	return s.awaitFrame(fmt.Sprintf("response id %d", id), func(frame map[string]any) bool {
		return frame["method"] == nil && jsonID(frame["id"]) == id
	})
}

func (s *stdioSession) close() int {
	s.t.Helper()
	_ = s.stdin.Close()
	select {
	case <-s.done:
		return s.code
	case <-time.After(mcpStdioAwaitTimeout):
		s.t.Fatalf("sofa mcp stdio did not exit after stdin closed; stderr: %s", s.errOut.String())
		return cli.ExitFailure
	}
}

// jsonID renders a decoded JSON number id as an int so assertions never compare float64s.
func jsonID(value any) int {
	if f, ok := value.(float64); ok {
		return int(f)
	}
	return -1
}

// toolNames extracts the `result.tools[].name` list from a tools/list response.
func toolNames(t *testing.T, response map[string]any) []string {
	t.Helper()
	result, ok := response["result"].(map[string]any)
	require.True(t, ok, "tools/list response has no result object: %v", response)
	rawTools, ok := result["tools"].([]any)
	require.True(t, ok, "tools/list result has no tools array: %v", result)
	names := make([]string, 0, len(rawTools))
	for _, raw := range rawTools {
		tool, ok := raw.(map[string]any)
		require.True(t, ok)
		name, _ := tool["name"].(string)
		names = append(names, name)
	}
	return names
}

// structuredContent returns the structuredContent object of a tools/call result.
func structuredContent(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	result, ok := response["result"].(map[string]any)
	require.True(t, ok, "tools/call response has no result object: %v", response)
	content, ok := result["structuredContent"].(map[string]any)
	require.True(t, ok, "tools/call result has no structuredContent: %v", result)
	return content
}

// newStdioServer builds a real control plane on an MCP-capable HTTP handler. publicAddr mirrors what
// `sofa server` configures: a bare host:port with no scheme.
func newStdioServer(t *testing.T, backend server.Backend, publicAddr string) *server.Server {
	t.Helper()
	store, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	srv, err := server.New(server.Config{
		PublicAddr: publicAddr,
		APIToken:   mcpStdioTestToken,
		Backend:    backend,
		BlobStore:  store,
	})
	require.NoError(t, err)
	return srv
}

// stdioClientInfo is the identity the bridge must preserve end to end.
func stdioClientInfo() map[string]any {
	return map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "claude-code", "version": "2.1.0"},
	}
}

// ---------------------------------------------------------------------------
// US1 + US3: transparent remote bridge
// ---------------------------------------------------------------------------

func TestCLIMCPStdio_RemoteBridgePreservesClientNameAndStreamsEvents(t *testing.T) {
	backend := newStdioFakeBackend()
	srv := newStdioServer(t, backend, "127.0.0.1:0")
	httpServer := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(func() {
		httpServer.CloseClientConnections()
		httpServer.Close()
	})

	stdio := newStdioSession(t, []string{
		"mcp", "stdio",
		"--server", httpServer.URL,
		"--token", mcpStdioTestToken,
	}, cli.Options{WorkingDir: t.TempDir()})

	// 1. The handshake is relayed verbatim, so the control plane sees the real client identity.
	stdio.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": stdioClientInfo()})
	initResponse := stdio.awaitResponse(1)
	initResult, ok := initResponse["result"].(map[string]any)
	require.True(t, ok, "initialize response has no result: %v", initResponse)
	assert.Equal(t, "2025-06-18", initResult["protocolVersion"])
	serverInfo, ok := initResult["serverInfo"].(map[string]any)
	require.True(t, ok)
	assert.NotEmpty(t, serverInfo["name"])

	stdio.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})

	// 2. The remote catalogue is proxied 1:1 and no local-authoring tool leaks into it.
	stdio.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	names := toolNames(t, stdio.awaitResponse(2))
	assert.Contains(t, names, "sofa_list_runs")
	assert.Contains(t, names, "sofa_post_board_message")
	for _, name := range names {
		assert.False(t, strings.HasPrefix(name, "sofa_local_"),
			"transparent bridge must not advertise the local authoring tools, got %q", name)
	}

	// 3. A write tool round-trips on the session the bridge established.
	stdio.send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name": "sofa_post_board_message",
			"arguments": map[string]any{
				"run_id":    mcpStdioTestRunID,
				"node_addr": mcpStdioTestNode,
				"message":   "keep going, the bridge is transparent",
			},
		},
	})
	callResponse := stdio.awaitResponse(3)
	result, ok := callResponse["result"].(map[string]any)
	require.True(t, ok, "tools/call response has no result: %v", callResponse)
	assert.NotEqual(t, true, result["isError"], "board message must succeed: %v", callResponse)

	interjections := backend.interjectionLog()
	require.Len(t, interjections, 1)
	assert.Equal(t, "keep going, the bridge is transparent", interjections[0].Message)
	assert.Equal(t, session.CallerKindMCP, interjections[0].Source.Kind,
		"the forwarded handshake must keep the caller an MCP caller")
	assert.Equal(t, "claude-code", interjections[0].Source.ClientName,
		"the bridge must forward the client's own initialize params, not a substituted identity")

	// 4. Two event streams stay open concurrently and multiplex over the single stdout writer.
	for _, id := range []int{4, 5} {
		stdio.send(map[string]any{
			"jsonrpc": "2.0", "id": id, "method": "events/stream",
			"params": map[string]any{"name": "sofa.control.event", "heartbeatMs": 5000},
		})
	}
	isActive := func(frame map[string]any) bool { return frame["method"] == "notifications/events/active" }
	first := subscriptionID(t, stdio.awaitFrame("first events/stream activation", isActive))
	second := subscriptionID(t, stdio.awaitFrame("second events/stream activation", isActive))
	assert.NotEmpty(t, first)
	assert.NotEmpty(t, second)
	assert.NotEqual(t, first, second, "each request id must get its own subscription id")

	// 5. Stdout stays a pure protocol channel: every line is one valid JSON-RPC frame.
	frames := stdio.out.lines()
	require.NotEmpty(t, frames)
	for _, line := range frames {
		var frame map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &frame), "stdout line is not JSON: %q", line)
		assert.Equal(t, "2.0", frame["jsonrpc"], "stdout line is not a JSON-RPC frame: %q", line)
	}

	assert.Equal(t, cli.ExitSuccess, stdio.close())
}

// subscriptionID reads the SEP-3415 subscription id out of a stream notification's `_meta`.
func subscriptionID(t *testing.T, frame map[string]any) string {
	t.Helper()
	params, ok := frame["params"].(map[string]any)
	require.True(t, ok, "stream notification has no params: %v", frame)
	meta, ok := params["_meta"].(map[string]any)
	require.True(t, ok, "stream notification has no _meta: %v", frame)
	id, _ := meta["io.modelcontextprotocol/subscriptionId"].(string)
	return id
}

// ---------------------------------------------------------------------------
// US2 + US4: local authoring
// ---------------------------------------------------------------------------

// localAuthoringPlan is a self-contained configuration: it declares no environment reference, so the
// control plane's preflight admits the uploaded archive without any operator configuration.
const localAuthoringPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
  api_key  = "literal-token"
}

harness "scripted" {}

worker "build" {
  upstream      = source.project
  model         = "gpt-5-mini"
  system_prompt = "ship it"
}
`

func TestCLIMCPStdio_LocalAuthoringOfflineValidatePlanTicketApplyAndSymlinkGuard(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, "cfg")
	require.NoError(t, os.MkdirAll(cfgDir, 0o755))
	writeCLIFile(t, filepath.Join(cfgDir, "main.sofa.hcl"), localAuthoringPlan)

	// A sibling directory outside the workspace root is the escape target for the symlink fence.
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "escape")))

	// Reserve a loopback port and release it: the bridge starts while nothing listens there.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	serverURL := "http://" + addr

	stdio := newStdioSession(t, []string{
		"mcp", "stdio",
		"--server", serverURL,
		"--token", mcpStdioTestToken,
		"--local-authoring",
		"--workspace-root", root,
	}, cli.Options{WorkingDir: root})

	// 1. Offline the handshake is answered locally instead of failing startup.
	stdio.send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": stdioClientInfo()})
	initResponse := stdio.awaitResponse(1)
	initResult, ok := initResponse["result"].(map[string]any)
	require.True(t, ok, "local-authoring initialize must succeed offline: %v", initResponse)
	serverInfo, ok := initResult["serverInfo"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "sofa-local-authoring", serverInfo["name"],
		"the offline handshake must identify the local authoring bridge")

	// 2. Only the tools that can work without a control plane are advertised.
	names := toolNames(t, func() map[string]any {
		stdio.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
		return stdio.awaitResponse(2)
	}())
	assert.ElementsMatch(t, []string{"sofa_local_init", "sofa_local_validate", "sofa_local_plan"}, names,
		"offline local authoring must not advertise the ticket-only apply tool")

	// 3. Validation compiles the workspace with the real planner.
	stdio.send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "sofa_local_validate", "arguments": map[string]any{"dir": "cfg"}},
	})
	validated := structuredContent(t, stdio.awaitResponse(3))
	assert.Equal(t, true, validated["ok"])
	validateNodeCount := validated["node_count"]
	require.Positive(t, validateNodeCount, "validation must report the compiled node count")

	// 4. Plan writes a self-contained archive and reports its digest.
	stdio.send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name":      "sofa_local_plan",
			"arguments": map[string]any{"dir": "cfg", "out_path": "out/plan.sofaplan"},
		},
	})
	planned := structuredContent(t, stdio.awaitResponse(4))
	assert.Equal(t, true, planned["ok"])
	assert.Equal(t, filepath.Join(root, "out", "plan.sofaplan"), planned["plan_path"])
	assert.Equal(t, validateNodeCount, planned["node_count"], "plan and validate must agree on the graph")
	assert.Len(t, planned["plan_sha256"], 64, "the plan digest must be a hex SHA-256")
	info, statErr := os.Stat(filepath.Join(root, "out", "plan.sofaplan"))
	require.NoError(t, statErr, "the plan archive must exist on disk")
	assert.Positive(t, info.Size())

	// 5. Neither tool may leave a state directory behind in the workspace.
	_, stateErr := os.Stat(filepath.Join(cfgDir, ".sofa"))
	assert.ErrorIs(t, stateErr, os.ErrNotExist, "validate and plan must compile without mutating <dir>/.sofa")

	// 6. `sofa_local_init` creates the plugin lock the planner would otherwise reuse.
	stdio.send(map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": "sofa_local_init", "arguments": map[string]any{"dir": "cfg"}},
	})
	initialised := structuredContent(t, stdio.awaitResponse(5))
	assert.Equal(t, true, initialised["ok"], "init must succeed: %v", initialised)
	_, lockErr := os.Stat(filepath.Join(cfgDir, ".sofa", "plugins.lock.json"))
	assert.NoError(t, lockErr, "sofa_local_init must write <dir>/.sofa/plugins.lock.json")

	// 7. A symlinked directory pointing outside the workspace root is refused as invalid params.
	stdio.send(map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "tools/call",
		"params": map[string]any{"name": "sofa_local_plan", "arguments": map[string]any{"dir": "escape"}},
	})
	symlinkErr := stdio.awaitResponse(6)
	rpcErr, ok := symlinkErr["error"].(map[string]any)
	require.True(t, ok, "a symlink escape must be a JSON-RPC error, got %v", symlinkErr)
	assert.EqualValues(t, -32602, jsonID(rpcErr["code"]))
	assert.Contains(t, fmt.Sprint(rpcErr["message"]), "escape")

	// `..` traversal is fenced by the same rule, including for a path that does not exist yet.
	stdio.send(map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{
			"name":      "sofa_local_plan",
			"arguments": map[string]any{"dir": "cfg", "out_path": "../escaped.sofaplan"},
		},
	})
	traversal := stdio.awaitResponse(7)
	traversalErr, ok := traversal["error"].(map[string]any)
	require.True(t, ok, "a ../ escape must be a JSON-RPC error, got %v", traversal)
	assert.EqualValues(t, -32602, jsonID(traversalErr["code"]))
	_, escapedErr := os.Stat(filepath.Join(filepath.Dir(root), "escaped.sofaplan"))
	assert.ErrorIs(t, escapedErr, os.ErrNotExist, "a refused out_path must never be written")

	// 8. Bring the control plane up on the reserved address; the bridge connects lazily.
	backend := newStdioFakeBackend()
	srv := newStdioServer(t, backend, addr)
	live, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	httpServer := httptest.NewUnstartedServer(srv.PublicHandler())
	require.NoError(t, httpServer.Listener.Close())
	httpServer.Listener = live
	httpServer.Start()
	t.Cleanup(func() {
		httpServer.CloseClientConnections()
		httpServer.Close()
	})

	// 9. Apply mints a single-use ticket on the very session the client owns and streams the archive.
	stdio.send(map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "tools/call",
		"params": map[string]any{
			"name":      "sofa_local_apply",
			"arguments": map[string]any{"target_path": "cfg", "namespace": "default"},
		},
	})
	appliedResponse := stdio.awaitResponse(8)
	applied := structuredContent(t, appliedResponse)
	require.Equal(t, true, applied["ok"], "apply failed: %v", appliedResponse)
	assert.NotEmpty(t, applied["run_id"])
	assert.Equal(t, "default", applied["namespace"])

	starts := backend.startLog()
	require.Len(t, starts, 1, "exactly one run must be started by the ticket redemption")
	assert.Equal(t, applied["run_id"], starts[0].RunID, "the reported run id must be the one that started")
	assert.Equal(t, session.CallerKindMCP, starts[0].CreatedBy.Kind)
	assert.Equal(t, "claude-code", starts[0].CreatedBy.ClientName,
		"the lazily established remote session must reuse the client's initialize params")
	assert.EqualValues(t, 1, starts[0].MCPLineageDepth)

	// 10. Compiling locally never leaks planner or golden diagnostics onto stdout.
	for _, line := range stdio.out.lines() {
		var frame map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &frame), "stdout line is not JSON: %q", line)
		assert.Equal(t, "2.0", frame["jsonrpc"], "stdout line is not a JSON-RPC frame: %q", line)
	}

	assert.Equal(t, cli.ExitSuccess, stdio.close())
}
