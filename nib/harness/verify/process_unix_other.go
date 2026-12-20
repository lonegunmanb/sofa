//go:build !windows && !linux

package verify

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

const processTreeWaitTimeout = 2 * time.Second

var processOwnershipMu sync.Mutex

type processOwnership struct {
	mu       sync.Mutex
	rootPID  int
	released bool
}

func acquireProcessOwnership() *processOwnership {
	processOwnershipMu.Lock()
	return &processOwnership{}
}

func (o *processOwnership) attachRoot(cmd *exec.Cmd) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rootPID == 0 && cmd != nil && cmd.Process != nil {
		o.rootPID = cmd.Process.Pid
	}
}

func (o *processOwnership) terminate(cmd *exec.Cmd) (bool, bool, error) {
	if o == nil {
		return false, false, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.rootPID == 0 && cmd != nil && cmd.Process != nil {
		o.rootPID = cmd.Process.Pid
	}
	if o.rootPID <= 0 || o.released {
		return false, false, nil
	}
	rootAlive := syscall.Kill(o.rootPID, 0) == nil
	groupErr := syscall.Kill(-o.rootPID, syscall.SIGKILL)
	rootErr := syscall.Kill(o.rootPID, syscall.SIGKILL)
	killedRoot := false
	killedDescendants := false
	if groupErr == nil {
		if rootAlive {
			killedRoot = true
		} else {
			killedDescendants = true
		}
	}
	if rootErr == nil {
		killedRoot = true
	}
	deadline := time.Now().Add(processTreeWaitTimeout)
	for syscall.Kill(-o.rootPID, 0) == nil && time.Now().Before(deadline) {
		_ = syscall.Kill(-o.rootPID, syscall.SIGKILL)
		time.Sleep(10 * time.Millisecond)
	}
	if rootErr != nil && !errors.Is(rootErr, syscall.ESRCH) && !errors.Is(rootErr, os.ErrProcessDone) {
		return killedRoot, killedDescendants, rootErr
	}
	if groupErr != nil && !errors.Is(groupErr, syscall.ESRCH) {
		return killedRoot, killedDescendants, groupErr
	}
	return killedRoot, killedDescendants, nil
}

func (o *processOwnership) release() {
	if o == nil {
		return
	}
	o.mu.Lock()
	if o.released {
		o.mu.Unlock()
		return
	}
	o.released = true
	o.mu.Unlock()
	processOwnershipMu.Unlock()
}
