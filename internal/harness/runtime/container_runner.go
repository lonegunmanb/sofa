package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin/runner"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
)

const containerPluginUnixDir = "/.sofa/plugin"

// ContainerRunner implements hashicorp/go-plugin's runner.Runner and runner.AddrTranslator
// to execute an external AgentHarness plugin as the primary PID inside a Podman/OCI container.
type ContainerRunner struct {
	runtimeBin    string
	containerName string
	hostOS        string
	hostTmpDir    string
	runArgs       []string
	// execArgs is the `<runtime> exec -i ...` argv used instead of runArgs when the backend cannot
	// keep a foreground run's stdio (gVisor). detachedBeforeExec marks that two-phase mode.
	execArgs           []string
	detachedBeforeExec bool
	useTCP             bool
	supportsRmTimeout  bool
	logger             hclog.Logger

	cmd        *exec.Cmd
	stdout     io.ReadCloser
	stderrPipe io.ReadCloser
	stderrBuf  *tailBuffer
	stderrCopy io.ReadCloser

	waitOnce sync.Once
	waitErr  error
	waitDone chan struct{}
}

var _ runner.Runner = (*ContainerRunner)(nil)
var _ runner.AddrTranslator = (*ContainerRunner)(nil)

// NewContainerRunnerFunc returns a plugin.ClientConfig.RunnerFunc that executes the plugin
// inside a sandbox container configured by baseLayout.
func NewContainerRunnerFunc(baseLayout sandboxruntime.SessionMountLayout, runtimeBin string) func(l hclog.Logger, cmd *exec.Cmd, tmpDir string) (runner.Runner, error) {
	return func(l hclog.Logger, cmd *exec.Cmd, tmpDir string) (runner.Runner, error) {
		return newContainerRunner(l, cmd, tmpDir, baseLayout, runtimeBin)
	}
}

func newContainerRunner(
	logger hclog.Logger,
	cmd *exec.Cmd,
	tmpDir string,
	baseLayout sandboxruntime.SessionMountLayout,
	runtimeBin string,
) (*ContainerRunner, error) {
	hostOS := strings.TrimSpace(baseLayout.HostOS)
	if hostOS == "" {
		hostOS = goruntime.GOOS
	}

	// A caller that forwards sandbox.runtime verbatim must not turn the virtual runtime name
	// ("katacontainer"/"gvisor") into a container CLI binary.
	override := strings.TrimSpace(runtimeBin)
	if strings.EqualFold(override, strings.TrimSpace(baseLayout.Sandbox.Runtime)) {
		override = ""
	}
	backend, err := sandboxruntime.ResolveContainerBackend(baseLayout.Sandbox.Runtime, override)
	if err != nil {
		return nil, err
	}
	// An isolated kernel cannot forward a host AF_UNIX connect() across its own kernel boundary,
	// so the plugin channel switches to the published loopback port even on Linux.
	useTCP := sandboxruntime.RequiresTCPPluginTransport(hostOS, baseLayout.Sandbox.Runtime)

	layout := baseLayout
	layout.HostOS = hostOS
	layout.ForAgentSession = true
	layout.Detached = false
	if strings.TrimSpace(layout.ContainerName) == "" {
		layout.ContainerName = "sofa-harness-" + uuid.NewString()[:12]
	}

	var srcEnv []string
	if cmd != nil {
		srcEnv = cmd.Env
	}
	handshakeEnv := buildContainerHandshakeEnv(srcEnv, useTCP, sandboxruntime.ContainerPluginPort)
	layout.HandshakeEnv = handshakeEnv

	if !useTCP {
		layout.PluginSocketDir = tmpDir
		layout.PublishPluginPort = false
	} else {
		layout.PluginSocketDir = ""
		layout.PublishPluginPort = true
	}

	detachedBeforeExec := backend.RequiresDetachedExec
	var runArgs, execArgs []string
	if detachedBeforeExec {
		// gVisor loses the plugin handshake line when the runtime client owns the foreground
		// stdio, so a detached keeper owns the container and the plugin runs through `exec -i`.
		bgLayout := layout
		bgLayout.Detached = true
		bgLayout.SharedNodeContainer = true
		bgLayout.HandshakeEnv = nil
		bgLayout.Entrypoint = "/bin/sh"
		bgLayout.Args = []string{"-c", sandboxruntime.NodeContainerBlockingScript}
		runArgs, err = sandboxruntime.BuildRunArgs(bgLayout)
		if err != nil {
			return nil, err
		}
		execArgs, err = buildDetachedExecArgs(layout, handshakeEnv)
		if err != nil {
			return nil, err
		}
	} else {
		runArgs, err = sandboxruntime.BuildRunArgs(layout)
		if err != nil {
			return nil, err
		}
	}

	return &ContainerRunner{
		runtimeBin:         backend.CLIBin,
		containerName:      layout.ContainerName,
		hostOS:             hostOS,
		hostTmpDir:         tmpDir,
		runArgs:            runArgs,
		execArgs:           execArgs,
		detachedBeforeExec: detachedBeforeExec,
		useTCP:             useTCP,
		supportsRmTimeout:  backend.SupportsRmTimeout,
		logger:             logger,
		waitDone:           make(chan struct{}),
	}, nil
}

