//go:build integration

package runner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/harness/verify"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// claudeIntegrationImage MUST stay a glibc image: the bundled Claude Code binary
// is manylinux_2_17 and never runs on musl/alpine.
const claudeIntegrationImage = "docker.io/library/golang:1.27"

const (
	// claudeTestAPIKey is the in-memory provider secret the proxy must inject.
	claudeTestAPIKey = "sk-ant-in-memory"
	// claudeTestTenantHeader/claudeTestTenant prove provider custom headers are
	// forwarded verbatim rather than dropped at the loopback boundary.
	claudeTestTenantHeader = "X-Stub-Tenant"
	claudeTestTenant       = "sofa-int"
	// claudeReportPath is the declared artifact path inside the sofa artifact root.
	claudeReportPath = ".sofa/artifacts/report.json"
)

// requireClaudeBundleToolchain skips when the Python bundler prerequisites are
// absent, because the bundle ships a real CPython plus the bundled CLI. A uv
// installed outside PATH (CI images, uv's own default ~/.local/bin) still counts,
// so the check accepts an explicit directory via SOFA_TEST_UV/UV.
func requireClaudeBundleToolchain(t *testing.T) {
	t.Helper()
	uvPath := resolveUv(t)
	if uvPath == "" {
		t.Skip("skip: uv is not installed, so the claude bundle cannot be built offline")
	}
	uvDir := filepath.Dir(uvPath)
	pathValue := os.Getenv("PATH")
	if pathValue == "" {
		pathValue = uvDir
	} else {
		pathValue = uvDir + string(os.PathListSeparator) + pathValue
	}
	t.Setenv("PATH", pathValue)
}

// resolveUv returns the uv executable used to build the bundle, preferring an
// explicit override and falling back to PATH and uv's documented install dirs.
func resolveUv(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{os.Getenv("SOFA_TEST_UV"), os.Getenv("UV")} {
		if candidate == "" {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			return candidate
		}
		t.Fatalf("SOFA_TEST_UV/UV=%q must name an executable uv", candidate)
	}
	if found, err := exec.LookPath("uv"); err == nil {
		return found
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for _, candidate := range []string{
		filepath.Join(home, ".local", "bin", "uv"),
		filepath.Join(home, ".cargo", "bin", "uv"),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			return candidate
		}
	}
	return ""
}

// requireClaudeCredentiallessHost keeps the credentialless 401 assertion honest:
// inside a sofa sandbox container the refusal is unconditional, but on a
// developer box with a real Claude login the no-credential path does not exist.
func requireClaudeCredentiallessHost(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/.sofa/harness"); err == nil {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", ".credentials.json")); err == nil {
		t.Skip("skip: this host has a real ~/.claude login, so the credentialless path is not exercised")
	}
}

