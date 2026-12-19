//go:build tsinterop

package harnesssdk

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-plugin"
	"github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
)

func typescriptSDKDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "typescript"))
}

func requireTypeScriptNodeModules(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "@grpc", "grpc-js")); err != nil {
		t.Skipf("TypeScript SDK node_modules missing (%v); run npm install in nib/sdk/typescript or drop -tags=tsinterop", err)
	}
}

func requireTypeScriptEchoCommand(t *testing.T) *exec.Cmd {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available on PATH; skipping TypeScript SDK interop test")
	}
	dir := typescriptSDKDir(t)
	requireTypeScriptNodeModules(t, dir)
	entry := filepath.Join(dir, "dist", "examples", "echo-harness.js")
	if _, err := os.Stat(entry); err != nil {
		t.Skipf("TypeScript SDK build artifacts missing (%v); run npm run build in nib/sdk/typescript", err)
	}
	posixLauncher := filepath.Join(dir, "bin", "nib-harness-echo")
	windowsLauncher := posixLauncher + ".cmd"
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(windowsLauncher); err != nil {
			t.Skipf("Windows launcher missing (%v); run npm run build in nib/sdk/typescript", err)
		}
		return exec.Command("cmd.exe", "/c", windowsLauncher)
	}
	if _, err := os.Stat(posixLauncher); err != nil {
		t.Skipf("POSIX launcher missing (%v); run npm run build in nib/sdk/typescript", err)
	}
	cmd := exec.Command(posixLauncher)
	cmd.Env = append(os.Environ(), "NIB_TEST_SENTINEL=kept")
	return cmd
}

func startTypeScriptEchoClient(t *testing.T, tcp bool) (*plugin.Client, harnessv2.AgentHarnessClient) {
	t.Helper()
	cfg := &plugin.ClientConfig{
		HandshakeConfig: Handshake,
		Plugins: plugin.PluginSet{
			PluginName: &GRPCPlugin{},
		},
		Cmd:              requireTypeScriptEchoCommand(t),
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		AutoMTLS:         true,
	}
	if tcp {
		port := reserveTCPPort(t)
		cfg.MinPort = port
		cfg.MaxPort = port
	}
	return startClient(t, cfg)
}

func assertTypeScriptEchoCapabilities(t *testing.T, client harnessv2.AgentHarnessClient) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	resp, err := client.GetCapabilities(ctx, &harnessv2.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities failed: %v", err)
	}
	if resp.GetHarnessName() != "echo-harness" || resp.GetHarnessVersion() != "0.1.0" || resp.GetProtocolVersion() != 2 {
		t.Fatalf("unexpected capabilities: %+v", resp)
	}
	if resp.GetSupportsSessionFork() {
		t.Fatalf("echo-harness must advertise supports_session_fork=false: %+v", resp)
	}
	wantTools := []string{"read_file", "write_file", "run_shell"}
	if len(resp.GetBuiltinTools()) != len(wantTools) {
		t.Fatalf("builtin tools = %+v, want %v", resp.GetBuiltinTools(), wantTools)
	}
	for i, want := range wantTools {
		if got := resp.GetBuiltinTools()[i].GetName(); got != want {
			t.Fatalf("builtin tool[%d] = %q, want %q", i, got, want)
		}
	}
}

func TestTypeScriptEchoInterop_AutoMTLSUnixAndTCP(t *testing.T) {
	for _, tcp := range []bool{false, true} {
		name := "unix"
		if tcp {
			name = "tcp"
		}
		t.Run(name, func(t *testing.T) {
			_, client := startTypeScriptEchoClient(t, tcp)
			assertTypeScriptEchoCapabilities(t, client)
		})
	}
}

