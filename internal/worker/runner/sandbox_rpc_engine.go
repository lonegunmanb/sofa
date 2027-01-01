package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	corespec "github.com/lonegunmanb/sofa/nib/spec"
	sb "github.com/lonegunmanb/sofa/nib/worker/executor"
)

const rpcCleanupTimeout = 30 * time.Second

type rpcContainerHandle struct {
	sandboxID            string
	containerID          string
	runtimeContainerName string
	hostMode             bool
}

type rpcStartedContainer struct {
	sandboxID            string
	containerID          string
	runtimeContainerName string
	start                sb.ContainerStartResult
}

type sandboxRPCEngine struct {
	sb          sb.SandboxManager
	gitAdapter  sandboxruntime.GitAdapter
	useLLMProxy bool
	opts        sandboxRPCEngineOptions

	mu         sync.RWMutex
	containers map[string]rpcContainerHandle
	host       *rpcContainerHandle
}

var (
	_ sandboxruntime.Engine          = (*sandboxRPCEngine)(nil)
	_ sandboxruntime.StreamingEngine = (*sandboxRPCEngine)(nil)
	_ sandboxruntime.VolumeManager   = (*sandboxRPCEngine)(nil)
)

func newSandboxRPCEngine(
	sbManager sb.SandboxManager,
	gitAdapter sandboxruntime.GitAdapter,
	useLLMProxy bool,
	opts sandboxRPCEngineOptions,
) *sandboxRPCEngine {
	return &sandboxRPCEngine{
		sb:          sbManager,
		gitAdapter:  gitAdapter,
		useLLMProxy: useLLMProxy,
		opts:        opts,
		containers:  make(map[string]rpcContainerHandle),
	}
}

func (e *sandboxRPCEngine) DetectPlatform(context.Context) (sandboxruntime.Platform, error) {
	osName := runtime.GOOS
	for _, supported := range e.sb.Capabilities().SupportedRuntimes {
		if strings.TrimSpace(supported) != "" && supported != "host" {
			osName = "linux"
			break
		}
	}
	return sandboxruntime.Platform{OS: osName, Arch: normalizeHostArch(runtime.GOARCH)}, nil
}

func (*sandboxRPCEngine) CreateVolume(context.Context, sandboxspec.SandboxConfig, string) error {
	return nil
}

func (*sandboxRPCEngine) RemoveVolume(context.Context, sandboxspec.SandboxConfig, string) error {
	return nil
}

func (e *sandboxRPCEngine) StartManagedContainer(
	ctx context.Context,
	spec sandboxruntime.ManagedContainerSpec,
) (sandboxruntime.ManagedContainerHandle, error) {
	caps := e.sb.Capabilities()
	sandboxReq, err := buildManagedSandboxRequest(spec, caps)
	if err != nil {
		return sandboxruntime.ManagedContainerHandle{}, err
	}
	containerReq, extraPorts, err := buildManagedContainerRequest(spec, "", caps, e.opts, e.useLLMProxy)
	if err != nil {
		return sandboxruntime.ManagedContainerHandle{}, err
	}
	started, err := e.createAndStart(ctx, sandboxReq, func(sandboxID string) sb.ContainerCreateRequest {
		req := containerReq
		req.SandboxID = sandboxID
		return req
	})
	if err != nil {
		return sandboxruntime.ManagedContainerHandle{}, err
	}
	handle := sandboxruntime.ManagedContainerHandle{ContainerName: spec.ContainerName}
	handle.HostPluginPort, handle.ExtraHostPluginPorts = backfillManagedPluginPorts(
		extraPorts, spec.PublishPluginPort, started.start.ForwardedPorts)
	e.mu.Lock()
	e.containers[spec.ContainerName] = rpcContainerHandle{
		sandboxID:            started.sandboxID,
		containerID:          started.containerID,
		runtimeContainerName: started.runtimeContainerName,
		hostMode:             spec.Sandbox.Runtime == "host",
	}
	e.mu.Unlock()
	return handle, nil
}

func (e *sandboxRPCEngine) StopManagedContainer(ctx context.Context, containerName string) error {
	e.mu.Lock()
	handle, ok := e.containers[containerName]
	if ok {
		delete(e.containers, containerName)
	}
	e.mu.Unlock()
	if !ok {
		return nil
	}
	return e.stopHandle(ctx, handle)
}

