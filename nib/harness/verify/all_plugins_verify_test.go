package verify_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/nib/harness/verify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const allPluginsVerifyTimeout = 5 * time.Minute

func TestAllPluginsVerify(t *testing.T) {
	t.Parallel()
	t.Run("codex", func(t *testing.T) { t.Parallel(); runCodexVerify(t) })
	t.Run("claude", func(t *testing.T) { t.Parallel(); runClaudeVerify(t) })
	t.Run("copilot", func(t *testing.T) { t.Parallel(); runCopilotVerify(t) })
	t.Run("agy", func(t *testing.T) { t.Parallel(); runAgyVerify(t) })
	t.Run("nib-harness-echo", func(t *testing.T) { t.Parallel(); runEchoVerify(t) })
}

func runCodexVerify(t *testing.T) {
	requireTool(t, "go")
	root := findRepoRoot(t)
	moduleDir := filepath.Join(root, "plugins", "sofa-harness-codex")
	requireGoPluginModuleStandalone(t, moduleDir)
	staging := t.TempDir()
	codexBin := strings.TrimSpace(os.Getenv("SOFA_TEST_CODEX_BIN"))
	buildArgs := []string{"run", "./scripts/build-bundle.go",
		"-out", staging, "-os", runtime.GOOS, "-arch", runtime.GOARCH}
	// fakecodex is a deterministic app-server stub that emits scripted turns
	// without calling the mock LLM over HTTP, so LLM-chaos scenarios need a real
	// codex CLI supplied via SOFA_TEST_CODEX_BIN.
	skipChaos := true
	if codexBin != "" {
		skipChaos = false
		buildArgs = append(buildArgs, "-codexbin", codexBin)
	} else {
		buildArgs = append(buildArgs, "-codexsrc", "./scripts/testdata/fakecodex")
	}
	out, err := runOfflineCmd(t, moduleDir, "go", buildArgs...)
	requireGoBuildOrSkip(t, err, out, "codex offline bundle")
	plugin := bundleExecutable(staging, "sofa-harness-codex")
	result, err := runVerify(t, plugin, "openai", "responses", skipChaos, codexOfflineProviderConfig())
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Passed, "codex verify failed:\n"+result.FormatText())
	assertVerifyResult(t, result, skipChaos)
}

// codexOfflineProviderConfig is an explicit provider fixture passed to the
// static audit so the Codex plugin can open a session without host login
// credentials (which are forbidden inside sandbox containers). It is never
// contacted during the static audit, which only exercises lifecycle RPCs.
func codexOfflineProviderConfig() *harnessv2.ProviderConfig {
	return &harnessv2.ProviderConfig{
		Type:    "openai",
		BaseUrl: "http://127.0.0.1:1",
		WireApi: "responses",
		Auth:    &harnessv2.ProviderConfig_ApiKey{ApiKey: "verify-offline-key"},
	}
}

func runCopilotVerify(t *testing.T) {
	requireTool(t, "go")
	root := findRepoRoot(t)
	moduleDir := filepath.Join(root, "plugins", "sofa-harness-copilot")
	requireGoPluginModuleStandalone(t, moduleDir)
	copilotBin := strings.TrimSpace(os.Getenv("SOFA_TEST_COPILOT_BIN"))
	if copilotBin == "" {
		t.Skip("skip: offline container has no prebuilt copilot CLI bundle; set SOFA_TEST_COPILOT_BIN to a host-executable Copilot CLI (fakecopilot fixture requires HarnessEnv secrets and writes outside the sandbox)")
	}
	staging := t.TempDir()
	out, err := runOfflineCmd(t, moduleDir, "go", "run", "./scripts/build-bundle.go",
		"-out", staging, "-os", runtime.GOOS, "-arch", runtime.GOARCH,
		"-copilotbin", copilotBin)
	requireGoBuildOrSkip(t, err, out, "copilot offline bundle")
	plugin := bundleExecutable(staging, "sofa-harness-copilot")
	requireVerifyPassed(t, plugin, "openai", "chat_completions", false)
}

