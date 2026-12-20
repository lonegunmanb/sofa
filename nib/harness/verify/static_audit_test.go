package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/lonegunmanb/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/pkg/harnessplugin"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type auditStubHarness struct {
	harnessv2.UnimplementedAgentHarnessServer
	mode          string
	expectedModel string
}

type auditV1StubHarness struct {
	harnessv1.UnimplementedAgentHarnessServer
}

func TestVerifyHelperPlugin(t *testing.T) {
	mode := os.Getenv("NIB_VERIFY_PLUGIN_MODE")
	if mode == "" {
		return
	}
	if pidFile := os.Getenv("NIB_VERIFY_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if mode == "leak_provider" || mode == "leak_provider_detached" {
		if err := startHelperProvider(mode == "leak_provider_detached"); err != nil {
			fmt.Fprintf(os.Stderr, "start provider: %v\n", err)
			os.Exit(5)
		}
	}
	if mode == "dual_protocol" {
		if os.Getenv(harnessplugin.Handshake.MagicCookieKey) == harnessplugin.Handshake.MagicCookieValue {
			harnessplugin.Serve(&auditV1StubHarness{})
			return
		}
		sdk.Serve(&auditStubHarness{
			mode:          "compliant",
			expectedModel: os.Getenv("NIB_VERIFY_EXPECTED_MODEL"),
		})
		os.Exit(0)
	}
	sdk.Serve(&auditStubHarness{mode: mode, expectedModel: os.Getenv("NIB_VERIFY_EXPECTED_MODEL")})
	os.Exit(0)
}

func startHelperProvider(detached bool) error {
	if detached && !helperDetachedSupported() {
		return errors.New("detached provider is unsupported on this platform")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		return err
	}
	cmd := exec.Command(sleepPath, "30")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if detached {
		configureHelperDetached(cmd)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	pidFile := os.Getenv("NIB_VERIFY_PROVIDER_PID_FILE")
	if pidFile == "" {
		_ = cmd.Process.Kill()
		return errors.New("NIB_VERIFY_PROVIDER_PID_FILE is required")
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	return nil
}

func (s *auditStubHarness) GetCapabilities(ctx context.Context, _ *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	if started := os.Getenv("NIB_VERIFY_GATE_STARTED"); started != "" {
		if err := os.WriteFile(started, []byte("ready"), 0o600); err != nil {
			return nil, err
		}
		release := os.Getenv("NIB_VERIFY_GATE_RELEASE")
		for {
			if _, err := os.Stat(release); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	resp := &harnessv2.GetCapabilitiesResponse{
		HarnessName:         "verify-audit-stub",
		HarnessVersion:      "0.0.1",
		ProtocolVersion:     2,
		SupportsSessionFork: false,
		BuiltinTools: []*harnessv2.BuiltinToolSpec{
			{Name: "read_file", Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ, PathArgKeys: []string{"path"}},
		},
	}
	switch s.mode {
	case "protocol_v1":
		resp.ProtocolVersion = 1
	case "empty_tools":
		resp.BuiltinTools = nil
	case "unspecified_tool":
		resp.BuiltinTools = append(resp.BuiltinTools, &harnessv2.BuiltinToolSpec{
			Name: "mystery", Category: harnessv2.ToolCategory_TOOL_CATEGORY_UNSPECIFIED,
		})
	case "duplicate_tools":
		resp.BuiltinTools = append(resp.BuiltinTools, &harnessv2.BuiltinToolSpec{
			Name: "read_file", Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ,
		})
	case "missing_tool_name":
		resp.BuiltinTools = append(resp.BuiltinTools, &harnessv2.BuiltinToolSpec{
			Name: "", Category: harnessv2.ToolCategory_TOOL_CATEGORY_READ,
		})
	case "undeclared_tool_category":
		resp.BuiltinTools = append(resp.BuiltinTools, &harnessv2.BuiltinToolSpec{
			Name: "mystery", Category: harnessv2.ToolCategory(99),
		})
	case "fork_supported":
		resp.SupportsSessionFork = true
	}
	return resp, nil
}

func (s *auditStubHarness) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	if s.mode == "require_model" && strings.TrimSpace(req.GetModel()) == "" {
		return &harnessv2.OpenSessionResponse{Error: &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        "model is required",
		}}, nil
	}
	if s.expectedModel != "" && req.GetModel() != s.expectedModel {
		return &harnessv2.OpenSessionResponse{Error: &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        fmt.Sprintf("model %q, want %q", req.GetModel(), s.expectedModel),
		}}, nil
	}
	if req.GetForkFromSessionId() != "" {
		switch s.mode {
		case "fork_accepts":
			return &harnessv2.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
		case "fork_wrong_error":
			return &harnessv2.OpenSessionResponse{Error: &harnessv2.ErrorDetail{
				Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
				HttpStatusCode: 500,
				Message:        "wrong error category",
			}}, nil
		case "fork_supported":
			return &harnessv2.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
		default:
			return &harnessv2.OpenSessionResponse{Error: &harnessv2.ErrorDetail{
				Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
				HttpStatusCode: 422,
				Message:        "session fork is not supported",
			}}, nil
		}
	}
	return &harnessv2.OpenSessionResponse{SessionId: req.GetSessionId()}, nil
}

func (s *auditStubHarness) CloseSession(_ context.Context, _ *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	switch s.mode {
	case "crash_on_close":
		os.Exit(2)
	case "close_structured_error":
		return &harnessv2.CloseSessionResponse{Error: &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 500,
			Message:        "provider session cleanup failed",
		}}, nil
	case "close_rpc_error":
		return nil, status.Error(codes.Unimplemented, "CloseSession is not implemented")
	}
	return &harnessv2.CloseSessionResponse{}, nil
}

