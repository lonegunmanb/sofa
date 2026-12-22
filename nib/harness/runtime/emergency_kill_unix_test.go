//go:build !windows

package runtime

import (
	"bufio"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
)

func TestHostSubprocessRunnerForceStopKillsHarnessProcessTree(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 60 & echo $!; wait")
	runner, err := NewHostSubprocessRunner(hclog.NewNullLogger(), cmd)
	if err != nil {
		t.Fatalf("new host runner: %v", err)
	}
	if err := runner.Start(t.Context()); err != nil {
		t.Fatalf("start host runner: %v", err)
	}
	if runner.stdout == nil {
		t.Fatal("runner stdout pipe not initialized")
	}
	line, err := bufio.NewReader(runner.stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("parse child pid %q: %v", line, err)
	}
	shellPID := cmd.Process.Pid

	if err := runner.ForceStop(t.Context()); err != nil {
		t.Fatalf("force stop: %v", err)
	}
	_ = cmd.Wait()

	deadline := time.Now().Add(3 * time.Second)
	for {
		childAlive := syscall.Kill(childPID, 0) == nil
		shellAlive := syscall.Kill(shellPID, 0) == nil
		if !childAlive && !shellAlive {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process tree still alive: shell=%v child=%v", shellAlive, childAlive)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHostSubprocessRunnerForceStopIgnoresAlreadyExitedProcess(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	runner, err := NewHostSubprocessRunner(hclog.NewNullLogger(), cmd)
	if err != nil {
		t.Fatalf("new host runner: %v", err)
	}
	if err := runner.Start(t.Context()); err != nil {
		t.Fatalf("start host runner: %v", err)
	}
	err = runner.ForceStop(t.Context())
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("unexpected force stop error for exited process: %v", err)
	}
}
