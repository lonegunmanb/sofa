//go:build windows

package runtime

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// openRegularNoFollow keeps the same opener contract as the Unix build. Windows has no O_NOFOLLOW
// for regular files, so the caller still validates the resulting handle.
func openRegularNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY, 0)
}

// checkRegularSingleLink is a no-op on Windows, which has no POSIX hard-link count.
func checkRegularSingleLink(os.FileInfo) error { return nil }

// restrictHostIPCRoot installs a protected DACL granting the current user alone full access.
func restrictHostIPCRoot(dir string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return errors.New("resolve current user failed")
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return errors.New("build current-user security descriptor failed")
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return errors.New("read current-user dacl failed")
	}
	if err := windows.SetNamedSecurityInfo(
		dir,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	); err != nil {
		return errors.New("secure tool ipc directory failed")
	}
	return nil
}
