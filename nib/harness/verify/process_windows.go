//go:build windows

package verify

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var processOwnershipMu sync.Mutex

type windowsJobAccounting struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

type processOwnership struct {
	mu       sync.Mutex
	rootPID  int
	job      windows.Handle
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
	if o.rootPID != 0 || cmd == nil || cmd.Process == nil {
		return
	}
	o.rootPID = cmd.Process.Pid
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(o.rootPID))
	if err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	defer windows.CloseHandle(proc)
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		_ = windows.CloseHandle(job)
		return
	}
	o.job = job
}

func (o *processOwnership) terminate(cmd *exec.Cmd) (bool, bool, error) {
	if o == nil {
		return false, false, nil
	}
	o.mu.Lock()
	if o.rootPID == 0 {
		o.mu.Unlock()
		o.attachRoot(cmd)
		o.mu.Lock()
	}
	if o.released || o.rootPID <= 0 {
		o.mu.Unlock()
		return false, false, nil
	}
	job := o.job
	rootPID := o.rootPID
	rootExited := cmd != nil && cmd.ProcessState != nil
	o.mu.Unlock()
	if job != 0 {
		killedRoot, killedDescendants, err := terminateWindowsJob(o, job, rootExited)
		if err == nil {
			return killedRoot, killedDescendants, nil
		}
	}
	if rootPID <= 0 {
		return false, false, nil
	}
	err := taskkillProcessTree(rootPID)
	if err != nil {
		return false, false, err
	}
	if rootExited {
		return false, true, nil
	}
	return true, false, nil
}

func terminateWindowsJob(o *processOwnership, job windows.Handle, rootExited bool) (bool, bool, error) {
	active, queryErr := jobActiveProcesses(job)
	killedRoot := false
	killedDescendants := false
	var terminateErr error
	if active > 0 {
		if rootExited {
			killedDescendants = true
		} else {
			killedRoot = true
		}
		terminateErr = windows.TerminateJobObject(job, 1)
	}
	o.mu.Lock()
	if o.job == job {
		_ = windows.CloseHandle(job)
		o.job = 0
	}
	o.mu.Unlock()
	if terminateErr != nil {
		return killedRoot, killedDescendants, terminateErr
	}
	return killedRoot, killedDescendants, queryErr
}

func jobActiveProcesses(job windows.Handle) (uint32, error) {
	var accounting windowsJobAccounting
	err := windows.QueryInformationJobObject(
		job,
		windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&accounting)),
		uint32(unsafe.Sizeof(accounting)),
		nil,
	)
	if err != nil {
		// A valid job object cannot fail this query on supported Windows.
		return 1, nil
	}
	return accounting.ActiveProcesses, nil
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
	job := o.job
	o.job = 0
	o.mu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
	processOwnershipMu.Unlock()
}

func configureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}

func taskkillProcessTree(pid int) error {
	if pid <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	taskkill := exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	if err := taskkill.Run(); err == nil {
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Kill(); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}
	return nil
}
