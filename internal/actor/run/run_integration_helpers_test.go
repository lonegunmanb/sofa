//go:build integration

package run_test

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/require"
)

func runGitCLI(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

// itBareRevParse resolves a ref inside a bare repository. Recent git releases default
// safe.bareRepository to "explicit", which rejects implicit -C/bare-dir invocations.
func itBareRevParse(t *testing.T, bareDir, ref string) string {
	t.Helper()
	return runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "rev-parse", "--verify", ref)
}

func initBareRepoForRunIT(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "remote.git")
	seedDir := filepath.Join(root, "seed")

	runGitCLI(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	runGitCLI(t, seedDir, "init")
	runGitCLI(t, seedDir, "config", "user.name", "seed")
	runGitCLI(t, seedDir, "config", "user.email", "seed@sofa.local")
	runGitCLI(t, seedDir, "config", "commit.gpgsign", "false")

	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "allowed"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "allowed", "base.txt"), []byte("base\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "initial")
	runGitCLI(t, seedDir, "branch", "-M", "main")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	baseSHA := runGitCLI(t, seedDir, "rev-parse", "HEAD")
	return bareDir, baseSHA
}

type itSandboxEngine struct{}

func (e *itSandboxEngine) DetectPlatform(_ context.Context) (sandboxruntime.Platform, error) {
	return harnessinstaller.Platform{OS: "linux", Arch: "amd64"}, nil
}

func (e *itSandboxEngine) Exec(_ context.Context, _, _ string, _ []string, _ map[string]string, _ io.Reader) (sandboxruntime.ExecResult, error) {
	return sandboxruntime.ExecResult{}, nil
}

func (e *itSandboxEngine) RunGatekeepers(_ context.Context, _ sandboxruntime.GatekeeperRunSpec, _ []workerspec.GatekeeperConfig) (*sandboxruntime.GatekeeperFailure, error) {
	return nil, nil
}

func (e *itSandboxEngine) StartNodeContainer(_ context.Context, _ sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
	return sandboxruntime.NodeContainerHandle{}, errors.New("node containers are not supported by the fake integration engine")
}

func (e *itSandboxEngine) ReapProcesses(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}

func (e *itSandboxEngine) StopNodeContainer(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}
