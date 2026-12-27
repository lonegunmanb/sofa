package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"time"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

type sandboxExecEmitter struct {
	mu      sync.Mutex
	onChunk func(executor.ExecStreamChunk) error
	cancel  context.CancelFunc
	cbErr   error
}

func (e *sandboxExecEmitter) emit(m *taskSandboxManager, stream, data string) {
	if data == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if m.ctx.Err() != nil || e.cbErr != nil || e.onChunk == nil {
		return
	}
	if err := e.onChunk(executor.ExecStreamChunk{Stream: stream, Data: []byte(data)}); err != nil {
		e.cbErr = err
		if e.cancel != nil {
			e.cancel()
		}
	}
}

func (e *sandboxExecEmitter) firstError() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cbErr
}

type sandboxExecWriter struct {
	manager  *taskSandboxManager
	stream   string
	scrubber *secrets.StreamScrubber
	emitter  *sandboxExecEmitter
}

func (w *sandboxExecWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.manager.ctx.Err() != nil {
		w.scrubber.Clear()
		return len(p), nil //nolint:nilerr // canceled streams discard writes; ExecStream surfaces m.ctx.Err()
	}
	out := w.scrubber.Write(p)
	if w.manager.ctx.Err() != nil {
		w.scrubber.Clear()
		return len(p), nil //nolint:nilerr // canceled streams discard writes; ExecStream surfaces m.ctx.Err()
	}
	w.emitter.emit(w.manager, w.stream, out)
	return len(p), nil
}

func (w *sandboxExecWriter) flush() {
	if w.manager.ctx.Err() != nil {
		w.scrubber.Clear()
		return
	}
	out := w.scrubber.Flush()
	if w.manager.ctx.Err() != nil {
		w.scrubber.Clear()
		return
	}
	w.emitter.emit(w.manager, w.stream, out)
}

func validateExecStreamRequest(req executor.ExecStreamRequest) error {
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return fmt.Errorf("%w: command is required", executor.ErrSandboxInvalidArgument)
	}
	if req.TimeoutSeconds < 0 {
		return fmt.Errorf("%w: timeout_seconds must not be negative", executor.ErrSandboxInvalidArgument)
	}
	return validateSandboxEnv(req.Env)
}

func (m *taskSandboxManager) ExecStream(ctx context.Context, req executor.ExecStreamRequest, onChunk func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
	if m == nil {
		return executor.ExecStreamResult{}, executor.ErrSandboxNotFound
	}
	if err := validateExecStreamRequest(req); err != nil {
		return executor.ExecStreamResult{}, err
	}
	ctr, sb, err := m.beginExecStream(req.ContainerID)
	if err != nil {
		return executor.ExecStreamResult{}, err
	}
	defer m.execWG.Done()

	execCtx, cancel := m.execContext(ctx, ctr, req.TimeoutSeconds)
	defer cancel()
	emitter := &sandboxExecEmitter{onChunk: onChunk, cancel: cancel}
	stdout := &sandboxExecWriter{manager: m, stream: "stdout", scrubber: m.secrets.StrictStream(), emitter: emitter}
	stderr := &sandboxExecWriter{manager: m, stream: "stderr", scrubber: m.secrets.StrictStream(), emitter: emitter}
	defer stdout.scrubber.Clear()
	defer stderr.scrubber.Clear()

	result, runErr := m.runExec(execCtx, ctr, sb, req, stdout, stderr)
	if m.ctx.Err() != nil {
		stdout.scrubber.Clear()
		stderr.scrubber.Clear()
		return executor.ExecStreamResult{}, m.ctx.Err()
	}
	if cbErr := emitter.firstError(); cbErr != nil {
		return executor.ExecStreamResult{}, cbErr
	}
	stdout.flush()
	stderr.flush()
	if cbErr := emitter.firstError(); cbErr != nil {
		return executor.ExecStreamResult{}, cbErr
	}
	if m.ctx.Err() != nil {
		return executor.ExecStreamResult{}, m.ctx.Err()
	}
	return m.finishExecStream(execCtx, result, runErr)
}

