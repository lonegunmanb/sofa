package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"

	"github.com/hashicorp/go-hclog"
	pluginrunner "github.com/hashicorp/go-plugin/runner"
)

// HostSubprocessRunner implements go-plugin's runner.Runner for native host harness plugins.
// Unlike go-plugin's default single-process cmdrunner, it starts the plugin in its own process
// group and ForceStop SIGKILLs the entire group (agent CLI + tool children) immediately.
type HostSubprocessRunner struct {
	logger hclog.Logger
	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr io.ReadCloser
	path   string

	mu  sync.Mutex
	pid int
}

var _ pluginrunner.Runner = (*HostSubprocessRunner)(nil)
var _ pluginrunner.AddrTranslator = (*HostSubprocessRunner)(nil)

// NewHostSubprocessRunner prepares a runner for a not-yet-started host command.
func NewHostSubprocessRunner(logger hclog.Logger, cmd *exec.Cmd) (*HostSubprocessRunner, error) {
	if cmd == nil {
		return nil, errors.New("host subprocess command is required")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("attach host subprocess stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdout.Close()
		return nil, fmt.Errorf("attach host subprocess stderr pipe: %w", err)
	}
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	return &HostSubprocessRunner{
		logger: logger,
		cmd:    cmd,
		stdout: stdout,
		stderr: stderr,
		path:   cmd.Path,
	}, nil
}

func (r *HostSubprocessRunner) Start(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	r.logger.Debug("starting host harness plugin", "path", r.cmd.Path, "args", r.cmd.Args)
	configureProcessGroup(r.cmd)
	if err := r.cmd.Start(); err != nil {
		return err
	}
	if r.cmd.Process != nil {
		r.mu.Lock()
		r.pid = r.cmd.Process.Pid
		r.mu.Unlock()
	}
	return nil
}

func (r *HostSubprocessRunner) Diagnose(_ context.Context) string {
	return fmt.Sprintf("host harness plugin %s did not produce a valid handshake", r.path)
}

func (r *HostSubprocessRunner) Stdout() io.ReadCloser { return r.stdout }

func (r *HostSubprocessRunner) Stderr() io.ReadCloser { return r.stderr }

func (r *HostSubprocessRunner) Name() string { return r.path }

func (r *HostSubprocessRunner) Wait(_ context.Context) error {
	return r.cmd.Wait()
}

func (r *HostSubprocessRunner) Kill(ctx context.Context) error {
	return r.ForceStop(ctx)
}

// ForceStop SIGKILLs the harness process group and falls back to killing the direct process.
func (r *HostSubprocessRunner) ForceStop(_ context.Context) error {
	if r == nil || r.cmd == nil {
		return nil
	}
	r.mu.Lock()
	pid := r.pid
	r.mu.Unlock()
	if pid <= 0 && r.cmd.Process != nil {
		pid = r.cmd.Process.Pid
	}
	if pid > 0 {
		killProcessTree(pid)
	}
	if r.cmd.Process != nil {
		if err := r.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
	}
	return nil
}

func (r *HostSubprocessRunner) ID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strconv.Itoa(r.pid)
}

func (r *HostSubprocessRunner) PluginToHost(pluginNet, pluginAddr string) (string, string, error) {
	return pluginNet, pluginAddr, nil
}

func (r *HostSubprocessRunner) HostToPlugin(hostNet, hostAddr string) (string, string, error) {
	return hostNet, hostAddr, nil
}
