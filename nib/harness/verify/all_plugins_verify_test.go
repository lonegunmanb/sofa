package verify_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa/nib/harness/verify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const allPluginsVerifyTimeout = 5 * time.Minute

func TestAllPluginsVerify(t *testing.T) {
	t.Parallel()
	t.Run("nib-harness-echo", func(t *testing.T) { t.Parallel(); runEchoVerify(t) })
}

var echoRuntimeModules = []string{"@grpc/grpc-js", "@grpc/proto-loader", "node-forge"}

func runEchoVerify(t *testing.T) {
	plugin, nodePath := requireEchoPluginWithEnv(t, findTypeScriptSDKDir(t))
	var extraEnv []string
	if nodePath != "" {
		extraEnv = append(extraEnv, "NODE_PATH="+nodePath)
	}
	requireVerifyPassed(t, plugin, "openai", "chat_completions", false, extraEnv)
}

func findTypeScriptSDKDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		for _, rel := range []string{
			filepath.Join("nib", "sdk", "typescript"),
			filepath.Join("sdk", "typescript"),
		} {
			candidate := filepath.Join(dir, rel)
			if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
				return candidate
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("echo-harness prerequisite missing: could not locate nib/sdk/typescript or sdk/typescript")
		}
		dir = parent
	}
}

func requireTool(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("echo-harness prerequisite missing: %s is not installed: %v", name, err)
	}
	return path
}

func requireEchoPlugin(t *testing.T, tsDir string) string {
	t.Helper()
	plugin, _ := requireEchoPluginWithEnv(t, tsDir)
	return plugin
}

func requireEchoPluginWithEnv(t *testing.T, tsDir string) (string, string) {
	t.Helper()
	requireTool(t, "node")
	plugin := filepath.Join(tsDir, "bin", "nib-harness-echo")
	if runtime.GOOS == "windows" {
		plugin += ".cmd"
	}
	info, err := os.Stat(plugin)
	if err != nil {
		t.Fatalf("echo-harness prerequisite missing: launcher unavailable: %v", err)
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
			t.Fatalf("echo-harness prerequisite missing: prebuilt TypeScript echo-harness missing %s (run `npm ci && npm run build` in nib/sdk/typescript or provide offline runtime deps): %v", rel, err)
		}
	}
	probeOut, probeErr := probeEchoRuntimeDeps(tsDir, "")
	if probeErr == nil {
		return plugin, ""
	}
	if preprovisioned := strings.TrimSpace(os.Getenv("NIB_TYPESCRIPT_NODE_MODULES")); preprovisioned != "" {
		info, statErr := os.Stat(preprovisioned)
		if statErr != nil || !info.IsDir() {
			t.Fatalf("echo-harness prerequisite missing: runtime deps unavailable for TypeScript SDK (NIB_TYPESCRIPT_NODE_MODULES=%s is not a directory): %v", preprovisioned, statErr)
		}
		if out, err := probeEchoRuntimeDeps(tsDir, preprovisioned); err != nil {
			t.Fatalf("echo-harness prerequisite missing: runtime deps unavailable for TypeScript SDK (NIB_TYPESCRIPT_NODE_MODULES=%s): %v: %s", preprovisioned, err, out)
		}
		return plugin, preprovisioned
	}
	nodePath, installErr := installEchoRuntimeDeps(t, tsDir)
	if installErr != nil {
		t.Fatalf("echo-harness prerequisite missing: runtime deps unavailable for TypeScript SDK %s (run `npm ci --omit=dev` in nib/sdk/typescript or set NIB_TYPESCRIPT_NODE_MODULES): %v: probe: %v: %s", tsDir, installErr, probeErr, probeOut)
	}
	return plugin, nodePath
}

func probeEchoRuntimeDeps(tsDir, nodePath string) (string, error) {
	return probeEchoRuntimeDepsWithEnv(tsDir, nodePath, os.Environ())
}

