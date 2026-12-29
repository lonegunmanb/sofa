package integration_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const dualModeTestTimeout = 6 * time.Minute

type managedProcess struct {
	cmd    *exec.Cmd
	output *lockedBuffer
	done   chan struct{}
}

func (p *managedProcess) String() string {
	if p == nil || p.output == nil {
		return ""
	}
	return p.output.String()
}

func startManagedProcess(t *testing.T, name, binary string, args, env []string) *managedProcess {
	t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Env = env
	out := &lockedBuffer{}
	cmd.Stdout = out
	cmd.Stderr = out
	require.NoError(t, cmd.Start(), "start %s", name)
	proc := &managedProcess{cmd: cmd, output: out, done: make(chan struct{}, 1)}
	go func() {
		_ = cmd.Wait()
		proc.done <- struct{}{}
	}()
	t.Cleanup(func() { stopManagedProcess(proc) })
	return proc
}

func stopManagedProcess(proc *managedProcess) {
	if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
		return
	}
	select {
	case <-proc.done:
		return
	default:
	}
	_ = proc.cmd.Process.Signal(os.Interrupt)
	select {
	case <-proc.done:
	case <-time.After(5 * time.Second):
		_ = proc.cmd.Process.Kill()
		<-proc.done
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func initBareRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "remote.git")
	seedDir := filepath.Join(root, "seed")
	runGit(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "allowed"), 0o755))
	runGit(t, seedDir, "init")
	runGit(t, seedDir, "config", "user.name", "seed")
	runGit(t, seedDir, "config", "user.email", "seed@sofa.local")
	runGit(t, seedDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "allowed", "base.txt"), []byte("base\n"), 0o644))
	runGit(t, seedDir, "add", "-A")
	runGit(t, seedDir, "commit", "-m", "initial")
	runGit(t, seedDir, "branch", "-M", "main")
	runGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	return bareDir
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "resolve caller path")
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func buildBinary(t *testing.T, pkg, name string) string {
	t.Helper()
	outPath := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-trimpath", "-o", outPath, pkg)
	cmd.Dir = repoRoot(t)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build %s: %s", pkg, string(out))
	return outPath
}

func platformKey() string {
	arch := runtime.GOARCH
	switch arch {
	case "amd64", "arm64", "386", "arm":
	default:
		arch = "amd64"
	}
	return runtime.GOOS + "_" + arch
}

func prepareTestHome(t *testing.T) (string, string) {
	t.Helper()
	homeDir := t.TempDir()
	pluginDir := filepath.Join(homeDir, ".sofa", "plugins")
	binName := "sofa-harness-scripted"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	pluginBin := filepath.Join(pluginDir, "sofa-harness-scripted", platformKey(), binName)
	require.NoError(t, os.MkdirAll(filepath.Dir(pluginBin), 0o755))
	realName := "sofa-harness-scripted-real"
	if runtime.GOOS == "windows" {
		realName += ".exe"
	}
	realPlugin := filepath.Join(filepath.Dir(pluginBin), realName)
	cmd := exec.Command("go", "build", "-trimpath", "-o", realPlugin, "./internal/worker/runner/testdata/scriptedplugin")
	cmd.Dir = repoRoot(t)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build scripted harness plugin: %s", string(out))
	require.NoError(t, os.Chmod(realPlugin, 0o755))
	buildHostModePluginWrapper(t, pluginBin, realPlugin)
	installDaprBinaries(t, homeDir)
	t.Setenv("HOME", homeDir)
	return homeDir, pluginDir
}

func buildHostModePluginWrapper(t *testing.T, wrapperPath, realPath string) {
	t.Helper()
	srcDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module dualmodewrapper\n\ngo 1.22\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(hostModeWrapperSource(realPath)), 0o644))
	cmd := exec.Command("go", "build", "-trimpath", "-o", wrapperPath, ".")
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build host-mode plugin wrapper: %s", string(out))
}

