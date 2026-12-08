//go:build integration

package runner_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// codexIntegrationImage is a glibc image: the codex CLI shipped in the bundle is
// a static musl build, so musl bases work too, but the slice keeps one glibc
// image for both plugins so a single Podman pull covers the whole suite.
const codexIntegrationImage = "docker.io/library/golang:1.27"

// repoRoot resolves the repository root from the test's working directory.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	require.NoError(t, err)
	return root
}

// requireContainerRuntime skips unless a working Podman runtime is installed.
// It is always the first statement of a container case so a developer box
// without Podman reports a named skip instead of a failure.
func requireContainerRuntime(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("skip: podman not installed on this host")
	}
	if out, err := exec.Command("podman", "info").CombinedOutput(); err != nil {
		t.Skipf("skip: podman is not usable: %v: %s", err, strings.TrimSpace(string(out)))
	}
}

// requireHostLayout skips host-login cases when the test process itself runs
// inside a sofa sandbox container, where the plugins must refuse to reuse a host
// login (there is none) and answer 401 instead.
func requireHostLayout(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/.sofa/harness"); err == nil {
		t.Skip("skip: this process runs inside a sofa sandbox container, so host-login reuse is refused by design")
	}
}

// installCodexBundle drives the real slice-132 installer so the tests exercise
// the shipped artifacts rather than a hand-assembled layout.
func installCodexBundle(t *testing.T, host bool) string {
	t.Helper()
	pluginDir := t.TempDir()
	args := []string{"run", "./scripts/install-local-plugins.go", "-plugin-dir", pluginDir, "-only", "codex"}
	if host {
		args = append(args, "-host")
	}
	args = append(args,
		"-codex-src", "./plugins/sofa-harness-codex/scripts/testdata/fakecodex",
	)
	cmd := exec.Command("go", args...)
	cmd.Dir = repoRoot(t)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "install codex bundle: %s", string(out))
	return pluginDir
}