func probeEchoRuntimeDepsWithEnv(tsDir, nodePath string, env []string) (string, error) {
	probe := exec.Command("node", "-e", `for (const m of ["@grpc/grpc-js","@grpc/proto-loader","node-forge"]) require.resolve(m)`)
	probe.Dir = tsDir
	probe.Env = env
	if nodePath != "" {
		probe.Env = setTestEnvValue(env, "NODE_PATH", nodePath)
	}
	out, err := probe.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func installEchoRuntimeDeps(t *testing.T, tsDir string) (string, error) {
	t.Helper()
	return installEchoRuntimeDepsWithEnv(t, tsDir, os.Environ())
}

func installEchoRuntimeDepsWithEnv(t *testing.T, tsDir string, env []string) (string, error) {
	t.Helper()
	npm := "npm"
	if runtime.GOOS == "windows" {
		npm = "npm.cmd"
	}
	if _, err := exec.LookPath(npm); err != nil {
		return "", fmt.Errorf("%s is not installed (set NIB_TYPESCRIPT_NODE_MODULES to a preprovisioned node_modules directory): %w", npm, err)
	}
	for _, rel := range []string{"package.json", "package-lock.json"} {
		if _, err := os.Stat(filepath.Join(tsDir, rel)); err != nil {
			return "", fmt.Errorf("TypeScript SDK missing %s: %w", rel, err)
		}
	}
	installDir := t.TempDir()
	for _, rel := range []string{"package.json", "package-lock.json"} {
		raw, err := os.ReadFile(filepath.Join(tsDir, rel))
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(installDir, rel), raw, 0o644); err != nil {
			return "", err
		}
	}
	offlineErr := runEchoNPMCI(installDir, env, true)
	if offlineErr != nil {
		if !echoOnlineRequested(env) {
			return "", fmt.Errorf("offline npm ci failed (populate the npm cache, set NIB_TYPESCRIPT_NODE_MODULES to a preprovisioned node_modules directory, or set NIB_TYPESCRIPT_NPM_ONLINE=true to allow network access): %w", offlineErr)
		}
		_ = os.RemoveAll(filepath.Join(installDir, "node_modules"))
		if onlineErr := runEchoNPMCI(installDir, env, false); onlineErr != nil {
			return "", fmt.Errorf("npm ci failed: offline: %w; online: %w", offlineErr, onlineErr)
		}
	}
	nodePath := filepath.Join(installDir, "node_modules")
	if out, err := probeEchoRuntimeDepsWithEnv(tsDir, nodePath, env); err != nil {
		return "", fmt.Errorf("installed runtime deps do not resolve: %w: %s", err, out)
	}
	return nodePath, nil
}

func runEchoNPMCI(dir string, env []string, offline bool) error {
	args := []string{"ci", "--omit=dev", "--ignore-scripts", "--no-audit", "--no-fund"}
	cmdEnv := setTestEnvValue(env, "npm_config_audit", "false")
	cmdEnv = setTestEnvValue(cmdEnv, "npm_config_fund", "false")
	cmdEnv = setTestEnvValue(cmdEnv, "npm_config_ignore_scripts", "true")
	if offline {
		args = append(args, "--offline")
		cmdEnv = setTestEnvValue(cmdEnv, "npm_config_offline", "true")
	} else {
		args = append(args, "--prefer-offline")
		cmdEnv = setTestEnvValue(cmdEnv, "npm_config_offline", "false")
	}
	name, fullArgs := echoNPMCommand(args...)
	cmd := exec.Command(name, fullArgs...)
	cmd.Dir = dir
	cmd.Env = cmdEnv
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func echoNPMCommand(args ...string) (string, []string) {
	if runtime.GOOS != "windows" {
		return "npm", append([]string(nil), args...)
	}
	interpreter := "cmd"
	if path, err := exec.LookPath("cmd"); err == nil {
		interpreter = path
	}
	return interpreter, append([]string{"/d", "/c", "npm.cmd"}, args...)
}

func echoOnlineRequested(env []string) bool {
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "NIB_TYPESCRIPT_NPM_ONLINE") && strings.EqualFold(strings.TrimSpace(value), "true") {
			return true
		}
	}
	return false
}

