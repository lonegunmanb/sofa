package verify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/hashicorp/go-plugin/runner"
	"github.com/lonegunmanb/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
	nibruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"google.golang.org/grpc"
)

const (
	expectedProtocolVersion uint32 = 2
	defaultAuditModel       string = "verify-audit-model"
	fixedFlushTimeoutLimit         = 2 * time.Second
	pluginSocketDirMaxLen          = 80
)

// StaticAuditOptions configures the phase-1 protocol and lifecycle auditor.
type StaticAuditOptions struct {
	PluginPath string
	Args       []string
	WorkDir    string
	Env        []string
	// Model is sent in both OpenSession audit probes. When empty a deterministic
	// non-empty default is used so compliant plugins that require a model can open
	// sessions during the audit.
	Model        string
	StartTimeout time.Duration
	RPCTimeout   time.Duration
	FlushTimeout time.Duration
	ExitTimeout  time.Duration
}

func (o StaticAuditOptions) withDefaults() StaticAuditOptions {
	if strings.TrimSpace(o.Model) == "" {
		o.Model = defaultAuditModel
	}
	if o.StartTimeout <= 0 {
		o.StartTimeout = 30 * time.Second
	}
	if o.RPCTimeout <= 0 {
		o.RPCTimeout = 15 * time.Second
	}
	// The protocol blueprint fixes the idle-flush acceptance ceiling at two
	// seconds. Callers may request a stricter deadline but can never raise it.
	if o.FlushTimeout <= 0 || o.FlushTimeout > fixedFlushTimeoutLimit {
		o.FlushTimeout = fixedFlushTimeoutLimit
	}
	if o.ExitTimeout <= 0 {
		o.ExitTimeout = 5 * time.Second
	}
	return o
}

func openSessionRequest(opts StaticAuditOptions, sessionID, forkFrom string) *harnessv2.OpenSessionRequest {
	return &harnessv2.OpenSessionRequest{
		SessionId:         sessionID,
		Model:             opts.Model,
		WorkingDirectory:  opts.WorkDir,
		ForkFromSessionId: forkFrom,
	}
}

// RunStaticAudit launches a nib.harness.v2 plugin over real AutoMTLS go-plugin
// transport and audits its protocol, lifecycle, and clean-shutdown behavior.
func RunStaticAudit(ctx context.Context, opts StaticAuditOptions) (*Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts = opts.withDefaults()
	report := NewReport(opts.PluginPath, PhaseStatic)
	exe, err := resolvePluginExecutable(opts.PluginPath)
	if err != nil {
		addLaunchFailure(report, err)
		return report, nil
	}
	handle, err := launchAuditPlugin(ctx, opts, exe)
	if err != nil {
		addLaunchFailure(report, err)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return report, ctxErr
		}
		return report, nil
	}
	defer func() { handle.finalize() }()
	caps, ok := auditCapabilities(ctx, handle.client, report, opts)
	if ok {
		auditForkRejection(ctx, handle.client, report, opts, caps.GetSupportsSessionFork())
		if err := ctx.Err(); err == nil {
			auditIdleFlush(ctx, handle.client, report, opts)
		} else {
			report.AddCheck(CheckResult{
				Name:        "idle_flush_ack",
				Code:        CodeFlushStreamFailed,
				Message:     fmt.Sprintf("audit canceled before idle flush probe: %v", err),
				Remediation: "Keep the audit context alive through Capabilities, fork rejection, and idle FlushRequest probes.",
			})
		}
	}
	exitState := handle.finalize()
	auditCleanExit(report, exitState)
	if err := ctx.Err(); err != nil {
		return report, err
	}
	return report, nil
}

func addLaunchFailure(report *Report, err error) {
	report.AddCheck(CheckResult{
		Name:        "launch_plugin",
		Code:        CodeLaunchFailed,
		Message:     err.Error(),
		Remediation: "Pass an existing, executable nib.harness.v2 plugin path (and args) that completes the go-plugin v2 AutoMTLS handshake.",
	})
}

