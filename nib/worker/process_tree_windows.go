//go:build windows

package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

type helperProcessTree struct {
	mu  sync.Mutex
	pid int
	job windows.Handle
}

func (t *helperProcessTree) kill() {
	if t == nil {
		return
	}
	t.mu.Lock()
	pid := t.pid
	job := t.job
	t.mu.Unlock()
	if job != 0 {
		if err := windows.TerminateJobObject(job, 1); err == nil {
			return
		}
	}
	if pid > 0 {
		if err := taskkillHelperTree(pid); err != nil {
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Kill()
			}
		}
	}
}

func (t *helperProcessTree) close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	job := t.job
	t.job = 0
	t.mu.Unlock()
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}

type helperProcessHandle struct {
	proc windows.Handle
	tree *helperProcessTree
	mu   sync.Mutex
	done bool
}

func (h *helperProcessHandle) Wait() error {
	if h == nil || h.proc == 0 {
		return errors.New("helper process handle is unavailable")
	}
	event, err := windows.WaitForSingleObject(h.proc, windows.INFINITE)
	if err != nil {
		return err
	}
	if event != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("unexpected helper wait result %d", event)
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(h.proc, &exitCode); err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("exit status %d", exitCode)
	}
	return nil
}

func (h *helperProcessHandle) Kill() error {
	if h == nil || h.proc == 0 {
		return nil
	}
	return windows.TerminateProcess(h.proc, 1)
}

func (h *helperProcessHandle) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done {
		return
	}
	h.done = true
	if h.proc != 0 {
		_ = windows.CloseHandle(h.proc)
		h.proc = 0
	}
}

func (h *helperProcessHandle) Tree() *helperProcessTree {
	if h == nil {
		return nil
	}
	return h.tree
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
	resolved, err := exec.LookPath(binary)
	if err != nil {
		return nil, fmt.Errorf("resolve helper executable: %w", err)
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}
	jobOwned := true
	defer func() {
		if jobOwned {
			_ = windows.CloseHandle(job)
		}
	}()
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		return nil, fmt.Errorf("configure job object: %w", err)
	}
	envBlock, err := createWindowsEnvBlock(env)
	if err != nil {
		return nil, err
	}
	appName, err := windows.UTF16PtrFromString(resolved)
	if err != nil {
		return nil, err
	}
	commandLine, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{binary}, args...)))
	if err != nil {
		return nil, err
	}
	handles := []windows.Handle{
		windows.Handle(stdin.Fd()),
		windows.Handle(stdout.Fd()),
		windows.Handle(stderr.Fd()),
	}
	for _, handle := range handles {
		if err := windows.SetHandleInformation(handle, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			return nil, fmt.Errorf("mark helper pipe inheritable: %w", err)
		}
	}
	attributeList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, err
	}
	defer attributeList.Delete()
	if err := attributeList.Update(
		windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&handles[0]),
		uintptr(len(handles))*unsafe.Sizeof(handles[0]),
	); err != nil {
		return nil, fmt.Errorf("configure helper handle list: %w", err)
	}
	startup := &windows.StartupInfoEx{
		StartupInfo: windows.StartupInfo{
			Cb:        uint32(unsafe.Sizeof(windows.StartupInfoEx{})),
			Flags:     windows.STARTF_USESTDHANDLES,
			StdInput:  handles[0],
			StdOutput: handles[1],
			StdErr:    handles[2],
		},
		ProcThreadAttributeList: attributeList.List(),
	}
	var processInfo windows.ProcessInformation
	flags := uint32(
		windows.CREATE_SUSPENDED |
			windows.CREATE_NEW_PROCESS_GROUP |
			windows.CREATE_UNICODE_ENVIRONMENT |
			windows.EXTENDED_STARTUPINFO_PRESENT,
	)
	if err := windows.CreateProcess(
		appName,
		commandLine,
		nil,
		nil,
		true,
		flags,
		&envBlock[0],
		nil,
		&startup.StartupInfo,
		&processInfo,
	); err != nil {
		return nil, fmt.Errorf("create process: %w", err)
	}
	runtime.KeepAlive(handles)
	launched := false
	defer func() {
		if launched {
			return
		}
		_ = windows.TerminateProcess(processInfo.Process, 1)
		_ = windows.CloseHandle(processInfo.Thread)
		_ = windows.CloseHandle(processInfo.Process)
	}()
	if err := helperLaunchFailure(helperLaunchStageAttach); err != nil {
		return nil, err
	}
	if err := windows.AssignProcessToJobObject(job, processInfo.Process); err != nil {
		return nil, fmt.Errorf("assign helper to job object: %w", err)
	}
	if err := helperLaunchFailure(helperLaunchStageResume); err != nil {
		return nil, err
	}
	if _, err := windows.ResumeThread(processInfo.Thread); err != nil {
		return nil, fmt.Errorf("resume helper process: %w", err)
	}
	_ = windows.CloseHandle(processInfo.Thread)
	launched = true
	jobOwned = false
	return &helperProcessHandle{
		proc: processInfo.Process,
		tree: &helperProcessTree{pid: int(processInfo.ProcessId), job: job},
	}, nil
}

func createWindowsEnvBlock(env []string) ([]uint16, error) {
	if len(env) == 0 {
		return []uint16{0, 0}, nil
	}
	entries := append([]string(nil), env...)
	sort.SliceStable(entries, func(i, j int) bool {
		return strings.ToUpper(windowsEnvKey(entries[i])) < strings.ToUpper(windowsEnvKey(entries[j]))
	})
	block := make([]uint16, 0, len(entries)*32)
	for _, entry := range entries {
		if strings.ContainsRune(entry, 0) {
			return nil, errors.New("environment entry contains a NUL byte")
		}
		block = append(block, utf16.Encode([]rune(entry))...)
		block = append(block, 0)
	}
	block = append(block, 0)
	return block, nil
}

func windowsEnvKey(entry string) string {
	if index := strings.IndexByte(entry, '='); index >= 0 {
		return entry[:index]
	}
	return entry
}

func taskkillHelperTree(pid int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	if err := cmd.Run(); err == nil {
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}
