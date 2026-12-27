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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin/runner"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// ContainerRunner implements hashicorp/go-plugin's runner.Runner and runner.AddrTranslator
// to execute an external AgentHarness plugin as the primary PID inside a Podman/OCI container.
type ContainerRunner struct {
	runtimeBin         string
	containerName      string
	hostOS             string
	hostTmpDir         string
	containerPluginDir string
	runArgs            []string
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
	// ("katacontainer") into a container CLI binary.
	override := strings.TrimSpace(runtimeBin)
	if strings.EqualFold(override, strings.TrimSpace(baseLayout.Sandbox.Runtime)) {
		override = ""
	}
	backend, err := sandboxruntime.ResolveSandboxBackend(baseLayout.Sandbox, override)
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
	containerPluginDir := sandboxruntime.ContainerPluginDirForRoot(baseLayout.ContainerRoot)
	handshakeEnv := buildContainerHandshakeEnv(srcEnv, useTCP, sandboxruntime.ContainerPluginPort, containerPluginDir)
	layout.HandshakeEnv = handshakeEnv

	if !useTCP {
		layout.PluginSocketDir = tmpDir
		layout.PublishPluginPort = false
	} else {
		layout.PluginSocketDir = ""
		layout.PublishPluginPort = true
	}

	runArgs, err := sandboxruntime.BuildRunArgs(layout)
	if err != nil {
		return nil, err
	}

	return &ContainerRunner{
		runtimeBin:         backend.CLIBin,
		containerName:      layout.ContainerName,
		hostOS:             hostOS,
		hostTmpDir:         tmpDir,
		containerPluginDir: containerPluginDir,
		runArgs:            runArgs,
		useTCP:             useTCP,
		supportsRmTimeout:  backend.SupportsRmTimeout,
		logger:             logger,
		waitDone:           make(chan struct{}),
	}, nil
}

// buildContainerHandshakeEnv rewrites the go-plugin handshake variables for the container: unix
// socket mode pins the mounted plugin directory, TCP mode strips the socket variables and pins the
// published container port. useTCP is true for non-Linux hosts and isolated kernels; containerPort
// is the loopback listener of the role (19500 for work/qc, 19501/19502 for duo_review experts).
func buildContainerHandshakeEnv(cmdEnv []string, useTCP bool, containerPort int, containerPluginUnixDir string) []string {
	if containerPluginUnixDir == "" {
		containerPluginUnixDir = sandboxruntime.DefaultContainerRoot + "/plugin"
	}
	var out []string
	for _, entry := range cmdEnv {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if key != "SOFA_HARNESS_PLUGIN" && key != "NIB_HARNESS_PLUGIN" && !strings.HasPrefix(key, "PLUGIN_") {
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

	// go-plugin cancels startCtx immediately after Start returns; container shutdown is managed
	// explicitly by Kill, so bind a background context for noctx and keep process lifetime here.
	cmd := exec.CommandContext(context.Background(), r.runtimeBin, r.runArgs...) //nolint:gosec // G204: runtimeBin is the operator-configured sandbox runtime CLI
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("attach container stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		return fmt.Errorf("attach container stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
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
	})
}

// Args returns the full argv (runtime binary first) of the container CLI invocation that launches
// the harness. It never mutates the launcher.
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

	// `-t 2` is a Podman-only rm flag: docker and nerdctl (Kata) reject it.
	rmArgs := []string{"rm", "-f", r.containerName}
	if r.supportsRmTimeout {
		rmArgs = []string{"rm", "-f", "-t", "2", r.containerName}
	}
	out, rmErr := exec.CommandContext(rmCtx, r.runtimeBin, rmArgs...).CombinedOutput() //nolint:gosec // G204: runtimeBin is the operator-configured sandbox runtime CLI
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

// ForceStop immediately stops the harness container so the agent process tree dies without
// waiting for log draining or container removal. Kill handles rm -f asynchronously afterwards.
func (r *ContainerRunner) ForceStop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if r.runtimeBin != "" && r.containerName != "" {
		_ = exec.CommandContext(ctx, r.runtimeBin, "kill", r.containerName).Run() //nolint:gosec // G204: runtimeBin is the operator-configured sandbox runtime CLI
	}
	if r.cmd != nil && r.cmd.Process != nil {
		_ = r.cmd.Process.Kill()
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
		prefix := r.containerPluginDir + "/"
		if !strings.HasPrefix(cleaned, prefix) {
			return "", "", fmt.Errorf("plugin unix socket %q must live under %s", pluginAddr, r.containerPluginDir)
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
		out, err := exec.CommandContext(context.Background(), r.runtimeBin, "port", r.containerName, portArg).Output() //nolint:gosec // G204: runtimeBin is the operator-configured sandbox runtime CLI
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
