package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveNerdctlVolumeStoreConfig_TOMLAndEnvPrecedence(t *testing.T) {
	t.Setenv("ROOTLESSKIT_STATE_DIR", "")
	t.Setenv("CONTAINERD_ADDRESS", "")
	t.Setenv("CONTAINERD_NAMESPACE", "")

	tomlPath := filepath.Join(t.TempDir(), "nerdctl.toml")
	require.NoError(t, os.WriteFile(tomlPath, []byte(
		"address = \"/run/custom/containerd.sock\"\n"+
			"namespace = \"sofa-production-workers\"\n"+
			"data_root = \"/mnt/worker-storage/production/region-a/container-runtime/persistent/nerdctl\"\n",
	), 0o600))
	t.Setenv("NERDCTL_TOML", tomlPath)

	cfg, err := ResolveNerdctlVolumeStoreConfig()
	require.NoError(t, err)
	assert.Equal(t, "/mnt/worker-storage/production/region-a/container-runtime/persistent/nerdctl", cfg.DataRoot)
	assert.Equal(t, "sofa-production-workers", cfg.Namespace)
	assert.Equal(t, "/run/custom/containerd.sock", cfg.Address)

	t.Setenv("CONTAINERD_ADDRESS", "unix:///run/env/containerd.sock")
	t.Setenv("CONTAINERD_NAMESPACE", "env-namespace")
	cfg, err = ResolveNerdctlVolumeStoreConfig()
	require.NoError(t, err)
	assert.Equal(t, "/mnt/worker-storage/production/region-a/container-runtime/persistent/nerdctl", cfg.DataRoot,
		"nerdctl has no env override for data_root")
	assert.Equal(t, "env-namespace", cfg.Namespace)
	assert.Equal(t, "unix:///run/env/containerd.sock", cfg.Address)
}

func TestResolveNerdctlVolumeStoreConfig_MalformedRelevantKeyFailsClosed(t *testing.T) {
	t.Setenv("ROOTLESSKIT_STATE_DIR", "")
	tomlPath := filepath.Join(t.TempDir(), "nerdctl.toml")
	require.NoError(t, os.WriteFile(tomlPath, []byte("data_root = 123\n"), 0o600))
	t.Setenv("NERDCTL_TOML", tomlPath)

	_, err := ResolveNerdctlVolumeStoreConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "data_root")
}

func TestResolveNerdctlVolumeStoreConfig_QuotedKeys(t *testing.T) {
	t.Setenv("ROOTLESSKIT_STATE_DIR", "")
	t.Setenv("CONTAINERD_ADDRESS", "")
	t.Setenv("CONTAINERD_NAMESPACE", "")

	tomlPath := filepath.Join(t.TempDir(), "nerdctl.toml")
	require.NoError(t, os.WriteFile(tomlPath, []byte(
		"\"data_root\" = \"/mnt/worker-storage/production/region-a/container-runtime/persistent/nerdctl\"\n"+
			"'namespace' = \"sofa-production-workers\"\n"+
			"\"address\" = \"/run/quoted/containerd.sock\"\n",
	), 0o600))
	t.Setenv("NERDCTL_TOML", tomlPath)

	cfg, err := ResolveNerdctlVolumeStoreConfig()
	require.NoError(t, err)
	assert.Equal(t, "/mnt/worker-storage/production/region-a/container-runtime/persistent/nerdctl", cfg.DataRoot)
	assert.Equal(t, "sofa-production-workers", cfg.Namespace)
	assert.Equal(t, "/run/quoted/containerd.sock", cfg.Address)
}

func TestNerdctlConfig_RootlessDefaults(t *testing.T) {
	t.Setenv("NERDCTL_TOML", "")
	t.Setenv("XDG_CONFIG_HOME", "/xdg-config")
	t.Setenv("XDG_DATA_HOME", "/xdg-data")

	cfgPath, err := nerdctlTOMLPath(true)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/xdg-config", "nerdctl", "nerdctl.toml"), cfgPath)

	dataRoot, err := defaultNerdctlDataRoot(true)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/xdg-data", "nerdctl"), dataRoot)

	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", "/home/worker")
	cfgPath, err = nerdctlTOMLPath(true)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/home/worker", ".config", "nerdctl", "nerdctl.toml"), cfgPath)
	dataRoot, err = defaultNerdctlDataRoot(true)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/home/worker", ".local", "share", "nerdctl"), dataRoot)

	t.Setenv("HOME", "")
	_, err = nerdctlTOMLPath(true)
	require.Error(t, err)
	_, err = defaultNerdctlDataRoot(true)
	require.Error(t, err)
}

func TestNerdctlConfig_RootfulDefaults(t *testing.T) {
	t.Setenv("NERDCTL_TOML", "")
	cfgPath, err := nerdctlTOMLPath(false)
	require.NoError(t, err)
	assert.Equal(t, "/etc/nerdctl/nerdctl.toml", cfgPath)

	dataRoot, err := defaultNerdctlDataRoot(false)
	require.NoError(t, err)
	assert.Equal(t, "/var/lib/nerdctl", dataRoot)
}

func TestNerdctlVolumeStoreConfig_ConfiguredBackingPath(t *testing.T) {
	addressPath := filepath.Join(t.TempDir(), "containerd.sock")
	require.NoError(t, os.WriteFile(addressPath, nil, 0o600))
	resolvedAddress, err := filepath.EvalSymlinks(addressPath)
	require.NoError(t, err)
	sum := sha256.Sum256([]byte(resolvedAddress))
	addressHash := hex.EncodeToString(sum[:])[:8]

	cfg := sandboxspec.NerdctlVolumeStoreConfig{
		DataRoot:  "/mnt/worker-storage/production/region-a/container-runtime/persistent/nerdctl",
		Namespace: "sofa-production-workers",
		Address:   addressPath,
	}
	volumeName := "sofa-node-issue16701-sock"
	assert.Equal(t,
		filepath.ToSlash(filepath.Join(cfg.DataRoot, addressHash, "volumes", cfg.Namespace, volumeName, "_data")),
		cfg.NamedVolumeMountPath(volumeName),
	)
}