func (s *auditStubHarness) RunTurn(stream harnessv2.AgentHarness_RunTurnServer) error {
	for {
		frame, err := stream.Recv()
		if err != nil {
			return nil
		}
		req := frame.GetFlushRequest()
		if req == nil {
			continue
		}
		switch s.mode {
		case "no_flush_ack":
			continue
		case "slow_flush_ack":
			time.Sleep(2200 * time.Millisecond)
			_ = stream.Send(&harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_FlushAck{
				FlushAck: &harnessv2.FlushAck{FlushId: req.GetFlushId()},
			}})
		case "wrong_flush_id":
			_ = stream.Send(&harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_FlushAck{
				FlushAck: &harnessv2.FlushAck{FlushId: "wrong-id"},
			}})
		default:
			_ = stream.Send(&harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_FlushAck{
				FlushAck: &harnessv2.FlushAck{FlushId: req.GetFlushId()},
			}})
		}
	}
}

func testPluginAuditOptions(t *testing.T, mode string, extraEnv ...string) StaticAuditOptions {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	env := append(os.Environ(), "NIB_VERIFY_PLUGIN_MODE="+mode)
	env = append(env, extraEnv...)
	return StaticAuditOptions{
		PluginPath:   exe,
		Args:         []string{"-test.run=^TestVerifyHelperPlugin$"},
		Env:          env,
		StartTimeout: 20 * time.Second,
		RPCTimeout:   5 * time.Second,
		FlushTimeout: 400 * time.Millisecond,
		ExitTimeout:  5 * time.Second,
	}
}

func TestRunStaticAudit_Compliant(t *testing.T) {
	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	report, err := RunStaticAudit(runCtx, testPluginAuditOptions(t, "compliant"))
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if !report.Passed {
		t.Fatalf("report not passed: %s", report.FormatText())
	}
	if len(report.FailureCodes()) != 0 {
		t.Fatalf("failure codes = %v", report.FailureCodes())
	}
	for _, check := range report.Checks {
		if !check.Passed {
			t.Fatalf("check %q failed: %s", check.Name, check.Message)
		}
	}
	clean := findCheck(report, "clean_exit")
	if clean == nil || !clean.Passed {
		t.Fatalf("clean_exit check missing or failed: %+v", clean)
	}
}

func TestRunStaticAudit_SupportsForkSkipsRejection(t *testing.T) {
	report, err := RunStaticAudit(context.Background(), testPluginAuditOptions(t, "fork_supported"))
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if !report.Passed {
		t.Fatalf("fork_supported report failed: %s", report.FormatText())
	}
	fork := findCheck(report, "fork_unsupported_rejected")
	if fork == nil || !fork.Passed {
		t.Fatalf("fork check = %+v", fork)
	}
}