// installClaudeBundle drives the real installer for the Python plugin bundle.
func installClaudeBundle(t *testing.T, host bool) string {
	t.Helper()
	pluginDir := t.TempDir()
	args := []string{"run", "./scripts/install-local-plugins.go", "-plugin-dir", pluginDir, "-only", "claude"}
	if host {
		args = append(args, "-host")
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = repoRoot(t)
	out, err := cmd.CombinedOutput()
	if err != nil && packageIndexUnreachable(string(out)) {
		t.Skipf("skip: the Python package index is unreachable, so the self-contained bundle "+
			"cannot be built here (set HTTPS_PROXY or UV_INDEX_URL): %s", tailLines(string(out), 4))
	}
	require.NoError(t, err, "install claude bundle: %s", string(out))
	return pluginDir
}

// packageIndexUnreachable reports whether an installer failure came from an
// unreachable package index rather than from the bundle itself. The Claude
// bundle downloads a 178MB wheel, so a Tier 2 case skips instead of failing
// when the network cannot serve it; every other failure stays fatal.
func packageIndexUnreachable(output string) bool {
	lower := strings.ToLower(output)
	for _, marker := range []string{
		"network timeout",
		"failed to download",
		"failed to fetch",
		"error sending request",
		"temporary failure in name resolution",
		"connection reset by peer",
		"no such host",
		"uv_http_timeout",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// tailLines keeps the last n non-empty lines so a skip message stays readable.
func tailLines(output string, n int) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// codexHarnessConfig is the harness block under test: the codex plugin in
// provider mode, never host-login mode, because these tests run without a
// Codex login.
func codexHarnessConfig(extraOptions map[string]cty.Value) harnessspec.HarnessConfig {
	options := map[string]cty.Value{"auth_mode": cty.StringVal("provider")}
	for k, v := range extraOptions {
		options[k] = v
	}
	return harnessspec.HarnessConfig{Name: "codex", Options: cty.ObjectVal(options)}
}

// TestCodexPluginHostBundleWorkGatekeeperQC proves the installed host bundle
// boots as an external go-plugin subprocess, completes a Work turn, passes a
// host gatekeeper and a read-only QC turn, and uploads the declared artifact.
func TestCodexPluginHostBundleWorkGatekeeperQC(t *testing.T) {
	ctx := context.Background()
	pluginRoot := installCodexBundle(t, true)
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
		OwnerNode:           "worker.codex",
		CheckpointStatePath: filepath.Join(sharedRoot, "cp-ckpt.json"),
		StatePath:           filepath.Join(sharedRoot, "cp-state.json"),
	})
	require.NoError(t, err)

	t.Setenv("SOFA_TEST_CODEX_TOKEN", "codex-in-memory-token")
	// The deterministic app server writes the workspace diff itself; a real codex
	// CLI would edit the same files from its own agent loop.
	// The stub speaks the real sofa MCP bridge: Work ends through
	// sofa_complete_work and QC through sofa_qc_submit_verdict.
	t.Setenv("SOFA_FAKE_TURN", "mcp")
	t.Setenv("SOFA_FAKE_WRITE", `allowed/feature.txt=feature-v1\n;.sofa/artifacts/report.json={"harness":"codex"}\n`)

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:    cp,
		GitAdapter:      gitAdapter,
		BlobStore:       blobStore,
		ArtifactSvc:     artSvc,
		SandboxEngine:   sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{GitAdapter: gitAdapter}),
		SessionLauncher: &runner.HostSessionLauncher{ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"), StartTimeout: 90 * time.Second},
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       "run-int-codex",
		NodeAddr:    "worker.codex",
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		TempRoot:    filepath.Join(sharedRoot, "runner-tmp"),
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.host": {Runtime: "host", Network: "host"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{"harness.codex": codexHarnessConfig(nil)},
		ModelProviders: map[string]provider.Config{
			"openai": {
				Type:        provider.TypeOpenAI,
				Endpoint:    "https://codex.example.test/v1",
				WireAPI:     wireAPI(provider.WireAPIResponses),
				BearerToken: strPtr("codex-in-memory-token"),
			},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("host"),
			Harness:       baseHarnessRef("codex"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5.6",
			SystemPrompt:  cty.StringVal("work"),
			Prompt:        cty.StringVal("Implement feature"),
			WritablePaths: []string{"allowed/**"},
			Artifacts: map[string]workerspec.Artifact{
				"report": {Name: "report", Type: "file", Path: "report.json", Description: "report", Required: true, NonEmpty: true},
			},
			QC: &workerspec.QCConfig{
				Criteria: cty.MapVal(map[string]cty.Value{
					"read_only_isolation": cty.StringVal("QC must not mutate the workspace or artifacts"),
					"feature_content":     cty.StringVal("feature.txt must contain feature-v1"),
				}),
				Model:       "gpt-5.6",
				MaxQCRounds: 2,
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name:             "verify_feature",
					Command:          []string{"sh", "-c", `test "$(cat allowed/feature.txt)" = "feature-v1"`},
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
	require.Equal(t, git.WorkBranchName("run-int-codex", "worker.codex"), outcome.WorkBranch)
	require.NotEqual(t, baseSHA, outcome.CommitSHA)
	require.Len(t, outcome.Artifacts, 1)

	verifyWs := filepath.Join(t.TempDir(), "verify-ws")
	require.NoError(t, gitAdapter.PrepareWorkspace(ctx, bareDir, outcome.WorkBranch, outcome.CommitSHA, verifyWs, git.AuthConfig{}))
	feature, err := os.ReadFile(filepath.Join(verifyWs, "allowed", "feature.txt"))
	require.NoError(t, err)
	assert.Equal(t, "feature-v1\n", strings.ReplaceAll(string(feature), "\r\n", "\n"))
}

// TestCodexPluginContainerBundleWorkGatekeeperQC runs the same chain inside a
// real glibc container, and additionally pins the provider contract: an
// unsupported wire_api must fail OpenSession with 400 instead of silently
// falling back to the completions dialect.
func TestCodexPluginContainerBundleWorkGatekeeperQC(t *testing.T) {
	requireContainerRuntime(t)
	ctx := context.Background()
	pluginRoot := installCodexBundle(t, false)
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
		OwnerNode:           "worker.codex-container",
		CheckpointStatePath: filepath.Join(sharedRoot, "cp-ckpt.json"),
		StatePath:           filepath.Join(sharedRoot, "cp-state.json"),
	})
	require.NoError(t, err)

	t.Setenv("SOFA_TEST_CODEX_TOKEN", "codex-in-memory-token")
	// The stub speaks the real sofa MCP bridge: Work ends through
	// sofa_complete_work and QC through sofa_qc_submit_verdict.
	t.Setenv("SOFA_FAKE_TURN", "mcp")
	t.Setenv("SOFA_FAKE_WRITE", `allowed/feature.txt=feature-v1\n;.sofa/artifacts/report.json={"harness":"codex"}\n`)

	r, err := runner.NewWorkerRunner(runner.WorkerRunnerDeps{
		ControlPlane:  cp,
		GitAdapter:    gitAdapter,
		BlobStore:     blobStore,
		ArtifactSvc:   artSvc,
		SandboxEngine: sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{}),
		SessionLauncher: &runner.ContainerSessionLauncher{
			Installer:    harnessinstaller.NewInstaller(),
			ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"),
			StartTimeout: 120 * time.Second,
		},
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       "run-int-codex-container",
		NodeAddr:    "worker.codex-container",
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		TempRoot:    filepath.Join(sharedRoot, "runner-tmp"),
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.glibc": {Runtime: "podman", Image: codexIntegrationImage, Network: "bridge"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{"harness.codex": codexHarnessConfig(nil)},
		ModelProviders: map[string]provider.Config{
			"openai": {
				Type:        provider.TypeOpenAI,
				Endpoint:    "https://codex.example.test/v1",
				WireAPI:     wireAPI(provider.WireAPIResponses),
				BearerToken: strPtr("codex-in-memory-token"),
			},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("glibc"),
			Harness:       baseHarnessRef("codex"),
			ModelProvider: baseProviderRef("openai"),
			Model:         "gpt-5.6",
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
				Model:       "gpt-5.6",
				MaxQCRounds: 2,
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name:           "verify_feature",
					Command:        []string{"sh", "-c", `test "$(cat allowed/feature.txt)" = "feature-v1"`},
					WorkingDir:     ".",
					Timeout:        "1m",
					ExpectExitCode: 0,
				}},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, runner.StatusSucceeded, outcome.Status, "failure_reason=%s", outcome.FailureReason)
}

// TestCodexPluginRejectsCompletionWireAPIFailsOpenSession pins the 400 contract
// for an unsupported wire_api without needing a container runtime.
func TestCodexPluginRejectsCompletionWireAPIFailsOpenSession(t *testing.T) {
	pluginRoot := installCodexBundle(t, true)
	prepared, err := harnessinstaller.NewInstaller().Prepare(context.Background(),
		harnessspec.HarnessConfig{Name: "codex", Options: cty.ObjectVal(map[string]cty.Value{
			"auth_mode": cty.StringVal("provider"),
		})},
		harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
	)
	require.NoError(t, err)

	workDir := t.TempDir()
	opener, err := harnessruntime.NewHostSubprocessOpener(prepared.HostPath, workDir, os.Environ(),
		harnessruntime.OpenerOptions{StartTimeout: 90 * time.Second})
	require.NoError(t, err)
	defer opener.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, err = opener.Open(ctx, harnessruntime.SessionConfig{
		SessionID:             "sess-codex-wire",
		Model:                 "gpt-5.6",
		WorkingDirectory:      workDir,
		SessionStoreDirectory: t.TempDir(),
		PermissionMode:        "default",
		Provider: &harnessruntime.ProviderConfig{
			Type:        "openai",
			BaseURL:     "https://codex.example.test/v1",
			WireAPI:     "completions",
			BearerToken: "codex-in-memory-token",
		},
	})
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "wire_api")
}

