package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	"github.com/hashicorp/go-plugin/runner"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// ExecRunnerSpec describes how to launch a harness plugin inside an already running container.
// Unlike ContainerRunner no container is created: the role entrypoint is started with
// `<runtime> exec -i` inside the shared node container of the current epoch.
type ExecRunnerSpec struct {
	// RuntimeBin is the container runtime binary (podman/docker/nerdctl).
	RuntimeBin string
	// HostOS selects unix-socket (linux) or TCP (darwin/windows) address translation.
	HostOS string
	// ContainerName is the shared node container to exec into; it is never removed here.
	ContainerName string
	// Entrypoint is the in-container harness executable, e.g.
	// /.sofa/harness/work/sofa-harness-copilot.
	Entrypoint string
	// WorkingDir is the optional in-container working directory (`exec -w`).
	WorkingDir string
	// PluginSocketDir is the host directory bind-mounted at /.sofa/plugin on Linux.
	PluginSocketDir string
	// ContainerPluginDir is the in-container directory holding the per-round plugin unix
	// socket on Linux. It defaults to sandboxruntime.ContainerPluginDir when empty; the
	// dual-root node container overrides it with /.sofa/rw/plugin.
	ContainerPluginDir string
	// HostPluginPort is the discovered host port published for ContainerPluginPort.
	HostPluginPort int
	// ContainerPluginPort is the loopback listener port inside the container. A zero value falls
	// back to sandboxruntime.ContainerPluginPort (19500); the expert roles of duo_review
	// arbitration use ContainerExpert1PluginPort (19501) and ContainerExpert2PluginPort (19502) so
	// three harnesses can run concurrently without colliding.
	ContainerPluginPort int
	// UseTCPPlugin forces the loopback TCP plugin transport on a Linux host. It is set for
	// isolated-kernel runtimes (Kata MicroVM, gVisor Sentry), which cannot forward a host
	// AF_UNIX connect() across the kernel boundary.
	UseTCPPlugin bool
}

// tcpMode reports whether the plugin handshake must use 127.0.0.1:<HostPluginPort> TCP instead of
// a bind-mounted unix socket: every non-Linux host, plus an isolated kernel even on Linux.
func (s ExecRunnerSpec) tcpMode() bool {
	return s.UseTCPPlugin || s.HostOS != "linux"
}