func TestRunStaticAudit_FailureModes(t *testing.T) {
	tests := []struct {
		mode     string
		wantCode string
	}{
		{mode: "protocol_v1", wantCode: CodeProtocolVersionMismatch},
		{mode: "empty_tools", wantCode: CodeBuiltinToolsEmpty},
		{mode: "unspecified_tool", wantCode: CodeBuiltinToolsUnspecified},
		{mode: "duplicate_tools", wantCode: CodeBuiltinToolsDuplicate},
		{mode: "missing_tool_name", wantCode: CodeBuiltinToolsInvalidName},
		{mode: "undeclared_tool_category", wantCode: CodeBuiltinToolsUnspecified},
		{mode: "close_rpc_error", wantCode: CodeCloseSessionFailed},
		{mode: "fork_accepts", wantCode: CodeForkUnsupportedNotRejected},
		{mode: "fork_wrong_error", wantCode: CodeForkWrongErrorCategory},
		{mode: "no_flush_ack", wantCode: CodeFlushAckTimeout},
		{mode: "wrong_flush_id", wantCode: CodeFlushAckIDMismatch},
		{mode: "crash_on_close", wantCode: CodeCleanExitFailed},
	}
	for _, tc := range tests {
		t.Run(tc.mode, func(t *testing.T) {
			runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			opts := testPluginAuditOptions(t, tc.mode)
			opts.FlushTimeout = 250 * time.Millisecond
			report, err := RunStaticAudit(runCtx, opts)
			if err != nil {
				t.Fatalf("RunStaticAudit: %v", err)
			}
			if report.Passed {
				t.Fatalf("report unexpectedly passed: %s", report.FormatText())
			}
			if !report.HasFailureCode(tc.wantCode) {
				t.Fatalf("want failure code %q, got %v\n%s", tc.wantCode, report.FailureCodes(), report.FormatText())
			}
			failed := findFailedCheck(report, tc.wantCode)
			if failed == nil {
				t.Fatalf("no failed check with code %q", tc.wantCode)
			}
			if strings.TrimSpace(failed.Message) == "" || strings.TrimSpace(failed.Remediation) == "" {
				t.Fatalf("failed check lacks message/remediation: %+v", failed)
			}
			clean := findCheck(report, "clean_exit")
			if clean == nil {
				t.Fatal("clean_exit check missing")
			}
			if tc.mode != "crash_on_close" && !clean.Passed {
				t.Fatalf("clean_exit should pass for %s: %+v", tc.mode, clean)
			}
			if tc.mode == "crash_on_close" {
				if clean.Details["exit_code"] != 2 {
					t.Fatalf("crash exit_code = %v, want 2", clean.Details["exit_code"])
				}
				if forced, ok := clean.Details["forced_kill"].(bool); !ok || forced {
					t.Fatalf("crash forced_kill = %v, want false", clean.Details["forced_kill"])
				}
			}
		})
	}
}

func TestRunStaticAudit_CleansUpChildProcess(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "plugin.pid")
	opts := testPluginAuditOptions(t, "no_flush_ack", "NIB_VERIFY_PID_FILE="+pidFile)
	opts.FlushTimeout = 200 * time.Millisecond
	report, err := RunStaticAudit(context.Background(), opts)
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if report.Passed {
		t.Fatal("no_flush_ack report unexpectedly passed")
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pid %q: %v", raw, err)
	}
	if runtime.GOOS == "linux" {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); !os.IsNotExist(err) {
			t.Fatalf("child process %d still alive after audit: err=%v", pid, err)
		}
	}
}

func writeExecutableScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write script %s: %v", path, err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatalf("chmod script %s: %v", path, err)
		}
	}
}

