package runner

import (
	"context"
	"io"
	"os/exec"

	pluginrunner "github.com/hashicorp/go-plugin/runner"
	sb "github.com/lonegunmanb/sofa/nib/worker/executor"
)

// sandboxPluginRunner is the compile-time seam for the host-mediated plugin runner.
// Its behavior is intentionally pending the next implementation worker.
type sandboxPluginRunner struct {
	cmd      *exec.Cmd
	id       string
	stdoutR  *io.PipeReader
	stderrR  *io.PipeReader
	waitDone chan struct{}
	waitErr  error

	// Configuration seams for the pending runner contract.
	manager                           sb.SandboxManager
	containerID, pidFile              string
	useTCP                            bool
	containerPort, hostPort           int
	containerPluginDir, dialSocketDir string
}

var (
	_ pluginrunner.Runner         = (*sandboxPluginRunner)(nil)
	_ pluginrunner.AddrTranslator = (*sandboxPluginRunner)(nil)
)

func (r *sandboxPluginRunner) Start(context.Context) error     { return nil }
func (r *sandboxPluginRunner) Diagnose(context.Context) string { return "" }
func (r *sandboxPluginRunner) Stdout() io.ReadCloser           { return r.stdoutR }
func (r *sandboxPluginRunner) Stderr() io.ReadCloser           { return r.stderrR }
func (r *sandboxPluginRunner) Name() string {
	if r.cmd == nil {
		return ""
	}
	return r.cmd.Path
}
func (r *sandboxPluginRunner) Wait(context.Context) error      { return r.waitErr }
func (r *sandboxPluginRunner) Kill(context.Context) error      { return nil }
func (r *sandboxPluginRunner) ForceStop(context.Context) error { return nil }
func (r *sandboxPluginRunner) ID() string                      { return r.id }
func (r *sandboxPluginRunner) PluginToHost(network, address string) (string, string, error) {
	return network, address, nil
}
func (r *sandboxPluginRunner) HostToPlugin(network, address string) (string, string, error) {
	return network, address, nil
}
