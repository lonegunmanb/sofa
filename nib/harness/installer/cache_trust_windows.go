//go:build windows

package installer

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func openPluginRegularNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY, 0)
}

func currentPluginCacheUserSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("get current user: %w", err)
	}
	return user.User.Sid, nil
}

func pluginPathOwnedAndControlled(path string, info os.FileInfo) bool {
	if info == nil || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return pluginPathSecurityTrusted(path, true)
}

func pluginPathOwnedAndControlledHandle(file *os.File, _ os.FileInfo) bool {
	if file == nil {
		return false
	}
	sd, err := windows.GetSecurityInfo(
		windows.Handle(file.Fd()),
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return false
	}
	return pluginSecurityDescriptorTrusted(sd, true, true)
}

func pluginPathTrustedAncestor(path string, info os.FileInfo) bool {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	return pluginPathSecurityTrusted(path, false)
}

func pluginPathSecurityTrusted(path string, requireOwnerCurrent bool) bool {
	sd, err := windows.GetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return false
	}
	return pluginSecurityDescriptorTrusted(sd, requireOwnerCurrent, requireOwnerCurrent)
}

const pluginWindowsFileWriteMask windows.ACCESS_MASK = windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER |
	windows.GENERIC_ALL | windows.GENERIC_WRITE |
	0x00000002 | 0x00000004 | 0x00000010 | 0x00000040 | 0x00000100

// pluginWindowsAncestorReplaceMask covers permissions that can delete, rename,
// or alter ACLs/ownership of an existing child entry. It excludes pure append
// bits (FILE_ADD_FILE=0x02, FILE_ADD_SUBDIRECTORY=0x04) so standard Windows
// volume roots like C:\ (which grant Authenticated Users:(AD)) remain trusted.
const pluginWindowsAncestorReplaceMask windows.ACCESS_MASK = windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER |
	windows.GENERIC_ALL | windows.GENERIC_WRITE |
	0x00000010 | 0x00000040 | 0x00000100

func pluginSecurityDescriptorTrusted(sd *windows.SECURITY_DESCRIPTOR, requireOwnerCurrent, requireCurrentWrite bool) bool {
	sid, err := currentPluginCacheUserSID()
	if err != nil {
		return false
	}
	return pluginSecurityDescriptorTrustedForSID(sd, sid, requireOwnerCurrent, requireCurrentWrite)
}

func pluginSecurityDescriptorTrustedForSID(
	sd *windows.SECURITY_DESCRIPTOR,
	sid *windows.SID,
	requireOwnerCurrent, requireCurrentWrite bool,
) bool {
	if sd == nil || sid == nil {
		return false
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PRESENT == 0 {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	writeMask := pluginWindowsAncestorReplaceMask
	if requireOwnerCurrent {
		writeMask = pluginWindowsFileWriteMask
		if !owner.Equals(sid) {
			return false
		}
	} else if !pluginTrustedWindowsOwner(owner, sid) {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return false
	}
	currentWritable, ok := pluginTrustedWindowsDACL(dacl, sid, writeMask)
	if !ok {
		return false
	}
	return !requireCurrentWrite || currentWritable
}

func pluginTrustedWindowsDACL(dacl *windows.ACL, current *windows.SID, writeMask windows.ACCESS_MASK) (bool, bool) {
	if dacl == nil || current == nil || dacl.AceCount == 0 {
		return false, false
	}
	currentWritable := false
	for i := uint16(0); i < dacl.AceCount; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil || ace == nil {
			return false, false
		}
		sid := pluginAccessAllowedACESID(ace)
		if sid == nil || !sid.IsValid() {
			return false, false
		}
		writes := ace.Mask&writeMask != 0
		inheritOnly := ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			if writes && !inheritOnly && sid.Equals(current) {
				return false, false
			}
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		default:
			return false, false
		}
		if !writes || inheritOnly {
			continue
		}
		if sid.Equals(current) {
			currentWritable = true
			continue
		}
		if !pluginTrustedWindowsWriterSID(sid) {
			return false, false
		}
	}
	return currentWritable, true
}

func pluginAccessAllowedACESID(ace *windows.ACCESS_ALLOWED_ACE) *windows.SID {
	const sidHeaderSize = 8
	if ace == nil || ace.Header.AceSize < 8+sidHeaderSize {
		return nil
	}
	raw := unsafe.Slice((*byte)(unsafe.Pointer(ace)), int(ace.Header.AceSize)) //nolint:gosec // G103: GetAce returns a pointer to an ACE of AceSize bytes within the ACL.
	if len(raw) < 8+sidHeaderSize || raw[8] != 1 {
		return nil
	}
	sidLen := sidHeaderSize + 4*int(raw[9])
	if sidLen > len(raw)-8 {
		return nil
	}
	return (*windows.SID)(unsafe.Pointer(&ace.SidStart)) //nolint:gosec // G103: GetAce returns the ACE header followed by its embedded SID at SidStart per the Win32 ACCESS_ALLOWED_ACE layout.
}

func pluginTrustedWindowsOwner(owner, current *windows.SID) bool {
	if owner == nil {
		return false
	}
	if current != nil && owner.Equals(current) {
		return true
	}
	return pluginTrustedWindowsWriterSID(owner)
}

func pluginTrustedWindowsWriterSID(sid *windows.SID) bool {
	if sid == nil {
		return false
	}
	if sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return true
	}
	if sid.String() == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" {
		return true
	}
	return false
}

func securePluginCachePath(path string, _ os.FileMode, isDir bool) error {
	sid, err := currentPluginCacheUserSID()
	if err != nil {
		return err
	}
	flags := ""
	if isDir {
		flags = "OICI"
	}
	descriptor, err := windows.SecurityDescriptorFromString(
		fmt.Sprintf("D:P(A;%s;FA;;;%s)", flags, sid.String()),
	)
	if err != nil {
		return fmt.Errorf("build current-user security descriptor: %w", err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return fmt.Errorf("read current-user dacl: %w", err)
	}
	if dacl == nil {
		return errors.New("current-user dacl is empty")
	}
	if err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	); err != nil {
		return fmt.Errorf("set current-user dacl: %w", err)
	}
	return nil
}