func resolvePluginExecutable(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("plugin path is required")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("resolve plugin path %q: %w", raw, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("plugin path %q is not accessible: %w", raw, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("plugin path %q is a directory, want an executable file", raw)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("plugin path %q is not executable", raw)
	}
	return abs, nil
}

func auditBaseEnv(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	return sandboxruntime.SanitizeHostBaseEnv(env)
}

type rawV2Plugin struct {
	plugin.Plugin
}

func (p *rawV2Plugin) GRPCServer(_ *plugin.GRPCBroker, _ *grpc.Server) error {
	return errors.New("raw v2 client plugin does not serve")
}

func (p *rawV2Plugin) GRPCClient(
	_ context.Context,
	_ *plugin.GRPCBroker,
	conn *grpc.ClientConn,
) (any, error) {
	return harnessv2.NewAgentHarnessClient(conn), nil
}

type auditPlugin struct {
	client        harnessv2.AgentHarnessClient
	pluginClient  *plugin.Client
	ref           *runnerRef
	socketBaseDir string
	exitTimeout   time.Duration
	finalized     bool
	exitState     auditExitState
}

func launchAuditPlugin(ctx context.Context, opts StaticAuditOptions, exe string) (*auditPlugin, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	socketBaseDir, err := createOwnedSocketBaseDir()
	if err != nil {
		return nil, fmt.Errorf("create audit plugin socket directory: %w", err)
	}
	startTimeout := opts.StartTimeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_ = os.RemoveAll(socketBaseDir)
			return nil, ctx.Err()
		}
		if remaining < startTimeout {
			startTimeout = remaining
		}
	}
	ref := &runnerRef{}
	cfg := nibruntime.NewClientConfig(nibruntime.OpenerOptions{StartTimeout: startTimeout})
	cfg.HandshakeConfig = sdk.Handshake
	cfg.Plugins = plugin.PluginSet{sdk.PluginName: &rawV2Plugin{}}
	cfg.Cmd = nil
	cfg.StartTimeout = startTimeout
	// go-plugin creates its per-launch "plugin-dir" under UnixSocketConfig.TempDir
	// and passes it to the plugin via PLUGIN_UNIX_SOCKET_DIR. Keeping that base
	// directory short with a /tmp fallback avoids Unix socket path limits under a
	// deeply nested TMPDIR, matching nib/harness/runtime's owned socket setup.
	cfg.UnixSocketConfig = &plugin.UnixSocketConfig{TempDir: socketBaseDir}
	cfg.RunnerFunc = newAuditRunnerFunc(ctx, exe, opts.Args, opts.WorkDir, auditBaseEnv(opts.Env), ref)
	pluginClient := plugin.NewClient(cfg)
	handle := &auditPlugin{
		pluginClient:  pluginClient,
		ref:           ref,
		socketBaseDir: socketBaseDir,
		exitTimeout:   opts.ExitTimeout,
	}
	proto, err := pluginClient.Client()
	if err != nil {
		handle.finalize()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("start plugin %q: %w", opts.PluginPath, err)
	}
	dispensed, err := proto.Dispense(sdk.PluginName)
	if err != nil {
		handle.finalize()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("dispense v2 harness plugin %q: %w", opts.PluginPath, err)
	}
	client, ok := dispensed.(harnessv2.AgentHarnessClient)
	if !ok {
		handle.finalize()
		return nil, fmt.Errorf("dispensed plugin %q has type %T, want harnessv2.AgentHarnessClient", opts.PluginPath, dispensed)
	}
	handle.client = client
	return handle, nil
}

