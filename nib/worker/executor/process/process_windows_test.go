//go:build windows

package process

import (
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	if pid <= 0 {
		t.Fatalf("invalid pid %d", pid)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		gone, err := waitProcessHandleGone(pid, deadline)
		if err != nil {
			t.Fatalf("inspect process %d: %v", pid, err)
		}
		if gone {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("process %d is still running", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitProcessHandleGone(pid int, deadline time.Time) (bool, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return true, nil
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	remaining := time.Until(deadline)
	if remaining < 0 {
		remaining = 0
	}
	event, err := windows.WaitForSingleObject(handle, uint32(remaining/time.Millisecond))
	if err != nil {
		return false, err
	}
	return event == windows.WAIT_OBJECT_0, nil
}