func TestRunStaticAudit_RelativePathPreservesPathEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix shell wrapper test")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	helper := fmt.Sprintf("#!/bin/sh\nexport NIB_VERIFY_PLUGIN_MODE=compliant\nexec %q -test.run='^TestVerifyHelperPlugin$'\n", exe)
	writeExecutableScript(t, filepath.Join(binDir, "audit-helper"), helper)
	wrapper := "#!/usr/bin/env sh\ncommand -v audit-helper >/dev/null 2>&1 || exit 9\nexec audit-helper\n"
	writeExecutableScript(t, filepath.Join(root, "audit-wrapper"), wrapper)
	t.Chdir(root)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	report, err := RunStaticAudit(context.Background(), StaticAuditOptions{
		PluginPath:   "audit-wrapper",
		StartTimeout: 20 * time.Second,
		RPCTimeout:   5 * time.Second,
		FlushTimeout: 500 * time.Millisecond,
		ExitTimeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if !report.Passed {
		t.Fatalf("relative wrapper report failed: %s", report.FormatText())
	}
	if report.Plugin != "audit-wrapper" {
		t.Fatalf("report.Plugin = %q, want audit-wrapper", report.Plugin)
	}
}

func TestRunStaticAudit_LaunchFailures(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	report, err := RunStaticAudit(context.Background(), StaticAuditOptions{PluginPath: missing})
	if err != nil {
		t.Fatalf("RunStaticAudit missing: %v", err)
	}
	if report.Passed || !report.HasFailureCode(CodeLaunchFailed) {
		t.Fatalf("missing executable report = %+v", report)
	}
	if c := findFailedCheck(report, CodeLaunchFailed); c == nil || c.Remediation == "" {
		t.Fatalf("missing executable remediation missing: %+v", c)
	}

	if runtime.GOOS != "windows" {
		nonExec := filepath.Join(t.TempDir(), "plain-file")
		if err := os.WriteFile(nonExec, []byte("not executable"), 0o644); err != nil {
			t.Fatalf("write non-executable: %v", err)
		}
		report, err = RunStaticAudit(context.Background(), StaticAuditOptions{PluginPath: nonExec})
		if err != nil {
			t.Fatalf("RunStaticAudit non-exec: %v", err)
		}
		if report.Passed || !report.HasFailureCode(CodeLaunchFailed) {
			t.Fatalf("non-executable report = %+v", report)
		}
	}
}

func TestRunStaticAudit_CanceledContext(t *testing.T) {
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	report, err := RunStaticAudit(cancelCtx, StaticAuditOptions{PluginPath: "whatever"})
	if err == nil {
		t.Fatalf("RunStaticAudit canceled: report=%+v, want error", report)
	}
	if report != nil {
		t.Fatalf("RunStaticAudit canceled report = %+v, want nil", report)
	}
}

func TestReport_FormattingAndFailureHelpers(t *testing.T) {
	report := NewReport("plugin-x", "static")
	report.AddCheck(CheckResult{Name: "ok", Passed: true, Message: "fine"})
	report.AddCheck(CheckResult{
		Name:        "protocol_version",
		Code:        CodeProtocolVersionMismatch,
		Passed:      false,
		Message:     "protocol_version=1, want 2",
		Remediation: "set protocol_version to 2",
		Details:     map[string]any{"got": uint32(1)},
	})
	if report.Passed {
		t.Fatal("report with failed check must not be Passed")
	}
	if !report.HasFailureCode(CodeProtocolVersionMismatch) {
		t.Fatal("HasFailureCode false")
	}
	if report.HasFailureCode("unknown") {
		t.Fatal("HasFailureCode unknown true")
	}
	if len(report.Failures()) != 1 || len(report.FailureCodes()) != 1 {
		t.Fatalf("Failures=%v FailureCodes=%v", report.Failures(), report.FailureCodes())
	}
	text := report.FormatText()
	for _, want := range []string{"plugin-x", "PASS", "FAIL", CodeProtocolVersionMismatch, "set protocol_version to 2"} {
		if !strings.Contains(text, want) {
			t.Fatalf("FormatText missing %q:\n%s", want, text)
		}
	}
	raw, err := report.FormatJSON()
	if err != nil {
		t.Fatalf("FormatJSON: %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal FormatJSON: %v", err)
	}
	if decoded.Plugin != "plugin-x" || len(decoded.Checks) != 2 || decoded.Passed {
		t.Fatalf("decoded report = %+v", decoded)
	}
}

func findCheck(report *Report, name string) *CheckResult {
	for i := range report.Checks {
		if report.Checks[i].Name == name {
			return &report.Checks[i]
		}
	}
	return nil
}

func findFailedCheck(report *Report, code string) *CheckResult {
	for i := range report.Checks {
		if !report.Checks[i].Passed && report.Checks[i].Code == code {
			return &report.Checks[i]
		}
	}
	return nil
}

func TestStaticAuditOptions_WithDefaultsFlushLimit(t *testing.T) {
	tests := []struct {
		name string
		in   time.Duration
		want time.Duration
	}{
		{name: "zero_uses_fixed_ceiling", in: 0, want: fixedFlushTimeoutLimit},
		{name: "over_ceiling_clamped", in: 4 * time.Second, want: fixedFlushTimeoutLimit},
		{name: "shorter_timeout_preserved", in: 300 * time.Millisecond, want: 300 * time.Millisecond},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := StaticAuditOptions{FlushTimeout: tc.in}.withDefaults()
			if got.FlushTimeout != tc.want {
				t.Fatalf("FlushTimeout = %s, want %s", got.FlushTimeout, tc.want)
			}
			if got.Model == "" {
				t.Fatal("withDefaults left Model empty")
			}
		})
	}
}

func TestRunStaticAudit_FlushLimitCannotBeRaisedByCaller(t *testing.T) {
	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := testPluginAuditOptions(t, "slow_flush_ack")
	opts.FlushTimeout = 4 * time.Second
	report, err := RunStaticAudit(runCtx, opts)
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if report.Passed {
		t.Fatalf("report passed with a 2.2s flush despite the fixed 2s limit: %s", report.FormatText())
	}
	if !report.HasFailureCode(CodeFlushAckTimeout) {
		t.Fatalf("want %s, got %v", CodeFlushAckTimeout, report.FailureCodes())
	}
}