// TestClaudePluginBundleLayoutAndCredentialGate pins the two bundle invariants
// the installer must guarantee plus the credential firewall: a symlink-free
// tree, an executable _bundled/claude, and a 401 for a credentialless session
// that tries to smuggle a host-mode hint through the options object.
func TestClaudePluginBundleLayoutAndCredentialGate(t *testing.T) {
	requireClaudeBundleToolchain(t)
	requireClaudeCredentiallessHost(t)
	pluginRoot := installClaudeBundle(t, true)

	pluginDir := filepath.Join(pluginRoot, "sofa-harness-claude", "linux_amd64")
	// The SDK wheel vendors the Claude Code CLI inside its own package tree, so
	// the bundle ships it at lib/site-packages/claude_agent_sdk/_bundled/claude.
	bundled := filepath.Join(pluginDir, "lib", "site-packages", "claude_agent_sdk", "_bundled", "claude")
	info, err := os.Stat(bundled)
	require.NoError(t, err, "bundled claude CLI must exist at %s", bundled)
	assert.True(t, info.Mode().Perm()&0o111 != 0, "bundled claude CLI must be executable, mode=%v", info.Mode())

	launcher := filepath.Join(pluginDir, "sofa-harness-claude")
	linfo, err := os.Stat(launcher)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), linfo.Mode().Perm(), "plugin entrypoint must be 0755")

	require.NoError(t, filepath.Walk(pluginDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("installed claude bundle must be symlink-free, found %s", path)
		}
		return nil
	}))

	prepared, err := harnessinstaller.NewInstaller().Prepare(context.Background(),
		harnessspec.HarnessConfig{Name: "claude"}.Pure(), harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		harnessinstaller.ResolveOptions{PluginDir: pluginRoot})
	require.NoError(t, err)

	workDir := t.TempDir()
	opener, err := harnessruntime.NewHostSubprocessOpener(prepared.HostPath, workDir, os.Environ(),
		harnessruntime.OpenerOptions{StartTimeout: 120 * time.Second})
	require.NoError(t, err)
	defer opener.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// The options object carries a forged host-mode hint: inside a container the
	// plugin must still refuse, proving the credential matrix is not client-tunable.
	// v2 opens credentialless sessions lazily so the static audit can probe
	// OpenSession/Flush before any provider call, so the 401 must surface on the
	// first turn instead of at open time.
	sess, err := opener.Open(ctx, harnessruntime.SessionConfig{
		SessionID:             "sess-claude-401",
		Model:                 "claude-haiku-4-5",
		WorkingDirectory:      workDir,
		SessionStoreDirectory: t.TempDir(),
		PermissionMode:        "default",
		HarnessOptionsJSON:    []byte(`{"_test_runtime_mode":"host"}`),
	})
	require.NoError(t, err)
	_, err = sess.RunTurn(ctx, "ping", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
}

// TestClaudePluginBundlePassesNibHarnessVerify runs the two-phase black-box
// verifier (static audit + Anthropic SSE chaos scenarios) against the installed
// host bundle, pinning Slice 248's verify acceptance gate.
func TestClaudePluginBundlePassesNibHarnessVerify(t *testing.T) {
	requireClaudeBundleToolchain(t)
	pluginRoot := installClaudeBundle(t, true)

	prepared, err := harnessinstaller.NewInstaller().Prepare(context.Background(),
		harnessspec.HarnessConfig{Name: "claude"}.Pure(), harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		harnessinstaller.ResolveOptions{PluginDir: pluginRoot})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	result, err := verify.RunVerify(ctx, verify.VerifyOptions{
		PluginPath:   prepared.HostPath,
		WorkDir:      t.TempDir(),
		Env:          os.Environ(),
		ProviderType: "anthropic",
	})
	require.NoError(t, err)
	require.NotNil(t, result.Static)
	require.NotNil(t, result.Chaos)
	require.True(t, result.Passed, "verify failed:\n%s", result.FormatText())
	require.True(t, result.Static.Passed, "static audit failed:\n%s", result.Static.FormatText())
	require.True(t, result.Chaos.Passed, "chaos scenarios failed:\n%s", result.Chaos.FormatText())
	assert.Equal(t, 0, result.ExitCode())
}