func setTestEnvValue(base []string, key, value string) []string {
	result := make([]string, 0, len(base)+1)
	for _, entry := range base {
		entryKey, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(entryKey, key) {
			continue
		}
		result = append(result, entry)
	}
	return append(result, key+"="+value)
}

func TestEchoVerifyPrerequisitesFailExplicitlyWhenMissing(t *testing.T) {
	if os.Getenv("NIB_ECHO_PREREQ_HELPER") == "1" {
		requireEchoPlugin(t, os.Getenv("NIB_ECHO_PREREQ_SDK_DIR"))
		return
	}
	tsDir := makeEchoSDKFixture(t, false)
	cmd := exec.Command(os.Args[0], "-test.run=^TestEchoVerifyPrerequisitesFailExplicitlyWhenMissing$")
	cmd.Env = echoHelperEnv(tsDir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected explicit prerequisite failure, got success:\n%s", out)
	}
	text := string(out)
	if strings.Contains(text, "--- SKIP:") || strings.Contains(text, "SKIP TestAllPluginsVerify") {
		t.Fatalf("prerequisite failure was reported as a skip:\n%s", text)
	}
	lower := strings.ToLower(text)
	for _, want := range []string{"echo-harness", "missing"} {
		if !strings.Contains(lower, want) {
			t.Fatalf("prerequisite failure output missing %q:\n%s", want, text)
		}
	}
	if _, nodeErr := exec.LookPath("node"); nodeErr != nil {
		for _, want := range []string{"node", "not installed"} {
			if !strings.Contains(lower, want) {
				t.Fatalf("node prerequisite failure output missing %q:\n%s", want, text)
			}
		}
		return
	}
	for _, want := range []string{"runtime deps unavailable", "typescript"} {
		if !strings.Contains(lower, want) {
			t.Fatalf("runtime prerequisite failure output missing %q:\n%s", want, text)
		}
	}
}

func TestRequireEchoPluginAcceptsResolvableRuntimeDeps(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatalf("node is required for this regression test: %v", err)
	}
	tsDir := makeEchoSDKFixture(t, true)
	plugin := requireEchoPlugin(t, tsDir)
	want := filepath.Join(tsDir, "bin", "nib-harness-echo")
	if runtime.GOOS == "windows" {
		want += ".cmd"
	}
	if plugin != want {
		t.Fatalf("requireEchoPlugin() = %q, want %q", plugin, want)
	}
}

func TestRequireEchoPluginUsesPreprovisionedNodeModules(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatalf("node is required for this regression test: %v", err)
	}
	tsDir := makeEchoSDKFixture(t, false)
	depsDir := t.TempDir()
	writeEchoRuntimeModules(t, depsDir)
	nodeOnlyBin := prepareNoNPMBin(t)
	t.Setenv("PATH", nodeOnlyBin)
	t.Setenv("NODE_PATH", "")
	t.Setenv("NIB_TYPESCRIPT_NODE_MODULES", depsDir)
	plugin, nodePath := requireEchoPluginWithEnv(t, tsDir)
	want := filepath.Join(tsDir, "bin", "nib-harness-echo")
	if runtime.GOOS == "windows" {
		want += ".cmd"
	}
	if plugin != want {
		t.Fatalf("requireEchoPluginWithEnv() plugin = %q, want %q", plugin, want)
	}
	if nodePath != depsDir {
		t.Fatalf("requireEchoPluginWithEnv() nodePath = %q, want %q", nodePath, depsDir)
	}
}