func createOwnedSocketBaseDir() (string, error) {
	dir, err := os.MkdirTemp("", "nv-")
	if err == nil {
		if len(dir) <= pluginSocketDirMaxLen {
			return dir, nil
		}
		_ = os.RemoveAll(dir)
	}
	if runtime.GOOS != "windows" && os.TempDir() != "/tmp" {
		if shortDir, shortErr := os.MkdirTemp("/tmp", "nv-"); shortErr == nil {
			return shortDir, nil
		}
	}
	if err != nil {
		return "", err
	}
	return "", errors.New("audit plugin socket directory path is too long")
}

func (p *auditPlugin) finalize() auditExitState {
	if p == nil {
		return auditExitState{}
	}
	if p.finalized {
		return p.exitState
	}
	p.finalized = true
	if p.pluginClient != nil {
		p.pluginClient.Kill()
	}
	if r := p.ref.get(); r != nil {
		if !r.waitExited(p.exitTimeout) {
			_ = r.Kill(context.Background())
			_ = r.waitExited(p.exitTimeout)
		}
		p.exitState = r.state()
	}
	if p.socketBaseDir != "" {
		_ = os.RemoveAll(p.socketBaseDir)
	}
	return p.exitState
}

func auditCapabilities(
	ctx context.Context,
	client harnessv2.AgentHarnessClient,
	report *Report,
	opts StaticAuditOptions,
) (*harnessv2.GetCapabilitiesResponse, bool) {
	callCtx, cancel := context.WithTimeout(ctx, opts.RPCTimeout)
	defer cancel()
	resp, err := client.GetCapabilities(callCtx, &harnessv2.GetCapabilitiesRequest{})
	if err != nil {
		report.AddCheck(CheckResult{
			Name:        "capabilities_rpc",
			Code:        CodeCapabilitiesFailed,
			Message:     fmt.Sprintf("GetCapabilities failed: %v", err),
			Remediation: "Implement GetCapabilities on the v2 AgentHarness gRPC service and respond within the RPC timeout.",
		})
		return nil, false
	}
	report.AddCheck(CheckResult{
		Name:    "capabilities_rpc",
		Passed:  true,
		Message: fmt.Sprintf("GetCapabilities returned %s %s", resp.GetHarnessName(), resp.GetHarnessVersion()),
	})
	auditProtocolVersion(report, resp.GetProtocolVersion())
	auditBuiltinTools(report, resp.GetBuiltinTools())
	return resp, true
}

func auditProtocolVersion(report *Report, got uint32) {
	if got == expectedProtocolVersion {
		report.AddCheck(CheckResult{
			Name:    "protocol_version",
			Passed:  true,
			Message: fmt.Sprintf("protocol_version=%d", got),
		})
		return
	}
	report.AddCheck(CheckResult{
		Name:        "protocol_version",
		Code:        CodeProtocolVersionMismatch,
		Message:     fmt.Sprintf("GetCapabilities protocol_version=%d, want %d", got, expectedProtocolVersion),
		Remediation: fmt.Sprintf("Return protocol_version=%d from GetCapabilities per nib.harness.v2.", expectedProtocolVersion),
		Details: map[string]any{
			"got":  got,
			"want": expectedProtocolVersion,
		},
	})
}

func auditBuiltinTools(report *Report, tools []*harnessv2.BuiltinToolSpec) {
	if len(tools) == 0 {
		report.AddCheck(CheckResult{
			Name:        "builtin_tools_non_empty",
			Code:        CodeBuiltinToolsEmpty,
			Message:     "GetCapabilities builtin_tools is empty",
			Remediation: "Declare at least one builtin tool in GetCapabilities.BuiltinTools with a non-empty name and explicit category.",
		})
		return
	}
	report.AddCheck(CheckResult{
		Name:    "builtin_tools_non_empty",
		Passed:  true,
		Message: fmt.Sprintf("declared %d builtin tool(s)", len(tools)),
	})
	counts := make(map[string]int, len(tools))
	duplicates := make([]string, 0)
	unspecified := make([]string, 0)
	invalidNames := make([]string, 0)
	for i, tool := range tools {
		name := strings.TrimSpace(tool.GetName())
		label := name
		if label == "" {
			label = fmt.Sprintf("builtin_tools[%d]", i)
			invalidNames = append(invalidNames, label)
		} else {
			counts[name]++
			if counts[name] == 2 {
				duplicates = append(duplicates, name)
			}
		}
		if !isAllowedToolCategory(tool.GetCategory()) {
			unspecified = append(unspecified, label)
		}
	}
	auditToolNames(report, invalidNames)
	auditToolUniqueness(report, duplicates)
	auditToolCategories(report, unspecified)
}