// TestClaudePluginHostBundleWorkGatekeeperQC drives the installed bundle through
// Work, a host gatekeeper and a read-only QC turn against a deterministic
// Anthropic SSE endpoint, asserting the in-memory proxy injects the real provider
// credential and the configured custom header while never leaking the loopback
// placeholder upstream. Provider auth needs no host login, so this case also runs
// inside a sandbox container.
func TestClaudePluginHostBundleWorkGatekeeperQC(t *testing.T) {
	requireClaudeBundleToolchain(t)

	stub := newAnthropicSSEStub(t, "claude-haiku-4-5")
	defer stub.Close()
	pluginRoot := installClaudeBundle(t, true)

	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoForRunner(t)
	sharedRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	ledger := git.NewLedger(git.SourceRef{URL: bareDir, Branch: "main"})
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{Ledger: ledger})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		Ledger:              ledger,
		OwnerNode:           "worker.claude",
		CheckpointStatePath: filepath.Join(sharedRoot, "cp-ckpt.json"),
		StatePath:           filepath.Join(sharedRoot, "cp-state.json"),
	})
	require.NoError(t, err)

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      gitAdapter,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
		SessionLauncher: &runner.HostSessionLauncher{ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"), StartTimeout: 120 * time.Second},
	})
	require.NoError(t, err)

	t.Setenv("SOFA_TEST_CLAUDE_TOKEN", "sk-ant-in-memory")
	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       "run-int-claude",
		NodeAddr:    "worker.claude",
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		TempRoot:    filepath.Join(sharedRoot, "runner-tmp"),
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.host": {Runtime: "host", Network: "host"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{"harness.claude": {Name: "claude"}},
		ModelProviders: map[string]provider.Config{
			"anthropic": {
				Type:     provider.TypeAnthropic,
				Endpoint: stub.URL(),
				APIKey:   strPtr(claudeTestAPIKey),
				Headers:  cty.MapVal(map[string]cty.Value{claudeTestTenantHeader: cty.StringVal(claudeTestTenant)}),
			},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("host"),
			Harness:       baseHarnessRef("claude"),
			ModelProvider: baseProviderRef("anthropic"),
			Model:         "claude-haiku-4-5",
			SystemPrompt:  cty.StringVal("work"),
			Prompt:        cty.StringVal("Implement feature"),
			WritablePaths: []string{"allowed/**"},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Criteria: cty.MapVal(map[string]cty.Value{
					"read_only_isolation": cty.StringVal("QC must not mutate the workspace or artifacts"),
				}),
				Model:       "claude-haiku-4-5",
				MaxQCRounds: 2,
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name:             "verify_feature",
					Command:          []string{"sh", "-c", `test -f allowed/feature.txt`},
					WorkingDir:       ".",
					Timeout:          "1m",
					ExpectExitCode:   0,
					RequireCleanTree: true,
				}},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, "failure_reason=%s", outcome.FailureReason)
	require.Equal(t, git.CandidateBranchName("run-int-claude", "worker.claude", 1), outcome.WorkBranch)
	require.NotEqual(t, baseSHA, outcome.CommitSHA)
	require.Len(t, outcome.Artifacts, 1)

	calls := stub.Calls()
	require.NotEmpty(t, calls, "the stubbed anthropic endpoint was never called")
	for _, call := range calls {
		assert.NotEqual(t, "sofa-loopback", call.APIKey, "the loopback placeholder must never reach the endpoint")
		assert.NotEqual(t, "Bearer sofa-loopback", call.Authorization)
	}
	assert.True(t, stub.SawProviderCredential(), "the endpoint must see the exact provider credential")
	assert.False(t, stub.LeakedLoopbackPlaceholder(), "the plugin placeholder must never be forwarded upstream")
	assert.True(t, stub.SawCustomHeader(), "provider custom headers must be forwarded verbatim")
}