func hostModeWrapperSource(realPath string) string {
	const envSetup = "\tenv := make([]string, 0, len(os.Environ())+1)\n" +
		"\tfor _, entry := range os.Environ() {\n" +
		"\t\tif !strings.HasPrefix(entry, \"SOFA_SCRIPTED_HOST_MODE=\") {\n" +
		"\t\t\tenv = append(env, entry)\n" +
		"\t\t}\n" +
		"\t}\n" +
		"\tenv = append(env, \"SOFA_SCRIPTED_HOST_MODE=1\")"
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`package main

import (
	"os"
	"os/exec"
	"strings"
)

func main() {
%s
	cmd := exec.Command(%q, os.Args[1:]...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		os.Exit(1)
	}
}
`, envSetup, realPath)
	}
	return fmt.Sprintf(`package main

import (
	"os"
	"strings"
	"syscall"
)

func main() {
%s
	if err := syscall.Exec(%q, append([]string{%q}, os.Args[1:]...), env); err != nil {
		os.Exit(1)
	}
}
`, envSetup, realPath, realPath)
}

func installDaprBinaries(t *testing.T, homeDir string) {
	t.Helper()
	daprd, scheduler, ok := locateDaprBinaries()
	if !ok {
		t.Skip("daprd and scheduler binaries are required for dual-mode E2E tests")
	}
	binDir := filepath.Join(homeDir, ".dapr", "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	linkOrCopy(t, daprd, filepath.Join(binDir, filepath.Base(daprd)))
	linkOrCopy(t, scheduler, filepath.Join(binDir, filepath.Base(scheduler)))
}

func locateDaprBinaries() (string, string, bool) {
	daprd, err := exec.LookPath("daprd")
	if err != nil {
		daprd = ""
	}
	scheduler, err := exec.LookPath("scheduler")
	if err != nil {
		scheduler = ""
	}
	if daprd != "" && scheduler != "" {
		return daprd, scheduler, true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", false
	}
	daprdName, schedulerName := "daprd", "scheduler"
	if runtime.GOOS == "windows" {
		daprdName += ".exe"
		schedulerName += ".exe"
	}
	if daprd == "" {
		daprd = filepath.Join(home, ".dapr", "bin", daprdName)
	}
	if scheduler == "" {
		scheduler = filepath.Join(home, ".dapr", "bin", schedulerName)
	}
	if !fileExists(daprd) || !fileExists(scheduler) {
		return "", "", false
	}
	return daprd, scheduler, true
}

func linkOrCopy(t *testing.T, src, dst string) {
	t.Helper()
	if fileExists(dst) {
		return
	}
	if err := os.Symlink(src, dst); err == nil {
		return
	}
	raw, err := os.ReadFile(src)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dst, raw, 0o755))
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func cleanChildEnv(homeDir string, extras ...string) []string {
	blocked := map[string]bool{
		"DAPR_GRPC_PORT":          true,
		"DAPR_API_TOKEN":          true,
		"APP_API_TOKEN":           true,
		"DAPR_SCHEDULER_ADDR":     true,
		"SOFA_SERVER_ADDR":        true,
		"SOFA_API_TOKEN":          true,
		"NIB_API_TOKEN":           true,
		"SOFA_PLUGIN_DIR":         true,
		"SOFA_SCRIPTED_HOST_MODE": true,
		"SOFA_SCRIPTED_QC_MARKER": true,
	}
	env := make([]string, 0, len(os.Environ())+len(extras)+2)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if blocked[key] {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "HOME="+homeDir, "SOFA_SCRIPTED_HOST_MODE=1")
	return append(env, extras...)
}

func waitHTTPStatus(t *testing.T, url, token string, timeout time.Duration, label string, proc *managedProcess) {
	t.Helper()
	httpClient := &http.Client{Timeout: 5 * time.Second}
	var lastStatus int
	var lastErr error
	require.Eventually(t, func() bool {
		if proc != nil {
			select {
			case <-proc.done:
				return false
			default:
			}
		}
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			lastErr = err
			return false
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			lastErr = err
			return false
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		lastStatus = resp.StatusCode
		return resp.StatusCode == http.StatusOK
	}, timeout, 250*time.Millisecond, "%s never became ready (status=%d, err=%v):\n%s", label, lastStatus, lastErr, proc)
}

