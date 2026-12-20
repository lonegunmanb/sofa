//go:build windows

package verify

import (
	"context"
	"fmt"
	"io"
	"os/exec"
)

func acquireHostProcessOwnership() *processOwnership {
	return acquireProcessOwnership()
}

type directAuditProcess struct {
	cmd       *exec.Cmd
	stdout    io.ReadCloser
	stderr    io.ReadCloser
	ownership *processOwnership
}

func newAuditProcess(cmd *exec.Cmd, ownership *processOwnership) (auditProcess, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("create plugin stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("create plugin stderr pipe: %w", err)
	}
	return &directAuditProcess{cmd: cmd, stdout: stdout, stderr: stderr, ownership: ownership}, nil
}

func (p *directAuditProcess) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.cmd.Start(); err != nil {
		return err
	}
	p.ownership.attachRoot(p.cmd)
	return nil
}

func (p *directAuditProcess) Wait() auditProcessWait {
	err := p.cmd.Wait()
	code := -1
	if p.cmd.ProcessState != nil {
		code = p.cmd.ProcessState.ExitCode()
	}
	return auditProcessWait{Exited: true, ExitCode: code, WaitErr: err}
}

func (p *directAuditProcess) Terminate() (bool, bool, error) {
	if p.ownership == nil {
		return false, false, nil
	}
	return p.ownership.terminate(p.cmd)
}

func (p *directAuditProcess) Stdout() io.ReadCloser { return p.stdout }

func (p *directAuditProcess) Stderr() io.ReadCloser { return p.stderr }

func (p *directAuditProcess) ID() string {
	if p.cmd == nil || p.cmd.Process == nil {
		return ""
	}
	return fmt.Sprintf("%d", p.cmd.Process.Pid)
}

func (p *directAuditProcess) Close() {}

var _ auditProcess = (*directAuditProcess)(nil)