func TestInstallEchoRuntimeDepsStaysOfflineByDefault(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatalf("node is required for this regression test: %v", err)
	}
	originalPath := os.Getenv("PATH")
	fakeBin := t.TempDir()
	writeFakeNPM(t, fakeBin)
	tsDir := makeEchoSDKFixture(t, false)
	writeEchoPackageLock(t, tsDir, map[string]string{}, map[string]string{})

	base := t.TempDir()
	emptyCache := filepath.Join(base, "empty-cache")
	require.NoError(t, os.MkdirAll(emptyCache, 0o755))
	userConfig := writeEmptyEchoConfig(t, filepath.Join(base, "empty.npmrc"))
	globalConfig := writeEmptyEchoConfig(t, filepath.Join(base, "empty-global.npmrc"))

	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+originalPath)

	coldLog := filepath.Join(t.TempDir(), "cold-cache.log")
	offlineEnv := isolatedEchoNPMEnv(os.Environ(), emptyCache, userConfig, globalConfig)
	offlineEnv = setTestEnvValue(offlineEnv, "FAKE_NPM_LOG", coldLog)
	offlineEnv = setTestEnvValue(offlineEnv, "FAKE_NPM_MODE", "fail-offline")
	_, err := installEchoRuntimeDepsWithEnv(t, tsDir, offlineEnv)
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "offline")
	require.Contains(t, err.Error(), "NIB_TYPESCRIPT_NODE_MODULES")
	require.Contains(t, err.Error(), "NIB_TYPESCRIPT_NPM_ONLINE")
	calls := readFakeNPMLog(t, coldLog)
	require.Len(t, calls, 1, "cold cache without opt-in must invoke npm offline exactly once")
	require.True(t, calls[0].OfflineArg)
	require.True(t, calls[0].OfflineEnv)
	require.Contains(t, calls[0].Args, "--offline")
	require.NotContains(t, calls[0].Args, "--prefer-offline")
	require.Equal(t, "true", calls[0].NPMConfigOffline)

	onlineLog := filepath.Join(t.TempDir(), "online-opt-in.log")
	onlineEnv := isolatedEchoNPMEnv(os.Environ(), emptyCache, userConfig, globalConfig)
	onlineEnv = setTestEnvValue(onlineEnv, "FAKE_NPM_LOG", onlineLog)
	onlineEnv = setTestEnvValue(onlineEnv, "FAKE_NPM_MODE", "fail-offline")
	onlineEnv = setTestEnvValue(onlineEnv, "NIB_TYPESCRIPT_NPM_ONLINE", "true")
	nodePath, err := installEchoRuntimeDepsWithEnv(t, tsDir, onlineEnv)
	require.NoError(t, err)
	require.DirExists(t, filepath.Join(nodePath, "@grpc", "grpc-js"))
	calls = readFakeNPMLog(t, onlineLog)
	require.Len(t, calls, 2, "explicit online opt-in must retry once after offline failure")
	require.True(t, calls[0].OfflineArg)
	require.Contains(t, calls[0].Args, "--offline")
	require.Equal(t, "true", calls[0].NPMConfigOffline)
	require.False(t, calls[1].OfflineArg)
	require.False(t, calls[1].OfflineEnv)
	require.Contains(t, calls[1].Args, "--prefer-offline")
	require.Equal(t, "false", calls[1].NPMConfigOffline)

	cachedLog := filepath.Join(t.TempDir(), "cached.log")
	cachedEnv := isolatedEchoNPMEnv(os.Environ(), emptyCache, userConfig, globalConfig)
	cachedEnv = setTestEnvValue(cachedEnv, "FAKE_NPM_LOG", cachedLog)
	cachedEnv = setTestEnvValue(cachedEnv, "FAKE_NPM_MODE", "succeed-offline")
	cachedNodePath, err := installEchoRuntimeDepsWithEnv(t, tsDir, cachedEnv)
	require.NoError(t, err)
	require.DirExists(t, filepath.Join(cachedNodePath, "node-forge"))
	calls = readFakeNPMLog(t, cachedLog)
	require.Len(t, calls, 1, "cached offline install must not retry online")
	require.True(t, calls[0].OfflineArg)
	require.Contains(t, calls[0].Args, "--offline")
	require.Equal(t, "true", calls[0].NPMConfigOffline)

	nodeOnlyBin := prepareNoNPMBin(t)
	t.Setenv("PATH", nodeOnlyBin)
	_, err = installEchoRuntimeDepsWithEnv(t, tsDir, isolatedEchoNPMEnv(os.Environ(), emptyCache, userConfig, globalConfig))
	require.Error(t, err)
	require.Contains(t, err.Error(), "npm is not installed")
	require.Contains(t, err.Error(), "NIB_TYPESCRIPT_NODE_MODULES")
}