func TestTypeScriptEchoInterop_OpenSessionAndForkRejection(t *testing.T) {
	_, client := startTypeScriptEchoClient(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	openResp, err := client.OpenSession(ctx, &harnessv2.OpenSessionRequest{
		SessionId:         "ts-interop-session",
		HostToolNamespace: "custom_ns",
	})
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	if openResp.GetError() != nil {
		t.Fatalf("OpenSession returned unexpected error: %+v", openResp.GetError())
	}
	if openResp.GetSessionId() != "ts-interop-session" || openResp.GetResumed() {
		t.Fatalf("unexpected OpenSession response: %+v", openResp)
	}
	forkResp, err := client.OpenSession(ctx, &harnessv2.OpenSessionRequest{
		SessionId:         "ts-interop-fork",
		ForkFromSessionId: "ts-interop-session",
	})
	if err != nil {
		t.Fatalf("OpenSession(fork) RPC failed: %v", err)
	}
	if forkResp.GetError() == nil || forkResp.GetError().GetCategory() != harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY || forkResp.GetError().GetHttpStatusCode() != 422 {
		t.Fatalf("fork rejection = %+v, want category=UNSUPPORTED_CAPABILITY(8) http=422", forkResp.GetError())
	}
}

func TestTypeScriptEchoInterop_RunTurnFlushAck(t *testing.T) {
	_, client := startTypeScriptEchoClient(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	defer func() { _ = stream.CloseSend() }()
	if err := stream.Send(&harnessv2.HostTurnFrame{Payload: &harnessv2.HostTurnFrame_FlushRequest{FlushRequest: &harnessv2.FlushRequest{FlushId: "flush-1"}}}); err != nil {
		t.Fatalf("send FlushRequest: %v", err)
	}
	for {
		frame, err := stream.Recv()
		if err != nil {
			t.Fatalf("receive FlushAck: %v", err)
		}
		if ack := frame.GetFlushAck(); ack != nil {
			if ack.GetFlushId() != "flush-1" {
				t.Fatalf("FlushAck id = %q, want flush-1", ack.GetFlushId())
			}
			return
		}
	}
}

func TestTypeScriptEchoLaunchers_POSIXAndWindowsParity(t *testing.T) {
	dir := typescriptSDKDir(t)
	posixPath := filepath.Join(dir, "bin", "nib-harness-echo")
	cmdPath := posixPath + ".cmd"
	nodePath := filepath.Join(dir, "bin", "nib-harness-echo.js")
	if _, err := os.Stat(filepath.Join(dir, "dist", "examples", "echo-harness.js")); err != nil {
		t.Skipf("TypeScript SDK build artifacts missing (%v); run npm run build in nib/sdk/typescript", err)
	}
	posix, err := os.ReadFile(posixPath)
	if err != nil {
		t.Fatalf("read POSIX launcher: %v", err)
	}
	windows, err := os.ReadFile(cmdPath)
	if err != nil {
		t.Fatalf("read Windows launcher: %v", err)
	}
	posixText := string(posix)
	if !strings.HasPrefix(posixText, "#!/bin/sh\n") || !strings.Contains(posixText, "exec node") || !strings.Contains(posixText, "echo-harness.js") {
		t.Fatalf("unexpected POSIX launcher content:\n%s", posixText)
	}
	windowsText := string(windows)
	if !strings.Contains(windowsText, "node") || !strings.Contains(windowsText, `"%~dp0..\dist\examples\echo-harness.js"`) {
		t.Fatalf("unexpected Windows launcher content:\n%s", windowsText)
	}
	if info, err := os.Stat(posixPath); err == nil && runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		t.Fatalf("POSIX launcher is not executable: mode=%v", info.Mode())
	}
	packageJSON, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		t.Fatalf("read package.json: %v", err)
	}
	if !strings.Contains(string(packageJSON), `"nib-harness-echo": "bin/nib-harness-echo.js"`) {
		t.Fatalf("package.json bin must point at the Node executable entry:\n%s", string(packageJSON))
	}
	nodeLauncher, err := os.ReadFile(nodePath)
	if err != nil {
		t.Fatalf("read Node launcher: %v", err)
	}
	nodeText := string(nodeLauncher)
	if !strings.HasPrefix(nodeText, "#!/usr/bin/env node\n") || !strings.Contains(nodeText, `require("../dist/examples/echo-harness.js").main()`) {
		t.Fatalf("unexpected Node launcher content:\n%s", nodeText)
	}
	if info, err := os.Stat(nodePath); err == nil && runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		t.Fatalf("Node launcher is not executable: mode=%v", info.Mode())
	}
}

func TestTypeScriptEchoInterop_NpmBinNodeEntry(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available on PATH; skipping TypeScript SDK interop test")
	}
	dir := typescriptSDKDir(t)
	requireTypeScriptNodeModules(t, dir)
	nodeLauncher := filepath.Join(dir, "bin", "nib-harness-echo.js")
	if _, err := os.Stat(nodeLauncher); err != nil {
		t.Skipf("TypeScript SDK build artifacts missing (%v); run npm run build in nib/sdk/typescript", err)
	}
	command := exec.Command("node", nodeLauncher)
	if runtime.GOOS != "windows" {
		binDir := filepath.Join(t.TempDir(), "node_modules", ".bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatalf("mkdir .bin: %v", err)
		}
		link := filepath.Join(binDir, "nib-harness-echo")
		if err := os.Symlink(nodeLauncher, link); err != nil {
			t.Fatalf("symlink npm bin: %v", err)
		}
		// Mirror npm's POSIX bin-link layout: node_modules/.bin/<name> symlinks
		// to the package's JS executable, whose require() resolves from its real path.
		command = exec.Command(link)
		command.Env = append(os.Environ(), "NIB_TEST_SENTINEL=kept")
	}
	cfg := &plugin.ClientConfig{
		HandshakeConfig: Handshake,
		Plugins: plugin.PluginSet{
			PluginName: &GRPCPlugin{},
		},
		Cmd:              command,
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		AutoMTLS:         true,
	}
	_, client := startClient(t, cfg)
	assertTypeScriptEchoCapabilities(t, client)
}

func TestTypeScriptEchoInterop_WindowsDefaultTransport(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("native Windows default transport test")
	}
	_, client := startTypeScriptEchoClient(t, false)
	assertTypeScriptEchoCapabilities(t, client)
}