func runClaudeVerify(t *testing.T) {
	requireLinuxHost(t, "claude")
	uv := requireUv(t)
	root := findRepoRoot(t)
	wheel := buildPythonSDKWheel(t, root, uv)
	staging := t.TempDir()
	moduleDir := filepath.Join(root, "plugins", "sofa-harness-claude")
	out, err := runOfflineCmd(t, moduleDir, uv, "run", "--python", "3.12",
		"./scripts/build_linux_bundle.py", "--out", staging,
		"--arch", runtime.GOARCH, "--nib-sdk-wheel", wheel)
	requireOfflineBuildSucceeded(t, err, out, "claude bundle")
	plugin := bundleExecutable(staging, "sofa-harness-claude")
	requireVerifyPassed(t, plugin, "anthropic", "messages", false)
}

func runAgyVerify(t *testing.T) {
	requireLinuxHost(t, "agy")
	uv := requireUv(t)
	root := findRepoRoot(t)
	wheel := buildPythonSDKWheel(t, root, uv)
	staging := t.TempDir()
	moduleDir := filepath.Join(root, "plugins", "sofa-harness-agy")
	out, err := runOfflineCmd(t, moduleDir, uv, "run", "--python", "3.12",
		"./scripts/build_linux_bundle.py", "--out", staging,
		"--arch", runtime.GOARCH, "--nib-sdk-wheel", wheel)
	requireOfflineBuildSucceeded(t, err, out, "agy bundle")
	plugin := bundleExecutable(staging, "sofa-harness-agy")
	requireVerifyPassed(t, plugin, "openai", "chat_completions", true)
}

func runEchoVerify(t *testing.T) {
	root := findRepoRoot(t)
	plugin := requireEchoPlugin(t, root)
	requireVerifyPassed(t, plugin, "openai", "chat_completions", false)
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "plugins", "sofa-harness-codex", "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root")
		}
		dir = parent
	}
}

func requireTool(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("skip: %s is not installed", name)
	}
	return path
}

func requireLinuxHost(t *testing.T, plugin string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("skip: %s linux bundle verification requires a linux host", plugin)
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skipf("skip: unsupported host architecture %q", runtime.GOARCH)
	}
}

func requireUv(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{os.Getenv("SOFA_TEST_UV"), os.Getenv("UV")} {
		if candidate == "" {
			continue
		}
		info, err := os.Stat(candidate)
		require.NoError(t, err, "SOFA_TEST_UV/UV must name an executable uv")
		require.False(t, info.IsDir(), "SOFA_TEST_UV/UV must name an executable uv")
		return candidate
	}
	if path, err := exec.LookPath("uv"); err == nil {
		return path
	}
	t.Skip("skip: uv is not installed, so Python plugin bundles cannot be built offline")
	return ""
}

func requireEchoPlugin(t *testing.T, root string) string {
	t.Helper()
	requireTool(t, "node")
	tsDir := filepath.Join(root, "nib", "sdk", "typescript")
	plugin := filepath.Join(tsDir, "bin", "nib-harness-echo")
	if runtime.GOOS == "windows" {
		plugin += ".cmd"
	}
	info, err := os.Stat(plugin)
	if err != nil {
		t.Skipf("skip: echo-harness launcher unavailable: %v", err)
	}
	if runtime.GOOS != "windows" {
		require.NotZero(t, info.Mode().Perm()&0o111, "echo-harness POSIX wrapper must be executable")
	}
	for _, rel := range []string{
		filepath.Join("bin", "nib-harness-echo.js"),
		filepath.Join("bin", "nib-harness-echo.cmd"),
		filepath.Join("dist", "examples", "echo-harness.js"),
	} {
		if _, err := os.Stat(filepath.Join(tsDir, rel)); err != nil {
			t.Skipf("skip: prebuilt TypeScript echo-harness missing %s (run `npm ci && npm run build` in nib/sdk/typescript): %v", rel, err)
		}
	}
	probe := exec.Command("node", "-e", `for (const m of ["@grpc/grpc-js","@grpc/proto-loader","node-forge"]) require.resolve(m)`)
	probe.Dir = tsDir
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("skip: echo-harness runtime deps unavailable (run `npm ci && npm run build` in nib/sdk/typescript): %v: %s", err, strings.TrimSpace(string(out)))
	}
	return plugin
}

