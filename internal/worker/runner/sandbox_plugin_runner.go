package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginrunner "github.com/hashicorp/go-plugin/runner"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sb "github.com/lonegunmanb/sofa/nib/worker/executor"
)

const sandboxPluginCleanupTimeout = 15 * time.Second

type sandboxSidecarPlan struct {
	sandboxReq         sb.SandboxCreateRequest
	containerReq       sb.ContainerCreateRequest
	useTCP             bool
	containerPort      int
	containerPluginDir string
	scratchDir         string
}

// sandboxPluginRunner executes a go-plugin harness through the host-managed SandboxManager
// instead of invoking a local container runtime CLI.
type sandboxPluginRunner struct {
	cmd         *exec.Cmd
	id          string
	stdoutR     *io.PipeReader
	stderrR     *io.PipeReader
	waitDone    chan struct{}
	waitErr     error
	launchCtx   context.Context
	startBudget time.Duration

	manager                           sb.SandboxManager
	containerID, pidFile              string
	useTCP                            bool
	containerPort, hostPort           int
	containerPluginDir, dialSocketDir string

	stdoutW     *io.PipeWriter
	stderrW     *io.PipeWriter
	stderrBuf   *sandboxTailBuffer
	execCtx     context.Context
	execCancel  context.CancelFunc
	sidecar     *sandboxSidecarPlan
	ownedID     string
	scratchDir  string
	socketDir   string
	socketAlias string

	closePipesOnce sync.Once
	cleanupOnce    sync.Once
	cleanupErr     error
	waitOnce       sync.Once
}

var (
	_ pluginrunner.Runner         = (*sandboxPluginRunner)(nil)
	_ pluginrunner.AddrTranslator = (*sandboxPluginRunner)(nil)
)

func (r *sandboxPluginRunner) Start(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if r.launchCtx != nil {
		if err := r.launchCtx.Err(); err != nil {
			return err
		}
	}
	if r.manager == nil {
		return errors.New("sandbox plugin runner: sandbox manager is required")
	}
	r.stdoutR, r.stdoutW = io.Pipe()
	r.stderrR, r.stderrW = io.Pipe()
	r.stderrBuf = newSandboxTailBuffer(8192)
	r.waitDone = make(chan struct{})
	execCtx, execCancel := context.WithCancel(context.Background())
	r.execCtx, r.execCancel = execCtx, execCancel
	if r.sidecar != nil {
		provisionCtx, cancelProvision := sandboxProvisionContext(ctx, r.launchCtx, r.startBudget)
		err := r.startSidecar(provisionCtx)
		cancelProvision()
		if err != nil {
			execCancel()
			r.finishWait()
			return err
		}
	}
	go r.runExec(execCtx, r.execRequest())
	return nil
}

// sandboxProvisionContext bounds synchronous provisioning RPCs without binding the long-lived
// ExecStream to Start's context. The parent launch context is primary so canceling the request
// that started the launch propagates synchronously into an in-flight provisioning RPC; the
// go-plugin Start context and the configured startup budget contribute deadlines and cancellation.
func sandboxProvisionContext(startCtx, launchCtx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	primary := launchCtx
	if primary == nil {
		primary = startCtx
	}
	if primary == nil {
		primary = context.Background()
	}
	deadline, _ := primary.Deadline()
	for _, parent := range []context.Context{startCtx, launchCtx} {
		if parent == nil {
			continue
		}
		if parentDeadline, ok := parent.Deadline(); ok && (deadline.IsZero() || parentDeadline.Before(deadline)) {
			deadline = parentDeadline
		}
	}
	if deadline.IsZero() && budget > 0 {
		deadline = time.Now().Add(budget)
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if deadline.IsZero() {
		ctx, cancel = context.WithCancel(primary)
	} else {
		ctx, cancel = context.WithDeadline(primary, deadline)
	}
	stops := make([]func() bool, 0, 2)
	for _, parent := range []context.Context{startCtx, launchCtx} {
		if parent == nil {
			continue
		}
		if parent.Err() != nil {
			cancel()
			continue
		}
		stops = append(stops, context.AfterFunc(parent, cancel))
	}
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}

func (r *sandboxPluginRunner) runExec(ctx context.Context, req sb.ExecStreamRequest) {
	res, err := r.manager.ExecStream(ctx, req, r.onChunk)
	r.waitErr = sandboxExecWaitError(res, err)
	r.closePipes()
	if r.sidecar != nil {
		_ = r.runCleanupOnce()
	}
	r.finishWait()
}

func (r *sandboxPluginRunner) finishWait() {
	r.waitOnce.Do(func() {
		r.closePipes()
		if r.waitDone != nil {
			close(r.waitDone)
		}
	})
}

func sandboxExecWaitError(res sb.ExecStreamResult, err error) error {
	if err != nil {
		if res.ExitCode != 0 && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("sandbox plugin exec failed: %w (exit code %d)", err, res.ExitCode)
		}
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("sandbox plugin exited with code %d", res.ExitCode)
	}
	return nil
}