// TestClaudePluginContainerBundleWorkGatekeeperQC is the doc's container case:
// the same Work -> gatekeeper -> QC chain runs inside docker.io/library/golang:1.27
// (glibc, never alpine) with a bundle installed by the real installer.
func TestClaudePluginContainerBundleWorkGatekeeperQC(t *testing.T) {
	requireContainerRuntime(t)
	requireClaudeBundleToolchain(t)

	stub := newAnthropicSSEStub(t, "claude-haiku-4-5")
	defer stub.Close()
	pluginRoot := installClaudeBundle(t, false)

	ctx := context.Background()
	bareDir, _, _ := initBareRepoForRunner(t)
	sharedRoot := t.TempDir()
	blobStore, err := blob.NewLocalStore(filepath.Join(sharedRoot, "blobs"))
	require.NoError(t, err)
	artSvc := artifact.NewService(blobStore, artifact.ServiceOptions{})
	ledger := git.NewLedger(git.SourceRef{URL: bareDir, Branch: "main"})
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{Ledger: ledger})
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{
		InitialEpoch:        1,
		Ledger:              ledger,
		OwnerNode:           "worker.claude-container",
		CheckpointStatePath: filepath.Join(sharedRoot, "cp-ckpt.json"),
		StatePath:           filepath.Join(sharedRoot, "cp-state.json"),
	})
	require.NoError(t, err)

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:  cp,
		GitAdapter:    gitAdapter,
		BlobStore:     blobStore,
		ArtifactSvc:   artSvc,
		SandboxEngine: sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{}),
		SessionLauncher: &runner.ContainerSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 180 * time.Second,
		},
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       "run-int-claude-container",
		NodeAddr:    "worker.claude-container",
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		TempRoot:    filepath.Join(sharedRoot, "runner-tmp"),
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.glibc": {Runtime: "podman", Image: claudeIntegrationImage, Network: "bridge"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{"harness.claude": claudeHarnessConfig(nil)},
		ModelProviders: map[string]provider.Config{
			"anthropic": {
				Type:     provider.TypeAnthropic,
				Endpoint: stub.URL(),
				APIKey:   strPtr(claudeTestAPIKey),
				Headers:  cty.MapVal(map[string]cty.Value{claudeTestTenantHeader: cty.StringVal(claudeTestTenant)}),
			},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("glibc"),
			Harness:       baseHarnessRef("claude"),
			ModelProvider: baseProviderRef("anthropic"),
			Model:         "claude-haiku-4-5",
			SystemPrompt:  cty.StringVal("work"),
			Prompt:        cty.StringVal("Implement feature"),
			WritablePaths: []string{"allowed/**"},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Criteria: cty.MapVal(map[string]cty.Value{
					"read_only_isolation": cty.StringVal("QC must not mutate the workspace or artifacts"),
				}),
				Model:       "claude-haiku-4-5",
				MaxQCRounds: 2,
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name:             "verify_feature",
					Command:          []string{"sh", "-c", `test -f allowed/feature.txt`},
					WorkingDir:       ".",
					Timeout:          "1m",
					ExpectExitCode:   0,
					RequireCleanTree: true,
				}},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, "failure_reason=%s", outcome.FailureReason)
	assert.True(t, stub.SawProviderCredential(), "the container bundle must inject the exact provider credential")
	assert.False(t, stub.LeakedLoopbackPlaceholder())
}

// anthropicSSEStub answers /v1/messages with a deterministic streamed tool call
// to the sofa completion tool, which is what lets a scripted turn end the Work
// phase without a live model.
type anthropicSSEStub struct {
	server *httptest.Server
	t      *testing.T
	model  string
	mu     sync.Mutex
	calls  []stubCall
	// seq numbers the streamed responses so every tool_use id is unique; the CLI
	// drops a later tool call that reuses an id already in the conversation.
	seq int
}

type stubCall struct {
	Path          string
	Authorization string
	APIKey        string
	Headers       http.Header
}

func newAnthropicSSEStub(t *testing.T, model string) *anthropicSSEStub {
	t.Helper()
	stub := &anthropicSSEStub{t: t, model: model}
	stub.server = httptest.NewServer(http.HandlerFunc(stub.handle))
	return stub
}

func (s *anthropicSSEStub) URL() string { return s.server.URL }
func (s *anthropicSSEStub) Close()      { s.server.Close() }
func (s *anthropicSSEStub) Calls() []stubCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stubCall(nil), s.calls...)
}

// SawProviderCredential reports whether an upstream request carried the exact
// in-memory provider secret in the header the anthropic provider type selects
// (x-api-key for api_key auth, Authorization: Bearer for bearer auth).
func (s *anthropicSSEStub) SawProviderCredential() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if c.APIKey == claudeTestAPIKey || c.Authorization == "Bearer "+claudeTestAPIKey {
			return true
		}
	}
	return false
}

// SawCustomHeader reports whether the provider custom header reached upstream.
func (s *anthropicSSEStub) SawCustomHeader() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if c.Headers.Get(claudeTestTenantHeader) == claudeTestTenant {
			return true
		}
	}
	return false
}

// LeakedLoopbackPlaceholder reports whether the plugin's own placeholder
// credential escaped to the upstream endpoint.
func (s *anthropicSSEStub) LeakedLoopbackPlaceholder() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		for _, values := range c.Headers {
			for _, value := range values {
				if strings.Contains(value, "sofa-loopback") {
					return true
				}
			}
		}
	}
	return false
}