// buildDetachedExecArgs renders the `<runtime> exec -i` argv for a detached keeper container. The
// go-plugin handshake variables and the layout Env entries are sorted so the argv is deterministic.
func buildDetachedExecArgs(layout sandboxruntime.SessionMountLayout, handshakeEnv []string) ([]string, error) {
	workDir, err := sandboxruntime.ResolveContainerWorkDir(layout.WorkingDir)
	if err != nil {
		return nil, err
	}
	envEntries := make([]string, 0, len(handshakeEnv)+len(layout.Env))
	envEntries = append(envEntries, handshakeEnv...)
	envEntries = append(envEntries, layout.Env...)
	sort.Strings(envEntries)
	args := []string{"exec", "-i", "-w", workDir}
	for _, entry := range envEntries {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		args = append(args, "-e", entry)
	}
	args = append(args, layout.ContainerName, layout.Entrypoint)
	return append(args, layout.Args...), nil
}

// buildContainerHandshakeEnv rewrites the go-plugin handshake variables for the container: unix
// socket mode pins the mounted plugin directory, TCP mode strips the socket variables and pins the
// published container port. useTCP is true for non-Linux hosts and isolated kernels; containerPort
// is the loopback listener of the role (19500 for work/qc, 19501/19502 for duo_review experts).
func buildContainerHandshakeEnv(cmdEnv []string, useTCP bool, containerPort int) []string {
	var out []string
	for _, entry := range cmdEnv {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if key != "SOFA_HARNESS_PLUGIN" && !strings.HasPrefix(key, "PLUGIN_") {
			continue
		}
		if !useTCP {
			if key == "PLUGIN_UNIX_SOCKET_DIR" {
				out = append(out, "PLUGIN_UNIX_SOCKET_DIR="+containerPluginUnixDir)
				continue
			}
			out = append(out, entry)
			continue
		}
		// TCP mode strips Unix socket env and pins the container TCP port.
		if key == "PLUGIN_UNIX_SOCKET_DIR" || key == "PLUGIN_MIN_PORT" || key == "PLUGIN_MAX_PORT" {
			continue
		}
		out = append(out, entry)
	}

	if useTCP {
		portStr := strconv.Itoa(containerPort)
		out = append(out,
			"PLUGIN_MIN_PORT="+portStr,
			"PLUGIN_MAX_PORT="+portStr,
		)
	}
	return out
}