func (r *sandboxPluginRunner) execRequest() sb.ExecStreamRequest {
	return sb.ExecStreamRequest{
		ContainerID: r.containerID,
		WorkingDir:  sandboxruntime.DefaultContainerWorkingDir,
		Command:     r.pluginCommand(),
		Env:         buildSandboxHandshakeEnv(r.cmdEnv(), r.useTCP, r.containerPort, r.containerPluginDir),
	}
}

func (r *sandboxPluginRunner) cmdEnv() []string {
	if r.cmd == nil {
		return nil
	}
	return r.cmd.Env
}

func (r *sandboxPluginRunner) pluginCommand() []string {
	if r.cmd == nil {
		return nil
	}
	entry := strings.TrimSpace(r.cmd.Path)
	if entry == "" && len(r.cmd.Args) > 0 {
		entry = r.cmd.Args[0]
	}
	if entry == "" {
		return nil
	}
	script := fmt.Sprintf("echo $$ > '%s'; exec \"$@\"", r.pidFile)
	out := []string{"/bin/sh", "-c", script, "sofa-harness", entry}
	if len(r.cmd.Args) > 1 {
		out = append(out, r.cmd.Args[1:]...)
	}
	return out
}

func buildSandboxHandshakeEnv(cmdEnv []string, useTCP bool, containerPort int, containerPluginDir string) map[string]string {
	out := make(map[string]string)
	for _, entry := range cmdEnv {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if key != "NIB_HARNESS_PLUGIN" && key != "SOFA_HARNESS_PLUGIN" && !strings.HasPrefix(key, "PLUGIN_") {
			continue
		}
		if key == "PLUGIN_UNIX_SOCKET_DIR" || key == "PLUGIN_MIN_PORT" || key == "PLUGIN_MAX_PORT" {
			continue
		}
		out[key] = value
	}
	if useTCP {
		port := strconv.Itoa(containerPort)
		out["PLUGIN_MIN_PORT"] = port
		out["PLUGIN_MAX_PORT"] = port
	} else {
		out["PLUGIN_UNIX_SOCKET_DIR"] = containerPluginDir
	}
	return out
}

func (r *sandboxPluginRunner) onChunk(chunk sb.ExecStreamChunk) error {
	if r.execCtx != nil && r.execCtx.Err() != nil {
		return io.ErrClosedPipe
	}
	if chunk.Stream == "stderr" {
		if r.stderrBuf != nil {
			_, _ = r.stderrBuf.Write(chunk.Data)
		}
		if err := writeSandboxPipe(r.stderrW, chunk.Data); err != nil {
			return sandboxPipeError(r, err)
		}
		return nil
	}
	if err := writeSandboxPipe(r.stdoutW, chunk.Data); err != nil {
		return sandboxPipeError(r, err)
	}
	return nil
}

func writeSandboxPipe(w *io.PipeWriter, data []byte) error {
	if w == nil {
		return io.ErrClosedPipe
	}
	_, err := w.Write(data)
	return err
}