func (e *sandboxRPCEngine) ReapProcesses(ctx context.Context, containerName string) error {
	if containerName == "" {
		return nil
	}
	e.mu.Lock()
	handle, ok := e.containers[containerName]
	e.mu.Unlock()
	if !ok {
		return nil
	}
	res, err := e.execCapture(ctx, sb.ExecStreamRequest{
		ContainerID: handle.containerID,
		WorkingDir:  "/",
		Command:     []string{"/bin/sh", "-c", sandboxruntime.NodeReapScript("/proc", "kill")},
	}, nil, nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("reap processes in container %q: %w", containerName, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("reap processes in container %q: exit code %d (%s)", containerName, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (e *sandboxRPCEngine) Close(ctx context.Context) error {
	e.mu.Lock()
	host := e.host
	e.host = nil
	e.mu.Unlock()
	if host == nil {
		return nil
	}
	return e.stopHandle(ctx, *host)
}

func (e *sandboxRPCEngine) createAndStart(
	ctx context.Context,
	sandboxReq sb.SandboxCreateRequest,
	buildContainer func(sandboxID string) sb.ContainerCreateRequest,
) (rpcStartedContainer, error) {
	sandbox, err := e.sb.CreateSandbox(ctx, sandboxReq)
	if err != nil {
		return rpcStartedContainer{}, err
	}
	container, err := e.sb.CreateContainer(ctx, buildContainer(sandbox.SandboxID))
	if err != nil {
		e.rollbackSandbox(sandbox.SandboxID)
		return rpcStartedContainer{}, err
	}
	startRes, err := e.sb.StartContainer(ctx, container.ContainerID)
	if err != nil {
		e.rollbackContainerAndSandbox(container.ContainerID, sandbox.SandboxID)
		return rpcStartedContainer{}, err
	}
	return rpcStartedContainer{
		sandboxID:            sandbox.SandboxID,
		containerID:          container.ContainerID,
		runtimeContainerName: container.ContainerName,
		start:                startRes,
	}, nil
}

func (e *sandboxRPCEngine) rollbackSandbox(sandboxID string) {
	cleanupCtx, cancel := rpcDetachedCleanupContext(context.Background(), rpcCleanupTimeout)
	defer cancel()
	_, _ = e.sb.DestroySandbox(cleanupCtx, sandboxID)
}

func (e *sandboxRPCEngine) rollbackContainerAndSandbox(containerID, sandboxID string) {
	cleanupCtx, cancel := rpcDetachedCleanupContext(context.Background(), rpcCleanupTimeout)
	defer cancel()
	_, _ = e.sb.RemoveContainer(cleanupCtx, containerID)
	_, _ = e.sb.DestroySandbox(cleanupCtx, sandboxID)
}

func (e *sandboxRPCEngine) stopHandle(ctx context.Context, handle rpcContainerHandle) error {
	cleanupCtx, cancel := rpcDetachedCleanupContext(ctx, rpcCleanupTimeout)
	defer cancel()
	_, removeErr := e.sb.RemoveContainer(cleanupCtx, handle.containerID)
	_, destroyErr := e.sb.DestroySandbox(cleanupCtx, handle.sandboxID)
	return errors.Join(removeErr, destroyErr)
}

func rpcDetachedCleanupContext(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if budget <= 0 {
		budget = rpcCleanupTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(budget)
	if ctx.Err() == nil {
		if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
			deadline = callerDeadline
		}
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
}

func (e *sandboxRPCEngine) ensureHostHandle(ctx context.Context) (rpcContainerHandle, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.host != nil {
		return *e.host, nil
	}
	started, err := e.createAndStart(ctx,
		sb.SandboxCreateRequest{Runtime: "host"},
		func(sandboxID string) sb.ContainerCreateRequest {
			return sb.ContainerCreateRequest{SandboxID: sandboxID, RoleName: "host"}
		},
	)
	if err != nil {
		return rpcContainerHandle{}, err
	}
	handle := rpcContainerHandle{
		sandboxID:            started.sandboxID,
		containerID:          started.containerID,
		runtimeContainerName: started.runtimeContainerName,
		hostMode:             true,
	}
	e.host = &handle
	return handle, nil
}

// lookupContainer returns the sandbox and container identifiers of a running managed container.
// It is concurrency-safe and nil-safe for callers that only need the opaque identifiers.
func (e *sandboxRPCEngine) lookupContainer(containerName string) (sandboxID, containerID string, ok bool) {
	if e == nil || strings.TrimSpace(containerName) == "" {
		return "", "", false
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	handle, found := e.containers[containerName]
	if !found {
		return "", "", false
	}
	return handle.sandboxID, handle.containerID, true
}

func (e *sandboxRPCEngine) lookupContainerHandle(name string) (rpcContainerHandle, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	handle, ok := e.containers[name]
	if !ok {
		return rpcContainerHandle{}, fmt.Errorf("managed container %q is not running: %w", name, sb.ErrSandboxNotFound)
	}
	return handle, nil
}

func (e *sandboxRPCEngine) resolveExecHandle(ctx context.Context, containerName string) (rpcContainerHandle, error) {
	if containerName == "" {
		return e.ensureHostHandle(ctx)
	}
	return e.lookupContainerHandle(containerName)
}

func (e *sandboxRPCEngine) Exec(
	ctx context.Context,
	containerName, workDir string,
	command []string,
	env map[string]string,
	stdin io.Reader,
) (sandboxruntime.ExecResult, error) {
	return e.ExecStream(ctx, containerName, workDir, command, env, stdin, nil, nil)
}

func (e *sandboxRPCEngine) ExecStream(
	ctx context.Context,
	containerName, workDir string,
	command []string,
	env map[string]string,
	stdin io.Reader,
	stdoutStream, stderrStream io.Writer,
) (sandboxruntime.ExecResult, error) {
	handle, err := e.resolveExecHandle(ctx, containerName)
	if err != nil {
		return sandboxruntime.ExecResult{}, err
	}
	resolvedWorkDir, err := e.resolveWorkDir(handle, workDir)
	if err != nil {
		return sandboxruntime.ExecResult{}, err
	}
	stdinBytes, err := readAllStdin(stdin)
	if err != nil {
		return sandboxruntime.ExecResult{}, err
	}
	return e.execCapture(ctx, sb.ExecStreamRequest{
		ContainerID: handle.containerID,
		WorkingDir:  resolvedWorkDir,
		Command:     command,
		Env:         env,
		Stdin:       stdinBytes,
	}, stdoutStream, stderrStream)
}

func readAllStdin(stdin io.Reader) ([]byte, error) {
	if stdin == nil {
		return nil, nil
	}
	return io.ReadAll(stdin)
}

func (e *sandboxRPCEngine) resolveWorkDir(handle rpcContainerHandle, workDir string) (string, error) {
	if handle.hostMode {
		return scratchRelativeWorkDir(e.sb.Capabilities().ScratchDir, workDir)
	}
	return sandboxruntime.ResolveContainerWorkDir(workDir)
}

func scratchRelativeWorkDir(scratchDir, workDir string) (string, error) {
	if strings.ContainsRune(workDir, 0) {
		return "", fmt.Errorf("host working_dir %q contains a NUL byte", workDir)
	}
	if filepath.IsAbs(workDir) {
		root := strings.TrimSpace(scratchDir)
		if root == "" {
			return "", errors.New("host working_dir cannot be resolved without scratch_dir")
		}
		rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(workDir))
		if err != nil {
			return "", fmt.Errorf("host working_dir %q escapes scratch_dir: %w", workDir, err)
		}
		if rel == "." {
			return ".", nil
		}
		if !filepath.IsLocal(rel) {
			return "", fmt.Errorf("host working_dir %q escapes scratch_dir", workDir)
		}
		return filepath.ToSlash(rel), nil
	}
	if len(workDir) >= 2 && rpcIsASCIIAlpha(workDir[0]) && workDir[1] == ':' {
		return "", fmt.Errorf("host working_dir %q must not contain a drive prefix", workDir)
	}
	if strings.HasPrefix(workDir, "/") || strings.HasPrefix(workDir, `\`) {
		return "", fmt.Errorf("host working_dir %q must be relative or inside scratch_dir", workDir)
	}
	if strings.Contains(workDir, `\`) {
		return "", fmt.Errorf("host working_dir %q must use '/' separators", workDir)
	}
	cleaned := filepath.Clean(workDir)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("host working_dir %q escapes scratch_dir", workDir)
	}
	if cleaned == "." || workDir == "" {
		return ".", nil
	}
	return filepath.ToSlash(cleaned), nil
}

func (e *sandboxRPCEngine) execCapture(
	ctx context.Context,
	req sb.ExecStreamRequest,
	stdoutStream, stderrStream io.Writer,
) (sandboxruntime.ExecResult, error) {
	stdoutBuf := sandboxruntime.NewCappedBuffer(sandboxruntime.DefaultMaxCapturedStdioBytes + 1)
	stderrBuf := sandboxruntime.NewCappedBuffer(sandboxruntime.DefaultMaxCapturedStdioBytes + 1)
	ctxStdout, ctxStderr := sandboxruntime.ExecOutputStreamsFromContext(ctx)
	stdoutWriters := rpcAppendWriter(rpcAppendWriter(nil, stdoutStream), ctxStdout)
	stderrWriters := rpcAppendWriter(rpcAppendWriter(nil, stderrStream), ctxStderr)
	var mu sync.Mutex
	send := func(chunk sb.ExecStreamChunk) error {
		mu.Lock()
		defer mu.Unlock()
		if chunk.Stream == "stderr" {
			_, _ = stderrBuf.Write(chunk.Data)
			for _, writer := range stderrWriters {
				_, _ = writer.Write(chunk.Data)
			}
			return nil
		}
		_, _ = stdoutBuf.Write(chunk.Data)
		for _, writer := range stdoutWriters {
			_, _ = writer.Write(chunk.Data)
		}
		return nil
	}
	res, err := e.sb.ExecStream(ctx, req, send)
	if err != nil {
		return sandboxruntime.ExecResult{
			Stdout: stdoutBuf.String(),
			Stderr: stderrBuf.String(),
		}, err
	}
	return sandboxruntime.ExecResult{
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
		ExitCode: int(res.ExitCode),
	}, nil
}

func rpcAppendWriter(writers []io.Writer, writer io.Writer) []io.Writer {
	if isNilWriter(writer) {
		return writers
	}
	value := reflect.ValueOf(writer)
	if value.Kind() == reflect.Pointer {
		ptr := value.Pointer()
		for _, existing := range writers {
			existingValue := reflect.ValueOf(existing)
			if existingValue.Kind() == reflect.Pointer && existingValue.Pointer() == ptr {
				return writers
			}
		}
	}
	return append(writers, writer)
}

func isNilWriter(writer io.Writer) bool {
	if writer == nil {
		return true
	}
	value := reflect.ValueOf(writer)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func (e *sandboxRPCEngine) RunCommands(
	ctx context.Context,
	spec sandboxruntime.CommandBatchSpec,
) (*sandboxruntime.CommandFailure, error) {
	if len(spec.EphemeralWritablePaths) > 0 && strings.TrimSpace(spec.HostWorkspaceDir) != "" {
		if err := validateSofaEphemeralRoots(spec.HostWorkspaceDir, spec.EphemeralWritablePaths); err != nil {
			return nil, err
		}
	}
	switch {
	case spec.ContainerName != "":
		return e.runCommandsLongLived(ctx, spec)
	case spec.Sandbox.Runtime == "host":
		return e.runCommandsHost(ctx, spec)
	default:
		return e.runCommandsEphemeral(ctx, spec)
	}
}

func (e *sandboxRPCEngine) runCommandsLongLived(
	ctx context.Context,
	spec sandboxruntime.CommandBatchSpec,
) (*sandboxruntime.CommandFailure, error) {
	handle, err := e.lookupContainerHandle(spec.ContainerName)
	if err != nil {
		return nil, err
	}
	containerRoot, err := sandboxruntime.NormalizeContainerRoot(spec.ContainerRoot)
	if err != nil {
		return nil, err
	}
	bundleRoot, err := rpcContainerBundleRoot(spec)
	if err != nil {
		return nil, err
	}
	prepare := func(cmd sandboxruntime.CommandSpec) (string, []string, error) {
		workDir, workErr := sandboxruntime.ResolveContainerWorkDir(cmd.WorkingDir)
		if workErr != nil {
			return "", nil, workErr
		}
		argv := relocateRPCContainerArgs(cmd.Command, spec, bundleRoot, containerRoot)
		return workDir, argv, nil
	}
	exec := func(ctx context.Context, workDir string, argv []string) (sandboxruntime.ExecResult, error) {
		return e.execCapture(ctx, sb.ExecStreamRequest{ContainerID: handle.containerID, WorkingDir: workDir, Command: argv}, nil, nil)
	}
	return e.executeBatch(ctx, spec, prepare, exec, false)
}

func (e *sandboxRPCEngine) runCommandsHost(
	ctx context.Context,
	spec sandboxruntime.CommandBatchSpec,
) (*sandboxruntime.CommandFailure, error) {
	handle, err := e.ensureHostHandle(ctx)
	if err != nil {
		return nil, err
	}
	scratchDir := e.sb.Capabilities().ScratchDir
	dirs := sandboxruntime.ContainerCommandDirs{BundleDir: spec.BundleDir, ImportsDir: spec.ImportsDir, ArtifactsDir: spec.ArtifactsDir}
	prepare := func(cmd sandboxruntime.CommandSpec) (string, []string, error) {
		abs, workErr := sandboxruntime.ResolveHostWorkingDir(spec.HostWorkspaceDir, cmd.WorkingDir)
		if workErr != nil {
			return "", nil, workErr
		}
		workDir, relErr := scratchRelativeWorkDir(scratchDir, abs)
		if relErr != nil {
			return "", nil, relErr
		}
		argv := sandboxruntime.RelocateContainerCommandArgsForHost(cmd.Command, dirs, spec.HostWorkspaceDir)
		return workDir, argv, nil
	}
	exec := func(ctx context.Context, workDir string, argv []string) (sandboxruntime.ExecResult, error) {
		return e.execCapture(ctx, sb.ExecStreamRequest{ContainerID: handle.containerID, WorkingDir: workDir, Command: argv}, nil, nil)
	}
	return e.executeBatch(ctx, spec, prepare, exec, true)
}

func (e *sandboxRPCEngine) runCommandsEphemeral(
	ctx context.Context,
	spec sandboxruntime.CommandBatchSpec,
) (*sandboxruntime.CommandFailure, error) {
	caps := e.sb.Capabilities()
	sandboxReq, err := ephemeralSandboxRequest(spec, caps)
	if err != nil {
		return nil, err
	}
	mounts, err := ephemeralMounts(spec, caps, e.opts)
	if err != nil {
		return nil, err
	}
	containerReq := ephemeralContainerRequest(spec, mounts, e.useLLMProxy)
	started, err := e.createAndStart(ctx, sandboxReq, func(sandboxID string) sb.ContainerCreateRequest {
		req := containerReq
		req.SandboxID = sandboxID
		return req
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanupCtx, cancel := rpcDetachedCleanupContext(ctx, rpcCleanupTimeout)
		e.cleanupStartedContainer(cleanupCtx, started)
		cancel()
	}()
	containerRoot, err := sandboxruntime.NormalizeContainerRoot(spec.ContainerRoot)
	if err != nil {
		return nil, err
	}
	bundleRoot, err := rpcContainerBundleRoot(spec)
	if err != nil {
		return nil, err
	}
	prepare := func(cmd sandboxruntime.CommandSpec) (string, []string, error) {
		workDir, workErr := sandboxruntime.ResolveContainerWorkDir(cmd.WorkingDir)
		if workErr != nil {
			return "", nil, workErr
		}
		argv := relocateRPCContainerArgs(cmd.Command, spec, bundleRoot, containerRoot)
		return workDir, argv, nil
	}
	exec := func(ctx context.Context, workDir string, argv []string) (sandboxruntime.ExecResult, error) {
		return e.execCapture(ctx, sb.ExecStreamRequest{ContainerID: started.containerID, WorkingDir: workDir, Command: argv}, nil, nil)
	}
	return e.executeBatch(ctx, spec, prepare, exec, true)
}

func ephemeralSandboxRequest(spec sandboxruntime.CommandBatchSpec, caps sb.SandboxCapabilities) (sb.SandboxCreateRequest, error) {
	nested := spec.Sandbox.ContainerNesting != nil
	if nested && !caps.DockerNestingAllowed {
		return sb.SandboxCreateRequest{}, fmt.Errorf("docker_nesting is not authorized by host policy: %w", sb.ErrSandboxPermissionDenied)
	}
	resources, err := sandboxResourcesFor(spec.Sandbox.Resources, spec.AllocatedDevices)
	if err != nil {
		return sb.SandboxCreateRequest{}, err
	}
	return sb.SandboxCreateRequest{
		Runtime:       spec.Sandbox.Runtime,
		Driver:        spec.Sandbox.Driver,
		Network:       spec.Sandbox.Network,
		DockerNesting: nested,
		Resources:     resources,
	}, nil
}

func ephemeralMounts(spec sandboxruntime.CommandBatchSpec, caps sb.SandboxCapabilities, opts sandboxRPCEngineOptions) ([]sb.ContainerMount, error) {
	mounts, err := ephemeralMountSources(spec)
	if err != nil {
		return nil, err
	}
	return sandboxRPCMountTranslator{caps: caps, opts: opts}.translate(mounts)
}

func ephemeralContainerRequest(spec sandboxruntime.CommandBatchSpec, mounts []sb.ContainerMount, useLLMProxy bool) sb.ContainerCreateRequest {
	return sb.ContainerCreateRequest{
		RoleName:   "cmd",
		Image:      spec.Sandbox.Image,
		Command:    []string{"/bin/sh"},
		Args:       []string{"-c", sandboxruntime.NodeContainerBlockingScript},
		WorkingDir: sandboxruntime.DefaultContainerWorkingDir,
		Env: map[string]string{
			"HOME":               sandboxruntime.DefaultContainerHomeDir,
			"TMPDIR":             "/tmp",
			"GIT_OPTIONAL_LOCKS": "0",
		},
		Mounts:      mounts,
		UseLLMProxy: useLLMProxy,
	}
}

func (e *sandboxRPCEngine) cleanupStartedContainer(ctx context.Context, started rpcStartedContainer) {
	_, _ = e.sb.RemoveContainer(ctx, started.containerID)
	_, _ = e.sb.DestroySandbox(ctx, started.sandboxID)
}

func rpcContainerBundleRoot(spec sandboxruntime.CommandBatchSpec) (string, error) {
	root, err := sandboxruntime.NormalizeContainerRoot(spec.ContainerRoot)
	if err != nil {
		return "", err
	}
	if trimmed := strings.TrimSpace(spec.ContainerBundleRoot); trimmed != "" {
		return trimmed, nil
	}
	return root + "/bundle", nil
}

func relocateRPCContainerArgs(
	command []string,
	spec sandboxruntime.CommandBatchSpec,
	bundleRoot, containerRoot string,
) []string {
	out := sandboxruntime.RelocateBundleCommandArgsWithRoot(command, spec.BundleDir, spec.HostWorkspaceDir, bundleRoot)
	targets := sandboxruntime.ContainerCommandTargets{}
	if strings.TrimSpace(spec.ContainerName) == "" {
		targets.ImportsRoot = path.Join(containerRoot, "imports")
		targets.ArtifactsRoot = path.Join(containerRoot, "artifacts")
	}
	return sandboxruntime.RelocateContainerCommandArgsWithTargets(out,
		sandboxruntime.ContainerCommandDirs{ImportsDir: spec.ImportsDir, ArtifactsDir: spec.ArtifactsDir},
		targets, spec.HostWorkspaceDir)
}

type rpcCommandPrepare func(cmd sandboxruntime.CommandSpec) (workDir string, argv []string, err error)
type rpcCommandExec func(ctx context.Context, workDir string, argv []string) (sandboxruntime.ExecResult, error)

func (e *sandboxRPCEngine) executeBatch(
	ctx context.Context,
	spec sandboxruntime.CommandBatchSpec,
	prepare rpcCommandPrepare,
	exec rpcCommandExec,
	honorCleanWorktree bool,
) (*sandboxruntime.CommandFailure, error) {
	for _, cmd := range spec.Commands {
		failure, err := e.executeOneCommand(ctx, spec, cmd, prepare, exec, honorCleanWorktree)
		if err != nil {
			return nil, err
		}
		if failure != nil {
			return failure, nil
		}
	}
	return nil, nil
}

func (e *sandboxRPCEngine) executeOneCommand(
	ctx context.Context,
	spec sandboxruntime.CommandBatchSpec,
	cmd sandboxruntime.CommandSpec,
	prepare rpcCommandPrepare,
	exec rpcCommandExec,
	honorCleanWorktree bool,
) (*sandboxruntime.CommandFailure, error) {
	workDir, argv, err := prepare(cmd)
	if err != nil {
		return nil, err
	}
	timeout, err := parseCommandTimeout(cmd.Timeout)
	if err != nil {
		return nil, err
	}
	guard, err := e.newCommandGuard(ctx, spec, cmd, honorCleanWorktree)
	if err != nil {
		return nil, err
	}
	cmdCtx, cancel := commandContext(ctx, timeout)
	res, execErr := exec(cmdCtx, workDir, argv)
	cmdCtxErr := cmdCtx.Err()
	cancel()
	parentErr := ctx.Err()
	timedOut := parentErr == nil && timeout > 0 && cmdCtxErr == context.DeadlineExceeded
	if parentErr != nil || (execErr != nil && !timedOut) {
		if guard != nil {
			cleanupCtx, cleanupCancel := rpcDetachedCleanupContext(ctx, rpcCleanupTimeout)
			_ = guard.restoreAfterFailure(cleanupCtx)
			cleanupCancel()
		}
		if parentErr != nil {
			return nil, parentErr
		}
		return nil, execErr
	}
	var dirtyPaths []string
	if guard != nil {
		dirtyPaths, err = guard.finish(ctx)
		if err != nil {
			return nil, err
		}
	}
	return recordCommandOutcome(spec, cmd, argv, res, dirtyPaths, timedOut), nil
}

func recordCommandOutcome(
	spec sandboxruntime.CommandBatchSpec,
	cmd sandboxruntime.CommandSpec,
	argv []string,
	res sandboxruntime.ExecResult,
	dirtyPaths []string,
	timedOut bool,
) *sandboxruntime.CommandFailure {
	stdout := sandboxruntime.SanitizeProcessOutput(res.Stdout)
	stderr := sandboxruntime.SanitizeProcessOutput(res.Stderr)
	if res.ExitCode != cmd.ExpectExitCode || timedOut || len(dirtyPaths) > 0 {
		return &sandboxruntime.CommandFailure{
			CommandName: sandboxruntime.SanitizeProcessOutput(cmd.Name),
			Command:     argv,
			ExitCode:    res.ExitCode,
			Expected:    cmd.ExpectExitCode,
			Stdout:      stdout,
			Stderr:      stderr,
			DirtyPaths:  dirtyPaths,
			TimedOut:    timedOut,
		}
	}
	if spec.Results != nil {
		*spec.Results = append(*spec.Results, sandboxruntime.CommandRunResult{
			Name:       sandboxruntime.SanitizeProcessOutput(cmd.Name),
			ExitCode:   res.ExitCode,
			OutputTail: rpcCommandOutputTail(stdout, stderr),
		})
	}
	return nil
}

func commandContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return context.WithCancel(ctx)
}

func parseCommandTimeout(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	duration, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("invalid command timeout %q: %w", raw, err)
	}
	if duration < 0 {
		return 0, fmt.Errorf("command timeout %q must not be negative", raw)
	}
	return duration, nil
}

func rpcCommandOutputTail(stdout, stderr string) string {
	combined := stdout
	if stderr != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += stderr
	}
	if len(combined) <= sandboxruntime.CommandResultOutputLimit {
		return combined
	}
	return combined[len(combined)-sandboxruntime.CommandResultOutputLimit:]
}

type rpcWorktreeKind uint8

const (
	rpcWorktreeAbsent rpcWorktreeKind = iota
	rpcWorktreeRegular
	rpcWorktreeDirectory
	rpcWorktreeSymlink
	rpcWorktreeOther
)

type rpcWorktreeEntry struct {
	kind rpcWorktreeKind
	mode os.FileMode
	data []byte
	link string
}

type rpcWorktreeGuard struct {
	git            sandboxruntime.GitAdapter
	workspace      string
	ephemeralPaths []string
	pre            map[string]rpcWorktreeEntry
	preDirs        map[string]struct{}
}

func (e *sandboxRPCEngine) newCommandGuard(
	ctx context.Context,
	spec sandboxruntime.CommandBatchSpec,
	cmd sandboxruntime.CommandSpec,
	honor bool,
) (*rpcWorktreeGuard, error) {
	if !honor || !cmd.RequireCleanWorktree {
		return nil, nil
	}
	return newRPCWorktreeGuardWithEphemeral(ctx, e.gitAdapter, spec.HostWorkspaceDir, spec.EphemeralWritablePaths)
}

func newRPCWorktreeGuard(ctx context.Context, git sandboxruntime.GitAdapter, workspace string) (*rpcWorktreeGuard, error) {
	return newRPCWorktreeGuardWithEphemeral(ctx, git, workspace, nil)
}

func newRPCWorktreeGuardWithEphemeral(
	ctx context.Context,
	git sandboxruntime.GitAdapter,
	workspace string,
	ephemeralGlobs []string,
) (*rpcWorktreeGuard, error) {
	if git == nil {
		return nil, errors.New("require_clean_worktree requires a git adapter")
	}
	if strings.TrimSpace(workspace) == "" {
		return nil, errors.New("require_clean_worktree requires a host workspace directory")
	}
	if len(ephemeralGlobs) > 0 {
		if err := validateSofaEphemeralRoots(workspace, ephemeralGlobs); err != nil {
			return nil, err
		}
	}
	changed, err := git.StatusPaths(ctx, workspace)
	if err != nil {
		return nil, err
	}
	changed = filterSofaEphemeralChangedPaths(changed, ephemeralGlobs)
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %q: %w", workspace, err)
	}
	defer func() { _ = root.Close() }()
	guard := &rpcWorktreeGuard{
		git:            git,
		workspace:      workspace,
		ephemeralPaths: append([]string(nil), ephemeralGlobs...),
		pre:            make(map[string]rpcWorktreeEntry, len(changed)),
		preDirs:        make(map[string]struct{}),
	}
	for _, changedPath := range changed {
		if err := guard.captureEntry(root, changedPath.Path); err != nil {
			return nil, err
		}
		if changedPath.OldPath != "" {
			if err := guard.captureEntry(root, changedPath.OldPath); err != nil {
				return nil, err
			}
		}
	}
	return guard, nil
}

func (g *rpcWorktreeGuard) captureEntry(root *os.Root, raw string) error {
	rel, err := rpcWorktreeRel(raw)
	if err != nil {
		return err
	}
	if _, seen := g.pre[rel]; seen {
		return nil
	}
	g.captureParentDirs(root, path.Dir(rel))
	entry, err := readRPCWorktreeEntry(root, rel)
	if err != nil {
		return fmt.Errorf("snapshot pre-command path %q: %w", rel, err)
	}
	g.pre[rel] = entry
	return nil
}

func (g *rpcWorktreeGuard) captureParentDirs(root *os.Root, dir string) {
	for dir != "." && dir != "" {
		if _, seen := g.preDirs[dir]; seen {
			return
		}
		info, err := root.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			return
		}
		g.preDirs[dir] = struct{}{}
		dir = path.Dir(dir)
	}
}

// rpcWorktreeRel validates one Git-reported workspace-relative path while
// preserving every filename byte. Git emits POSIX-separated relative paths;
// non-canonical or unsafe spellings are rejected instead of being normalized
// onto a different path.
func rpcWorktreeRel(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("worktree path is empty")
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("worktree path %q contains NUL", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("worktree path %q must be relative", raw)
	}
	if len(raw) >= 2 && rpcIsASCIIAlpha(raw[0]) && raw[1] == ':' {
		return "", fmt.Errorf("worktree path %q must not be drive-qualified", raw)
	}
	if runtime.GOOS == "windows" && strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("worktree path %q must use '/' separators", raw)
	}
	rel := strings.TrimSuffix(raw, "/")
	if strings.HasSuffix(rel, "/") {
		return "", fmt.Errorf("worktree path %q contains empty path segments", raw)
	}
	for _, segment := range strings.Split(rel, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("worktree path %q is not a canonical workspace-relative path", raw)
		}
		if strings.EqualFold(segment, ".git") {
			return "", fmt.Errorf("worktree path %q must not target .git", raw)
		}
	}
	return rel, nil
}

func readRPCWorktreeEntry(root *os.Root, rel string) (rpcWorktreeEntry, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return rpcWorktreeEntry{}, nil
		}
		return rpcWorktreeEntry{}, err
	}
	entry := rpcWorktreeEntry{mode: info.Mode().Perm()}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, linkErr := root.Readlink(rel)
		if linkErr != nil {
			return rpcWorktreeEntry{}, linkErr
		}
		entry.kind = rpcWorktreeSymlink
		entry.link = target
	case info.IsDir():
		entry.kind = rpcWorktreeDirectory
	case info.Mode().IsRegular():
		entry.kind = rpcWorktreeRegular
		data, readErr := root.ReadFile(rel)
		if readErr != nil {
			return rpcWorktreeEntry{}, readErr
		}
		entry.data = data
	default:
		entry.kind = rpcWorktreeOther
	}
	return entry, nil
}

func rpcWorktreeEntriesEqual(a, b rpcWorktreeEntry) bool {
	if a.kind != b.kind {
		return false
	}
	if a.kind == rpcWorktreeAbsent {
		return true
	}
	if a.mode != b.mode {
		return false
	}
	switch a.kind {
	case rpcWorktreeRegular:
		return bytes.Equal(a.data, b.data)
	case rpcWorktreeSymlink:
		return a.link == b.link
	default:
		return true
	}
}

func (g *rpcWorktreeGuard) finish(ctx context.Context) ([]string, error) {
	changed, err := g.git.StatusPaths(ctx, g.workspace)
	if err != nil {
		return nil, err
	}
	changed = filterSofaEphemeralChangedPaths(changed, g.ephemeralPaths)
	dirty := make(map[string]struct{}, len(g.pre))
	restore, err := g.changedPreEntries(dirty)
	if err != nil {
		return nil, err
	}
	newDirty, err := rpcNewDirtyPaths(changed, g.pre, dirty)
	if err != nil {
		if len(restore) > 0 {
			if restoreErr := rpcRestorePreEntries(g.workspace, g.pre, g.preDirs, restore); restoreErr != nil {
				return nil, errors.Join(err, restoreErr)
			}
		}
		return nil, err
	}
	if len(newDirty) > 0 {
		if revertErr := g.git.RevertPaths(ctx, g.workspace, newDirty); revertErr != nil {
			return nil, revertErr
		}
	}
	if len(restore) > 0 {
		if restoreErr := rpcRestorePreEntries(g.workspace, g.pre, g.preDirs, restore); restoreErr != nil {
			return nil, restoreErr
		}
	}
	return rpcSortedSet(dirty), nil
}

func (g *rpcWorktreeGuard) changedPreEntries(dirty map[string]struct{}) ([]string, error) {
	root, err := os.OpenRoot(g.workspace)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %q: %w", g.workspace, err)
	}
	defer func() { _ = root.Close() }()
	rels := make([]string, 0, len(g.pre))
	for rel := range g.pre {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	var restore []string
	for _, rel := range rels {
		current, inspectErr := readRPCWorktreeEntry(root, rel)
		if inspectErr != nil {
			return nil, fmt.Errorf("inspect post-command path %q: %w", rel, inspectErr)
		}
		if rpcWorktreeEntriesEqual(g.pre[rel], current) {
			continue
		}
		dirty[rel] = struct{}{}
		restore = append(restore, rel)
	}
	return restore, nil
}

func rpcNewDirtyPaths(
	changed []corespec.ChangedPath,
	pre map[string]rpcWorktreeEntry,
	dirty map[string]struct{},
) ([]string, error) {
	var newDirty []string
	for _, changedPath := range changed {
		raws := []string{changedPath.Path}
		if changedPath.OldPath != "" {
			raws = append(raws, changedPath.OldPath)
		}
		for _, raw := range raws {
			rel, err := rpcWorktreeRel(raw)
			if err != nil {
				return nil, err
			}
			if _, captured := pre[rel]; captured {
				continue
			}
			if _, seen := dirty[rel]; seen {
				continue
			}
			dirty[rel] = struct{}{}
			newDirty = append(newDirty, rel)
		}
	}
	sort.Strings(newDirty)
	return newDirty, nil
}

func (g *rpcWorktreeGuard) restoreAfterFailure(ctx context.Context) error {
	if _, err := g.finish(ctx); err != nil {
		return g.restorePre()
	}
	return nil
}

func (g *rpcWorktreeGuard) restorePre() error {
	paths := make([]string, 0, len(g.pre))
	for rel := range g.pre {
		paths = append(paths, rel)
	}
	return rpcRestorePreEntries(g.workspace, g.pre, g.preDirs, paths)
}

func rpcRestorePreEntries(
	workspace string,
	pre map[string]rpcWorktreeEntry,
	preDirs map[string]struct{},
	rels []string,
) error {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return fmt.Errorf("open workspace root %q: %w", workspace, err)
	}
	defer func() { _ = root.Close() }()
	sort.Strings(rels)
	for _, rel := range rels {
		if err := restoreRPCWorktreeEntry(root, rel, pre[rel], preDirs); err != nil {
			return err
		}
	}
	return nil
}

func restoreRPCWorktreeEntry(
	root *os.Root,
	rel string,
	pre rpcWorktreeEntry,
	preDirs map[string]struct{},
) error {
	if pre.kind == rpcWorktreeAbsent {
		if err := removeRPCWorktreePath(root, rel); err != nil {
			return fmt.Errorf("remove command-created path %q: %w", rel, err)
		}
		pruneRPCEmptyParents(root, path.Dir(rel), preDirs)
		return nil
	}
	if err := ensureRPCParentDir(root, path.Dir(rel)); err != nil {
		return err
	}
	switch pre.kind {
	case rpcWorktreeDirectory:
		return restoreRPCDirectory(root, rel, pre.mode)
	case rpcWorktreeSymlink:
		if err := removeRPCWorktreePath(root, rel); err != nil {
			return fmt.Errorf("clear mutated path %q before restore: %w", rel, err)
		}
		if err := root.Symlink(pre.link, rel); err != nil {
			return fmt.Errorf("restore symlink %q: %w", rel, err)
		}
		return nil
	case rpcWorktreeRegular:
		return restoreRPCFile(root, rel, pre)
	default:
		return nil
	}
}

func restoreRPCDirectory(root *os.Root, rel string, mode os.FileMode) error {
	info, err := root.Lstat(rel)
	if err == nil && info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
		return root.Chmod(rel, mode)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect post-command directory %q: %w", rel, err)
	}
	if err := removeRPCWorktreePath(root, rel); err != nil {
		return fmt.Errorf("clear mutated path %q before restore: %w", rel, err)
	}
	if err := root.Mkdir(rel, mode); err != nil {
		return fmt.Errorf("restore directory %q: %w", rel, err)
	}
	return root.Chmod(rel, mode)
}

func restoreRPCFile(root *os.Root, rel string, pre rpcWorktreeEntry) error {
	if err := removeRPCWorktreePath(root, rel); err != nil {
		return fmt.Errorf("clear mutated path %q before restore: %w", rel, err)
	}
	file, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, pre.mode)
	if err != nil {
		return fmt.Errorf("recreate pre-command file %q: %w", rel, err)
	}
	_, writeErr := file.Write(pre.data)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("restore pre-command file %q: %w", rel, err)
	}
	if err := root.Chmod(rel, pre.mode); err != nil {
		return fmt.Errorf("restore pre-command mode %q: %w", rel, err)
	}
	return nil
}

func ensureRPCParentDir(root *os.Root, dir string) error {
	if dir == "." || dir == "" {
		return nil
	}
	current := ""
	for _, segment := range strings.Split(dir, "/") {
		if segment == "" || segment == "." {
			continue
		}
		if current == "" {
			current = segment
		} else {
			current += "/" + segment
		}
		info, err := root.Lstat(current)
		if err == nil {
			if info.IsDir() && info.Mode()&fs.ModeSymlink == 0 {
				continue
			}
			if err := removeRPCWorktreePath(root, current); err != nil {
				return fmt.Errorf("clear non-directory parent %q: %w", current, err)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("inspect parent directory %q: %w", current, err)
		}
		if err := root.Mkdir(current, 0o755); err != nil {
			return fmt.Errorf("recreate parent directory %q: %w", current, err)
		}
	}
	return nil
}

func removeRPCWorktreePath(root *os.Root, rel string) error {
	if rel == "." || rel == "" {
		return nil
	}
	if err := root.RemoveAll(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func pruneRPCEmptyParents(root *os.Root, dir string, preDirs map[string]struct{}) {
	for dir != "." && dir != "" && dir != ".git" && !strings.HasPrefix(dir, ".git/") {
		if _, keep := preDirs[dir]; keep {
			return
		}
		if err := root.Remove(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

func rpcSortedSet(set map[string]struct{}) []string {
	paths := make([]string, 0, len(set))
	for rel := range set {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	return paths
}

func rpcIsASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