// ExecContainerRunner implements hashicorp/go-plugin's runner.Runner and runner.AddrTranslator to
// execute an AgentHarness plugin inside an already running container through `exec`.
type ExecContainerRunner struct {
	runtimeBin         string
	containerName      string
	useTCP             bool
	hostSocketDir      string
	containerPluginDir string
	hostPort           int
	containerPort      int
	entrypoint         string
	args               []string
	pidFile            string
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

var _ runner.Runner = (*ExecContainerRunner)(nil)
var _ runner.AddrTranslator = (*ExecContainerRunner)(nil)

// NewExecContainerRunnerFunc returns a plugin.ClientConfig.RunnerFunc that starts the role
// entrypoint inside an existing container. The go-plugin handshake environment captured from cmd
// is rewritten exactly like the per-session container runner.
func NewExecContainerRunnerFunc(spec ExecRunnerSpec) func(l hclog.Logger, cmd *exec.Cmd, tmpDir string) (runner.Runner, error) {
	return func(l hclog.Logger, cmd *exec.Cmd, _ string) (runner.Runner, error) {
		return newExecContainerRunner(l, cmd, spec)
	}
}

func (s ExecRunnerSpec) normalize() (ExecRunnerSpec, error) {
	out := s
	out.RuntimeBin = strings.TrimSpace(s.RuntimeBin)
	if out.RuntimeBin == "" {
		return ExecRunnerSpec{}, errors.New("container runtime binary is required for exec launch")
	}
	out.ContainerName = strings.TrimSpace(s.ContainerName)
	if out.ContainerName == "" {
		return ExecRunnerSpec{}, errors.New("container name is required for exec launch")
	}
	out.Entrypoint = strings.TrimSpace(s.Entrypoint)
	if out.Entrypoint == "" {
		return ExecRunnerSpec{}, errors.New("harness entrypoint is required for exec launch")
	}
	if out.ContainerPluginPort == 0 {
		out.ContainerPluginPort = sandboxruntime.ContainerPluginPort
	}
	if out.ContainerPluginPort < 0 || out.ContainerPluginPort > 65535 {
		return ExecRunnerSpec{}, fmt.Errorf("container plugin port %d must be a valid TCP port", s.ContainerPluginPort)
	}
	out.HostOS = strings.TrimSpace(s.HostOS)
	if out.HostOS == "" {
		out.HostOS = goruntime.GOOS
	}
	out.PluginSocketDir = strings.TrimSpace(s.PluginSocketDir)
	if !out.tcpMode() && out.PluginSocketDir == "" {
		return ExecRunnerSpec{}, errors.New("plugin socket directory is required for exec launch on linux hosts")
	}
	out.ContainerPluginDir = strings.TrimSpace(s.ContainerPluginDir)
	if out.ContainerPluginDir == "" {
		out.ContainerPluginDir = sandboxruntime.ContainerPluginDir
	}
	out.ContainerPluginDir = path.Clean(strings.ReplaceAll(out.ContainerPluginDir, `\`, "/"))
	if out.tcpMode() && out.HostPluginPort <= 0 {
		return ExecRunnerSpec{}, fmt.Errorf("published plugin port is required for exec launch on %s hosts", out.HostOS)
	}
	return out, nil
}

// newExecContainerRunner builds the exec launcher, rewriting the handshake environment so the
// plugin listens on the shared socket directory (Linux) or the fixed TCP port (other hosts).
func newExecContainerRunner(logger hclog.Logger, cmd *exec.Cmd, spec ExecRunnerSpec) (*ExecContainerRunner, error) {
	norm, err := spec.normalize()
	if err != nil {
		return nil, err
	}

	var srcEnv []string
	if cmd != nil {
		srcEnv = cmd.Env
	}
	handshakeEnv := buildContainerHandshakeEnv(srcEnv, norm.tcpMode(), norm.ContainerPluginPort, norm.ContainerPluginDir)
	if !norm.tcpMode() {
		handshakeEnv = setHandshakeEnv(handshakeEnv, "PLUGIN_UNIX_SOCKET_DIR", norm.ContainerPluginDir)
	}

	args, err := execContainerArgs(norm, handshakeEnv)
	if err != nil {
		return nil, err
	}

	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	return &ExecContainerRunner{
		runtimeBin:         norm.RuntimeBin,
		containerName:      norm.ContainerName,
		useTCP:             norm.tcpMode(),
		hostSocketDir:      norm.PluginSocketDir,
		containerPluginDir: norm.ContainerPluginDir,
		hostPort:           norm.HostPluginPort,
		containerPort:      norm.ContainerPluginPort,
		entrypoint:         norm.Entrypoint,
		args:               args,
		pidFile:            newPluginPIDFile(),
		logger:             logger,
		waitDone:           make(chan struct{}),
	}, nil
}

// execContainerArgs renders `<runtime> exec -i [-w <dir>] [-e K=V ...] <container> <entrypoint>`.
// The handshake environment is sorted so the argv is deterministic.
func execContainerArgs(spec ExecRunnerSpec, handshakeEnv []string) ([]string, error) {
	if spec.ContainerName == "" || spec.Entrypoint == "" {
		return nil, errors.New("container name and entrypoint are required for exec launch")
	}
	args := []string{"exec", "-i"}
	if workDir := strings.TrimSpace(spec.WorkingDir); workDir != "" {
		args = append(args, "-w", workDir)
	}
	sorted := append([]string(nil), handshakeEnv...)
	sort.Strings(sorted)
	for _, entry := range sorted {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		args = append(args, "-e", entry)
	}
	args = append(args, spec.ContainerName, spec.Entrypoint)
	return args, nil
}

// setHandshakeEnv replaces every existing key=value entry and appends the value when the key is
// absent. The exec launcher uses it to pin PLUGIN_UNIX_SOCKET_DIR to the dual-root plugin directory
// after buildContainerHandshakeEnv has rewritten go-plugin's host-side socket directory.
func setHandshakeEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				out = append(out, prefix+value)
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

// Args returns the full argv (runtime binary first) used to launch the plugin, including the
// go-plugin handshake environment rendered as `-e` flags. It never mutates the launcher.
func (r *ExecContainerRunner) Args() []string {
	out := make([]string, 0, len(r.args)+1)
	out = append(out, r.runtimeBin)
	return append(out, r.args...)
}

// Start launches `<runtime> exec ...` as a local child process with stdout and stderr pipes.
func (r *ExecContainerRunner) Start(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	// Bind a context for noctx lint; go-plugin cancels startCtx right after Start returns, so a
	// background context is used deliberately and shutdown stays managed by Kill.
	cmd := exec.CommandContext(context.Background(), r.runtimeBin, r.startArgs()...) //nolint:gosec // G204: runtimeBin is the operator-configured sandbox runtime CLI
	configureProcessGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("attach exec stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		return fmt.Errorf("attach exec stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		return fmt.Errorf("start harness plugin in container %q: %w", r.containerName, err)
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

// startArgs wraps the role entrypoint so the launched plugin records its exact in-container PID
// before exec'ing, giving this generation a targeted stop handle independent of the go-plugin
// controller RPC. Args() keeps the logical argv unchanged for callers and tests.
func (r *ExecContainerRunner) startArgs() []string {
	if len(r.args) < 2 || r.pidFile == "" {
		return r.args
	}
	prefix := r.args[:len(r.args)-2]
	containerName := r.args[len(r.args)-2]
	entrypoint := r.args[len(r.args)-1]
	script := fmt.Sprintf("echo $$ > '%s'; exec \"$1\"", r.pidFile)
	out := make([]string, 0, len(prefix)+6)
	out = append(out, prefix...)
	out = append(out, containerName, "/bin/sh", "-c", script, "sofa-harness", entrypoint)
	return out
}

func newPluginPIDFile() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("/tmp/sofa-plugin-%d.pid", time.Now().UnixNano())
	}
	return "/tmp/sofa-plugin-" + hex.EncodeToString(raw[:]) + ".pid"
}

// ForceStop terminates the exact in-container harness process tree launched by this runner
// (wrapper, agent CLI, and tool descendants) plus the local exec client process group. It works
// independently of a blocked go-plugin controller Shutdown and never stops the shared epoch
// container or any sibling role process.
func (r *ExecContainerRunner) ForceStop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var stopErr error
	if r.pidFile != "" && r.containerName != "" && r.runtimeBin != "" {
		script := fmt.Sprintf(`p=$(cat '%[1]s' 2>/dev/null); rm -f '%[1]s'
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
while [ -d "/proc/$p" ] && [ $i -lt 50 ]; do sleep 0.02; i=$((i+1)); done`, r.pidFile)
		cmd := exec.CommandContext(ctx, r.runtimeBin, "exec", r.containerName, "/bin/sh", "-c", script) //nolint:gosec // G204: runtimeBin is the operator-configured sandbox runtime CLI
		if err := cmd.Run(); err != nil {
			stopErr = fmt.Errorf("force-stop harness plugin tree in container %q: %w", r.containerName, err)
		}
	}
	if r.cmd != nil && r.cmd.Process != nil {
		killProcessTree(r.cmd.Process.Pid)
	}
	return stopErr
}

// Wait waits for the local exec process to exit.
func (r *ExecContainerRunner) Wait(ctx context.Context) error {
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

func (r *ExecContainerRunner) doWait() {
	r.waitOnce.Do(func() {
		defer close(r.waitDone)
		r.waitErr = r.cmd.Wait()
	})
}

// Kill terminates only the local exec client. The shared node container is owned by the worker
// runner and is never removed here.
func (r *ExecContainerRunner) Kill(_ context.Context) error {
	if r.cmd == nil || r.cmd.Process == nil {
		return nil
	}
	select {
	case <-r.waitDone:
	case <-time.After(3 * time.Second):
	}
	killProcessTree(r.cmd.Process.Pid)
	r.doWait()
	return nil
}

// ID returns the shared container name, usable directly by sandbox Engine.Exec.
func (r *ExecContainerRunner) ID() string {
	return r.containerName
}

// Name returns a human-readable identifier of the exec-launched harness process.
func (r *ExecContainerRunner) Name() string {
	return "exec-container"
}

// Stdout exposes the exec stdout stream for go-plugin's handshake line.
func (r *ExecContainerRunner) Stdout() io.ReadCloser {
	return r.stdout
}

// Stderr exposes the exec stderr stream for go-plugin log forwarding.
func (r *ExecContainerRunner) Stderr() io.ReadCloser {
	return r.stderrCopy
}

// Diagnose returns recent exec stderr output to aid startup failure debugging.
func (r *ExecContainerRunner) Diagnose(_ context.Context) string {
	if r.stderrBuf == nil {
		return ""
	}
	return strings.TrimSpace(r.stderrBuf.String())
}

// PluginToHost translates a container-side plugin listener address to the host address the
// go-plugin client dials. Only the two frozen forms are translated - the unix socket directory the
// epoch container bind-mounts on Linux, and the single published loopback port on other hosts. Any
// other address is preserved unchanged so an unexpected form surfaces as a startup failure instead
// of being silently rewritten.
func (r *ExecContainerRunner) PluginToHost(pluginNet, pluginAddr string) (string, string, error) {
	if !r.useTCP {
		if pluginNet != "unix" {
			return pluginNet, pluginAddr, nil
		}
		rel, ok := containerPluginSocketRel(pluginAddr, r.containerPluginDir)
		if !ok || strings.TrimSpace(r.hostSocketDir) == "" {
			return pluginNet, pluginAddr, nil
		}
		return "unix", filepath.Join(r.hostSocketDir, rel), nil
	}
	if pluginNet != "tcp" || r.hostPort <= 0 {
		return pluginNet, pluginAddr, nil
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(pluginAddr))
	_, expectedPort, _ := net.SplitHostPort(containerPluginTCPAddrFor(r.containerPort))
	if err != nil || port != expectedPort {
		// An address we cannot parse is preserved verbatim so an unexpected form surfaces as a
		// startup failure instead of being silently rewritten.
		return pluginNet, pluginAddr, nil //nolint:nilerr // preserve unparsable addresses unchanged
	}
	// The harness handshake advertises the listener it binds (0.0.0.0:19500, [::1]:19500 or
	// [::]:19500); all of them reach the same published loopback port on the host.
	switch host {
	case "127.0.0.1", "0.0.0.0", "::", "::1", "":
	default:
		return pluginNet, pluginAddr, nil
	}
	return "tcp", "127.0.0.1:" + strconv.Itoa(r.hostPort), nil
}

// HostToPlugin translates a host-reachable plugin address back to the container-side form, so a
// harness can report an address the sandbox can dial. Unrecognised addresses are preserved.
func (r *ExecContainerRunner) HostToPlugin(hostNet, hostAddr string) (string, string, error) {
	if !r.useTCP {
		if hostNet != "unix" || strings.TrimSpace(r.hostSocketDir) == "" {
			return hostNet, hostAddr, nil
		}
		cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(hostAddr), `\`, "/"))
		prefix := path.Clean(strings.ReplaceAll(r.hostSocketDir, `\`, "/")) + "/"
		if !strings.HasPrefix(cleaned, prefix) {
			return hostNet, hostAddr, nil
		}
		name := strings.TrimPrefix(cleaned, prefix)
		if !validPluginSocketName(name) {
			return hostNet, hostAddr, nil
		}
		return "unix", path.Join(r.containerPluginDirOrFallback(), name), nil
	}
	if hostNet != "tcp" || r.hostPort <= 0 {
		return hostNet, hostAddr, nil
	}
	if strings.TrimSpace(hostAddr) != "127.0.0.1:"+strconv.Itoa(r.hostPort) {
		return hostNet, hostAddr, nil
	}
	return "tcp", containerPluginTCPAddrFor(r.containerPort), nil
}

// containerPluginTCPAddrFor renders the in-container loopback listener address of one plugin role.
func containerPluginTCPAddrFor(containerPort int) string {
	if containerPort <= 0 {
		containerPort = sandboxruntime.ContainerPluginPort
	}
	return "127.0.0.1:" + strconv.Itoa(containerPort)
}

// containerPluginSocketRel extracts the socket file name of a container-side unix address that
// lives directly under the mounted plugin directory.
func (r *ExecContainerRunner) containerPluginDirOrFallback() string {
	if strings.TrimSpace(r.containerPluginDir) != "" {
		return r.containerPluginDir
	}
	return sandboxruntime.ContainerPluginDir
}

func containerPluginSocketRel(pluginAddr, pluginDir string) (string, bool) {
	if strings.TrimSpace(pluginDir) == "" {
		pluginDir = sandboxruntime.ContainerPluginDir
	}
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(pluginAddr), `\`, "/"))
	prefix := path.Clean(strings.ReplaceAll(strings.TrimSpace(pluginDir), `\`, "/")) + "/"
	if !strings.HasPrefix(cleaned, prefix) {
		return "", false
	}
	name := strings.TrimPrefix(cleaned, prefix)
	if !validPluginSocketName(name) {
		return "", false
	}
	return name, true
}

// validPluginSocketName accepts a bare socket file name, never a nested or parent-relative path.
func validPluginSocketName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

// ExecClientConfig builds the go-plugin client configuration for an exec-launched harness. It is
// derived from baseClientConfig so AutoMTLS, SkipHostEnv, Logger, SyncStderr and StartTimeout stay
// identical to NewContainerOpener.
func ExecClientConfig(spec ExecRunnerSpec, opts OpenerOptions) *plugin.ClientConfig {
	cfg := baseClientConfig(opts)
	if strings.TrimSpace(spec.RuntimeBin) == "" {
		spec.RuntimeBin = strings.TrimSpace(opts.RuntimeBin)
	}
	cfg.RunnerFunc = NewExecContainerRunnerFunc(spec)
	return cfg
}

// NewExecContainerOpener starts a harness plugin inside an already running container.
func NewExecContainerOpener(spec ExecRunnerSpec, opts OpenerOptions) (*GRPCClientOpener, error) {
	return newOpenerFromClientConfig(ExecClientConfig(spec, opts), false)
}