func (s *anthropicSSEStub) handle(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/v1/messages") {
		http.NotFound(w, r)
		return
	}
	body := map[string]any{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	call := stubCall{
		Path:          r.URL.Path,
		Authorization: r.Header.Get("Authorization"),
		APIKey:        r.Header.Get("X-Api-Key"),
		Headers:       r.Header.Clone(),
	}
	tool, input := stubToolCall(body)
	s.mu.Lock()
	s.calls = append(s.calls, call)
	s.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	write := func(event, payload string) {
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, payload)
		if flusher != nil {
			flusher.Flush()
		}
	}

	write("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_stub","type":"message","role":"assistant","model":%q,"content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1}}}`, s.model))
	write("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	write("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"stub"}}`)
	write("content_block_stop", `{"type":"content_block_stop","index":0}`)
	if tool != "" {
		s.mu.Lock()
		s.seq++
		id := fmt.Sprintf("toolu_stub_%d", s.seq)
		s.mu.Unlock()
		write("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, id, tool))
		write("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":%q}}`, input))
		write("content_block_stop", `{"type":"content_block_stop","index":1}`)
		write("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":12}}`)
	} else {
		write("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":12}}`)
	}
	write("message_stop", `{"type":"message_stop"}`)
}

// requestToolNames lists the tool names the client advertised, for diagnostics.
func requestToolNames(body map[string]any) []string {
	tools, _ := body["tools"].([]any)
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		if tool, ok := raw.(map[string]any); ok {
			if name, ok := tool["name"].(string); ok {
				names = append(names, name)
			}
		}
	}
	return names
}

// stubToolCall decides which tool the scripted assistant asks for and with which
// arguments. The Work turn writes the two files the runner requires (the writable
// feature plus the declared artifact) through the CLI's real tool pipeline and
// then asks for the advertised completion tool; the QC turn asks for the
// advertised verdict tool immediately because QC is read-only. The v2 plugin
// disables deferred MCP schemas so host tools are advertised eagerly, and the
// stub resolves them by marker rather than assuming any hardcoded namespace.
func stubToolCall(body map[string]any) (string, string) {
	if promptMentionsVerdict(body) {
		if terminalToolAccepted(body, "qc_submit_verdict") {
			return "", ""
		}
		if name := advertisedTool(body, "qc_submit_verdict"); name != "" {
			return name, `{"decision":"pass","summary":"stub qc"}`
		}
		return "", ""
	}
	created := createdFiles(body)
	switch {
	case !created["allowed/feature.txt"]:
		return "Write", `{"file_path":"allowed/feature.txt","content":"feature-v1\n"}`
	case !calledTool(body, "sofa_checkpoint"):
		// The host locks every non-checkpoint tool after the first business tool
		// call, so the scripted turn must checkpoint before writing the artifact.
		if name := advertisedTool(body, "sofa_checkpoint"); name != "" {
			return name, `{"completed":["wrote feature"],"next_steps":["write artifact"]}`
		}
		return "", ""
	case !created[claudeReportPath]:
		return "Write", `{"file_path":".sofa/artifacts/report.json","content":"{\"harness\":\"claude\"}\n"}`
	}
	if terminalToolAccepted(body, "complete_work") {
		return "", ""
	}
	if name := advertisedTool(body, "complete_work"); name != "" {
		return name, `{"summary":"stub work"}`
	}
	return "", ""
}

// advertisedTool returns the advertised tool whose name contains marker.
func advertisedTool(body map[string]any, marker string) string {
	for _, name := range requestToolNames(body) {
		if strings.Contains(name, marker) {
			return name
		}
	}
	return ""
}

