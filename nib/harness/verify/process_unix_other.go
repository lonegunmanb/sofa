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

type pidIdentity struct {
	pid       int
	startTime uint64
}

type scannedProcess struct {
	pid       int
	ppid      int
	pgid      int
	startTime uint64
}

type processOwnership struct {
	mu        sync.Mutex
	selfPID   int
	rootPID   int
	rootStart uint64
	token     string
	tracked   map[pidIdentity]struct{}
	released  bool
}

func acquireProcessOwnership() *processOwnership {
	return &processOwnership{
		selfPID: os.Getpid(),
		tracked: make(map[pidIdentity]struct{}),
	}
}

func (o *processOwnership) attachRoot(cmd *exec.Cmd) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ensureRootLocked(cmd)
}

func (o *processOwnership) ensureRootLocked(cmd *exec.Cmd) {
	if o.rootPID != 0 || cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid <= 0 {
		return
	}
	o.rootPID = pid
	o.token = processMarkerFromEnv(cmd.Env)
	for _, proc := range scanSystemProcesses() {
		if proc.pid == pid {
			o.rootStart = proc.startTime
			o.tracked[pidIdentity{pid: pid, startTime: proc.startTime}] = struct{}{}
			break
		}
	}
}

func (o *processOwnership) terminate(cmd *exec.Cmd) (bool, bool, error) {
	if o == nil {
		return false, false, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ensureRootLocked(cmd)
	if o.rootPID <= 0 || o.released {
		return false, false, nil
	}
	return o.cleanupLocked()
}

func (o *processOwnership) cleanupLocked() (bool, bool, error) {
	deadline := time.Now().Add(processTreeWaitTimeout)
	killedRoot := false
	killedDescendants := false
	var resultErr error
	for {
		targets := o.collectTargetsLocked(scanSystemProcesses())
		if len(targets) == 0 {
			return killedRoot, killedDescendants, resultErr
		}
		rootPresent := false
		for pid := range targets {
			if pid == o.rootPID {
				rootPresent = true
				continue
			}
			if err := killForeignPID(pid); err == nil {
				killedDescendants = true
			} else if !errors.Is(err, syscall.ESRCH) && !errors.Is(err, os.ErrProcessDone) {
				if resultErr == nil {
					resultErr = err
				}
			}
		}
		groupErr := syscall.Kill(-o.rootPID, syscall.SIGKILL)
		if groupErr == nil {
			if rootPresent {
				killedRoot = true
			} else {
				killedDescendants = true
			}
		} else if !errors.Is(groupErr, syscall.ESRCH) && !errors.Is(groupErr, os.ErrProcessDone) {
			if resultErr == nil {
				resultErr = groupErr
			}
		}
		if rootPresent {
			if err := killForeignPID(o.rootPID); err == nil {
				killedRoot = true
			} else if !errors.Is(err, syscall.ESRCH) && !errors.Is(err, os.ErrProcessDone) {
				if resultErr == nil {
					resultErr = err
				}
			}
		}
		if time.Now().After(deadline) {
			return killedRoot, killedDescendants, resultErr
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func killForeignPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	return syscall.Kill(pid, syscall.SIGKILL)
}

func (o *processOwnership) collectTargetsLocked(procs []scannedProcess) map[int]scannedProcess {
	byPID := make(map[int]scannedProcess, len(procs))
	children := make(map[int][]int)
	for _, proc := range procs {
		if proc.pid <= 0 {
			continue
		}
		byPID[proc.pid] = proc
		children[proc.ppid] = append(children[proc.ppid], proc.pid)
	}
	seeds := make(map[int]struct{})
	if proc, ok := byPID[o.rootPID]; ok && !o.isStaleRootLocked(proc) {
		seeds[o.rootPID] = struct{}{}
	}
	if o.rootPID > 0 {
		for _, proc := range procs {
			if proc.pgid != o.rootPID || proc.pid == o.selfPID {
				continue
			}
			if o.rootStart != 0 && proc.startTime != 0 && proc.startTime < o.rootStart {
				continue
			}
			seeds[proc.pid] = struct{}{}
		}
	}
	for id := range o.tracked {
		if proc, ok := byPID[id.pid]; ok && (id.startTime == 0 || proc.startTime == 0 || proc.startTime == id.startTime) {
			seeds[proc.pid] = struct{}{}
		}
	}
	for _, pid := range markerPIDs(o.token) {
		if _, ok := byPID[pid]; ok && pid != o.selfPID {
			seeds[pid] = struct{}{}
		}
	}
	for _, proc := range procs {
		if proc.ppid == o.selfPID && proc.pid != o.selfPID {
			seeds[proc.pid] = struct{}{}
		}
	}
	targets := make(map[int]scannedProcess)
	visited := make(map[int]struct{}, len(seeds))
	queue := make([]int, 0, len(seeds))
	for pid := range seeds {
		if _, exists := byPID[pid]; !exists {
			continue
		}
		visited[pid] = struct{}{}
		queue = append(queue, pid)
	}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		proc, exists := byPID[pid]
		if !exists || pid == o.selfPID {
			continue
		}
		if pid == o.rootPID && o.isStaleRootLocked(proc) {
			continue
		}
		targets[pid] = proc
		o.tracked[pidIdentity{pid: pid, startTime: proc.startTime}] = struct{}{}
		for _, child := range children[pid] {
			if _, seen := visited[child]; seen || child == o.selfPID {
				continue
			}
			visited[child] = struct{}{}
			queue = append(queue, child)
		}
	}
	return targets
}

func (o *processOwnership) isStaleRootLocked(proc scannedProcess) bool {
	return o.rootStart != 0 && proc.startTime != 0 && proc.startTime != o.rootStart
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
	if o.rootPID > 0 {
		_, _, _ = o.cleanupLocked()
	}
	o.released = true
	o.mu.Unlock()
}