func buildPythonSDKWheel(t *testing.T, root, uv string) string {
	t.Helper()
	sdkDir := filepath.Join(root, "nib", "sdk", "python")
	wheelDir := t.TempDir()
	out, err := runOfflineCmd(t, sdkDir, uv, "build", "--wheel", "--out-dir", wheelDir)
	requireOfflineBuildSucceeded(t, err, out, "nib-harness-sdk wheel")
	wheels, err := filepath.Glob(filepath.Join(wheelDir, "*.whl"))
	require.NoError(t, err)
	require.Len(t, wheels, 1, "expected exactly one nib-harness-sdk wheel")
	return wheels[0]
}

func bundleExecutable(staging, name string) string {
	return filepath.Join(staging, name, executableName(name))
}

func executableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func requireVerifyPassed(t *testing.T, pluginPath, provider, wireAPI string, skipChaos bool) {
	t.Helper()
	result, err := runVerify(t, pluginPath, provider, wireAPI, skipChaos, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Passed, "verify failed for %s:\n%s", pluginPath, result.FormatText())
	assertVerifyResult(t, result, skipChaos)
}

func runVerify(t *testing.T, pluginPath, provider, wireAPI string, skipChaos bool, providerConfig *harnessv2.ProviderConfig) (*verify.VerifyResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), allPluginsVerifyTimeout)
	defer cancel()
	return verify.RunVerify(ctx, verify.VerifyOptions{
		PluginPath:   pluginPath,
		WorkDir:      t.TempDir(),
		Env:          os.Environ(),
		ProviderType: provider,
		WireAPI:      wireAPI,
		Provider:     providerConfig,
		SkipLLMChaos: skipChaos,
	})
}

func assertVerifyResult(t *testing.T, result *verify.VerifyResult, skipChaos bool) {
	t.Helper()
	require.NotNil(t, result.Static)
	require.True(t, result.Static.Passed, "static audit failed:\n%s", result.Static.FormatText())
	if skipChaos {
		assert.Nil(t, result.Chaos)
	} else {
		require.NotNil(t, result.Chaos)
		require.True(t, result.Chaos.Passed, "chaos scenarios failed:\n%s", result.Chaos.FormatText())
	}
	assert.Equal(t, 0, result.ExitCode())
}

func requireGoPluginModuleStandalone(t *testing.T, moduleDir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(moduleDir, "go.mod"))
	require.NoError(t, err)
	sofaRequire := regexp.MustCompile(`(?m)^\s*(?:require\s+)?github\.com/lonegunmanb/sofa(?:\s|$)`)
	assert.False(t, sofaRequire.Match(data), "plugin module must depend only on nib/sdk/go, never sofa")
}