func TestRunStaticAudit_OpenSessionProbesSendModel(t *testing.T) {
	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := testPluginAuditOptions(t, "require_model")
	report, err := RunStaticAudit(runCtx, opts)
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if !report.Passed {
		t.Fatalf("require_model report failed: %s", report.FormatText())
	}

	opts = testPluginAuditOptions(t, "require_model", "NIB_VERIFY_EXPECTED_MODEL=custom-audit-model")
	opts.Model = "custom-audit-model"
	report, err = RunStaticAudit(runCtx, opts)
	if err != nil {
		t.Fatalf("RunStaticAudit custom model: %v", err)
	}
	if !report.Passed {
		t.Fatalf("custom model report failed: %s", report.FormatText())
	}
}

func TestRunStaticAudit_CloseSessionFailureReported(t *testing.T) {
	for _, mode := range []string{"close_structured_error", "close_rpc_error"} {
		t.Run(mode, func(t *testing.T) {
			runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			report, err := RunStaticAudit(runCtx, testPluginAuditOptions(t, mode))
			if err != nil {
				t.Fatalf("RunStaticAudit: %v", err)
			}
			if report.Passed {
				t.Fatalf("report passed despite CloseSession failure: %s", report.FormatText())
			}
			if !report.HasFailureCode(CodeCloseSessionFailed) {
				t.Fatalf("want %s, got %v", CodeCloseSessionFailed, report.FailureCodes())
			}
			clean := findCheck(report, "clean_exit")
			if clean == nil || !clean.Passed {
				t.Fatalf("clean_exit should remain independent and pass: %+v", clean)
			}
		})
	}
}

func TestRunStaticAudit_DeepTempDirSocketFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket path limit is POSIX-specific")
	}
	deep := filepath.Join(t.TempDir(), strings.Repeat("nested-directory-", 10))
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatalf("mkdir deep temp dir: %v", err)
	}
	if len(deep) <= 60 {
		t.Fatalf("deep temp dir %q is not long enough (%d chars)", deep, len(deep))
	}
	t.Setenv("TMPDIR", deep)
	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	report, err := RunStaticAudit(runCtx, testPluginAuditOptions(t, "compliant"))
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if !report.Passed {
		t.Fatalf("deep TMPDIR report failed: %s", report.FormatText())
	}
}

func TestRunStaticAudit_DualProtocolExecutableSelectsV2(t *testing.T) {
	if runtime.GOOS != "windows" {
		deep := filepath.Join(t.TempDir(), strings.Repeat("nested-directory-", 10))
		if err := os.MkdirAll(deep, 0o755); err != nil {
			t.Fatalf("mkdir deep temp dir: %v", err)
		}
		if len(deep) <= 60 {
			t.Fatalf("deep temp dir %q is not long enough (%d chars)", deep, len(deep))
		}
		t.Setenv("TMPDIR", deep)
	}
	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	report, err := RunStaticAudit(runCtx, testPluginAuditOptions(t, "dual_protocol"))
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if !report.Passed {
		t.Fatalf("dual-protocol report failed: %s", report.FormatText())
	}
}

func runWrapperTimeoutAudit(t *testing.T, wrapper string, startTimeout time.Duration) *Report {
	t.Helper()
	runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	report, err := RunStaticAudit(runCtx, StaticAuditOptions{
		PluginPath:   wrapper,
		StartTimeout: startTimeout,
		RPCTimeout:   2 * time.Second,
		FlushTimeout: 200 * time.Millisecond,
		ExitTimeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if report.Passed || !report.HasFailureCode(CodeLaunchFailed) {
		t.Fatalf("wrapper timeout report = %+v, want launch_failed", report)
	}
	return report
}

func readWorkerPID(t *testing.T, pidFile string) int {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read worker pid file %s: %v", pidFile, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid worker pid %q: %v", raw, err)
	}
	t.Cleanup(func() {
		if proc, findErr := os.FindProcess(pid); findErr == nil {
			_ = proc.Kill()
		}
	})
	return pid
}

func assertWorkerGoneImmediately(t *testing.T, pid int) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	}
	if linuxProcessRunning(pid) {
		t.Fatalf("wrapper-spawned worker %d still running after RunStaticAudit returned", pid)
	}
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); !os.IsNotExist(err) {
		t.Fatalf("wrapper-spawned worker %d still present in /proc after RunStaticAudit returned: err=%v", pid, err)
	}
}