func TestHarnessGoTestsPassWithoutNPMWithPreprovisionedDeps(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Fatalf("node is required for this regression test: %v", err)
	}
	sourceSDK := findTypeScriptSDKDir(t)
	preprovisioned := resolvePreprovisionedEchoDeps(t, sourceSDK)

	tempRepo := t.TempDir()
	copyEchoSDKFixture(t, sourceSDK, filepath.Join(tempRepo, "sdk", "typescript"))
	nodeOnlyBin := prepareNoNPMBin(t)
	nodeOnlyPATH := buildNoNPMPath(t, nodeOnlyBin)

	cmd := exec.Command(os.Args[0], "-test.v", "-test.run",
		"^(TestAllPluginsVerify|TestRequireEchoPluginAcceptsResolvableRuntimeDeps|TestRequireEchoPluginUsesPreprovisionedNodeModules|TestEchoVerifyPrerequisitesFailExplicitlyWhenMissing|TestInstallEchoRuntimeDepsStaysOfflineByDefault)$")
	cmd.Dir = tempRepo
	cmd.Env = echoSuiteEnv(os.Environ(), nodeOnlyPATH, preprovisioned)
	out, err := cmd.CombinedOutput()
	text := string(out)
	require.NoError(t, err, "harness Go tests failed without npm:\n%s", text)
	require.Contains(t, text, "--- PASS: TestAllPluginsVerify/nib-harness-echo", "echo acceptance did not execute")
	require.NotContains(t, text, "--- SKIP:")
	require.NotContains(t, text, "SKIP TestAllPluginsVerify")
}

type fakeNPMInvocation struct {
	Mode                   string   `json:"mode"`
	Offline                bool     `json:"offline"`
	OfflineEnv             bool     `json:"offlineEnv"`
	OfflineArg             bool     `json:"offlineArg"`
	Args                   []string `json:"args"`
	NPMConfigOffline       string   `json:"npmConfigOffline"`
	NPMConfigAudit         string   `json:"npmConfigAudit"`
	NPMConfigFund          string   `json:"npmConfigFund"`
	NPMConfigIgnoreScripts string   `json:"npmConfigIgnoreScripts"`
}

func writeFakeNPM(t *testing.T, binDir string) {
	t.Helper()
	script := `const fs = require("node:fs");
const path = require("node:path");
const args = process.argv.slice(2);
const mode = process.env.FAKE_NPM_MODE || "succeed-offline";
const offlineEnv = (process.env.npm_config_offline || "").toLowerCase() === "true";
const offlineArg = args.includes("--offline");
const offline = offlineEnv || offlineArg;
const log = process.env.FAKE_NPM_LOG;
if (log) {
  fs.appendFileSync(log, JSON.stringify({
    mode,
    offline,
    offlineEnv,
    offlineArg,
    args,
    npmConfigOffline: process.env.npm_config_offline || "",
    npmConfigAudit: process.env.npm_config_audit || "",
    npmConfigFund: process.env.npm_config_fund || "",
    npmConfigIgnoreScripts: process.env.npm_config_ignore_scripts || ""
  }) + "\n");
}
if (offline && mode !== "succeed-offline") {
  console.error("npm error code ENOTCACHED");
  console.error("npm error cache miss");
  process.exit(1);
}
for (const mod of ["@grpc/grpc-js", "@grpc/proto-loader", "node-forge"]) {
  const dir = path.join(process.cwd(), "node_modules", mod);
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, "package.json"), JSON.stringify({ name: mod, main: "index.js" }));
  fs.writeFileSync(path.join(dir, "index.js"), "module.exports = {};\n");
}
`
	fakeScript := filepath.Join(binDir, "fake-npm.js")
	require.NoError(t, os.WriteFile(fakeScript, []byte(script), 0o644))
	if runtime.GOOS == "windows" {
		wrapper := "@echo off\r\nnode \"%~dp0fake-npm.js\" %*\r\n"
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "npm.cmd"), []byte(wrapper), 0o644))
		return
	}
	wrapper := fmt.Sprintf("#!/bin/sh\nexec node %q \"$@\"\n", fakeScript)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "npm"), []byte(wrapper), 0o755))
}

