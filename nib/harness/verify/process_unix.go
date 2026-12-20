//go:build !windows

package verify

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const processTreeWaitTimeout = 2 * time.Second

func configureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return nil
	}
	killProcessTreePID(pid, processMarkerFromEnv(cmd.Env))
	return fallbackKill(cmd)
}

func killProcessTreePID(rootPID int, token string) {
	seen := make(map[int]struct{})
	deadline := time.Now().Add(processTreeWaitTimeout)
	for {
		targets := collectProcessTreeTargets(rootPID, token)
		for _, target := range targets {
			seen[target] = struct{}{}
		}
		if processAlive(rootPID) {
			_ = syscall.Kill(-rootPID, syscall.SIGKILL)
			_ = syscall.Kill(rootPID, syscall.SIGKILL)
		}
		for _, target := range targets {
			_ = syscall.Kill(-target, syscall.SIGKILL)
			_ = syscall.Kill(target, syscall.SIGKILL)
		}
		if !processTreePresent(seen) && !processAlive(rootPID) {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func collectProcessTreeTargets(rootPID int, token string) []int {
	seen := map[int]struct{}{rootPID: {}}
	var targets []int
	appendTarget := func(pid int) {
		if pid <= 0 {
			return
		}
		if _, exists := seen[pid]; exists {
			return
		}
		seen[pid] = struct{}{}
		targets = append(targets, pid)
	}
	for _, pid := range descendantPIDs(rootPID) {
		appendTarget(pid)
	}
	for _, pid := range markerPIDs(token) {
		appendTarget(pid)
	}
	return targets
}

func processTreePresent(pids map[int]struct{}) bool {
	for pid := range pids {
		if processPresent(pid) {
			return true
		}
	}
	return false
}

func fallbackKill(cmd *exec.Cmd) error {
	if err := cmd.Process.Kill(); err != nil {
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	return nil
}
