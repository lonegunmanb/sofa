//go:build integration

package cli_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/lonegunmanb/sofa/internal/git"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func reserveFreeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func runGitCLIForIT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func initBareRepoForCLIIT(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "remote.git")
	seedDir := filepath.Join(root, "seed")

	runGitCLIForIT(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	runGitCLIForIT(t, seedDir, "init")
	runGitCLIForIT(t, seedDir, "config", "user.name", "seed")
	runGitCLIForIT(t, seedDir, "config", "user.email", "seed@sofa.local")
	runGitCLIForIT(t, seedDir, "config", "commit.gpgsign", "false")

	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "allowed"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "allowed", "base.txt"), []byte("base\n"), 0o644))
	runGitCLIForIT(t, seedDir, "add", "-A")
	runGitCLIForIT(t, seedDir, "commit", "-m", "initial")
	runGitCLIForIT(t, seedDir, "branch", "-M", "main")
	runGitCLIForIT(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	return bareDir
}

func crossCompileScriptedPluginForCLIIT(t *testing.T, arch string) string {
	t.Helper()
	pluginRoot := t.TempDir()
	binPath := filepath.Join(pluginRoot, "sofa-harness-scripted", "linux_"+arch, "sofa-harness-scripted")
	require.NoError(t, os.MkdirAll(filepath.Dir(binPath), 0o755))

	cmd := exec.Command("go", "build", "-trimpath", "-o", binPath, "../worker/runner/testdata/scriptedplugin")
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=0",
		"GOOS=linux",
		"GOARCH="+arch,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "cross-compile scriptedplugin for linux/%s: %s", arch, string(out))
	require.NoError(t, os.Chmod(binPath, 0o755))
	return pluginRoot
}

func buildSofaBinaryForIT(t *testing.T) string {
	t.Helper()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	binPath := filepath.Join(t.TempDir(), "sofa"+ext)
	cmd := exec.Command("go", "build", "-trimpath", "-o", binPath, "../../cmd/sofa")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build cmd/sofa: %s", string(out))
	return binPath
}