func (m *taskSandboxManager) beginExecStream(containerID string) (*taskContainer, *taskSandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.ctx.Err() != nil {
		return nil, nil, fmt.Errorf("%w: container %q", executor.ErrSandboxNotFound, containerID)
	}
	ctr := m.containers[containerID]
	if ctr == nil {
		return nil, nil, fmt.Errorf("%w: container %q", executor.ErrSandboxNotFound, containerID)
	}
	if ctr.destroyRequested || (ctr.handleCtx != nil && ctr.handleCtx.Err() != nil) {
		return nil, nil, fmt.Errorf("%w: container %q", executor.ErrSandboxNotFound, containerID)
	}
	if ctr.state != containerStarted {
		return nil, nil, fmt.Errorf("%w: container %q is not started", executor.ErrSandboxInvalidArgument, containerID)
	}
	sb := m.sandboxes[ctr.sandboxID]
	if sb == nil || sb.destroyed {
		return nil, nil, fmt.Errorf("%w: sandbox %q", executor.ErrSandboxNotFound, ctr.sandboxID)
	}
	m.execWG.Add(1)
	return ctr, sb, nil
}

func (m *taskSandboxManager) execContext(ctx context.Context, ctr *taskContainer, timeoutSeconds int32) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	execCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	var stopHandle func() bool
	if ctr != nil && ctr.handleCtx != nil {
		stopHandle = context.AfterFunc(ctr.handleCtx, cancel)
	}
	if m.ctx.Err() != nil {
		cancel()
	}
	if ctr != nil && ctr.handleCtx != nil && ctr.handleCtx.Err() != nil {
		cancel()
	}
	if timeoutSeconds > 0 {
		timedCtx, timeoutCancel := context.WithTimeout(execCtx, time.Duration(timeoutSeconds)*time.Second)
		return timedCtx, func() {
			timeoutCancel()
			stop()
			if stopHandle != nil {
				stopHandle()
			}
			cancel()
		}
	}
	return execCtx, func() {
		stop()
		if stopHandle != nil {
			stopHandle()
		}
		cancel()
	}
}

func (m *taskSandboxManager) runExec(ctx context.Context, ctr *taskContainer, sb *taskSandbox, req executor.ExecStreamRequest, stdout, stderr *sandboxExecWriter) (sandboxruntime.ExecResult, error) {
	var stdin io.Reader
	if len(req.Stdin) > 0 {
		stdin = bytes.NewReader(req.Stdin)
	}
	command := append([]string(nil), req.Command...)
	if sb.runtime == "host" {
		env := mergeHostEnvMap(ctr.env, req.Env)
		return m.runHostExec(ctx, ctr, sb, req, command, env, stdin, stdout, stderr)
	}
	env := mergeEnvMap(ctr.env, req.Env)
	workDir := strings.TrimSpace(req.WorkingDir)
	if workDir == "" {
		workDir = strings.TrimSpace(ctr.workingDir)
	}
	return m.engine.ExecStreamRaw(ctx, ctr.containerName, workDir, command, env, stdin, stdout, stderr)
}

func (m *taskSandboxManager) runHostExec(ctx context.Context, ctr *taskContainer, sb *taskSandbox, req executor.ExecStreamRequest, command []string, env map[string]string, stdin io.Reader, stdout, stderr *sandboxExecWriter) (sandboxruntime.ExecResult, error) {
	rel := strings.TrimSpace(req.WorkingDir)
	if rel == "" {
		rel = strings.TrimSpace(ctr.workingDir)
	}
	if rel == "" {
		rel = "."
	}
	workDir, err := ResolveScratchSubpath(sb.scratchDir, rel, false)
	if err != nil {
		return sandboxruntime.ExecResult{}, err
	}
	engine := sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}).WithAllocatedDevices(sb.allocatedDevices)
	return engine.ExecStream(ctx, "", workDir, command, env, stdin, stdout, stderr)
}

func (m *taskSandboxManager) finishExecStream(execCtx context.Context, result sandboxruntime.ExecResult, runErr error) (executor.ExecStreamResult, error) {
	if m.ctx.Err() != nil {
		return executor.ExecStreamResult{}, m.ctx.Err()
	}
	if err := execCtx.Err(); err != nil {
		return executor.ExecStreamResult{}, err
	}
	res := executor.ExecStreamResult{ExitCode: clampExitCode(result.ExitCode)}
	message := result.Stderr
	if strings.TrimSpace(message) == "" && runErr != nil {
		message = runErr.Error()
	}
	if message != "" {
		message = sanitizeExecDiagnostic(message, m.secrets)
	}
	if m.ctx.Err() != nil {
		return executor.ExecStreamResult{}, m.ctx.Err()
	}
	res.ErrorMessage = message
	if runErr != nil {
		err := sanitizeExecError(runErr, m.secrets)
		if m.ctx.Err() != nil {
			return executor.ExecStreamResult{}, m.ctx.Err()
		}
		return res, err
	}
	return res, nil
}