// Start launches the container CLI foreground process with stdout and stderr pipes attached.
func (r *ContainerRunner) Start(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	if r.detachedBeforeExec {
		// The keeper owns the container, so it must be reported as started before the plugin is
		// exec'd into it; any later failure destroys it again.
		bgCtx := context.Background()
		if ctx != nil {
			bgCtx = ctx
		}
		bgCtx, cancel := context.WithTimeout(bgCtx, 30*time.Second)
		out, bgErr := exec.CommandContext(bgCtx, r.runtimeBin, r.runArgs...).CombinedOutput()
		cancel()
		if bgErr != nil {
			return fmt.Errorf("start harness keeper container %q: %w (%s)", r.containerName, bgErr, strings.TrimSpace(string(out)))
		}
	}

	// Do NOT use exec.CommandContext(ctx, ...) because go-plugin cancels startCtx immediately
	// after Start returns; container shutdown is managed explicitly by Kill.
	startArgs := r.runArgs
	if r.detachedBeforeExec {
		startArgs = r.execArgs
	}
	cmd := exec.Command(r.runtimeBin, startArgs...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		r.removeDetachedKeeper()
		return fmt.Errorf("attach container stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		r.removeDetachedKeeper()
		return fmt.Errorf("attach container stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		r.removeDetachedKeeper()
		return fmt.Errorf("start harness container %q: %w", r.containerName, err)
	}

	r.cmd = cmd
	r.stdout = stdout
	r.stderrPipe = stderr
	r.stderrBuf = newTailBuffer(8192)
	r.stderrCopy = &teeReadCloser{
		r: io.TeeReader(stderr, r.stderrBuf),
		c: stderr,
	}
	return nil
}

// Wait waits for the container CLI process to exit.
func (r *ContainerRunner) Wait(ctx context.Context) error {
	if r.cmd == nil {
		return nil
	}
	go r.doWait()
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

func (r *ContainerRunner) doWait() {
	r.waitOnce.Do(func() {
		defer close(r.waitDone)
		r.waitErr = r.cmd.Wait()
		r.removeDetachedKeeper()
	})
}

// removeDetachedKeeper destroys the detached keeper container of a gVisor session. A foreground
// run removes itself through `--rm`, so the call is a no-op for every other backend.
func (r *ContainerRunner) removeDetachedKeeper() {
	if !r.detachedBeforeExec {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, r.runtimeBin, "rm", "-f", r.containerName).Run()
}

// Args returns the full argv (runtime binary first) of the container CLI invocation that launches
// the harness: the `run` argv for a foreground backend and the keeper `run` argv for a detached
// one. It never mutates the launcher.
func (r *ContainerRunner) Args() []string {
	out := make([]string, 0, len(r.runArgs)+1)
	out = append(out, r.runtimeBin)
	return append(out, r.runArgs...)
}

// Kill forcefully stops and removes the running container so zero orphan containers remain.
func (r *ContainerRunner) Kill(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rmCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	// `-t 2` is a Podman-only rm flag: docker and nerdctl (Kata, gVisor) reject it.
	rmArgs := []string{"rm", "-f", r.containerName}
	if r.supportsRmTimeout {
		rmArgs = []string{"rm", "-f", "-t", "2", r.containerName}
	}
	out, rmErr := exec.CommandContext(rmCtx, r.runtimeBin, rmArgs...).CombinedOutput()
	if r.cmd != nil && r.cmd.Process != nil {
		select {
		case <-r.waitDone:
		case <-time.After(3 * time.Second):
			_ = r.cmd.Process.Kill()
		}
		r.doWait()
	}

	if rmErr != nil {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "no such container") || strings.Contains(msg, "not found") {
			return nil
		}
		return fmt.Errorf("remove harness container %q: %w (%s)", r.containerName, rmErr, strings.TrimSpace(string(out)))
	}
	return nil
}

// ID returns the unique container name, usable directly by PodmanEngine.Exec.
func (r *ContainerRunner) ID() string {
	return r.containerName
}

// Name returns a human-readable plugin container identifier.
func (r *ContainerRunner) Name() string {
	return r.containerName
}

// Stdout exposes the container stdout stream for go-plugin's handshake line.
func (r *ContainerRunner) Stdout() io.ReadCloser {
	return r.stdout
}

// Stderr exposes the container stderr stream for go-plugin log forwarding.
func (r *ContainerRunner) Stderr() io.ReadCloser {
	return r.stderrCopy
}

// Diagnose returns recent container stderr output to aid startup failure debugging.
func (r *ContainerRunner) Diagnose(_ context.Context) string {
	if r.stderrBuf == nil {
		return ""
	}
	return strings.TrimSpace(r.stderrBuf.String())
}

// PluginToHost translates a container-side plugin listener address to a host-reachable address.
func (r *ContainerRunner) PluginToHost(pluginNet, pluginAddr string) (string, string, error) {
	if !r.useTCP {
		if pluginNet != "unix" {
			return "", "", fmt.Errorf("expected unix network on linux host, got %q (%q)", pluginNet, pluginAddr)
		}
		cleaned := path.Clean(pluginAddr)
		prefix := containerPluginUnixDir + "/"
		if !strings.HasPrefix(cleaned, prefix) {
			return "", "", fmt.Errorf("plugin unix socket %q must live under %s", pluginAddr, containerPluginUnixDir)
		}
		rel := strings.TrimPrefix(cleaned, prefix)
		if rel == "" || strings.Contains(rel, "/") || rel == "." || rel == ".." {
			return "", "", fmt.Errorf("invalid plugin unix socket relative name %q", rel)
		}
		return "unix", filepath.Join(r.hostTmpDir, rel), nil
	}

	if pluginNet != "tcp" {
		return "", "", fmt.Errorf("expected tcp network on %s host, got %q (%q)", r.hostOS, pluginNet, pluginAddr)
	}

	portArg := strconv.Itoa(sandboxruntime.ContainerPluginPort)
	var lastErr error
	for attempt := 0; attempt < 10; attempt++ {
		// .Output() keeps stdout free of the runtime's own stderr: a WSL2 `wsl.exe` proxy warning
		// mixed into the mapping would become a bogus host port.
		out, err := exec.Command(r.runtimeBin, "port", r.containerName, portArg).Output()
		if err == nil {
			addr, _, normErr := sandboxruntime.NormalizePublishedLoopbackAddr(string(out))
			if normErr == nil {
				return "tcp", addr, nil
			}
			lastErr = normErr
		} else {
			lastErr = fmt.Errorf("%w (%s)", err, exitErrorStderr(err))
		}
		time.Sleep(50 * time.Millisecond)
	}
	return "", "", fmt.Errorf("resolve published port %s for container %q: %w", portArg, r.containerName, lastErr)
}

// exitErrorStderr returns the stderr a failed runtime invocation captured on its own stream, so
// the diagnostic reaches the error message without polluting the parsed stdout.
func exitErrorStderr(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return strings.TrimSpace(string(exitErr.Stderr))
	}
	return ""
}

// HostToPlugin passes host addresses through unchanged (no host-side reverse dial is used).
func (r *ContainerRunner) HostToPlugin(hostNet, hostAddr string) (string, string, error) {
	return hostNet, hostAddr, nil
}

type teeReadCloser struct {
	r io.Reader
	c io.Closer
}

func (t *teeReadCloser) Read(p []byte) (int, error) { return t.r.Read(p) }
func (t *teeReadCloser) Close() error               { return t.c.Close() }

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func newTailBuffer(maxBytes int) *tailBuffer {
	return &tailBuffer{max: maxBytes}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.max {
		b.buf.Reset()
		b.buf.Write(p[len(p)-b.max:])
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.max {
		excess := b.buf.Len() + len(p) - b.max
		data := b.buf.Bytes()
		b.buf.Reset()
		b.buf.Write(data[excess:])
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