func isAllowedToolCategory(category harnessv2.ToolCategory) bool {
	switch category {
	case harnessv2.ToolCategory_TOOL_CATEGORY_READ,
		harnessv2.ToolCategory_TOOL_CATEGORY_WRITE,
		harnessv2.ToolCategory_TOOL_CATEGORY_EXEC,
		harnessv2.ToolCategory_TOOL_CATEGORY_META:
		return true
	default:
		return false
	}
}

func auditToolNames(report *Report, invalid []string) {
	if len(invalid) == 0 {
		report.AddCheck(CheckResult{Name: "builtin_tools_valid_names", Passed: true, Message: "all builtin tools have non-empty names"})
		return
	}
	report.AddCheck(CheckResult{
		Name:        "builtin_tools_valid_names",
		Code:        CodeBuiltinToolsInvalidName,
		Message:     fmt.Sprintf("builtin tools have empty names: %s", strings.Join(invalid, ", ")),
		Remediation: "Give every BuiltinToolSpec a usable non-empty name.",
		Details:     map[string]any{"entries": invalid},
	})
}

func auditToolUniqueness(report *Report, duplicates []string) {
	if len(duplicates) == 0 {
		report.AddCheck(CheckResult{Name: "builtin_tools_unique", Passed: true, Message: "all builtin tool names are unique"})
		return
	}
	report.AddCheck(CheckResult{
		Name:        "builtin_tools_unique",
		Code:        CodeBuiltinToolsDuplicate,
		Message:     fmt.Sprintf("duplicate builtin tool names: %s", strings.Join(duplicates, ", ")),
		Remediation: "Give every BuiltinToolSpec a unique non-empty name.",
		Details:     map[string]any{"duplicates": duplicates},
	})
}

func auditToolCategories(report *Report, unspecified []string) {
	if len(unspecified) == 0 {
		report.AddCheck(CheckResult{Name: "builtin_tools_categorized", Passed: true, Message: "all builtin tools have explicit categories"})
		return
	}
	report.AddCheck(CheckResult{
		Name:        "builtin_tools_categorized",
		Code:        CodeBuiltinToolsUnspecified,
		Message:     fmt.Sprintf("builtin tools use TOOL_CATEGORY_UNSPECIFIED or an unknown category: %s", strings.Join(unspecified, ", ")),
		Remediation: "Assign every BuiltinToolSpec an explicit category (READ, WRITE, EXEC, or META).",
		Details:     map[string]any{"tools": unspecified},
	})
}