func readFakeNPMLog(t *testing.T, logPath string) []fakeNPMInvocation {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	var calls []fakeNPMInvocation
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var call fakeNPMInvocation
		require.NoError(t, json.Unmarshal([]byte(line), &call))
		calls = append(calls, call)
	}
	return calls
}

func prepareNoNPMBin(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	nodePath, err := exec.LookPath("node")
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		wrapper := "@echo off\r\n\"" + nodePath + "\" %*\r\n"
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "node.cmd"), []byte(wrapper), 0o644))
		return binDir
	}
	wrapper := fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", nodePath)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "node"), []byte(wrapper), 0o755))
	for _, tool := range []string{"sleep", "touch"} {
		if toolPath, lookErr := exec.LookPath(tool); lookErr == nil {
			require.NoError(t, os.Symlink(toolPath, filepath.Join(binDir, tool)))
		}
	}
	return binDir
}

func buildNoNPMPath(t *testing.T, nodeOnlyBin string) string {
	t.Helper()
	parts := []string{nodeOnlyBin}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" || dir == nodeOnlyBin || dirContainsNPM(dir) {
			continue
		}
		parts = append(parts, dir)
	}
	if runtime.GOOS == "windows" {
		if systemRoot := os.Getenv("SystemRoot"); systemRoot != "" {
			system32 := filepath.Join(systemRoot, "System32")
			found := false
			for _, part := range parts {
				if strings.EqualFold(part, system32) {
					found = true
					break
				}
			}
			if !found {
				parts = append(parts, system32)
			}
		}
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func dirContainsNPM(dir string) bool {
	for _, name := range []string{"npm", "npm.cmd", "npm.exe"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

func echoSuiteEnv(base []string, nodeOnlyPATH, preprovisioned string) []string {
	result := make([]string, 0, len(base)+2)
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			switch strings.ToUpper(key) {
			case "PATH", "NODE_PATH", "NIB_TYPESCRIPT_NODE_MODULES", "NIB_TYPESCRIPT_NPM_ONLINE",
				"FAKE_NPM_LOG", "FAKE_NPM_MODE", "NIB_ECHO_PREREQ_HELPER", "NIB_ECHO_PREREQ_SDK_DIR":
				continue
			}
		}
		result = append(result, entry)
	}
	return append(result,
		"PATH="+nodeOnlyPATH,
		"NIB_TYPESCRIPT_NODE_MODULES="+preprovisioned,
	)
}

func resolvePreprovisionedEchoDeps(t *testing.T, sourceSDK string) string {
	t.Helper()
	if preprovisioned := strings.TrimSpace(os.Getenv("NIB_TYPESCRIPT_NODE_MODULES")); preprovisioned != "" {
		abs, err := filepath.Abs(preprovisioned)
		require.NoError(t, err)
		info, err := os.Stat(abs)
		if err != nil || !info.IsDir() {
			t.Fatalf("NIB_TYPESCRIPT_NODE_MODULES=%s is not a directory: %v", preprovisioned, err)
		}
		if out, probeErr := probeEchoRuntimeDepsWithEnv(sourceSDK, abs, os.Environ()); probeErr != nil {
			t.Fatalf("NIB_TYPESCRIPT_NODE_MODULES=%s does not resolve echo runtime deps: %v: %s", preprovisioned, probeErr, out)
		}
		return abs
	}
	localModules := filepath.Join(sourceSDK, "node_modules")
	if info, err := os.Stat(localModules); err == nil && info.IsDir() {
		if _, probeErr := probeEchoRuntimeDepsWithEnv(sourceSDK, "", os.Environ()); probeErr == nil {
			return localModules
		}
	}
	nodePath, err := installEchoRuntimeDeps(t, sourceSDK)
	if err != nil {
		t.Fatalf("echo-harness prerequisite missing: no preprovisioned runtime deps and offline npm install failed (set NIB_TYPESCRIPT_NODE_MODULES to a preprovisioned node_modules directory or populate the npm cache): %v", err)
	}
	return nodePath
}

func copyEchoSDKFixture(t *testing.T, sourceSDK, fixtureSDK string) {
	t.Helper()
	for _, rel := range []string{"bin", "dist", "proto", "package.json", "package-lock.json"} {
		src := filepath.Join(sourceSDK, filepath.FromSlash(rel))
		dst := filepath.Join(fixtureSDK, filepath.FromSlash(rel))
		info, err := os.Stat(src)
		if err != nil {
			t.Fatalf("echo SDK fixture missing %s: %v", rel, err)
		}
		if !info.IsDir() {
			require.NoError(t, copyEchoFixtureFile(src, dst, info.Mode().Perm()))
			continue
		}
		err = filepath.WalkDir(src, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			relPath, relErr := filepath.Rel(src, path)
			if relErr != nil {
				return relErr
			}
			target := filepath.Join(dst, relPath)
			if entry.IsDir() {
				return os.MkdirAll(target, 0o755)
			}
			entryInfo, infoErr := entry.Info()
			if infoErr != nil {
				return infoErr
			}
			return copyEchoFixtureFile(path, target, entryInfo.Mode().Perm())
		})
		if err != nil {
			t.Fatalf("copy echo SDK fixture %s: %v", rel, err)
		}
	}
}