func waitWorkerRegistered(t *testing.T, baseURL, token string, proc *managedProcess) client.WorkerView {
	t.Helper()
	nibClient := client.New(baseURL, token)
	var registered client.WorkerView
	var lastErr error
	require.Eventually(t, func() bool {
		resp, err := nibClient.ListWorkers(context.Background(), false)
		if err != nil {
			lastErr = err
			return false
		}
		for _, worker := range resp.Workers {
			if worker.ProcessID != "" && worker.AllowHostSandbox {
				registered = worker
				return true
			}
		}
		return false
	}, 90*time.Second, 500*time.Millisecond, "worker never registered at %s (last error: %v):\n%s", baseURL, lastErr, proc)
	return registered
}

func writeDualModeWorkflow(t *testing.T, repoDir string) string {
	t.Helper()
	hclDir := filepath.Join(t.TempDir(), "workflow")
	require.NoError(t, os.MkdirAll(hclDir, 0o755))
	hcl := fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "host" {
  runtime = "host"
}

model_provider "openai" {
  type     = "openai"
  endpoint = "https://api.openai.com/v1"
}

harness "scripted" {}

worker "build" {
  upstream       = source.project
  model          = "work-model"
  system_prompt  = "Implement feature"
  writable_paths = ["allowed/**"]
  artifact "report" {
    type        = "file"
    path        = "report.json"
    description = "Report output"
  }
}

output "work_branch" {
  value = worker.build.work_branch
}
`, repoDir)
	require.NoError(t, os.WriteFile(filepath.Join(hclDir, "main.sofa.hcl"), []byte(hcl), 0o644))
	return hclDir
}

func runCLIProcess(ctx context.Context, t *testing.T, sofaBin string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, sofaBin, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "sofa %v failed:\n%s", args, string(out))
	return string(out)
}

func submitDualModeRun(ctx context.Context, t *testing.T, sofaBin, hclDir, serverURL, apiToken, homeDir string) string {
	t.Helper()
	env := cleanChildEnv(homeDir,
		"SOFA_SERVER_ADDR="+serverURL,
		"SOFA_API_TOKEN="+apiToken,
		"SOFA_TEST_API_KEY=secret-test-key-value",
	)
	runCLIProcess(ctx, t, sofaBin, env, "secret", "set", "--from-env", "SOFA_TEST_API_KEY")
	out := runCLIProcess(ctx, t, sofaBin, env, "apply", hclDir)
	match := regexp.MustCompile(`Run created:\s+(\S+)`).FindStringSubmatch(out)
	require.Len(t, match, 2, "expected run_id in apply output: %s", out)
	return match[1]
}

func getRunDetail(t *testing.T, serverURL, token, runID string) map[string]any {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, serverURL+"/api/v1/runs/"+runID, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "run detail body: %s", string(raw))
	var detail map[string]any
	require.NoError(t, json.Unmarshal(raw, &detail), "decode run detail: %s", string(raw))
	return detail
}

func waitRunSucceeded(t *testing.T, serverURL, token, runID string) map[string]any {
	t.Helper()
	var detail map[string]any
	require.Eventually(t, func() bool {
		detail = getRunDetail(t, serverURL, token, runID)
		status, _ := detail["status"].(string)
		if status == "FAILED" || status == "CANCELLED" {
			t.Fatalf("run %s ended with %s: %v", runID, status, detail)
		}
		return status == "SUCCEEDED"
	}, 2*time.Minute, 250*time.Millisecond, "run %s did not reach SUCCEEDED", runID)
	return detail
}

func findNonEmptyStringField(value any, key string) bool {
	switch typed := value.(type) {
	case map[string]any:
		if field, ok := typed[key].(string); ok && strings.TrimSpace(field) != "" {
			return true
		}
		for _, child := range typed {
			if findNonEmptyStringField(child, key) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if findNonEmptyStringField(child, key) {
				return true
			}
		}
	}
	return false
}

func assertRunOutputsAndNodeTask(t *testing.T, detail map[string]any, runID string) {
	t.Helper()
	outputs, ok := detail["outputs"].(map[string]any)
	require.True(t, ok, "run detail has no outputs: %v", detail)
	workBranch, ok := outputs["work_branch"].(map[string]any)
	require.True(t, ok, "work_branch output missing: %v", outputs)
	assert.Equal(t, git.WorkBranchName(runID, "worker.build"), workBranch["value"])
	nodes, ok := detail["nodes"]
	require.True(t, ok, "run detail has no nodes: %v", detail)
	assert.True(t, findNonEmptyStringField(nodes, "task_id"), "expected a node task_id in %v", nodes)
}

func assertArtifactZipContent(t *testing.T, blobDir, runID string) {
	t.Helper()
	needle := filepath.ToSlash(filepath.Join("runs", runID, "artifacts"))
	var matches []string
	require.Eventually(t, func() bool {
		matches = matches[:0]
		_ = filepath.WalkDir(filepath.Join(blobDir, "objects"), func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() || filepath.Ext(path) != ".zip" {
				return nil
			}
			if strings.Contains(filepath.ToSlash(path), needle) {
				matches = append(matches, path)
			}
			return nil
		})
		return len(matches) > 0
	}, 30*time.Second, 250*time.Millisecond, "expected artifact zip for run %s under %s", runID, blobDir)
	require.Contains(t, filepath.ToSlash(matches[0]), "/g1-a1/", "artifact must be written in the attempt scope")
	reader, err := zip.OpenReader(matches[0])
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	for _, entry := range reader.File {
		if entry.Name != "payload" {
			continue
		}
		file, openErr := entry.Open()
		require.NoError(t, openErr)
		raw, readErr := io.ReadAll(file)
		_ = file.Close()
		require.NoError(t, readErr)
		require.NotEmpty(t, raw, "single-file artifact archive payload must not be empty")
		require.True(t, json.Valid(raw), "artifact payload must be valid JSON: %s", string(raw))
		require.Contains(t, string(raw), `"status":"ok"`)
		return
	}
	t.Fatalf("artifact zip %s did not contain a payload entry", matches[0])
}

func TestSofaDualModeEmbeddedDevRealRun(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for dual-mode E2E")
	}
	ctx, cancel := context.WithTimeout(context.Background(), dualModeTestTimeout)
	defer cancel()

	homeDir, pluginDir := prepareTestHome(t)
	sofaBin := buildBinary(t, "./cmd/sofa", "sofa")
	repoDir := initBareRepo(t)
	hclDir := writeDualModeWorkflow(t, repoDir)

	listenAddr := freeLoopbackAddr(t)
	serverURL := "http://" + listenAddr
	stateDir := filepath.Join(t.TempDir(), "dev-state")
	apiToken := "dual-mode-dev-token"
	serverProc := startManagedProcess(t, "sofa server --dev", sofaBin, []string{
		"server", "--dev",
		"--listen", listenAddr,
		"--state-dir", stateDir,
		"--plugin-dir", pluginDir,
		"--api-token", apiToken,
		"--runtime-bin", "podman-not-installed",
	}, cleanChildEnv(homeDir, "SOFA_PLUGIN_DIR="+pluginDir))

	waitHTTPStatus(t, serverURL+"/healthz", apiToken, 90*time.Second, "embedded sofa server", serverProc)
	waitWorkerRegistered(t, serverURL, apiToken, serverProc)

	runID := submitDualModeRun(ctx, t, sofaBin, hclDir, serverURL, apiToken, homeDir)
	detail := waitRunSucceeded(t, serverURL, apiToken, runID)
	assertRunOutputsAndNodeTask(t, detail, runID)
	assertArtifactZipContent(t, filepath.Join(stateDir, "blobs"), runID)
}

func TestSofaDualModeExternalNibEndpointRealRun(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for dual-mode E2E")
	}
	homeDir, pluginDir := prepareTestHome(t)
	ctx, cancel := context.WithTimeout(context.Background(), dualModeTestTimeout)
	defer cancel()

	sofaBin := buildBinary(t, "./cmd/sofa", "sofa")
	nibBin := buildBinary(t, "./nib/cmd/nib", "nib")
	executorBin := buildBinary(t, "./cmd/sofa-executor", "sofa-executor")
	repoDir := initBareRepo(t)
	hclDir := writeDualModeWorkflow(t, repoDir)

	sharedDB := filepath.Join(t.TempDir(), "nameresolution.db")
	sharedBlobDir := filepath.Join(t.TempDir(), "blobs")
	schedMgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:             filepath.Join(t.TempDir(), "shared-scheduler"),
		AppID:                "dual-mode-scheduler",
		AppPort:              0,
		NameResolutionDBPath: sharedDB,
	})
	require.NoError(t, err)
	_, err = schedMgr.Start(ctx)
	require.NoError(t, err, "start shared dapr scheduler")
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer stopCancel()
		_ = schedMgr.Stop(stopCtx)
	})
	schedulerAddr := schedMgr.SchedulerAddress()
	nibToken := "dual-mode-nib-token"

	nibListen := freeLoopbackAddr(t)
	nibURL := "http://" + nibListen
	nibProc := startManagedProcess(t, "nib server", nibBin, []string{
		"server",
		"--listen", nibListen,
		"--internal-listen", "127.0.0.1:0",
		"--state-dir", filepath.Join(t.TempDir(), "nib-server-state"),
		"--app-id", "nib-server",
		"--api-token", nibToken,
		"--external-scheduler", schedulerAddr,
		"--name-resolution-db", sharedDB,
		"--blob-dir", sharedBlobDir,
	}, cleanChildEnv(homeDir, "SOFA_PLUGIN_DIR="+pluginDir))
	waitHTTPStatus(t, nibURL+"/api/v1/workers", nibToken, 90*time.Second, "external nib server", nibProc)

	workerEnv := cleanChildEnv(homeDir,
		"SOFA_PLUGIN_DIR="+pluginDir,
		"SOFA_SCRIPTED_HOST_MODE=1",
		"SOFA_TEST_API_KEY=secret-test-key-value",
	)
	startManagedProcess(t, "nib worker", nibBin, []string{
		"worker",
		"--listen", "127.0.0.1:0",
		"--state-dir", filepath.Join(t.TempDir(), "nib-worker-state"),
		"--app-id", "nib-worker-dual-mode",
		"--external-scheduler", schedulerAddr,
		"--name-resolution-db", sharedDB,
		"--arch", platformKey(),
		"--allow-host-sandbox",
		"--executor-plugin", executorBin,
		"--host-helper-plugin", "git-credential=" + executorBin,
		"--host-helper-legacy-git-scope",
		"--blob-dir", sharedBlobDir,
	}, workerEnv)
	worker := waitWorkerRegistered(t, nibURL, nibToken, nibProc)
	assert.Contains(t, worker.SupportedExecutors, "sofa.worker.v1")
	assert.Contains(t, worker.SupportedExecutors, "sofa.merge.v1")

	sofaListen := freeLoopbackAddr(t)
	sofaURL := "http://" + sofaListen
	sofaToken := "dual-mode-sofa-token"
	sofaState := filepath.Join(t.TempDir(), "sofa-state")
	sofaProc := startManagedProcess(t, "sofa server --nib-endpoint", sofaBin, []string{
		"server", "--dev",
		"--listen", sofaListen,
		"--state-dir", sofaState,
		"--blob-dir", sharedBlobDir,
		"--api-token", sofaToken,
		"--nib-endpoint", nibURL,
		"--runtime-bin", "podman-not-installed",
	}, cleanChildEnv(homeDir,
		"SOFA_PLUGIN_DIR="+pluginDir,
		"NIB_API_TOKEN="+nibToken,
		"SOFA_SCRIPTED_HOST_MODE=1",
	))
	waitHTTPStatus(t, sofaURL+"/healthz", sofaToken, 90*time.Second, "external nib-endpoint sofa server", sofaProc)
	waitWorkerRegistered(t, sofaURL, sofaToken, sofaProc)

	runID := submitDualModeRun(ctx, t, sofaBin, hclDir, sofaURL, sofaToken, homeDir)
	detail := waitRunSucceeded(t, sofaURL, sofaToken, runID)
	assertRunOutputsAndNodeTask(t, detail, runID)
	assertArtifactZipContent(t, sharedBlobDir, runID)
}