// createdFiles reports which files the CLI already wrote successfully, derived
// from the tool results in the conversation, so a retried turn never rewrites.
func createdFiles(body map[string]any) map[string]bool {
	created := map[string]bool{}
	messages, _ := body["messages"].([]any)
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		content, ok := message["content"].([]any)
		if !ok {
			continue
		}
		for _, blockRaw := range content {
			block, ok := blockRaw.(map[string]any)
			if !ok || block["type"] != "tool_result" {
				continue
			}
			text := toolResultText(block)
			if !strings.Contains(text, "created successfully") {
				continue
			}
			if strings.Contains(text, "allowed/feature.txt") {
				created["allowed/feature.txt"] = true
			}
			if strings.Contains(text, claudeReportPath) {
				created[claudeReportPath] = true
			}
		}
	}
	return created
}

// terminalToolAccepted reports whether the named protocol tool already returned an
// accepted result. Once the host accepts a completion or verdict it locks the
// round, so the scripted assistant must answer with plain text and end its turn
// instead of calling another tool (which Gate 3 would deny forever).
func terminalToolAccepted(body map[string]any, marker string) bool {
	names := map[string]string{}
	messages, _ := body["messages"].([]any)
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		content, ok := message["content"].([]any)
		if !ok {
			continue
		}
		for _, blockRaw := range content {
			block, ok := blockRaw.(map[string]any)
			if !ok {
				continue
			}
			id, _ := block["id"].(string)
			name, _ := block["name"].(string)
			if block["type"] == "tool_use" && id != "" {
				names[id] = name
			}
		}
	}
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		content, ok := message["content"].([]any)
		if !ok {
			continue
		}
		for _, blockRaw := range content {
			block, ok := blockRaw.(map[string]any)
			if !ok || block["type"] != "tool_result" {
				continue
			}
			id, _ := block["tool_use_id"].(string)
			if !strings.Contains(names[id], marker) {
				continue
			}
			text := toolResultText(block)
			if strings.Contains(text, `"accepted":true`) || strings.Contains(text, "round already complete") {
				return true
			}
		}
	}
	return false
}

// calledTool reports whether the scripted conversation already issued the named
// tool, whether or not its result survived into the replayed history.
func calledTool(body map[string]any, name string) bool {
	messages, _ := body["messages"].([]any)
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		content, ok := message["content"].([]any)
		if !ok {
			continue
		}
		for _, blockRaw := range content {
			block, ok := blockRaw.(map[string]any)
			if !ok {
				continue
			}
			toolName, _ := block["name"].(string)
			if strings.Contains(toolName, name) {
				return true
			}
			if block["type"] == "tool_result" && strings.Contains(toolResultText(block), "checkpoint recorded") {
				return true
			}
		}
	}
	return false
}

// toolResultText flattens a tool_result block's textual payload.
func toolResultText(block map[string]any) string {
	switch content := block["content"].(type) {
	case string:
		return content
	case []any:
		var b strings.Builder
		for _, innerRaw := range content {
			inner, ok := innerRaw.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := inner["text"].(string); ok {
				b.WriteString(text)
			}
		}
		return b.String()
	}
	return ""
}

// promptMentionsVerdict reports whether the turn is the read-only QC turn by
// looking for the QC verdict tool name the runner puts in the QC prompt.
func promptMentionsVerdict(body map[string]any) bool {
	return strings.Contains(promptText(body), "sofa_qc_submit_verdict")
}

// promptText flattens every text block of the request so the stub can tell the
// Work turn from the QC turn without any model reasoning.
func promptText(body map[string]any) string {
	var b strings.Builder
	messages, _ := body["messages"].([]any)
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch content := message["content"].(type) {
		case string:
			b.WriteString(content)
		case []any:
			for _, blockRaw := range content {
				block, ok := blockRaw.(map[string]any)
				if !ok {
					continue
				}
				if text, ok := block["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
	}
	if system, ok := body["system"].(string); ok {
		b.WriteString(system)
	}
	return b.String()
}

// claudeHarnessConfig is the harness block under test.
func claudeHarnessConfig(extraOptions map[string]cty.Value) harnessspec.HarnessConfig {
	options := map[string]cty.Value{}
	for k, v := range extraOptions {
		options[k] = v
	}
	if len(options) == 0 {
		return harnessspec.HarnessConfig{Name: "claude"}
	}
	return harnessspec.HarnessConfig{Name: "claude", Options: cty.ObjectVal(options)}
}
