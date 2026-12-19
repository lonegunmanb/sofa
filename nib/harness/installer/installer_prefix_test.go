package installer_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness"
	"github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessspec "github.com/lonegunmanb/sofa/nib/harness/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalPluginDiscoveryNibPrefixPreference(t *testing.T) {
	t.Parallel()
	inst := installer.NewInstaller()
	cfg := harnessspec.HarnessConfig{Name: "copilot"}
	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	noEnv := func(string) (string, bool) { return "", false }

	t.Run("nib preferred over legacy when both exist", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		writeLocalEntrypoint(t, filepath.Join(base, "sofa-harness-copilot", "linux_amd64"), "sofa-harness-copilot")
		nibPath := writeLocalEntrypoint(t, filepath.Join(base, "nib-harness-copilot", "linux_amd64"), "nib-harness-copilot")

		prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{PluginDir: base, LookupEnv: noEnv})
		require.NoError(t, err)
		assert.Equal(t, nibPath, prep.HostPath)
		assert.Equal(t, "/.sofa/harness/nib-harness-copilot", prep.ContainerPath)
	})

	t.Run("legacy fallback still resolves", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		legacyPath := writeLocalEntrypoint(t, filepath.Join(base, "sofa-harness-copilot", "linux_amd64"), "sofa-harness-copilot")

		prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{PluginDir: base, LookupEnv: noEnv})
		require.NoError(t, err)
		assert.Equal(t, legacyPath, prep.HostPath)
		assert.Equal(t, "/.sofa/harness/sofa-harness-copilot", prep.ContainerPath)
	})

	t.Run("custom binary prefix resolves", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		customPath := writeLocalEntrypoint(t, filepath.Join(base, "custom-harness-copilot", "linux_amd64"), "custom-harness-copilot")

		prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
			PluginDir:    base,
			LookupEnv:    noEnv,
			BinaryPrefix: "custom-harness-",
		})
		require.NoError(t, err)
		assert.Equal(t, customPath, prep.HostPath)
		assert.Equal(t, "/.sofa/harness/custom-harness-copilot", prep.ContainerPath)
	})
}

func TestRemotePluginNibPrefixExtractAndCacheHit(t *testing.T) {
	t.Parallel()
	inst := installer.NewInstaller()
	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	cfg := newRemotePluginConfig("copilot", "1.2.3")
	zipBytes := buildTestZip(t, []zipEntrySpec{
		{name: "nib-harness-copilot", data: []byte("#!/bin/sh\n"), mode: 0o755},
		{name: "lib/helper.txt", data: []byte("ok"), mode: 0o644},
	})
	sum := sha256.Sum256(zipBytes)
	digest := hex.EncodeToString(sum[:])
	lock := harness.PluginLockFile{
		FormatVersion: harness.LockFormatVersion,
		Plugins: []harness.PluginLockEntry{{
			Name:              cfg.Name,
			Source:            cfg.Source,
			Version:           cfg.Version,
			VerifiedSignature: "none",
			Assets: map[string]harness.PluginAsset{
				"linux_amd64": {Filename: "nib-harness-copilot_linux_amd64.zip", SHA256: digest},
			},
		}},
	}

	t.Run("extracts nib asset from archive", func(t *testing.T) {
		t.Parallel()
		prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
			CacheRoot: t.TempDir(),
			LockFile:  lock,
			ReleaseFetcher: &fakeReleaseFetcher{assets: map[string][]byte{
				"github.com/org/sofa-harness-copilot@v1.2.3/nib-harness-copilot_linux_amd64.zip": zipBytes,
			}},
		})
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(prep.HostDir, "nib-harness-copilot"), prep.HostPath)
		assert.Equal(t, "/.sofa/harness/nib-harness-copilot", prep.ContainerPath)
	})

	t.Run("nib cache hit avoids fetch and beats legacy entrypoint", func(t *testing.T) {
		t.Parallel()
		cacheRoot := t.TempDir()
		cacheDir := filepath.Join(cacheRoot, "github.com", "org", "sofa-harness-copilot", "1.2.3", "linux_amd64")
		require.NoError(t, os.MkdirAll(cacheDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ".verified.sha256"), []byte(digest+"\n"), 0o644))
		writeLocalEntrypoint(t, cacheDir, "sofa-harness-copilot")
		nibPath := writeLocalEntrypoint(t, cacheDir, "nib-harness-copilot")

		prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
			CacheRoot:      cacheRoot,
			LockFile:       lock,
			ReleaseFetcher: &fakeReleaseFetcher{},
		})
		require.NoError(t, err)
		assert.Equal(t, nibPath, prep.HostPath)
		assert.Equal(t, "/.sofa/harness/nib-harness-copilot", prep.ContainerPath)
	})
}

func TestRemotePluginCustomPrefixLockAndInstall(t *testing.T) {
	t.Parallel()
	const customPrefix = "custom-harness-"
	inst := installer.NewInstaller()
	cfg := newRemotePluginConfig("demo", "1.2.3")
	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	zipBytes := buildTestZip(t, []zipEntrySpec{
		{name: customPrefix + "demo", data: []byte("#!/bin/sh\nexit 0\n"), mode: 0o755},
	})
	sum := sha256.Sum256(zipBytes)
	filename := customPrefix + "demo_linux_amd64.zip"
	assetKey := cfg.Source + "@v" + cfg.Version + "/" + filename
	lock := harness.PluginLockFile{
		FormatVersion: harness.LockFormatVersion,
		Plugins: []harness.PluginLockEntry{{
			Name:              cfg.Name,
			Source:            cfg.Source,
			Version:           cfg.Version,
			VerifiedSignature: "none",
			Assets: map[string]harness.PluginAsset{
				"linux_amd64": {Filename: filename, SHA256: hex.EncodeToString(sum[:])},
			},
		}},
	}
	noEnv := func(string) (string, bool) { return "", false }

	for _, mode := range []string{"single", "list"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			opts := installer.ResolveOptions{
				CacheRoot:      t.TempDir(),
				LockFile:       lock,
				ReleaseFetcher: &fakeReleaseFetcher{assets: map[string][]byte{assetKey: zipBytes}},
				LookupEnv:      noEnv,
			}
			if mode == "single" {
				opts.BinaryPrefix = customPrefix
			} else {
				opts.BinaryPrefixes = []string{customPrefix}
			}
			prepared, err := inst.Prepare(t.Context(), cfg, platform, opts)
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(prepared.HostDir, customPrefix+"demo"), prepared.HostPath)
			assert.Equal(t, "/.sofa/harness/"+customPrefix+"demo", prepared.ContainerPath)

			cached, err := inst.Prepare(t.Context(), cfg, platform, opts)
			require.NoError(t, err)
			assert.Equal(t, prepared.HostPath, cached.HostPath)
		})
	}

	t.Run("default prefixes reject unconfigured custom archive", func(t *testing.T) {
		t.Parallel()
		_, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
			CacheRoot:      t.TempDir(),
			LockFile:       lock,
			ReleaseFetcher: &fakeReleaseFetcher{assets: map[string][]byte{assetKey: zipBytes}},
			LookupEnv:      noEnv,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), customPrefix+"demo_linux_amd64.zip")
	})
}
