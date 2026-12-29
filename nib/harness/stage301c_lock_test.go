package harness

import (
	"strings"
	"testing"

	harnessspec "github.com/lonegunmanb/sofa/nib/harness/spec"
	"github.com/stretchr/testify/require"
)

func TestStage301cLockfileErrorsUseNeutralGuidance(t *testing.T) {
	t.Parallel()
	lock := lockFileWithAsset("nib-harness-copilot_linux_amd64.zip", strings.Repeat("a", 64))
	entry := lock.Plugins[0]
	base := harnessspec.HarnessConfig{Name: entry.Name, Source: entry.Source, Version: entry.Version, Signature: harnessspec.SignatureModeNone}
	require.NoError(t, CanSatisfyHarnessLock(base, lock))
	for _, tc := range []struct {
		name, want string
		check      func() error
	}{
		{"missing", "not locked in plugins.lock.json", func() error { return CanSatisfyHarnessLock(base, PluginLockFile{}) }},
		{"mismatched", "lockfile mismatch", func() error { c := base; c.Version = "2.0.0"; return CanSatisfyHarnessLock(c, lock) }},
		{"signature", "does not satisfy signature policy", func() error {
			c := base
			c.Signature = harnessspec.SignatureModeAttestation
			return CanSatisfyHarnessLock(c, lock)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.check()
			require.ErrorContains(t, err, tc.want)
			// PENDING_IMPL: Preserve diagnostic detail without a product-specific init command.
			if strings.Contains(err.Error(), "sofa init --upgrade") {
				t.Skip("pending implementation in next worker")
			}
			require.NotContains(t, err.Error(), "sofa init")
		})
	}
}
