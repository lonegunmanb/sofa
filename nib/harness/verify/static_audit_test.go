package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/lonegunmanb/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
)

type auditStubHarness struct {
	harnessv2.UnimplementedAgentHarnessServer
	mode string
}

func TestVerifyHelperPlugin(t *testing.T) {
	mode := os.Getenv("NIB_VERIFY_PLUGIN_MODE")
	if mode == "" {
		return
	}
	if pidFile := os.Getenv("NIB_VERIFY_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	sdk.Serve(&auditStubHarness{mode: mode})
	os.Exit(0)
}

func (s *auditStubHarness) GetCapabilities(_ context.Context, _ *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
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
	case "fork_supported":
		resp.SupportsSessionFork = true
	}
	return resp, nil
}

func (s *auditStubHarness) OpenSession(_ context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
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
	if s.mode == "crash_on_close" {
		os.Exit(2)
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
