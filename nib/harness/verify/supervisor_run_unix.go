//go:build !windows

package verify

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"time"
)

const supervisorRootWaitTimeout = time.Second

func runSupervisorMain() int {
	statusFile := os.NewFile(supervisorStatusFD, "sofa-verify-status")
	controlFile := os.NewFile(supervisorControlFD, "sofa-verify-control")
	if statusFile == nil || controlFile == nil {
		return 1
	}
	defer func() { _ = statusFile.Close() }()
	cfg, err := decodeSupervisorConfig(os.Getenv(supervisorConfigEnv))
	if err != nil {
		writeSupervisorEvent(statusFile, supervisorEvent{Event: supervisorEventStart, Error: err.Error()})
		return 1
	}
	return supervisePlugin(statusFile, controlFile, cfg)
}

func supervisePlugin(statusFile, controlFile *os.File, cfg supervisorConfig) int {
	ownership := acquireProcessOwnership()
	root := supervisorRootCommand(cfg)
	killCh := watchSupervisorControl(controlFile)
	if err := root.Start(); err != nil {
		ownership.release()
		writeSupervisorEvent(statusFile, supervisorEvent{Event: supervisorEventStart, Error: err.Error()})
		return 1
	}
	ownership.attachRoot(root)
	writeSupervisorEvent(statusFile, supervisorEvent{Event: supervisorEventStarted, PID: root.Process.Pid})
	done := waitSupervisorRoot(root)
	select {
	case waitErr := <-done:
		return cleanupExitedSupervisorRoot(statusFile, ownership, root, waitErr)
	case <-killCh:
		killedRoot, killedDesc, termErr := ownership.terminate(root)
		waitErr, completed := waitSupervisorRootAfterKill(done)
		return finishSupervisorRoot(statusFile, ownership, root, waitErr, completed, killedRoot, killedDesc, termErr)
	}
}

func supervisorRootCommand(cfg supervisorConfig) *exec.Cmd {
	root := exec.CommandContext(context.Background(), cfg.Path, cfg.Args...) //nolint:gosec // G204: re-executes the audited plugin executable passed through the supervisor config
	root.Env = cfg.Env
	root.Dir = cfg.Dir
	root.Stdin = os.Stdin
	root.Stdout = os.Stdout
	root.Stderr = os.Stderr
	configureProcessGroup(root)
	return root
}

func waitSupervisorRoot(root *exec.Cmd) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- root.Wait()
	}()
	return done
}

func waitSupervisorRootAfterKill(done <-chan error) (error, bool) {
	timer := time.NewTimer(supervisorRootWaitTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err, true
	case <-timer.C:
		return nil, false
	}
}

func cleanupExitedSupervisorRoot(
	statusFile *os.File,
	ownership *processOwnership,
	root *exec.Cmd,
	waitErr error,
) int {
	killedRoot, killedDesc, termErr := ownership.terminate(root)
	return finishSupervisorRoot(statusFile, ownership, root, waitErr, true, killedRoot, killedDesc, termErr)
}

func finishSupervisorRoot(
	statusFile *os.File,
	ownership *processOwnership,
	root *exec.Cmd,
	waitErr error,
	completed bool,
	killedRoot bool,
	killedDesc bool,
	termErr error,
) int {
	ev := supervisorEvent{
		Event:             supervisorEventExit,
		Exited:            completed,
		WaitErr:           errorString(waitErr),
		ForcedKill:        killedRoot,
		DescendantsKilled: killedDesc,
		CleanupErr:        errorString(termErr),
	}
	if completed && root.ProcessState != nil {
		ev.ExitCode = root.ProcessState.ExitCode()
	}
	writeSupervisorEvent(statusFile, ev)
	ownership.release()
	return 0
}

func writeSupervisorEvent(file *os.File, ev supervisorEvent) {
	_ = json.NewEncoder(file).Encode(ev)
}

func watchSupervisorControl(file *os.File) <-chan struct{} {
	ch := make(chan struct{}, 1)
	go func() {
		defer func() { _ = file.Close() }()
		buf := make([]byte, 16)
		for {
			n, err := file.Read(buf)
			for _, b := range buf[:n] {
				if b == 'K' {
					ch <- struct{}{}
					return
				}
			}
			if err != nil {
				ch <- struct{}{}
				return
			}
		}
	}()
	return ch
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
