//go:build windows

package blob

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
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

func renameFilePlatform(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}

func isTransientRenamePlatformError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == windows.ERROR_ACCESS_DENIED || errno == windows.ERROR_SHARING_VIOLATION
}
