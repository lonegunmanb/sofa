//go:build linux

package verify

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	prSetChildSubreaper    = 36
	prGetChildSubreaper    = 37
	processTreeWaitTimeout = 2 * time.Second
)

type pidIdentity struct {
	pid       int
	startTime uint64
}

type procStat struct {
	state     byte
	ppid      int
	pgrp      int
	session   int
	startTime uint64
}

var processOwnershipMu sync.Mutex

type processOwnership struct {
	mu               sync.Mutex
	selfPID          int
	rootPID          int
	rootStart        uint64
	token            string
	baseline         map[pidIdentity]struct{}
	tracked          map[pidIdentity]struct{}
	prevSubreaper    int
	restoreSubreaper bool
	released         bool
}

func acquireProcessOwnership() *processOwnership {
	processOwnershipMu.Lock()
	o := &processOwnership{
		selfPID:  os.Getpid(),
		baseline: make(map[pidIdentity]struct{}),
		tracked:  make(map[pidIdentity]struct{}),
	}
	for pid, st := range scanProcStats() {
		if st.ppid == o.selfPID {
			o.baseline[pidIdentity{pid: pid, startTime: st.startTime}] = struct{}{}
		}
	}
	if prev, ok := getChildSubreaper(); ok {
		o.prevSubreaper = prev
		if prev == 0 && setChildSubreaper(1) == nil {
			o.restoreSubreaper = true
		}
	}
	return o
}

func getChildSubreaper() (int, bool) {
	var value int32
	if err := unix.Prctl(prGetChildSubreaper, uintptr(unsafe.Pointer(&value)), 0, 0, 0); err != nil {
		return 0, false
	}
	return int(value), true
}