func runOfflineCmd(t *testing.T, dir, name string, args ...string) (string, error) {
	t.Helper()
	env := append([]string{}, os.Environ()...)
	env = append(env, "GOPROXY=off", "GOSUMDB=off", "UV_OFFLINE=1")
	cmd := exec.CommandContext(context.Background(), name, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireGoBuildOrSkip(t *testing.T, err error, out, label string) {
	t.Helper()
	if err == nil {
		return
	}
	if reason, ok := classifyOfflineUnavailable(out, err); ok && reason == offlineKindGoModuleCache {
		t.Skipf("skip: %s requires pre-populated Go module cache: %v: %s", label, err, tailOut(out))
	}
	require.NoError(t, err, "%s failed: %s", label, out)
}

const (
	offlineKindGoModuleCache   = "go-module-cache"
	offlineKindPythonRuntime   = "python-runtime"
	offlineKindPythonWheels    = "python-offline-wheels"
	offlineKindBundledArtifact = "bundled-offline-artifact"
)

// offlineFailureMarkers are output fragments that prove an offline build failed
// because a required local asset (module cache, interpreter, wheel, or bundled
// binary) is unavailable. Anything else is a real source/script failure and
// must fail the test instead of hiding behind a skip.
var offlineFailureMarkers = []struct {
	kind    string
	markers []string
}{
	{offlineKindGoModuleCache, []string{
		"goproxy=off", "module lookup disabled", "cannot find module",
		"no required module provides", "missing go.sum entry",
	}},
	{offlineKindPythonRuntime, []string{
		"no interpreter found", "failed to find interpreter", "no python at",
		"python3.12: not found", "python 3.12 interpreter not found",
		"no python 3.12",
	}},
	{offlineKindPythonWheels, []string{
		"offline mode is enabled", "failed to download", "no solution found when resolving",
		"not found in cache", "cache miss", "could not find a version that satisfies",
		"network is unreachable", "temporary failure in name resolution",
		"no versions of ", "no matching distribution found",
	}},
	{offlineKindBundledArtifact, []string{
		"missing offline asset", "offline asset", "missing bundled",
		"bundled claude binary", "bundled agy binary", "prebuilt claude",
		"no such file or directory: 'vendor/", "no such file or directory: \"vendor/",
	}},
}

// hardBuildFailureMarkers are clear source/script errors that must never be
// classified as a missing-offline-asset skip, even if unrelated output also
// happens to mention an offline marker.
var hardBuildFailureMarkers = []string{
	"syntaxerror", "indentationerror", "nameerror", "typeerror",
	"attributeerror", "assertionerror", "importerror", "traceback (most recent call last)",
	".go:", "undefined:", "cannot use ", "too many arguments", "not enough arguments",
	"permission denied", "exit status 127",
}

func classifyOfflineUnavailable(out string, err error) (string, bool) {
	if err == nil {
		return "", false
	}
	lower := strings.ToLower(out)
	for _, marker := range hardBuildFailureMarkers {
		if strings.Contains(lower, marker) {
			return "", false
		}
	}
	for _, group := range offlineFailureMarkers {
		for _, marker := range group.markers {
			if strings.Contains(lower, marker) {
				return group.kind, true
			}
		}
	}
	return "", false
}

func requireOfflineBuildSucceeded(t *testing.T, err error, out, label string) {
	t.Helper()
	if err == nil {
		return
	}
	if kind, ok := classifyOfflineUnavailable(out, err); ok {
		t.Skipf("skip: %s needs unavailable offline input (%s): %v: %s", label, kind, err, tailOut(out))
	}
	require.NoErrorf(t, err, "%s offline build failed (not hidden as an environment skip):\n%s", label, out)
}

func tailOut(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	return strings.Join(lines, " | ")
}

func TestClassifyOfflineUnavailable(t *testing.T) {
	t.Parallel()
	boom := errors.New("exit status 1")
	cases := []struct {
		name     string
		out      string
		err      error
		wantKind string
		wantOK   bool
	}{
		{
			name:     "nil error is never a skip",
			out:      "offline mode is enabled",
			err:      nil,
			wantKind: "",
			wantOK:   false,
		},
		{
			name:     "missing Go module cache",
			out:      "go: github.com/foo/bar@v1.0.0: module lookup disabled by GOPROXY=off",
			err:      boom,
			wantKind: offlineKindGoModuleCache,
			wantOK:   true,
		},
		{
			name:     "missing Python 3.12 interpreter",
			out:      "error: Failed to find interpreter for Python 3.12: No interpreter found in managed installations",
			err:      boom,
			wantKind: offlineKindPythonRuntime,
			wantOK:   true,
		},
		{
			name:     "uv offline wheel resolution failure",
			out:      "error: No solution found when resolving dependencies: because offline mode is enabled...",
			err:      boom,
			wantKind: offlineKindPythonWheels,
			wantOK:   true,
		},
		{
			name:     "missing bundled offline artifact",
			out:      "RuntimeError: missing bundled claude binary at vendor/claude",
			err:      boom,
			wantKind: offlineKindBundledArtifact,
			wantOK:   true,
		},
		{
			name:     "syntax error is a hard failure even with offline text",
			out:      "Traceback (most recent call last):\n  File \"build_linux_bundle.py\", line 4\nSyntaxError: invalid syntax\nUV_OFFLINE=1 offline mode is enabled",
			err:      boom,
			wantKind: "",
			wantOK:   false,
		},
		{
			name:     "Go compile error is a hard failure",
			out:      "./main.go:12:2: undefined: missingSymbol",
			err:      boom,
			wantKind: "",
			wantOK:   false,
		},
		{
			name:     "broken build flag is a hard failure",
			out:      "build_linux_bundle.py: error: unrecognized arguments: --bad-flag",
			err:      boom,
			wantKind: "",
			wantOK:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, ok := classifyOfflineUnavailable(tc.out, tc.err)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantKind, kind)
		})
	}
}
