//go:build !windows

package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

const supervisorStopTimeout = 5 * time.Second

type supervisorProcess struct {
	cmd            *exec.Cmd
	stdout         io.ReadCloser
	stderr         io.ReadCloser
	control        *os.File
	status         *os.File
	childControl   *os.File
	childStatus    *os.File
	startCh        chan supervisorEvent
	exitReady      chan struct{}
	exitOnce       sync.Once
	exitEvent      supervisorEvent
	supervisorDone chan struct{}
	mu             sync.Mutex
	rootPID        int
	started        bool
	killSent       bool
	closed         bool
}

func newSupervisorProcess(pluginCmd *exec.Cmd) (*supervisorProcess, error) {
	encoded, err := encodeSupervisorLaunch(pluginCmd)
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve audit supervisor executable: %w", err)
	}
	controlR, controlW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create supervisor control pipe: %w", err)
	}
	statusR, statusW, err := os.Pipe()
	if err != nil {
		closeFiles(controlR, controlW)
		return nil, fmt.Errorf("create supervisor status pipe: %w", err)
	}
	supCmd := exec.CommandContext(context.Background(), exe) //nolint:gosec // G204: exe is the current binary from os.Executable for the audit supervisor
	supCmd.Env = append(filterSupervisorEnv(os.Environ()), supervisorModeEnv+"=1", supervisorConfigEnv+"="+encoded)
	supCmd.Stdin = pluginCmd.Stdin
	supCmd.ExtraFiles = []*os.File{controlR, statusW}
	configureProcessGroup(supCmd)
	stdout, err := supCmd.StdoutPipe()
	if err != nil {
		closeFiles(controlR, controlW, statusR, statusW)
		return nil, fmt.Errorf("create supervisor stdout pipe: %w", err)
	}
	stderr, err := supCmd.StderrPipe()
	if err != nil {
		closeFiles(controlR, controlW, statusR, statusW)
		return nil, fmt.Errorf("create supervisor stderr pipe: %w", err)
	}
	return &supervisorProcess{
		cmd:            supCmd,
		stdout:         stdout,
		stderr:         stderr,
		control:        controlW,
		status:         statusR,
		childControl:   controlR,
		childStatus:    statusW,
		startCh:        make(chan supervisorEvent, 1),
		exitReady:      make(chan struct{}),
		supervisorDone: make(chan struct{}),
	}, nil
}

func closeFiles(files ...*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

func encodeSupervisorLaunch(pluginCmd *exec.Cmd) (string, error) {
	env := pluginCmd.Env
	if env == nil {
		env = os.Environ()
	}
	var args []string
	if len(pluginCmd.Args) > 1 {
		args = append([]string(nil), pluginCmd.Args[1:]...)
	}
	cfg := supervisorConfig{
		Path: pluginCmd.Path,
		Args: args,
		Env:  filterSupervisorEnv(env),
		Dir:  pluginCmd.Dir,
	}
	return encodeSupervisorConfig(cfg)
}

func filterSupervisorEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, supervisorModeEnv+"=") || strings.HasPrefix(entry, supervisorConfigEnv+"=") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func (p *supervisorProcess) Stdout() io.ReadCloser { return p.stdout }

func (p *supervisorProcess) Stderr() io.ReadCloser { return p.stderr }

func (p *supervisorProcess) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.cmd.Start(); err != nil {
		p.closeFiles()
		return err
	}
	p.mu.Lock()
	p.started = true
	p.mu.Unlock()
	p.closeChildFiles()
	go p.waitSupervisorCommand()
	go p.readSupervisorEvents()
	if err := p.awaitStart(ctx); err != nil {
		p.stopSupervisorAfterStartFailure()
		p.closeFiles()
		return err
	}
	return nil
}

func (p *supervisorProcess) stopSupervisorAfterStartFailure() {
	p.requestKill()
	deadline := time.Now().Add(supervisorStopTimeout)
	if !waitChannelClosed(p.exitReady, deadline) {
		p.killSupervisorFallback()
		return
	}
	if !waitChannelClosed(p.supervisorDone, deadline) {
		p.killSupervisorFallback()
	}
}

func (p *supervisorProcess) waitSupervisorCommand() {
	_ = p.cmd.Wait()
	close(p.supervisorDone)
}