func setChildSubreaper(value int) error {
	return unix.Prctl(prSetChildSubreaper, uintptr(value), 0, 0, 0)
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
	if st, ok := readProcStat(pid); ok {
		o.rootStart = st.startTime
		o.tracked[pidIdentity{pid: pid, startTime: st.startTime}] = struct{}{}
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
		stats := scanProcStats()
		targets := o.collectTargetsLocked(stats)
		if len(targets) == 0 {
			return killedRoot, killedDescendants, resultErr
		}
		rootKilled, descendantsKilled, err := o.signalTargetsLocked(targets)
		if rootKilled {
			killedRoot = true
		}
		if descendantsKilled {
			killedDescendants = true
		}
		if err != nil && resultErr == nil {
			resultErr = err
		}
		o.reapAdoptedLocked(stats)
		if time.Now().After(deadline) {
			return killedRoot, killedDescendants, resultErr
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (o *processOwnership) signalTargetsLocked(targets map[pidIdentity]procStat) (bool, bool, error) {
	killedRoot := false
	killedDescendants := false
	var resultErr error
	for id, st := range targets {
		if !isLiveProcStat(st) {
			continue
		}
		if id.pid == o.rootPID {
			ok, err := killPID(id.pid)
			if ok {
				killedRoot = true
			}
			resultErr = firstError(resultErr, err)
			continue
		}
		ok, err := killPID(id.pid)
		if ok {
			killedDescendants = true
		}
		resultErr = firstError(resultErr, err)
		if st.pgrp == id.pid {
			_, groupErr := killProcessGroup(id.pid)
			resultErr = firstError(resultErr, groupErr)
		}
	}
	if _, err := killProcessGroup(o.rootPID); err != nil {
		resultErr = firstError(resultErr, err)
	}
	return killedRoot, killedDescendants, resultErr
}

func killPID(pid int) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	err := unix.Kill(pid, unix.SIGKILL)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	return false, err
}

func killProcessGroup(pgrp int) (bool, error) {
	if pgrp <= 0 {
		return false, nil
	}
	err := unix.Kill(-pgrp, unix.SIGKILL)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	return false, err
}

func firstError(current, next error) error {
	if current != nil {
		return current
	}
	return next
}

func (o *processOwnership) collectTargetsLocked(stats map[int]procStat) map[pidIdentity]procStat {
	seeds := o.seedPIDsLocked(stats)
	children := make(map[int][]int)
	for pid, st := range stats {
		children[st.ppid] = append(children[st.ppid], pid)
	}
	targets := make(map[pidIdentity]procStat)
	visited := make(map[int]struct{}, len(seeds))
	queue := make([]int, 0, len(seeds))
	for pid := range seeds {
		if _, exists := stats[pid]; !exists {
			continue
		}
		visited[pid] = struct{}{}
		queue = append(queue, pid)
	}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		st, exists := stats[pid]
		if !exists || pid == o.selfPID {
			continue
		}
		id := pidIdentity{pid: pid, startTime: st.startTime}
		staleRoot := pid == o.rootPID && o.rootStart != 0 && st.startTime != o.rootStart
		if _, base := o.baseline[id]; !base && !staleRoot {
			if pid != o.rootPID || isLiveProcStat(st) {
				targets[id] = st
			}
			o.tracked[id] = struct{}{}
		}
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

func (o *processOwnership) seedPIDsLocked(stats map[int]procStat) map[int]struct{} {
	seeds := make(map[int]struct{})
	if o.rootPID > 0 {
		seeds[o.rootPID] = struct{}{}
	}
	for pid, st := range stats {
		if o.rootPID > 0 && st.pgrp == o.rootPID && (o.rootStart == 0 || st.startTime >= o.rootStart) {
			seeds[pid] = struct{}{}
		}
		if st.ppid == o.selfPID && pid != o.selfPID && o.isOwnedOrphanLocked(pidIdentity{pid: pid, startTime: st.startTime}, st) {
			seeds[pid] = struct{}{}
		}
	}
	for _, pid := range markerPIDs(o.token) {
		seeds[pid] = struct{}{}
	}
	for id := range o.tracked {
		if st, exists := stats[id.pid]; exists && st.startTime == id.startTime {
			seeds[id.pid] = struct{}{}
		}
	}
	return seeds
}

func (o *processOwnership) isOwnedOrphanLocked(id pidIdentity, st procStat) bool {
	if _, base := o.baseline[id]; base {
		return false
	}
	return o.rootStart == 0 || st.startTime >= o.rootStart
}

func (o *processOwnership) reapAdoptedLocked(stats map[int]procStat) {
	for pid, st := range stats {
		if pid == o.selfPID || pid == o.rootPID || st.ppid != o.selfPID {
			continue
		}
		if !o.isOwnedOrphanLocked(pidIdentity{pid: pid, startTime: st.startTime}, st) {
			continue
		}
		var status unix.WaitStatus
		_, _ = unix.Wait4(pid, &status, unix.WNOHANG, nil)
	}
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
	if o.restoreSubreaper {
		_ = setChildSubreaper(o.prevSubreaper)
	}
	o.mu.Unlock()
	processOwnershipMu.Unlock()
}

func scanProcStats() map[int]procStat {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	stats := make(map[int]procStat, len(entries))
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if st, ok := readProcStat(pid); ok {
			stats[pid] = st
		}
	}
	return stats
}

func readProcStat(pid int) (procStat, bool) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStat{}, false
	}
	return parseProcStat(data)
}

func parseProcStat(data []byte) (procStat, bool) {
	line := string(data)
	closeIdx := strings.LastIndexByte(line, ')')
	if closeIdx < 0 || closeIdx+1 >= len(line) {
		return procStat{}, false
	}
	fields := strings.Fields(line[closeIdx+1:])
	if len(fields) < 20 || len(fields[0]) == 0 {
		return procStat{}, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return procStat{}, false
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return procStat{}, false
	}
	session, err := strconv.Atoi(fields[3])
	if err != nil {
		return procStat{}, false
	}
	startTime, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return procStat{}, false
	}
	return procStat{
		state:     fields[0][0],
		ppid:      ppid,
		pgrp:      pgrp,
		session:   session,
		startTime: startTime,
	}, true
}

func isLiveProcStat(st procStat) bool {
	return st.state != 'Z' && st.state != 'X' && st.state != 'x'
}

// markerPIDs finds surviving processes carrying this audit's unique launch
// marker in their environment, even when they detached into a new session or
// were reparented after their wrapper exited.
func markerPIDs(token string) []int {
	if token == "" {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	needle := []byte(processMarkerEnvKey + "=" + token)
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "environ"))
		if err != nil {
			continue
		}
		for _, variable := range bytes.Split(data, []byte{0}) {
			if bytes.Equal(variable, needle) {
				pids = append(pids, pid)
				break
			}
		}
	}
	return pids
}