func auditForkRejection(
	ctx context.Context,
	client harnessv2.AgentHarnessClient,
	report *Report,
	opts StaticAuditOptions,
	supportsFork bool,
) {
	if supportsFork {
		report.AddCheck(CheckResult{
			Name:    "fork_unsupported_rejected",
			Passed:  true,
			Message: "supports_session_fork=true; unsupported-fork rejection probe is not applicable",
		})
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, opts.RPCTimeout)
	defer cancel()
	resp, err := client.OpenSession(callCtx, openSessionRequest(opts, "verify-fork-session", "verify-fork-source"))
	if err != nil {
		report.AddCheck(CheckResult{
			Name:        "fork_unsupported_rejected",
			Code:        CodeForkWrongErrorCategory,
			Message:     fmt.Sprintf("OpenSession fork probe returned RPC error: %v", err),
			Remediation: "Return an OpenSessionResponse with ErrorDetail{category: ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, http_status_code: 422} rather than a transport error.",
		})
		return
	}
	detail := resp.GetError()
	if detail == nil {
		if resp.GetSessionId() != "" {
			recordCloseSession(report, "fork_probe_close_session", closeAuditSession(client, resp.GetSessionId(), opts.RPCTimeout))
		}
		report.AddCheck(CheckResult{
			Name:        "fork_unsupported_rejected",
			Code:        CodeForkUnsupportedNotRejected,
			Message:     "OpenSession accepted fork_from_session_id while supports_session_fork=false",
			Remediation: "Reject non-empty fork_from_session_id with ERROR_CATEGORY_UNSUPPORTED_CAPABILITY (HTTP 422) when supports_session_fork is false.",
			Details:     map[string]any{"session_id": resp.GetSessionId()},
		})
		return
	}
	if detail.GetCategory() == harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY &&
		detail.GetHttpStatusCode() == 422 {
		report.AddCheck(CheckResult{
			Name:    "fork_unsupported_rejected",
			Passed:  true,
			Message: "fork rejected with ERROR_CATEGORY_UNSUPPORTED_CAPABILITY (422)",
		})
		return
	}
	report.AddCheck(CheckResult{
		Name:        "fork_unsupported_rejected",
		Code:        CodeForkWrongErrorCategory,
		Message:     fmt.Sprintf("fork rejection category=%s http_status_code=%d, want UNSUPPORTED_CAPABILITY (422)", detail.GetCategory(), detail.GetHttpStatusCode()),
		Remediation: "Reject fork_from_session_id with ERROR_CATEGORY_UNSUPPORTED_CAPABILITY and http_status_code 422 when supports_session_fork is false.",
		Details: map[string]any{
			"category":         detail.GetCategory().String(),
			"http_status_code": detail.GetHttpStatusCode(),
			"message":          detail.GetMessage(),
		},
	})
}

func auditIdleFlush(
	ctx context.Context,
	client harnessv2.AgentHarnessClient,
	report *Report,
	opts StaticAuditOptions,
) {
	sessionID, ok := openFlushSession(ctx, client, report, opts)
	if !ok {
		return
	}
	probeFlushAck(ctx, client, report, opts, sessionID)
	recordCloseSession(report, "close_session", closeAuditSession(client, sessionID, opts.RPCTimeout))
}

func openFlushSession(
	ctx context.Context,
	client harnessv2.AgentHarnessClient,
	report *Report,
	opts StaticAuditOptions,
) (string, bool) {
	callCtx, cancel := context.WithTimeout(ctx, opts.RPCTimeout)
	defer cancel()
	const defaultSessionID = "verify-flush-session"
	resp, err := client.OpenSession(callCtx, openSessionRequest(opts, defaultSessionID, ""))
	if err != nil {
		report.AddCheck(CheckResult{
			Name:        "idle_flush_session",
			Code:        CodeSessionOpenFailed,
			Message:     fmt.Sprintf("OpenSession for idle flush probe failed: %v", err),
			Remediation: "Allow OpenSession with no fork_from_session_id to succeed before probing FlushRequest.",
		})
		return "", false
	}
	if detail := resp.GetError(); detail != nil {
		report.AddCheck(CheckResult{
			Name:        "idle_flush_session",
			Code:        CodeSessionOpenFailed,
			Message:     fmt.Sprintf("OpenSession for idle flush probe returned %s: %s", detail.GetCategory(), detail.GetMessage()),
			Remediation: "Allow OpenSession with no fork_from_session_id to succeed before probing FlushRequest.",
		})
		return "", false
	}
	sessionID := resp.GetSessionId()
	if sessionID == "" {
		sessionID = defaultSessionID
	}
	return sessionID, true
}

