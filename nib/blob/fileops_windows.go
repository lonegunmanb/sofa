//go:build windows

package blob

import (
	"errors"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// Bounded rename retry budget for transient Windows sharing violations raised by
// handles opened outside this package (for example an antivirus scanner or a test
// helper that used os.Open without FILE_SHARE_DELETE).
const (
	renameMaxAttempts    = 20
	renameInitialBackoff = 2 * time.Millisecond
	renameMaxBackoff     = 25 * time.Millisecond
)

// openBlobFile opens path for reading while allowing concurrent rename and
// delete. Go's os.Open on Windows only requests FILE_SHARE_READ|FILE_SHARE_WRITE,
// so a Put that atomically replaces the file fails with "Access is denied" until
// every reader closes. FILE_SHARE_DELETE lets the replacement succeed while the
// reader keeps streaming the old file contents.
func openBlobFile(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := windows.CreateFile(
		name,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

// renameFile atomically replaces newpath with oldpath, retrying briefly when
// Windows reports a sharing violation from a handle that does not allow delete.
func renameFile(oldpath, newpath string) error {
	var err error
	backoff := renameInitialBackoff
	for attempt := 0; attempt < renameMaxAttempts; attempt++ {
		err = os.Rename(oldpath, newpath)
		if err == nil {
			return nil
		}
		if !isTransientSharingError(err) || attempt == renameMaxAttempts-1 {
			return err
		}
		time.Sleep(backoff)
		backoff *= 2
		if backoff > renameMaxBackoff {
			backoff = renameMaxBackoff
		}
	}
	return err
}

func isTransientSharingError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == windows.ERROR_ACCESS_DENIED || errno == windows.ERROR_SHARING_VIOLATION
}
