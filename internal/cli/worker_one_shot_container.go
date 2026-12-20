package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	goruntime "runtime"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// ActionContainerExecFunc runs one container-runtime CLI invocation.
type ActionContainerExecFunc func(ctx context.Context, runtimeBin string, args []string, env []string, stdin []byte) (stdout, stderr string, exitCode int, err error)

// OneShotContainerRunner runs exactly one command in a fresh ephemeral container. All CLI
// flags come from sandboxruntime.BuildRunArgs so the worker never hand-rolls them.
type OneShotContainerRunner struct {
	Exec ActionContainerExecFunc
	// AllocatedDevices is the lease granted to the node this one-shot container serves, so the
	// ephemeral container gets exactly the same per-device CDI flags as the node container.
	AllocatedDevices []sandboxspec.AllocatedDevice
}

// NewOneShotContainerRunner returns a runner backed by exec.CommandContext for a node holding
// the given device allocation.
func NewOneShotContainerRunner(allocatedDevices []sandboxspec.AllocatedDevice) *OneShotContainerRunner {
	return &OneShotContainerRunner{AllocatedDevices: append([]sandboxspec.AllocatedDevice(nil), allocatedDevices...)}
}

// RunOnce builds the ephemeral container args and executes them. A non-zero container exit
// is a normal result; only spawn/cancellation failures are errors.
func (r *OneShotContainerRunner) RunOnce(
	ctx context.Context,
	req actionruntime.ContainerRunRequest,
) (actionruntime.ContainerRunResult, error) {
	if err := validateOneShotContainerRequest(req); err != nil {
		return actionruntime.ContainerRunResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	backend, err := sandboxruntime.ResolveSandboxBackend(req.Sandbox, "")
	if err != nil {
		return actionruntime.ContainerRunResult{}, fmt.Errorf("action tool container runner: %w", err)
	}
	runtimeBin := backend.CLIBin
	containerName := "sofa-action-" + uuid.NewString()[:12]
	layout := oneShotContainerLayout(req, containerName, r.AllocatedDevices)
	args, err := sandboxruntime.BuildRunArgs(layout)
	if err != nil {
		return actionruntime.ContainerRunResult{}, fmt.Errorf("action tool container runner: build arguments: %w", err)
	}
	execFn := r.Exec
	if execFn == nil {
		execFn = defaultActionContainerExec
	}
	stdout, stderr, exitCode, execErr := execFn(ctx, runtimeBin, args, nil, req.Stdin)
	if execErr != nil {
		r.removeContainer(execFn, runtimeBin, containerName)
		return actionruntime.ContainerRunResult{},
			fmt.Errorf("action tool container runner: run %s: %w", runtimeBin, execErr)
	}
	return actionruntime.ContainerRunResult{Stdout: stdout, Stderr: stderr, ExitCode: exitCode}, nil
}

func validateOneShotContainerRequest(req actionruntime.ContainerRunRequest) error {
	if req.Sandbox.ContainerNesting != nil {
		return errors.New("action tool container runner: container_nesting is not supported for one-shot tool containers")
	}
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return errors.New("action tool container runner: command is required")
	}
	return nil
}

func oneShotContainerLayout(
	req actionruntime.ContainerRunRequest,
	containerName string,
	devices []sandboxspec.AllocatedDevice,
) sandboxruntime.SessionMountLayout {
	env := make([]string, 0, len(req.Env))
	for key, value := range req.Env {
		env = append(env, key+"="+value)
	}
	slices.Sort(env)
	return sandboxruntime.SessionMountLayout{
		Sandbox:          req.Sandbox,
		HostOS:           goruntime.GOOS,
		ContainerName:    containerName,
		Entrypoint:       req.Command[0],
		Args:             req.Command[1:],
		WorkingDir:       req.WorkingDir,
		HostWorkspaceDir: req.HostWorkspaceDir,
		BundleDir:        req.BundleDir,
		ImportsDir:       req.ImportsDir,
		ToolsDir:         req.ToolsDir,
		ToolIPCDir:       req.ToolIPCDir,
		Env:              env,
		AllocatedDevices: devices,
	}
}

// removeContainer is a best-effort cleanup for cancellation and spawn failures. It never
// overrides the original error.
func (r *OneShotContainerRunner) removeContainer(execFn ActionContainerExecFunc, runtimeBin, containerName string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 5*time.Second)
	defer cancel()
	_, _, _, _ = execFn(cleanupCtx, runtimeBin, []string{"rm", "-f", "-v", containerName}, nil, nil)
}

func defaultActionContainerExec(
	ctx context.Context,
	runtimeBin string,
	args []string,
	env []string,
	stdin []byte,
) (string, string, int, error) {
	//nolint:gosec // G204: runtimeBin is the configured vetted container runtime binary
	cmd := exec.CommandContext(ctx, runtimeBin, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	cmd.WaitDelay = 2 * time.Second
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stdoutBuf := sandboxruntime.NewCappedBuffer(sandboxruntime.DefaultMaxCapturedStdioBytes + 1)
	stderrBuf := sandboxruntime.NewCappedBuffer(sandboxruntime.DefaultMaxCapturedStdioBytes + 1)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf
	runErr := cmd.Run()
	stdout := sandboxruntime.SanitizeProcessOutput(stdoutBuf.String())
	stderr := sandboxruntime.SanitizeProcessOutput(stderrBuf.String())
	if runErr == nil {
		return stdout, stderr, 0, nil
	}
	if ctx.Err() != nil {
		return stdout, stderr, -1, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return stdout, stderr, exitErr.ExitCode(), nil
	}
	return stdout, stderr, -1, fmt.Errorf("run %s: %w", runtimeBin, runErr)
}
