//go:build windows

package installer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestVerifiedPluginCacheEnforcesCurrentUserACL(t *testing.T) {
	t.Parallel()

	const (
		exeName = "sofa-harness-copilot.exe"
		sha     = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	dir := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, securePluginCachePath(dir, 0o700, true))
	require.NoError(t, os.WriteFile(filepath.Join(dir, verifiedMarkerFile), []byte(sha+"\n"), 0o600))
	require.NoError(t, securePluginCachePath(filepath.Join(dir, verifiedMarkerFile), 0o600, false))
	require.NoError(t, os.WriteFile(filepath.Join(dir, exeName), []byte("MZ"), 0o755))
	require.NoError(t, securePluginCachePath(filepath.Join(dir, exeName), 0o755, false))

	_, ok := isVerifiedCacheHit(dir, exeName, "windows", sha)
	require.True(t, ok)
}

func TestPluginSecurityDescriptorTrustedMatchesLocalSystemBinarySID(t *testing.T) {
	t.Parallel()

	localSystem, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	require.NoError(t, err)

	accepted, err := windows.SecurityDescriptorFromString("O:SYD:P(A;OICI;FA;;;SY)")
	require.NoError(t, err)
	assert.True(t, pluginSecurityDescriptorTrustedForSID(accepted, localSystem, true, true))

	rejected, err := windows.SecurityDescriptorFromString("O:SYD:P(A;OICI;FA;;;BU)")
	require.NoError(t, err)
	assert.False(t, pluginSecurityDescriptorTrustedForSID(rejected, localSystem, true, true))

	inheritOnly, err := windows.SecurityDescriptorFromString("O:SYD:P(A;IO;FA;;;SY)")
	require.NoError(t, err)
	assert.False(t, pluginSecurityDescriptorTrustedForSID(inheritOnly, localSystem, true, true))
}