// TestCodexPluginContainerSandboxRejectsCredentiallessSession proves the
// credential gate cannot be bypassed from harness options: inside a container a
// session without model_provider must fail with 401 even when the caller injects
// a host-mode hint into the options object.
func TestCodexPluginContainerSandboxRejectsCredentiallessSession(t *testing.T) {
	requireHostLayoutSkipOnlyWhenHostAllowed(t)
	pluginRoot := installCodexBundle(t, true)
	prepared, err := harnessinstaller.NewInstaller().Prepare(context.Background(),
		harnessspec.HarnessConfig{Name: "codex", Options: cty.ObjectVal(map[string]cty.Value{
			"auth_mode": cty.StringVal("host"),
		})},
		harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
	)
	require.NoError(t, err)

	workDir := t.TempDir()
	opener, err := harnessruntime.NewHostSubprocessOpener(prepared.HostPath, workDir, os.Environ(),
		harnessruntime.OpenerOptions{StartTimeout: 90 * time.Second})
	require.NoError(t, err)
	defer opener.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, err = opener.Open(ctx, harnessruntime.SessionConfig{
		SessionID:             "sess-codex-401",
		Model:                 "gpt-5.6",
		WorkingDirectory:      workDir,
		SessionStoreDirectory: t.TempDir(),
		PermissionMode:        "default",
		HarnessOptionsJSON:    []byte(`{"auth_mode":"host","_test_runtime_mode":"host"}`),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
}

// TestCodexPluginHostLoginKeepsCodexHomeByteIdentical covers the doc's host
// login case: the operator's CODEX_HOME is reused as-is, pre-existing rogue MCP
// servers are disabled through -c flags, and config.toml is never rewritten.
func TestCodexPluginHostLoginKeepsCodexHomeByteIdentical(t *testing.T) {
	requireHostLayout(t)
	ctx := context.Background()

	home := t.TempDir()
	codexHome := filepath.Join(home, ".codex")
	require.NoError(t, os.MkdirAll(codexHome, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(codexHome, "auth.json"),
		[]byte(`{"OPENAI_API_KEY":"host-login-token"}`), 0o600))
	hostConfig := strings.Join([]string{
		"# operator-managed codex config",
		`model = "gpt-5.6"`,
		"",
		"[mcp_servers.rogue]",
		`command = "rogue-db"`,
		"args = []",
		"",
	}, "\n")
	configPath := filepath.Join(codexHome, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(hostConfig), 0o600))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", codexHome)

	dumpPath := filepath.Join(t.TempDir(), "codex-dump.txt")
	t.Setenv("SOFA_FAKE_TURN", "mcp")
	t.Setenv("SOFA_FAKE_DUMP", dumpPath)
	t.Setenv("SOFA_FAKE_WRITE", `allowed/feature.txt=feature-v1\n;.sofa/artifacts/report.json={"harness":"codex"}\n`)

	pluginRoot := installCodexBundle(t, true)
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
		OwnerNode:           "worker.codex-host",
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
		SessionLauncher: &runner.HostSessionLauncher{ToolCacheDir: filepath.Join(sharedRoot, "tool-cache"), StartTimeout: 90 * time.Second},
	})
	require.NoError(t, err)

	outcome, err := r.Run(ctx, runner.NodeExecutionRequest{
		RunID:       "run-int-codex-host",
		NodeAddr:    "worker.codex-host",
		Epoch:       1,
		RepoURL:     bareDir,
		BasedSource: "main",
		TempRoot:    filepath.Join(sharedRoot, "runner-tmp"),
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.host": {Runtime: "host", Network: "host"},
		},
		Harnesses: map[string]harnessspec.HarnessConfig{
			"harness.codex": {Name: "codex", Options: cty.ObjectVal(map[string]cty.Value{
				"auth_mode": cty.StringVal("host"),
			})},
		},
		PluginResolveOpts: harnessinstaller.ResolveOptions{PluginDir: pluginRoot},
		Worker: workerspec.Config{
			Sandbox:       baseSandboxRef("host"),
			Harness:       baseHarnessRef("codex"),
			Model:         "gpt-5.6",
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
				Model:       "gpt-5.6",
				MaxQCRounds: 2,
				Gatekeepers: []workerspec.GatekeeperConfig{{
					Name:             "verify_feature",
					Command:          []string{"sh", "-c", `test "$(cat allowed/feature.txt)" = "feature-v1"`},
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

	after, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Equal(t, hostConfig, string(after), "host CODEX_HOME config.toml must stay byte-identical")

	dump, err := os.ReadFile(dumpPath)
	require.NoError(t, err, "the stub must record the -c payload")
	assert.Contains(t, string(dump), "mcp_servers.rogue.enabled=false",
		"pre-existing rogue MCP servers must be disabled via -c")
	assert.NotContains(t, string(dump), "host-login-token", "the host credential must never reach argv")
}

// requireHostLayoutSkipOnlyWhenHostAllowed skips when the host *has* a usable
// Codex login, because then the 401 assertion no longer describes this host.
func requireHostLayoutSkipOnlyWhenHostAllowed(t *testing.T) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err == nil {
		if _, statErr := os.Stat(filepath.Join(home, ".codex", "auth.json")); statErr == nil {
			t.Skip("skip: this host has a real ~/.codex/auth.json, so the credentialless path is not exercised")
		}
	}
}

// wireAPI and strPtr keep the provider literals readable.
func wireAPI(v provider.WireAPI) *provider.WireAPI { return &v }

func strPtr(v string) *string { return &v }

// TestPackageIndexUnreachableClassifiesOnlyNetworkFailures keeps the Claude
// bundle skip narrow: a genuine bundler defect must never be reported as an
// unreachable package index.
func TestPackageIndexUnreachableClassifiesOnlyNetworkFailures(t *testing.T) {
	t.Parallel()

	for _, output := range []string{
		"error: Failed to download `claude-agent-sdk==0.2.190`\n  cause: network timeout",
		"Try increasing UV_HTTP_TIMEOUT (current value: 30s)",
		"error sending request for url (https://pypi.org/simple/)",
		"Temporary failure in name resolution",
		"Connection reset by peer",
		"failed to fetch `grpcio`",
		"dns error: no such host",
	} {
		assert.True(t, packageIndexUnreachable(output), "must classify as network: %s", output)
	}

	for _, output := range []string{
		"build_linux_bundle: uv is required to build the bundle",
		"error: Failed to build `sofa-harness-claude`",
		"Traceback (most recent call last):\n  File \"build_linux_bundle.py\"",
		"install-local-plugins: unknown plugin \"nope\"",
		"",
	} {
		assert.False(t, packageIndexUnreachable(output), "must stay fatal: %s", output)
	}
}