func sandboxPipeError(r *sandboxPluginRunner, err error) error {
	if r.execCtx != nil && r.execCtx.Err() != nil {
		return io.ErrClosedPipe
	}
	return err
}

func (r *sandboxPluginRunner) closePipes() {
	r.closePipesOnce.Do(func() {
		if r.stdoutW != nil {
			_ = r.stdoutW.CloseWithError(io.EOF)
		}
		if r.stderrW != nil {
			_ = r.stderrW.CloseWithError(io.EOF)
		}
	})
}

func (r *sandboxPluginRunner) Diagnose(context.Context) string {
	if r.stderrBuf == nil {
		return ""
	}
	return strings.TrimSpace(r.stderrBuf.String())
}

func (r *sandboxPluginRunner) Stdout() io.ReadCloser { return r.stdoutR }
func (r *sandboxPluginRunner) Stderr() io.ReadCloser { return r.stderrR }

func (r *sandboxPluginRunner) Name() string {
	if r.cmd == nil {
		return ""
	}
	return r.cmd.Path
}

func (r *sandboxPluginRunner) Wait(ctx context.Context) error {
	if r.waitDone == nil {
		return nil
	}
	if ctx == nil {
		<-r.waitDone
		return r.waitErr
	}
	select {
	case <-r.waitDone:
		return r.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *sandboxPluginRunner) Kill(ctx context.Context) error      { return r.stop(ctx) }
func (r *sandboxPluginRunner) ForceStop(ctx context.Context) error { return r.stop(ctx) }

func (r *sandboxPluginRunner) stop(_ context.Context) error {
	if r == nil {
		return nil
	}
	if r.execCancel != nil {
		r.execCancel()
	}
	r.closePipes()
	cleanupErr := r.runCleanupOnce()
	r.waitForDone(3 * time.Second)
	return cleanupErr
}

func (r *sandboxPluginRunner) runCleanupOnce() error {
	r.cleanupOnce.Do(func() { r.cleanupErr = r.cleanup() })
	return r.cleanupErr
}

func (r *sandboxPluginRunner) waitForDone(timeout time.Duration) {
	if r.waitDone == nil {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-r.waitDone:
	case <-timer.C:
	}
}

func (r *sandboxPluginRunner) cleanup() error {
	if r.ownedID != "" {
		return r.cleanupOwnedSidecar()
	}
	var err error
	if r.manager != nil && r.containerID != "" && r.pidFile != "" {
		cleanupCtx, cancel := rpcDetachedCleanupContext(context.Background(), sandboxPluginCleanupTimeout)
		_, err = r.manager.ExecStream(cleanupCtx, sb.ExecStreamRequest{
			ContainerID: r.containerID,
			WorkingDir:  "/",
			Command:     []string{"/bin/sh", "-c", sandboxPluginCleanupScript(r.pidFile)},
		}, nil)
		cancel()
	}
	if r.socketAlias != "" {
		_ = os.Remove(r.socketAlias)
	}
	return err
}

func (r *sandboxPluginRunner) cleanupOwnedSidecar() error {
	cleanupCtx, cancel := rpcDetachedCleanupContext(context.Background(), sandboxPluginCleanupTimeout)
	defer cancel()
	var errs []error
	if r.manager != nil && r.containerID != "" {
		if _, err := r.manager.RemoveContainer(cleanupCtx, r.containerID); err != nil {
			errs = append(errs, err)
		}
	}
	if r.manager != nil && r.ownedID != "" {
		if _, err := r.manager.DestroySandbox(cleanupCtx, r.ownedID); err != nil {
			errs = append(errs, err)
		}
	}
	r.removeSocketDirs()
	return errors.Join(errs...)
}

func (r *sandboxPluginRunner) ID() string { return r.id }

func (r *sandboxPluginRunner) PluginToHost(network, address string) (string, string, error) {
	if r.useTCP {
		return r.tcpPluginToHost(network, address)
	}
	return r.unixPluginToHost(network, address)
}

func (r *sandboxPluginRunner) HostToPlugin(network, address string) (string, string, error) {
	if r.useTCP {
		return r.tcpHostToPlugin(network, address)
	}
	return r.unixHostToPlugin(network, address)
}

func (r *sandboxPluginRunner) tcpPluginToHost(network, address string) (string, string, error) {
	if network != "tcp" || r.hostPort <= 0 {
		return network, address, nil
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(address))
	if err == nil && port == strconv.Itoa(r.containerPort) {
		switch host {
		case "127.0.0.1", "0.0.0.0", "::", "::1", "":
			return "tcp", fmt.Sprintf("127.0.0.1:%d", r.hostPort), nil
		}
	}
	return network, address, nil
}

func (r *sandboxPluginRunner) tcpHostToPlugin(network, address string) (string, string, error) {
	if network != "tcp" || r.hostPort <= 0 {
		return network, address, nil
	}
	if strings.TrimSpace(address) != fmt.Sprintf("127.0.0.1:%d", r.hostPort) {
		return network, address, nil
	}
	return "tcp", fmt.Sprintf("127.0.0.1:%d", r.containerPort), nil
}

func (r *sandboxPluginRunner) unixPluginToHost(network, address string) (string, string, error) {
	if network != "unix" || strings.TrimSpace(r.dialSocketDir) == "" {
		return network, address, nil
	}
	name, ok := sandboxPluginSocketName(address, r.containerPluginDir)
	if !ok {
		return network, address, nil
	}
	return "unix", filepath.Join(r.dialSocketDir, name), nil
}

func (r *sandboxPluginRunner) unixHostToPlugin(network, address string) (string, string, error) {
	if network != "unix" || strings.TrimSpace(r.dialSocketDir) == "" {
		return network, address, nil
	}
	name, ok := sandboxPluginSocketName(address, r.dialSocketDir)
	if !ok {
		return network, address, nil
	}
	return "unix", path.Join(r.containerPluginDir, name), nil
}

func sandboxPluginSocketName(address, dir string) (string, bool) {
	if strings.TrimSpace(dir) == "" {
		return "", false
	}
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(address), `\`, "/"))
	prefix := path.Clean(strings.ReplaceAll(strings.TrimSpace(dir), `\`, "/")) + "/"
	if !strings.HasPrefix(cleaned, prefix) {
		return "", false
	}
	name := strings.TrimPrefix(cleaned, prefix)
	if !validSandboxPluginSocketName(name) {
		return "", false
	}
	return name, true
}

func validSandboxPluginSocketName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/") && !strings.ContainsRune(name, 0)
}

func (r *sandboxPluginRunner) startSidecar(ctx context.Context) error {
	plan := r.sidecar
	r.scratchDir = plan.scratchDir
	if !plan.useTCP {
		socketDir, err := os.MkdirTemp(plan.scratchDir, "sidecar-pl-*")
		if err != nil {
			return fmt.Errorf("create sidecar plugin socket dir: %w", err)
		}
		r.socketDir = socketDir
		subpath, err := scratchRelativeMountSubpath(plan.scratchDir, socketDir)
		if err != nil {
			r.removeSocketDirs()
			return err
		}
		plan.containerReq.Mounts = append(plan.containerReq.Mounts, sb.ContainerMount{
			HostSubpath:   subpath,
			ContainerPath: plan.containerPluginDir,
			ReadOnly:      false,
		})
	}
	sandbox, err := r.manager.CreateSandbox(ctx, plan.sandboxReq)
	if err != nil {
		r.removeSocketDirs()
		return err
	}
	containerReq := plan.containerReq
	containerReq.SandboxID = sandbox.SandboxID
	container, err := r.manager.CreateContainer(ctx, containerReq)
	if err != nil {
		r.rollbackSidecar("", sandbox.SandboxID)
		r.removeSocketDirs()
		return err
	}
	startRes, err := r.manager.StartContainer(ctx, container.ContainerID)
	if err != nil {
		r.rollbackSidecar(container.ContainerID, sandbox.SandboxID)
		r.removeSocketDirs()
		return err
	}
	if err := r.finalizeSidecarStart(startRes, container, sandbox); err != nil {
		r.rollbackSidecar(container.ContainerID, sandbox.SandboxID)
		r.removeSocketDirs()
		return err
	}
	return nil
}

func (r *sandboxPluginRunner) finalizeSidecarStart(
	startRes sb.ContainerStartResult,
	container sb.ContainerHandle,
	sandbox sb.SandboxHandle,
) error {
	plan := r.sidecar
	if plan.useTCP {
		hostPort := startRes.ForwardedPorts[uint32(sandboxruntime.ContainerPluginPort)]
		if hostPort == 0 {
			return fmt.Errorf("sidecar container %s did not publish forwarded port %d", container.ContainerID, plan.containerPort)
		}
		r.hostPort = int(hostPort)
	} else if r.socketDir != "" {
		dial, alias, err := sandboxDialSocketDir(r.socketDir)
		if err != nil {
			return err
		}
		r.dialSocketDir, r.socketAlias = dial, alias
	}
	r.ownedID = sandbox.SandboxID
	r.containerID = container.ContainerID
	r.id = container.ContainerName
	return nil
}

func (r *sandboxPluginRunner) rollbackSidecar(containerID, sandboxID string) {
	cleanupCtx, cancel := rpcDetachedCleanupContext(context.Background(), sandboxPluginCleanupTimeout)
	defer cancel()
	if containerID != "" {
		_, _ = r.manager.RemoveContainer(cleanupCtx, containerID)
	}
	if sandboxID != "" {
		_, _ = r.manager.DestroySandbox(cleanupCtx, sandboxID)
	}
}

func (r *sandboxPluginRunner) removeSocketDirs() {
	if r.socketAlias != "" {
		_ = os.Remove(r.socketAlias)
		r.socketAlias = ""
	}
	if r.socketDir != "" {
		_ = os.RemoveAll(r.socketDir)
		r.socketDir = ""
	}
}

func sandboxDialSocketDir(socketDir string) (string, string, error) {
	if socketDir == "" || len(socketDir) <= 64 {
		return socketDir, "", nil
	}
	alias, err := shortNodePluginSocketDir(socketDir)
	if err != nil {
		return "", "", err
	}
	return alias, alias, nil
}

func sandboxPluginCleanupScript(pidFile string) string {
	return fmt.Sprintf(`p=$(cat '%[1]s' 2>/dev/null); rm -f '%[1]s'
[ -n "$p" ] || exit 0
targets="$p"
changed=1
while [ "$changed" = 1 ]; do
  changed=0
  for stat in /proc/[0-9]*/stat; do
    [ -r "$stat" ] || continue
    line=$(cat "$stat" 2>/dev/null) || continue
    cpid=${stat#/proc/}; cpid=${cpid%%/stat}
    rest=${line#*) }
    set -- $rest
    ppid=${2:-}
    case " $targets " in *" $ppid "*) case " $targets " in *" $cpid "*) ;; *) targets="$targets $cpid"; changed=1;; esac;; esac
  done
done
for t in $targets; do kill -9 "$t" 2>/dev/null || true; done
i=0
while [ -d "/proc/$p" ] && [ $i -lt 50 ]; do sleep 0.02; i=$((i+1)); done`, pidFile)
}

func newSandboxPluginPIDFile() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("/tmp/sofa-plugin-%d.pid", time.Now().UnixNano())
	}
	return "/tmp/sofa-plugin-" + hex.EncodeToString(raw[:]) + ".pid"
}

type sandboxTailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newSandboxTailBuffer(maxBytes int) *sandboxTailBuffer {
	return &sandboxTailBuffer{max: maxBytes}
}

func (b *sandboxTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	if len(b.buf)+len(p) > b.max {
		excess := len(b.buf) + len(p) - b.max
		b.buf = append(b.buf[:0], b.buf[excess:]...)
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *sandboxTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
