//go:build windows

package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func applyTestDACL(t *testing.T, path, sddl string) {
	t.Helper()
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	require.NoError(t, err)
	dacl, _, err := descriptor.DACL()
	require.NoError(t, err)
	require.NotNil(t, dacl)
	require.NoError(t, windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	))
}

func TestWindowsCompilerCacheTrustValidatesOwnerAndExclusiveDACL(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, secureCachePath(dir, compilerCacheRootMode, true))
	info, err := os.Lstat(dir)
	require.NoError(t, err)
	assert.True(t, pathOwnedAndControlled(dir, info))
	assert.True(t, pathTrustedAncestor(dir, info))

	// A protected DACL that grants write access to an unprivileged group must be rejected.
	applyTestDACL(t, dir, "D:P(A;OICI;FA;;;BU)")
	info, err = os.Lstat(dir)
	require.NoError(t, err)
	assert.False(t, pathOwnedAndControlled(dir, info))
	assert.False(t, pathTrustedAncestor(dir, info))

	// The installer-secured current-user DACL is accepted again, and descendant files inherit
	// the current-user full-control ACE while ownership remains with the current account.
	require.NoError(t, secureCachePath(dir, compilerCacheRootMode, true))
	child := filepath.Join(dir, "tool.exe")
	require.NoError(t, os.WriteFile(child, []byte("binary"), 0o600))
	require.NoError(t, secureCachePath(child, 0o755, false))
	childInfo, err := os.Lstat(child)
	require.NoError(t, err)
	assert.True(t, pathOwnedAndControlled(child, childInfo))
}

func TestWindowsCompilerCacheTrustSyntheticDescriptors(t *testing.T) {
	t.Parallel()

	localSystem, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	require.NoError(t, err)
	current := mustCurrentUserSID(t)

	t.Run("LocalSystem owner and SDDL SY full-control ACE are accepted", func(t *testing.T) {
		descriptor, err := windows.SecurityDescriptorFromString("O:SYD:P(A;OICI;FA;;;SY)")
		require.NoError(t, err)
		assert.True(t, securityDescriptorTrustedForSID(descriptor, localSystem, true, true))
		assert.True(t, securityDescriptorTrustedForSID(descriptor, localSystem, false, true))
	})

	t.Run("non-current owner is rejected", func(t *testing.T) {
		descriptor, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:BUD:P(A;OICI;FA;;;%s)", current.String()))
		require.NoError(t, err)
		assert.False(t, securityDescriptorTrustedForSID(descriptor, current, true, true))
	})

	t.Run("inherit-only ACE does not grant current-object write", func(t *testing.T) {
		descriptor, err := windows.SecurityDescriptorFromString("O:SYD:P(A;IO;FA;;;SY)")
		require.NoError(t, err)
		assert.False(t, securityDescriptorTrustedForSID(descriptor, localSystem, true, true))
		assert.True(t, securityDescriptorTrustedForSID(descriptor, localSystem, true, false))
	})

	t.Run("untrusted writable group is rejected", func(t *testing.T) {
		descriptor, err := windows.SecurityDescriptorFromString("O:SYD:P(A;OICI;FA;;;BU)")
		require.NoError(t, err)
		assert.False(t, securityDescriptorTrustedForSID(descriptor, localSystem, true, true))
	})

	t.Run("deny write overrides allowed write for current account", func(t *testing.T) {
		descriptor, err := windows.SecurityDescriptorFromString("O:SYD:P(D;;FA;;;SY)(A;;FA;;;SY)")
		require.NoError(t, err)
		assert.False(t, securityDescriptorTrustedForSID(descriptor, localSystem, true, true))
	})
}

func mustCurrentUserSID(t *testing.T) *windows.SID {
	t.Helper()
	sid, err := currentCacheUserSID()
	require.NoError(t, err)
	return sid
}