func probeFlushAck(
	ctx context.Context,
	client harnessv2.AgentHarnessClient,
	report *Report,
	opts StaticAuditOptions,
	sessionID string,
) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := client.RunTurn(streamCtx)
	if err != nil {
		report.AddCheck(CheckResult{
			Name:        "idle_flush_ack",
			Code:        CodeFlushStreamFailed,
			Message:     fmt.Sprintf("open RunTurn stream for idle flush probe: %v", err),
			Remediation: "Accept a RunTurn stream on an idle session and answer FlushRequest with FlushAck.",
		})
		return
	}
	const flushID = "audit-flush-1"
	if err := stream.Send(&harnessv2.HostTurnFrame{
		Payload: &harnessv2.HostTurnFrame_FlushRequest{FlushRequest: &harnessv2.FlushRequest{FlushId: flushID}},
	}); err != nil {
		report.AddCheck(CheckResult{
			Name:        "idle_flush_ack",
			Code:        CodeFlushStreamFailed,
			Message:     fmt.Sprintf("send FlushRequest on idle session: %v", err),
			Remediation: "Keep the RunTurn receive loop active for idle sessions so FlushRequest frames are accepted.",
		})
		return
	}
	ackCh := make(chan *harnessv2.FlushAck, 1)
	errCh := make(chan error, 1)
	go func() { waitForFlushAck(stream, ackCh, errCh) }()
	timer := time.NewTimer(opts.FlushTimeout)
	defer timer.Stop()
	select {
	case ack := <-ackCh:
		auditFlushAckValue(report, flushID, ack.GetFlushId())
	case err := <-errCh:
		report.AddCheck(CheckResult{
			Name:        "idle_flush_ack",
			Code:        CodeFlushAckTimeout,
			Message:     fmt.Sprintf("RunTurn stream ended before FlushAck: %v", err),
			Remediation: "Reply to an idle-session FlushRequest with FlushAck{FlushId: same id} within 2 seconds.",
		})
	case <-timer.C:
		report.AddCheck(CheckResult{
			Name:        "idle_flush_ack",
			Code:        CodeFlushAckTimeout,
			Message:     fmt.Sprintf("no FlushAck received within %s for flush_id %q", opts.FlushTimeout, flushID),
			Remediation: "Reply to an idle-session FlushRequest with FlushAck{FlushId: same id} within 2 seconds.",
			Details:     map[string]any{"flush_id": flushID, "timeout": opts.FlushTimeout.String()},
		})
	}
	closeStream(stream, cancel)
}

func waitForFlushAck(
	stream harnessv2.AgentHarness_RunTurnClient,
	ackCh chan<- *harnessv2.FlushAck,
	errCh chan<- error,
) {
	for {
		frame, err := stream.Recv()
		if err != nil {
			errCh <- err
			return
		}
		if ack := frame.GetFlushAck(); ack != nil {
			ackCh <- ack
			return
		}
	}
}

func auditFlushAckValue(report *Report, want, got string) {
	if got == want {
		report.AddCheck(CheckResult{
			Name:    "idle_flush_ack",
			Passed:  true,
			Message: fmt.Sprintf("idle FlushRequest received FlushAck with matching flush_id %q", got),
		})
		return
	}
	report.AddCheck(CheckResult{
		Name:        "idle_flush_ack",
		Code:        CodeFlushAckIDMismatch,
		Message:     fmt.Sprintf("FlushAck flush_id=%q, want %q", got, want),
		Remediation: "Echo the incoming FlushRequest.flush_id verbatim in FlushAck.flush_id.",
		Details:     map[string]any{"want": want, "got": got},
	})
}

func closeStream(stream harnessv2.AgentHarness_RunTurnClient, cancel context.CancelFunc) {
	_ = stream.CloseSend()
	cancel()
}