type sanitizedExecError struct {
	message string
	cause   error
}

func (e *sanitizedExecError) Error() string { return e.message }
func (e *sanitizedExecError) Unwrap() error { return e.cause }

func sanitizeExecError(runErr error, sec *secrets.ResolvedSecrets) error {
	if runErr == nil {
		return nil
	}
	message := sanitizeExecDiagnostic(runErr.Error(), sec)
	for _, sentinel := range []error{
		executor.ErrSandboxInvalidArgument,
		executor.ErrSandboxPermissionDenied,
		executor.ErrSandboxNotFound,
		context.Canceled,
		context.DeadlineExceeded,
	} {
		if errors.Is(runErr, sentinel) {
			return &sanitizedExecError{message: message, cause: sentinel}
		}
	}
	return errors.New(message)
}

func sanitizeExecDiagnostic(raw string, sec *secrets.ResolvedSecrets) string {
	message := raw
	if sec != nil {
		message = sec.ScrubStrict(message)
	}
	return strings.ToValidUTF8(message, "\uFFFD")
}

func clampExitCode(code int) int32 {
	const (
		minInt32 = -1 << 31
		maxInt32 = 1<<31 - 1
	)
	if code < minInt32 {
		return minInt32
	}
	if code > maxInt32 {
		return maxInt32
	}
	return int32(code)
}

func (m *taskSandboxManager) ForwardEndpoint(ctx context.Context, req executor.ForwardEndpointRequest) (executor.ForwardEndpointResult, error) {
	if m == nil {
		return executor.ForwardEndpointResult{}, executor.ErrSandboxNotFound
	}
	m.mu.Lock()
	sb := m.sandboxes[req.SandboxID]
	if sb == nil || sb.destroyed {
		m.mu.Unlock()
		return executor.ForwardEndpointResult{}, fmt.Errorf("%w: sandbox %q", executor.ErrSandboxNotFound, req.SandboxID)
	}
	hasContainer := strings.TrimSpace(req.ContainerID) != ""
	hasUDS := strings.TrimSpace(req.ScratchUDSSubpath) != ""
	if hasContainer == hasUDS {
		m.mu.Unlock()
		return executor.ForwardEndpointResult{}, fmt.Errorf("%w: exactly one of container_id or scratch_uds_subpath is required", executor.ErrSandboxInvalidArgument)
	}
	if hasContainer {
		ctr := m.containers[req.ContainerID]
		if ctr == nil || ctr.sandboxID != sb.id {
			m.mu.Unlock()
			return executor.ForwardEndpointResult{}, fmt.Errorf("%w: container %q", executor.ErrSandboxNotFound, req.ContainerID)
		}
		hostPort, ok := ctr.forwardedPorts[req.ContainerPort]
		m.mu.Unlock()
		if !ok {
			return executor.ForwardEndpointResult{}, fmt.Errorf("%w: container port %d is not published", executor.ErrSandboxInvalidArgument, req.ContainerPort)
		}
		return executor.ForwardEndpointResult{
			HostEndpoint:      fmt.Sprintf("127.0.0.1:%d", hostPort),
			ContainerEndpoint: fmt.Sprintf("127.0.0.1:%d", req.ContainerPort),
		}, nil
	}
	sandboxRuntime := sb.runtime
	scratchDir := sb.scratchDir
	m.mu.Unlock()
	if req.ContainerPort != 0 {
		return executor.ForwardEndpointResult{}, fmt.Errorf("%w: container_port must be zero for UDS forwarding", executor.ErrSandboxInvalidArgument)
	}
	if sandboxruntime.RequiresTCPPluginTransport(runtime.GOOS, sandboxRuntime) {
		return executor.ForwardEndpointResult{}, fmt.Errorf("%w: runtime %q does not support UDS forwarding", executor.ErrSandboxInvalidArgument, sandboxRuntime)
	}
	hostPath, err := ResolveScratchSubpath(scratchDir, req.ScratchUDSSubpath, false)
	if err != nil {
		return executor.ForwardEndpointResult{}, err
	}
	return executor.ForwardEndpointResult{HostEndpoint: "unix://" + hostPath}, nil
}