func copyEchoFixtureFile(src, dst string, mode fs.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, data, mode)
}

func writeEchoPackageLock(t *testing.T, dir string, resolved, integrities map[string]string) {
	t.Helper()
	deps := make(map[string]string, len(echoRuntimeModules))
	packages := map[string]any{}
	for _, mod := range echoRuntimeModules {
		deps[mod] = "1.0.0"
		packages["node_modules/"+mod] = map[string]any{
			"version":   "1.0.0",
			"resolved":  resolved[mod],
			"integrity": integrities[mod],
		}
	}
	packages[""] = map[string]any{
		"name":         "@nib/harness-sdk",
		"version":      "0.1.0",
		"dependencies": deps,
	}
	manifest, err := json.Marshal(map[string]any{
		"name":         "@nib/harness-sdk",
		"version":      "0.1.0",
		"dependencies": deps,
	})
	require.NoError(t, err)
	lock, err := json.Marshal(map[string]any{
		"name":            "@nib/harness-sdk",
		"version":         "0.1.0",
		"lockfileVersion": 3,
		"requires":        true,
		"packages":        packages,
	})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package.json"), manifest, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package-lock.json"), lock, 0o644))
}

func isolatedEchoNPMEnv(base []string, cacheDir, userConfig, globalConfig string) []string {
	env := make([]string, 0, len(base)+6)
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		lowerKey := strings.ToLower(key)
		if ok && (strings.HasPrefix(lowerKey, "npm_config_") || strings.HasPrefix(lowerKey, "nib_typescript_")) {
			continue
		}
		env = append(env, entry)
	}
	env = setTestEnvValue(env, "npm_config_cache", cacheDir)
	env = setTestEnvValue(env, "npm_config_userconfig", userConfig)
	env = setTestEnvValue(env, "npm_config_globalconfig", globalConfig)
	env = setTestEnvValue(env, "npm_config_fetch_retries", "0")
	env = setTestEnvValue(env, "npm_config_update_notifier", "false")
	env = setTestEnvValue(env, "NO_PROXY", "127.0.0.1,localhost")
	return env
}