func killProcessTree(cmd *exec.Cmd, done <-chan error) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	select {
	case <-done:
		return
	default:
	}
	if runtime.GOOS == "windows" {
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	} else {
		_ = cmd.Process.Signal(os.Interrupt)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

func TestSofaServerDevAndCLIEndToEndIntegration(t *testing.T) {
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("podman is required for the container runtime E2E test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	eng := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{})
	platform, err := eng.DetectPlatform(ctx)
	require.NoError(t, err)

	pluginDir := crossCompileScriptedPluginForCLIIT(t, platform.Arch)
	sofaBin := buildSofaBinaryForIT(t)
	bareDir := initBareRepoForCLIIT(t)

	stateDir := filepath.Join(t.TempDir(), "dev-state")
	listenAddr := reserveFreeLoopbackAddr(t)
	serverURL := "http://" + listenAddr

	// Launch real `sofa server --dev` subprocess.
	srvCmd := exec.Command(sofaBin,
		"server", "--dev",
		"--listen", listenAddr,
		"--state-dir", stateDir,
		"--plugin-dir", pluginDir,
	)
	var srvOut bytes.Buffer
	srvCmd.Stdout = &srvOut
	srvCmd.Stderr = &srvOut
	require.NoError(t, srvCmd.Start())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srvCmd.Wait()
	}()
	t.Cleanup(func() {
		killProcessTree(srvCmd, srvDone)
	})

	// Poll /healthz until 200 OK.
	require.Eventually(t, func() bool {
		select {
		case exitErr := <-srvDone:
			t.Fatalf("sofa server --dev exited prematurely (%v):\n%s", exitErr, srvOut.String())
		default:
		}
		resp, err := http.Get(serverURL + "/healthz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 45*time.Second, 200*time.Millisecond, "sofa server --dev logs:\n%s", srvOut.String())

	// Author HCL workflow in a fresh config dir (without running sofa init manually first).
	hclDir := filepath.Join(t.TempDir(), "workflow")
	require.NoError(t, os.MkdirAll(hclDir, 0o755))
	writeCLIFile(t, filepath.Join(hclDir, "main.sofa.hcl"), fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "alpine" {
  runtime = "podman"
  image   = "alpine:latest"
}

model_provider "openai" {
  type        = "openai"
  endpoint    = "https://api.openai.com/v1"
  api_key_ref = "TEST_API_KEY"
}

harness "scripted" {}

worker "build" {
  based_source   = source.project.branch
  model          = "work-model"
  system_prompt  = "Implement feature"
  writable_paths = ["allowed/**"]
  artifact "report" {
    type        = "file"
    path        = "report.json"
    description = "Report output"
  }
  qc {
    sandbox       = sandbox.host
    model         = "qc-model"
    criteria      = { feature_content = "feature.txt and report.json must be valid" }
    max_qc_rounds = 1
    gatekeeper "clean_tree" {
      command                = ["git", "status", "--porcelain", "-uall"]
      working_dir            = "."
      timeout                = "1m"
      expect_exit_code       = 0
      require_clean_worktree = true
    }
  }
}

output "work_branch" {
  value = worker.build.work_branch
}
`, bareDir))

	// 1. Apply BEFORE setting TEST_API_KEY -> 422 preflight failure with sofa secret set guidance.
	var outBuf, errBuf bytes.Buffer
	optsMissing := cli.Options{
		WorkingDir: hclDir,
		LookupEnv: mapLookupEnv(map[string]string{
			"SOFA_SERVER_ADDR": serverURL,
		}),
	}
	code := cli.Run(ctx, []string{"apply", "."}, strings.NewReader(""), &outBuf, &errBuf, optsMissing)
	assert.Equal(t, cli.ExitFailure, code)
	assert.Contains(t, errBuf.String(), "TEST_API_KEY")
	assert.Contains(t, errBuf.String(), "sofa secret set --from-env")

	// 2. Set TEST_API_KEY via `sofa secret set --from-env TEST_API_KEY`.
	outBuf.Reset()
	errBuf.Reset()
	optsWithSecret := cli.Options{
		WorkingDir: hclDir,
		LookupEnv: mapLookupEnv(map[string]string{
			"SOFA_SERVER_ADDR": serverURL,
			"TEST_API_KEY":     "secret-test-key-value",
		}),
	}
	code = cli.Run(ctx, []string{"secret", "set", "--from-env", "TEST_API_KEY"}, strings.NewReader(""), &outBuf, &errBuf, optsWithSecret)
	require.Equal(t, cli.ExitSuccess, code, "stderr: %s", errBuf.String())
	assert.NotContains(t, outBuf.String(), "secret-test-key-value")

	// 3. Apply in foreground and follow until SUCCEEDED.
	outBuf.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"apply", hclDir}, strings.NewReader(""), &outBuf, &errBuf, optsWithSecret)
	require.Equal(t, cli.ExitSuccess, code, "stdout:\n%s\nstderr:\n%s\nserver:\n%s", outBuf.String(), errBuf.String(), srvOut.String())

	m := regexp.MustCompile(`Run created:\s+(\S+)`).FindStringSubmatch(outBuf.String())
	require.Len(t, m, 2, "expected run_id in stdout: %s", outBuf.String())
	runID := m[1]

	// 4. Verify `sofa runs get <run_id>` shows SUCCEEDED and work_branch.
	outBuf.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"runs", "get", runID}, strings.NewReader(""), &outBuf, &errBuf, optsWithSecret)
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "Status: SUCCEEDED")
	expectedWorkBranch := git.WorkBranchName(runID, "worker.build")
	assert.Contains(t, outBuf.String(), expectedWorkBranch)

	// Verify work_branch exists in bare remote.git and local blob + worker bundle dirs exist.
	workSHA := runGitCLIForIT(t, bareDir, "rev-parse", "--verify", "refs/heads/"+expectedWorkBranch)
	assert.NotEmpty(t, workSHA)
	runBlobDir := filepath.Join(stateDir, "blobs", "objects", "runs", runID)
	_, statErr := os.Stat(runBlobDir)
	require.NoError(t, statErr, "expected blob directory %s to exist before delete", runBlobDir)
	workerBundleDir := filepath.Join(stateDir, "worker-tmp", "bundles", runID)
	_, bundleStatErr := os.Stat(workerBundleDir)
	require.NoError(t, bundleStatErr, "expected worker bundle directory %s to exist before delete", workerBundleDir)

	// 5. Run `sofa delete <run_id>` and verify remote ckpt/work branches, local blobs, and worker bundle dir are deleted while main remains.
	outBuf.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"delete", runID}, strings.NewReader(""), &outBuf, &errBuf, optsWithSecret)
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())

	mainSHA := runGitCLIForIT(t, bareDir, "rev-parse", "--verify", "refs/heads/main")
	assert.NotEmpty(t, mainSHA)

	refsOut := runGitCLIForIT(t, t.TempDir(), "--git-dir="+bareDir, "for-each-ref", "--format=%(refname)", "refs/heads")
	assert.NotContains(t, refsOut, expectedWorkBranch)
	assert.NotContains(t, refsOut, "sofa/ckpt/"+runID)

	_, statAfterErr := os.Stat(runBlobDir)
	assert.ErrorIs(t, statAfterErr, os.ErrNotExist, "expected blob directory %s to be deleted", runBlobDir)
	_, bundleAfterErr := os.Stat(workerBundleDir)
	assert.ErrorIs(t, bundleAfterErr, os.ErrNotExist, "expected worker bundle directory %s to be deleted", workerBundleDir)
}

// cliHostArch normalizes runtime.GOARCH the same way the dev server's platform fallback does.
func cliHostArch() string {
	switch runtime.GOARCH {
	case "amd64", "arm64", "386", "arm":
		return runtime.GOARCH
	}
	return "amd64"
}

// buildNativeScriptedPluginForCLIIT builds the scripted harness plugin for the current host
// platform. Host workflows run the plugin natively, so no cross-compilation is involved.
func buildNativeScriptedPluginForCLIIT(t *testing.T) string {
	t.Helper()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	pluginRoot := t.TempDir()
	binPath := filepath.Join(
		pluginRoot,
		"sofa-harness-scripted",
		runtime.GOOS+"_"+cliHostArch(),
		"sofa-harness-scripted"+ext,
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(binPath), 0o755))

	cmd := exec.Command("go", "build", "-trimpath", "-o", binPath, "../worker/runner/testdata/scriptedplugin")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build native scriptedplugin: %s", string(out))
	require.NoError(t, os.Chmod(binPath, 0o755))
	return pluginRoot
}

// daprRuntimeAvailable reports whether a daprd binary the dev server can start exists.
func daprRuntimeAvailable() bool {
	if _, err := exec.LookPath("daprd"); err == nil {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	bin := "daprd"
	if runtime.GOOS == "windows" {
		bin = "daprd.exe"
	}
	_, statErr := os.Stat(filepath.Join(home, ".dapr", "bin", bin))
	return statErr == nil
}

func TestSofaServerDevHostRuntimeEndToEndIntegration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the host runtime dev E2E test")
	}
	if !daprRuntimeAvailable() {
		t.Skip("daprd is required to run `sofa server --dev`; install Dapr or skip this test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	pluginRoot := buildNativeScriptedPluginForCLIIT(t)
	sofaBin := buildSofaBinaryForIT(t)
	bareDir := initBareRepoForCLIIT(t)
	// A second commit makes `HEAD^` resolvable in any full clone, so the shallow-clone gatekeeper
	// below genuinely distinguishes a depth=1 QC clone from the main workspace.
	seedClone := t.TempDir()
	runGitCLIForIT(t, seedClone, "clone", "--branch", "main", bareDir, ".")
	runGitCLIForIT(t, seedClone, "config", "user.name", "seed")
	runGitCLIForIT(t, seedClone, "config", "user.email", "seed@sofa.local")
	require.NoError(t, os.WriteFile(filepath.Join(seedClone, "allowed", "base.txt"), []byte("base-2\n"), 0o644))
	runGitCLIForIT(t, seedClone, "add", "-A")
	runGitCLIForIT(t, seedClone, "commit", "-m", "second")
	runGitCLIForIT(t, seedClone, "push", "origin", "HEAD:refs/heads/main")

	gitBin, err := exec.LookPath("git")
	require.NoError(t, err, "git is required for the host QC gatekeeper")

	stateDir := filepath.Join(t.TempDir(), "dev-state")
	tempDir := filepath.Join(t.TempDir(), "dev-temp")
	listenAddr := reserveFreeLoopbackAddr(t)
	serverURL := "http://" + listenAddr

	mainSHABeforeRun := runGitCLIForIT(t, t.TempDir(), "--git-dir="+bareDir, "rev-parse", "--verify", "refs/heads/main")

	// --runtime-bin points at a binary that does not exist: a host-only workflow must never need it.
	srvCmd := exec.Command(sofaBin,
		"server", "--dev",
		"--listen", listenAddr,
		"--state-dir", stateDir,
		"--temp-dir", tempDir,
		"--plugin-dir", pluginRoot,
		"--runtime-bin", "podman-not-installed",
	)
	qcMarkerPath := filepath.Join(t.TempDir(), "qc-marker.txt")
	srvCmd.Env = append(os.Environ(),
		"SOFA_SCRIPTED_HOST_MODE=1",
		"SOFA_SCRIPTED_QC_MARKER="+qcMarkerPath,
		"PATH="+os.Getenv("PATH"),
	)
	var srvOut devServerOutput
	srvCmd.Stdout = &srvOut
	srvCmd.Stderr = &srvOut
	require.NoError(t, srvCmd.Start())
	srvDone := make(chan error, 1)
	go func() {
		err := srvCmd.Wait()
		srvOut.setExit(err)
		srvDone <- err
	}()
	t.Cleanup(func() {
		if exited, _ := srvOut.status(); exited {
			return
		}
		killProcessTree(srvCmd, srvDone)
	})

	require.Eventually(t, func() bool {
		if exited, _ := srvOut.status(); exited {
			return false
		}
		resp, err := http.Get(serverURL + "/healthz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 60*time.Second, 200*time.Millisecond, "sofa server --dev never became healthy:\n%s", srvOut.String())

	hclDir := filepath.Join(t.TempDir(), "workflow")
	require.NoError(t, os.MkdirAll(hclDir, 0o755))
	writeCLIFile(t, filepath.Join(hclDir, "main.sofa.hcl"), fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "host" {
  runtime = "host"
}

model_provider "openai" {
  type        = "openai"
  endpoint    = "https://api.openai.com/v1"
  api_key_ref = "TEST_API_KEY"
}

harness "scripted" {}

worker "build" {
  based_source   = source.project.branch
  model          = "work-model"
  system_prompt  = "Implement feature"
  writable_paths = ["allowed/**"]
  artifact "report" {
    type        = "file"
    path        = "report.json"
    description = "Report output"
  }
  qc {
    sandbox       = sandbox.host
    model         = "qc-model"
    criteria      = { feature_content = "feature.txt and report.json must be valid" }
    max_qc_rounds = 1
    # HEAD^ resolves only outside a shallow clone, so expecting git's "needed a single
    # revision" exit status proves QC received a --depth=1 clone instead of the main workspace.
    gatekeeper "shallow_clone" {
      command                = [%q, "rev-parse", "--verify", "HEAD^"]
      working_dir            = "."
      timeout                = "1m"
      expect_exit_code       = 128
      require_clean_worktree = true
    }
  }
}

output "work_branch" {
  value = worker.build.work_branch
}
`, bareDir, gitBin))

	opts := cli.Options{
		WorkingDir: hclDir,
		LookupEnv: mapLookupEnv(map[string]string{
			"SOFA_SERVER_ADDR": serverURL,
			"TEST_API_KEY":     "secret-test-key-value",
		}),
	}

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(ctx, []string{"secret", "set", "--from-env", "TEST_API_KEY"}, strings.NewReader(""), &outBuf, &errBuf, opts)
	require.Equal(t, cli.ExitSuccess, code, "stderr: %s", errBuf.String())

	outBuf.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"apply", hclDir}, strings.NewReader(""), &outBuf, &errBuf, opts)
	require.Equal(t, cli.ExitSuccess, code, "stdout:\n%s\nstderr:\n%s\nserver:\n%s", outBuf.String(), errBuf.String(), srvOut.String())

	m := regexp.MustCompile(`Run created:\s+(\S+)`).FindStringSubmatch(outBuf.String())
	require.Len(t, m, 2, "expected run_id in stdout: %s", outBuf.String())
	runID := m[1]

	outBuf.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"runs", "get", runID}, strings.NewReader(""), &outBuf, &errBuf, opts)
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "Status: SUCCEEDED", "host workflow must succeed without any container runtime:\n%s", srvOut.String())
	expectedWorkBranch := git.WorkBranchName(runID, "worker.build")
	assert.Contains(t, outBuf.String(), expectedWorkBranch)

	// The isolated host QC phase really ran and passed. The QC turn (`model = "qc-model"`, selected
	// only for a non-empty `criteria`) writes a marker recording its verdict and the clone facts it
	// observed; the scripted plugin also fails the turn unless it saw a shallow (`--depth=1`),
	// non-local (`--no-local`) clone with `/.sofa/` excluded and the expected contents. The
	// shallow-clone gatekeeper independently proves depth=1 with `HEAD^` unresolvable.
	markerText := ""
	require.Eventually(t, func() bool {
		raw, readErr := os.ReadFile(qcMarkerPath)
		if readErr != nil {
			return false
		}
		markerText = string(raw)
		return true
	}, 10*time.Second, 100*time.Millisecond, "expected the host QC turn to run and report its verdict")
	assert.Equal(t, "verdict=pass host=true shallow=true exclude=true issues=", markerText,
		"host QC must pass inside a shallow, non-local, .sofa-excluded clone")

	// The main branch is untouched by Work and QC.
	mainSHAAfterRun := runGitCLIForIT(t, t.TempDir(), "--git-dir="+bareDir, "rev-parse", "--verify", "refs/heads/main")
	assert.Equal(t, mainSHABeforeRun, mainSHAAfterRun, "the main branch must be unchanged by Work and QC")

	// The work branch exists on the bare remote and carries no `.sofa/` path.
	workSHA := runGitCLIForIT(t, t.TempDir(), "--git-dir="+bareDir, "rev-parse", "--verify", "refs/heads/"+expectedWorkBranch)
	assert.NotEmpty(t, workSHA)
	tree := runGitCLIForIT(t, t.TempDir(), "--git-dir="+bareDir, "ls-tree", "-r", "--name-only", "refs/heads/"+expectedWorkBranch)
	assert.Contains(t, tree, "allowed/feature.txt")
	assert.NotContains(t, tree, ".sofa/")
	assert.NotContains(t, tree, "sofa/ckpt/")

	// The artifact was published to the blob store.
	artifactGlob := filepath.Join(stateDir, "blobs", "objects", "runs", runID, "artifacts", "*.zip")
	require.Eventually(t, func() bool {
		matches, globErr := filepath.Glob(artifactGlob)
		return globErr == nil && len(matches) > 0
	}, 10*time.Second, 100*time.Millisecond, "expected a published artifact under %s", artifactGlob)

	// `sofa delete` removes the ckpt/work branches while keeping main.
	outBuf.Reset()
	errBuf.Reset()
	code = cli.Run(ctx, []string{"delete", runID}, strings.NewReader(""), &outBuf, &errBuf, opts)
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())

	mainSHA := runGitCLIForIT(t, t.TempDir(), "--git-dir="+bareDir, "rev-parse", "--verify", "refs/heads/main")
	assert.NotEmpty(t, mainSHA)
	refsOut := runGitCLIForIT(t, t.TempDir(), "--git-dir="+bareDir, "for-each-ref", "--format=%(refname)", "refs/heads")
	assert.NotContains(t, refsOut, expectedWorkBranch)
	assert.NotContains(t, refsOut, "sofa/ckpt/"+runID)
}

// devServerOutput captures `sofa server --dev` output and exit status without racing the
// health-poll goroutine inside require.Eventually.
type devServerOutput struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	exited bool
	err    error
}

func (o *devServerOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *devServerOutput) setExit(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.exited = true
	o.err = err
}

func (o *devServerOutput) status() (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.exited, o.err
}

func (o *devServerOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}