func TestRunStaticAudit_WrapperTimeoutReapsLaunchedChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix process group wrapper test")
	}
	root := t.TempDir()
	pidFile := filepath.Join(root, "worker.pid")
	logFile := filepath.Join(root, "worker.log")
	wrapper := filepath.Join(root, "audit-wrapper")
	script := fmt.Sprintf("#!/bin/sh\nsleep 30 > '%s' 2>&1 &\necho $! > '%s'\nwait\n", logFile, pidFile)
	writeExecutableScript(t, wrapper, script)
	runWrapperTimeoutAudit(t, wrapper, 800*time.Millisecond)
	pid := readWorkerPID(t, pidFile)
	assertWorkerGoneImmediately(t, pid)
}

func TestRunStaticAudit_OrphanedWorkerReapedOnTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix process group wrapper test")
	}
	root := t.TempDir()
	pidFile := filepath.Join(root, "worker.pid")
	wrapper := filepath.Join(root, "audit-wrapper")
	script := fmt.Sprintf("#!/bin/sh\nsleep 30 &\necho $! > '%s'\nexit 0\n", pidFile)
	writeExecutableScript(t, wrapper, script)
	runWrapperTimeoutAudit(t, wrapper, 600*time.Millisecond)
	pid := readWorkerPID(t, pidFile)
	assertWorkerGoneImmediately(t, pid)
}

func TestRunStaticAudit_WrapperRealPluginWorkerReapedOnTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix shell wrapper test")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	root := t.TempDir()
	pidFile := filepath.Join(root, "worker.pid")
	logFile := filepath.Join(root, "worker.log")
	wrapper := filepath.Join(root, "audit-wrapper")
	script := fmt.Sprintf("#!/bin/sh\n%q -test.run='^TestVerifyHelperPlugin$' > %q 2>&1 &\necho $! > %q\nwait\n", exe, logFile, pidFile)
	writeExecutableScript(t, wrapper, script)
	runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	report, err := RunStaticAudit(runCtx, StaticAuditOptions{
		PluginPath:   wrapper,
		Env:          append(os.Environ(), "NIB_VERIFY_PLUGIN_MODE=compliant"),
		StartTimeout: 800 * time.Millisecond,
		RPCTimeout:   2 * time.Second,
		FlushTimeout: 200 * time.Millisecond,
		ExitTimeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunStaticAudit: %v", err)
	}
	if report.Passed || !report.HasFailureCode(CodeLaunchFailed) {
		t.Fatalf("wrapper timeout report = %+v, want launch_failed", report)
	}
	pid := readWorkerPID(t, pidFile)
	assertWorkerGoneImmediately(t, pid)
}

func TestRunStaticAudit_DetachedOrphanWorkerReapedOnTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix detached-session wrapper test")
	}
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is not available")
	}
	root := t.TempDir()
	pidFile := filepath.Join(root, "worker.pid")
	logFile := filepath.Join(root, "worker.log")
	wrapper := filepath.Join(root, "audit-wrapper")
	script := fmt.Sprintf("#!/bin/sh\nsetsid sleep 30 > '%s' 2>&1 &\necho $! > '%s'\nexit 0\n", logFile, pidFile)
	writeExecutableScript(t, wrapper, script)
	runWrapperTimeoutAudit(t, wrapper, 500*time.Millisecond)
	pid := readWorkerPID(t, pidFile)
	assertWorkerGoneImmediately(t, pid)
}

func TestRunStaticAudit_DetachedWaitingWrapperTimeoutReapsWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix detached-session wrapper test")
	}
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is not available")
	}
	root := t.TempDir()
	pidFile := filepath.Join(root, "worker.pid")
	logFile := filepath.Join(root, "worker.log")
	wrapper := filepath.Join(root, "audit-wrapper")
	script := fmt.Sprintf("#!/bin/sh\nsetsid sleep 30 > '%s' 2>&1 &\necho $! > '%s'\nwait\n", logFile, pidFile)
	writeExecutableScript(t, wrapper, script)
	runWrapperTimeoutAudit(t, wrapper, 500*time.Millisecond)
	pid := readWorkerPID(t, pidFile)
	assertWorkerGoneImmediately(t, pid)
}