func (p *supervisorProcess) readSupervisorEvents() {
	defer func() { _ = p.status.Close() }()
	decoder := json.NewDecoder(p.status)
	var first supervisorEvent
	if err := decoder.Decode(&first); err != nil {
		first = supervisorEvent{Event: supervisorEventStart, Error: fmt.Sprintf("supervisor status unavailable: %v", err)}
		p.startCh <- first
		p.finishSupervisorExit(supervisorEvent{Event: supervisorEventExit, WaitErr: first.Error})
		return
	}
	p.startCh <- first
	if first.Event != supervisorEventStarted {
		p.finishSupervisorExit(supervisorEvent{Event: supervisorEventExit, WaitErr: first.Error})
		return
	}
	var next supervisorEvent
	if err := decoder.Decode(&next); err != nil {
		next = supervisorEvent{Event: supervisorEventExit, WaitErr: fmt.Sprintf("supervisor ended without status: %v", err)}
	}
	if next.Event != supervisorEventExit {
		next = supervisorEvent{Event: supervisorEventExit, WaitErr: fmt.Sprintf("unexpected supervisor event %q", next.Event)}
	}
	p.finishSupervisorExit(next)
}

func (p *supervisorProcess) finishSupervisorExit(ev supervisorEvent) {
	p.exitOnce.Do(func() {
		p.exitEvent = ev
		close(p.exitReady)
	})
}

func (p *supervisorProcess) awaitStart(ctx context.Context) error {
	select {
	case ev := <-p.startCh:
		if ev.Event == supervisorEventStarted {
			p.mu.Lock()
			p.rootPID = ev.PID
			p.mu.Unlock()
			return nil
		}
		return errors.New(ev.Error)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *supervisorProcess) Wait() auditProcessWait {
	<-p.exitReady
	<-p.supervisorDone
	ev := p.exitEvent
	return auditProcessWait{
		Exited:            ev.Exited,
		ExitCode:          ev.ExitCode,
		WaitErr:           errorFromString(ev.WaitErr),
		ForcedKill:        ev.ForcedKill,
		DescendantsKilled: ev.DescendantsKilled,
	}
}

func (p *supervisorProcess) Terminate() (bool, bool, error) {
	p.mu.Lock()
	started := p.started
	p.mu.Unlock()
	if !started {
		p.closeFiles()
		return false, false, nil
	}
	p.requestKill()
	deadline := time.Now().Add(supervisorStopTimeout)
	if !waitChannelClosed(p.exitReady, deadline) {
		p.killSupervisorFallback()
		return false, false, errors.New("timed out waiting for audit supervisor cleanup")
	}
	if !waitChannelClosed(p.supervisorDone, deadline) {
		p.killSupervisorFallback()
		return false, false, errors.New("timed out waiting for audit supervisor exit")
	}
	ev := p.exitEvent
	return ev.ForcedKill, ev.DescendantsKilled, errorFromString(ev.CleanupErr)
}

func waitChannelClosed(ch <-chan struct{}, deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

func (p *supervisorProcess) requestKill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.killSent {
		return
	}
	p.killSent = true
	if p.control != nil {
		_, _ = p.control.Write([]byte("K\n"))
	}
}

func (p *supervisorProcess) killSupervisorFallback() {
	p.mu.Lock()
	rootPID := p.rootPID
	p.mu.Unlock()
	if rootPID > 0 {
		_ = syscall.Kill(-rootPID, syscall.SIGKILL)
		_ = syscall.Kill(rootPID, syscall.SIGKILL)
	}
	if p.cmd == nil || p.cmd.Process == nil {
		return
	}
	_ = p.cmd.Process.Kill()
}

func (p *supervisorProcess) ID() string {
	p.mu.Lock()
	rootPID := p.rootPID
	p.mu.Unlock()
	if rootPID > 0 {
		return fmt.Sprintf("%d", rootPID)
	}
	if p.cmd == nil || p.cmd.Process == nil {
		return ""
	}
	return fmt.Sprintf("%d", p.cmd.Process.Pid)
}

func (p *supervisorProcess) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	control := p.control
	p.control = nil
	p.mu.Unlock()
	if control != nil {
		_ = control.Close()
	}
	p.closeChildFiles()
	_ = p.stdout.Close()
	_ = p.stderr.Close()
}

func (p *supervisorProcess) closeChildFiles() {
	p.mu.Lock()
	control := p.childControl
	status := p.childStatus
	p.childControl = nil
	p.childStatus = nil
	p.mu.Unlock()
	if control != nil {
		_ = control.Close()
	}
	if status != nil {
		_ = status.Close()
	}
}

func (p *supervisorProcess) closeFiles() {
	p.Close()
	if p.status != nil {
		_ = p.status.Close()
	}
}

func errorFromString(message string) error {
	if message == "" {
		return nil
	}
	return errors.New(message)
}

var _ auditProcess = (*supervisorProcess)(nil)
