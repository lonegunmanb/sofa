//go:build !windows

package worker

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

type helperProcessTree struct {
	pgid int
}

func (t *helperProcessTree) kill() {
	if t == nil || t.pgid <= 0 {
		return
	}
	_ = syscall.Kill(-t.pgid, syscall.SIGKILL)
}

func (t *helperProcessTree) close() {}

type helperProcessHandle struct {
	cmd  *exec.Cmd
	tree *helperProcessTree
}

func startContainedHelperProcess(
	binary string,
	args []string,
	stdin, stdout, stderr *os.File,
	env []string,
) (*helperProcessHandle, error) {
	if err := helperLaunchFailure(helperLaunchStageContainment); err != nil {
		return nil, err
	}
	//nolint:gosec // G204: binary is operator-configured and argv is fixed to host-helper plus a validated name.
	cmd := exec.CommandContext(context.Background(), binary, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = env
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &helperProcessHandle{
		cmd:  cmd,
		tree: &helperProcessTree{pgid: cmd.Process.Pid},
	}, nil
}

func (h *helperProcessHandle) Wait() error {
	return h.cmd.Wait()
}

func (h *helperProcessHandle) Kill() error {
	if h == nil || h.cmd == nil || h.cmd.Process == nil {
		return nil
	}
	return h.cmd.Process.Kill()
}

func (h *helperProcessHandle) Close() {
}

func (h *helperProcessHandle) Tree() *helperProcessTree {
	if h == nil {
		return nil
	}
	return h.tree
}