func TestRunStaticAudit_AllowlistedOrphanSameGroupReapedOnTimeout(t *testing.T) {
	requireLinuxForOwnershipTest(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	root := t.TempDir()
	pidFile := filepath.Join(root, "worker.pid")
	logFile := filepath.Join(root, "worker.log")
	wrapper := filepath.Join(root, "audit-wrapper")
	writeAllowlistedPluginWrapper(t, wrapper, exe, pidFile, logFile, false)
	runWrapperTimeoutAudit(t, wrapper, 800*time.Millisecond)
	pid := readWorkerPID(t, pidFile)
	assertWorkerGoneImmediately(t, pid)
}

func TestRunStaticAudit_AllowlistedOrphanDetachedReapedOnTimeout(t *testing.T) {
	requireLinuxForOwnershipTest(t)
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is not available")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	root := t.TempDir()
	pidFile := filepath.Join(root, "worker.pid")
	logFile := filepath.Join(root, "worker.log")
	wrapper := filepath.Join(root, "audit-wrapper")
	writeAllowlistedPluginWrapper(t, wrapper, exe, pidFile, logFile, true)
	runWrapperTimeoutAudit(t, wrapper, 800*time.Millisecond)
	pid := readWorkerPID(t, pidFile)
	assertWorkerGoneImmediately(t, pid)
}

func TestRunStaticAudit_GracefulShutdownLiveProviderFailsAndReaps(t *testing.T) {
	requireLinuxForOwnershipTest(t)
	for _, detached := range []bool{false, true} {
		name := "same_group"
		if detached {
			name = "detached"
		}
		if detached {
			if _, err := exec.LookPath("setsid"); err != nil {
				t.Skip("setsid is not available")
			}
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			pidFile := filepath.Join(root, "provider.pid")
			mode := "leak_provider"
			if detached {
				mode = "leak_provider_detached"
			}
			runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			report, err := RunStaticAudit(runCtx, testPluginAuditOptions(t, mode, "NIB_VERIFY_PROVIDER_PID_FILE="+pidFile))
			if err != nil {
				t.Fatalf("RunStaticAudit: %v", err)
			}
			if report.Passed {
				t.Fatalf("report passed despite live provider child: %s", report.FormatText())
			}
			if !report.HasFailureCode(CodeCleanExitFailed) {
				t.Fatalf("want %s, got %v", CodeCleanExitFailed, report.FailureCodes())
			}
			clean := findCheck(report, "clean_exit")
			if clean == nil || clean.Passed {
				t.Fatalf("clean_exit should fail when cleanup reaps surviving descendants: %+v", clean)
			}
			assertWorkerGoneImmediately(t, readWorkerPID(t, pidFile))
		})
	}
}

func TestRunStaticAudit_UnrelatedCallerChildSurvivesDuringAudit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix unrelated-child regression")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep is not available")
	}
	root := t.TempDir()
	startedFile := filepath.Join(root, "getcapabilities.started")
	releaseFile := filepath.Join(root, "getcapabilities.release")
	opts := testPluginAuditOptions(t, "compliant",
		"NIB_VERIFY_GATE_STARTED="+startedFile,
		"NIB_VERIFY_GATE_RELEASE="+releaseFile,
	)
	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	type auditResult struct {
		report *Report
		err    error
	}
	done := make(chan auditResult, 1)
	go func() {
		report, auditErr := RunStaticAudit(runCtx, opts)
		done <- auditResult{report: report, err: auditErr}
	}()
	waitForTestFile(t, startedFile)
	helper := exec.Command(sleepPath, "30")
	if err := helper.Start(); err != nil {
		t.Fatalf("start unrelated caller child: %v", err)
	}
	helperWaited := false
	defer func() {
		if helperWaited || helper.Process == nil {
			return
		}
		_ = helper.Process.Kill()
		_, _ = helper.Process.Wait()
	}()
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("release GetCapabilities gate: %v", err)
	}
	result := <-done
	if result.err != nil {
		t.Fatalf("RunStaticAudit: %v", result.err)
	}
	if !result.report.Passed {
		t.Fatalf("audit failed with unrelated caller child present: %s", result.report.FormatText())
	}
	if !linuxProcessRunning(helper.Process.Pid) {
		t.Fatalf("unrelated caller child %d was killed during audit", helper.Process.Pid)
	}
	if err := helper.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("kill unrelated caller child: %v", err)
	}
	waitErr := helper.Wait()
	helperWaited = true
	if waitErr == nil {
		t.Fatalf("unrelated caller child exited without expected signal")
	}
	if strings.Contains(waitErr.Error(), "no child processes") {
		t.Fatalf("caller Wait lost the unrelated child: %v", waitErr)
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		t.Fatalf("caller Wait error = %T %v, want *exec.ExitError", waitErr, waitErr)
	}
}