func writeEmptyEchoConfig(t *testing.T, path string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	return path
}

func makeEchoSDKFixture(t *testing.T, withRuntimeDeps bool) string {
	t.Helper()
	tsDir := t.TempDir()
	for _, rel := range []string{"bin/nib-harness-echo.js", "bin/nib-harness-echo.cmd", "dist/examples/echo-harness.js"} {
		path := filepath.Join(tsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("// fixture\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	launcher := filepath.Join(tsDir, "bin", "nib-harness-echo")
	if runtime.GOOS == "windows" {
		launcher += ".cmd"
	}
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !withRuntimeDeps {
		return tsDir
	}
	writeEchoRuntimeModules(t, filepath.Join(tsDir, "node_modules"))
	return tsDir
}

func writeEchoRuntimeModules(t *testing.T, modulesDir string) {
	t.Helper()
	for _, mod := range echoRuntimeModules {
		dir := filepath.Join(modulesDir, filepath.FromSlash(mod))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		manifest := `{"name":"` + mod + `","main":"index.js"}`
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "index.js"), []byte("module.exports = {};\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func echoHelperEnv(tsDir string) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "NODE_PATH=") ||
			strings.HasPrefix(entry, "NIB_ECHO_PREREQ_") ||
			strings.HasPrefix(entry, "NIB_TYPESCRIPT_NODE_MODULES=") ||
			strings.HasPrefix(entry, "NIB_TYPESCRIPT_NPM_ONLINE=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"NIB_ECHO_PREREQ_HELPER=1",
		"NIB_ECHO_PREREQ_SDK_DIR="+tsDir,
	)
}

func requireVerifyPassed(t *testing.T, pluginPath, provider, wireAPI string, skipChaos bool, extraEnv []string) {
	t.Helper()
	result, err := runVerify(t, pluginPath, provider, wireAPI, skipChaos, nil, extraEnv...)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Passed, "verify failed for %s:\n%s", pluginPath, result.FormatText())
	assertVerifyResult(t, result, skipChaos)
}

func runVerify(t *testing.T, pluginPath, provider, wireAPI string, skipChaos bool, providerConfig *harnessv2.ProviderConfig, extraEnv ...string) (*verify.VerifyResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), allPluginsVerifyTimeout)
	defer cancel()
	env := os.Environ()
	for _, entry := range extraEnv {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		env = setTestEnvValue(env, key, value)
	}
	env = ensureVerifyPATH(env)
	return verify.RunVerify(ctx, verify.VerifyOptions{
		PluginPath:   pluginPath,
		WorkDir:      t.TempDir(),
		Env:          env,
		ProviderType: provider,
		WireAPI:      wireAPI,
		Provider:     providerConfig,
		SkipLLMChaos: skipChaos,
	})
}

func ensureVerifyPATH(env []string) []string {
	pathValue := ""
	for _, entry := range env {
		if key, value, ok := strings.Cut(entry, "="); ok && strings.EqualFold(key, "PATH") {
			pathValue = value
			break
		}
	}
	parts := filepath.SplitList(pathValue)
	add := func(dir string) {
		if dir == "" {
			return
		}
		for _, existing := range parts {
			if existing == dir {
				return
			}
		}
		parts = append(parts, dir)
	}
	if runtime.GOOS == "windows" {
		if systemRoot := os.Getenv("SystemRoot"); systemRoot != "" {
			add(filepath.Join(systemRoot, "System32"))
		}
	} else {
		for _, dir := range []string{"/bin", "/usr/bin", "/sbin", "/usr/sbin"} {
			if info, err := os.Stat(dir); err == nil && info.IsDir() {
				add(dir)
			}
		}
	}
	return setTestEnvValue(env, "PATH", strings.Join(parts, string(os.PathListSeparator)))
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