func closeAuditSession(client harnessv2.AgentHarnessClient, sessionID string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := client.CloseSession(ctx, &harnessv2.CloseSessionRequest{SessionId: sessionID})
	if err != nil {
		return fmt.Errorf("CloseSession RPC failed: %w", err)
	}
	if detail := resp.GetError(); detail != nil {
		return fmt.Errorf("CloseSession returned %s: %s", detail.GetCategory(), detail.GetMessage())
	}
	return nil
}

func recordCloseSession(report *Report, name string, err error) {
	if err == nil {
		report.AddCheck(CheckResult{
			Name:    name,
			Passed:  true,
			Message: "CloseSession completed without transport or structured errors",
		})
		return
	}
	report.AddCheck(CheckResult{
		Name:        name,
		Code:        CodeCloseSessionFailed,
		Message:     err.Error(),
		Remediation: "Return a nil gRPC error and a CloseSessionResponse without ErrorDetail; release the provider session during CloseSession.",
	})
}

func auditCleanExit(report *Report, state auditExitState) {
	if !state.Started {
		report.AddCheck(CheckResult{
			Name:        "clean_exit",
			Code:        CodeCleanExitFailed,
			Message:     "plugin process was never started",
			Remediation: "Ensure the plugin starts and completes Shutdown so the process exits with code 0.",
		})
		return
	}
	clean := state.Exited && !state.ForcedKill && state.ExitCode == 0 && state.WaitErr == nil
	if clean {
		report.AddCheck(CheckResult{
			Name:    "clean_exit",
			Passed:  true,
			Message: "plugin exited cleanly with code 0 after Shutdown",
			Details: map[string]any{
				"exited":      true,
				"exit_code":   0,
				"forced_kill": false,
			},
		})
		return
	}
	details := map[string]any{
		"started":     state.Started,
		"exited":      state.Exited,
		"exit_code":   state.ExitCode,
		"forced_kill": state.ForcedKill,
	}
	if state.WaitErr != nil {
		details["wait_error"] = state.WaitErr.Error()
	}
	report.AddCheck(CheckResult{
		Name:        "clean_exit",
		Code:        CodeCleanExitFailed,
		Message:     fmt.Sprintf("plugin exit was not clean (exited=%v exit_code=%d forced_kill=%v)", state.Exited, state.ExitCode, state.ForcedKill),
		Remediation: "Handle plugin.GRPCController Shutdown and return from Serve with exit code 0; do not crash, hang until SIGKILL, or exit non-zero.",
		Details:     details,
	})
}

type runnerRef struct {
	mu sync.Mutex
	r  *auditRunner
}

func (r *runnerRef) set(candidate *auditRunner) {
	r.mu.Lock()
	r.r = candidate
	r.mu.Unlock()
}

func (r *runnerRef) get() *auditRunner {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r
}

type auditExitState struct {
	Started    bool
	Exited     bool
	ForcedKill bool
	ExitCode   int
	WaitErr    error
}

type auditRunner struct {
	cmd        *exec.Cmd
	path       string
	stdout     io.ReadCloser
	stderr     io.ReadCloser
	mu         sync.Mutex
	started    bool
	exited     bool
	forcedKill bool
	exitCode   int
	waitErr    error
	waitDone   chan struct{}
}

func newAuditRunnerFunc(
	ctx context.Context,
	exe string,
	args []string,
	workDir string,
	baseEnv []string,
	ref *runnerRef,
) func(hclog.Logger, *exec.Cmd, string) (runner.Runner, error) {
	return func(_ hclog.Logger, spec *exec.Cmd, _ string) (runner.Runner, error) {
		cmd := buildPluginCommand(ctx, exe, args, workDir)
		var pluginEnv []string
		if spec != nil {
			pluginEnv = spec.Env
			cmd.Stdin = spec.Stdin
		}
		cmd.Env = mergeEnv(baseEnv, pluginEnv)
		r, err := newAuditRunner(cmd, exe)
		if err != nil {
			return nil, err
		}
		ref.set(r)
		return r, nil
	}
}