func TestRunStaticAudit_ConcurrentAuditRespectsContextDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix supervisor concurrency regression")
	}
	root := t.TempDir()
	startedFile := filepath.Join(root, "first.started")
	releaseFile := filepath.Join(root, "first.release")
	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelFirst()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = RunStaticAudit(firstCtx, testPluginAuditOptions(t, "compliant",
			"NIB_VERIFY_GATE_STARTED="+startedFile,
			"NIB_VERIFY_GATE_RELEASE="+releaseFile,
		))
	}()
	released := false
	defer func() {
		if !released {
			_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		}
		cancelFirst()
		select {
		case <-firstDone:
		case <-time.After(10 * time.Second):
			t.Errorf("first audit did not finish after release")
		}
	}()
	waitForTestFile(t, startedFile)
	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancelSecond()
	secondStart := time.Now()
	secondOpts := testPluginAuditOptions(t, "compliant",
		"NIB_VERIFY_GATE_STARTED="+filepath.Join(root, "second.started"),
		"NIB_VERIFY_GATE_RELEASE="+filepath.Join(root, "second.release"),
	)
	secondErr := make(chan error, 1)
	go func() {
		_, err := RunStaticAudit(secondCtx, secondOpts)
		secondErr <- err
	}()
	select {
	case err := <-secondErr:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("second audit error = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(secondStart); elapsed > 4*time.Second {
			t.Fatalf("second audit returned after %s, expected prompt deadline handling", elapsed)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("second audit blocked behind active audit instead of honoring context deadline")
	}
	select {
	case <-firstDone:
		t.Fatal("first audit finished before its GetCapabilities gate was released")
	default:
	}
	released = true
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatalf("release first GetCapabilities gate: %v", err)
	}
	<-firstDone
}

func waitForTestFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		<-ticker.C
	}
}

func requireLinuxForOwnershipTest(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc and subreaper process ownership test")
	}
}

func writeAllowlistedPluginWrapper(t *testing.T, wrapper, exe, pidFile, logFile string, detached bool) {
	t.Helper()
	handshakeEnv := `PATH="$PATH" NIB_HARNESS_PLUGIN="$NIB_HARNESS_PLUGIN" PLUGIN_CLIENT_CERT="$PLUGIN_CLIENT_CERT" PLUGIN_PROTOCOL_VERSIONS="$PLUGIN_PROTOCOL_VERSIONS" PLUGIN_UNIX_SOCKET_DIR="$PLUGIN_UNIX_SOCKET_DIR" PLUGIN_MIN_PORT="$PLUGIN_MIN_PORT" PLUGIN_MAX_PORT="$PLUGIN_MAX_PORT" NIB_VERIFY_PLUGIN_MODE=compliant`
	var body string
	if detached {
		body = fmt.Sprintf(
			"setsid sh -c 'echo $$ > \"$1\"; shift; exec \"$@\"' sh %q env -i %s %q -test.run='^TestVerifyHelperPlugin$' > %q 2>&1 &\ni=0; while [ ! -s %q ] && [ $i -lt 100 ]; do i=$((i+1)); sleep 0.01; done\nexit 0\n",
			pidFile, handshakeEnv, exe, logFile, pidFile)
	} else {
		body = fmt.Sprintf("env -i %s %q -test.run='^TestVerifyHelperPlugin$' > %q 2>&1 &\necho $! > %q\nexit 0\n",
			handshakeEnv, exe, logFile, pidFile)
	}
	writeExecutableScript(t, wrapper, "#!/bin/sh\n"+body)
}

func linuxProcessRunning(pid int) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	text := string(raw)
	end := strings.LastIndex(text, ")")
	if end < 0 || end+2 >= len(text) {
		return true
	}
	state := text[end+2]
	return state != 'Z' && state != 'X'
}

func TestRunStaticAudit_StartupContextDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("posix shell wrapper test")
	}
	root := t.TempDir()
	wrapper := filepath.Join(root, "slow-start")
	writeExecutableScript(t, wrapper, "#!/bin/sh\nsleep 30\n")
	runCtx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	report, err := RunStaticAudit(runCtx, StaticAuditOptions{
		PluginPath:   wrapper,
		StartTimeout: 20 * time.Second,
		RPCTimeout:   2 * time.Second,
		FlushTimeout: 200 * time.Millisecond,
		ExitTimeout:  2 * time.Second,
	})
	if err == nil {
		t.Fatalf("RunStaticAudit returned nil error for expired startup context (report=%+v)", report)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunStaticAudit error = %v, want context.DeadlineExceeded", err)
	}
}

func TestFormatWindowsBatchCommandLine(t *testing.T) {
	got := formatWindowsBatchCommandLine(
		`C:\Program Files\cmd.exe`,
		`C:\dir with space\sdk.cmd`,
		[]string{`arg with space`, `plain`},
	)
	want := `"C:\Program Files\cmd.exe" /d /s /c ""C:\dir with space\sdk.cmd" "arg with space" "plain""`
	if got != want {
		t.Fatalf("command line = %q, want %q", got, want)
	}
}
