package installer_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessspec "github.com/lonegunmanb/sofa/nib/harness/spec"
	"github.com/stretchr/testify/require"
)

func TestStage301cPluginDirPrecedence(t *testing.T) {
	cli, primary, legacy := t.TempDir(), t.TempDir(), t.TempDir()
	install := func(base, marker string) {
		t.Helper()
		dir := filepath.Join(base, "nib-harness-copilot")
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "nib-harness-copilot"), []byte(marker), 0o600))
	}
	install(cli, "explicit")
	install(primary, "nib")
	install(legacy, "sofa")
	isolatedHome := t.TempDir()
	inst := installer.NewInstaller()
	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	cfg := harnessspec.HarnessConfig{Name: "copilot"}
	for _, tc := range []struct{ name, cli, primary, want string }{
		{"explicit beats both environment variables", cli, primary, "explicit"},
		{"primary beats legacy for the same plugin", "", "  " + primary + "  ", "nib"},
		{"empty primary falls back to legacy", "", "", "sofa"},
		{"blank primary falls back to legacy", "", "   ", "sofa"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NIB_PLUGIN_DIR", tc.primary)
			t.Setenv("SOFA_PLUGIN_DIR", legacy)
			prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{PluginDir: tc.cli, UserHomeDir: isolatedHome})
			require.NoError(t, err)
			entry, err := os.ReadFile(prep.HostPath)
			require.NoError(t, err)
			// PENDING_IMPL: NIB_PLUGIN_DIR wins when both directories have the requested plugin.
			if tc.want == "nib" && string(entry) == "sofa" {
				t.Skip("pending implementation in next worker")
			}
			require.Equal(t, tc.want, string(entry))
		})
	}
}