func buildPluginCommand(ctx context.Context, exe string, args []string, workDir string) *exec.Cmd {
	if ctx == nil {
		ctx = context.Background()
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" && isWindowsScript(exe) {
		shell := strings.TrimSpace(os.Getenv("ComSpec"))
		if shell == "" {
			shell = "cmd.exe"
		}
		cmd = newWindowsBatchCommand(ctx, shell, exe, args)
	} else {
		cmd = exec.CommandContext(ctx, exe, args...)
	}
	configureProcessGroup(cmd)
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 2 * time.Second
	if trimmed := strings.TrimSpace(workDir); trimmed != "" {
		cmd.Dir = trimmed
	}
	return cmd
}

func isWindowsScript(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".cmd", ".bat":
		return true
	default:
		return false
	}
}

func mergeEnv(base, overlay []string) []string {
	merged := make([]string, 0, len(base)+len(overlay))
	index := make(map[string]int, len(base)+len(overlay))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		index[key] = len(merged)
		merged = append(merged, entry)
	}
	for _, entry := range overlay {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if i, exists := index[key]; exists {
			merged[i] = entry
			continue
		}
		index[key] = len(merged)
		merged = append(merged, entry)
	}
	return merged
}

func newAuditRunner(cmd *exec.Cmd, path string) (*auditRunner, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("create plugin stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("create plugin stderr pipe: %w", err)
	}
	return &auditRunner{
		cmd:      cmd,
		path:     path,
		stdout:   stdout,
		stderr:   stderr,
		waitDone: make(chan struct{}),
	}, nil
}

func (r *auditRunner) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.cmd.Start(); err != nil {
		return err
	}
	r.mu.Lock()
	r.started = true
	r.mu.Unlock()
	return nil
}

func (r *auditRunner) Wait(_ context.Context) error {
	err := r.cmd.Wait()
	code := -1
	if r.cmd.ProcessState != nil {
		code = r.cmd.ProcessState.ExitCode()
	}
	r.mu.Lock()
	r.exited = true
	r.exitCode = code
	r.waitErr = err
	close(r.waitDone)
	r.mu.Unlock()
	return err
}

func (r *auditRunner) Kill(_ context.Context) error {
	r.mu.Lock()
	if r.exited || !r.started || r.cmd.Process == nil {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()
	err := killProcessTree(r.cmd)
	if err == nil {
		r.mu.Lock()
		if !r.exited {
			r.forcedKill = true
		}
		r.mu.Unlock()
		return nil
	}
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func (r *auditRunner) waitExited(timeout time.Duration) bool {
	r.mu.Lock()
	if !r.started || r.exited {
		r.mu.Unlock()
		return true
	}
	r.mu.Unlock()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-r.waitDone:
		return true
	case <-timer.C:
		return false
	}
}

func (r *auditRunner) state() auditExitState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return auditExitState{
		Started:    r.started,
		Exited:     r.exited,
		ForcedKill: r.forcedKill,
		ExitCode:   r.exitCode,
		WaitErr:    r.waitErr,
	}
}

func (r *auditRunner) Stdout() io.ReadCloser { return r.stdout }

func (r *auditRunner) Stderr() io.ReadCloser { return r.stderr }

func (r *auditRunner) Name() string { return r.path }

func (r *auditRunner) ID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.started || r.cmd.Process == nil {
		return ""
	}
	return strconv.Itoa(r.cmd.Process.Pid)
}

func (r *auditRunner) Diagnose(_ context.Context) string {
	state := r.state()
	return fmt.Sprintf("plugin %s started=%v exited=%v exit_code=%d forced_kill=%v", r.path, state.Started, state.Exited, state.ExitCode, state.ForcedKill)
}

func (r *auditRunner) PluginToHost(pluginNet, pluginAddr string) (string, string, error) {
	return pluginNet, pluginAddr, nil
}

func (r *auditRunner) HostToPlugin(hostNet, hostAddr string) (string, string, error) {
	return hostNet, hostAddr, nil
}
