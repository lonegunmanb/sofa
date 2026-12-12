package installer_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/harness"
	"github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessspec "github.com/lonegunmanb/sofa/nib/harness/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeReleaseFetcher struct {
	mu     sync.Mutex
	assets map[string][]byte
	err    error
	calls  int
	tokens []string
}

func (f *fakeReleaseFetcher) FetchReleaseAsset(_ context.Context, host, owner, repo, tag, filename, token string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.tokens = append(f.tokens, token)
	if f.err != nil {
		return nil, f.err
	}
	key := fmt.Sprintf("%s/%s/%s@%s/%s", host, owner, repo, tag, filename)
	data, ok := f.assets[key]
	if !ok {
		return nil, fmt.Errorf("asset %q not found", key)
	}
	return data, nil
}

func TestPlatformKeyAndValidate(t *testing.T) {
	t.Parallel()

	p := installer.Platform{OS: "linux", Arch: "amd64"}
	assert.Equal(t, "linux_amd64", p.Key())
	require.NoError(t, p.Validate())

	for _, supported := range []installer.Platform{
		{OS: "linux", Arch: "arm64"},
		{OS: "darwin", Arch: "amd64"},
		{OS: "darwin", Arch: "arm64"},
		{OS: "windows", Arch: "amd64"},
		{OS: "windows", Arch: "arm64"},
	} {
		require.NoError(t, supported.Validate(), "expected %+v to be supported", supported)
		assert.Equal(t, supported.OS+"_"+supported.Arch, supported.Key())
	}

	for _, bad := range []installer.Platform{
		{OS: "linux", Arch: ""},
		{OS: "linux", Arch: "386"},
		{OS: "", Arch: "amd64"},
		{OS: "freebsd", Arch: "amd64"},
	} {
		assert.Error(t, bad.Validate(), "expected error for %+v", bad)
	}

	badOS := installer.Platform{OS: "plan9", Arch: "amd64"}.Validate()
	require.Error(t, badOS)
	for _, want := range []string{"linux", "darwin", "windows", "plan9"} {
		assert.Contains(t, badOS.Error(), want)
	}

	badArch := installer.Platform{OS: "linux", Arch: "riscv64"}.Validate()
	require.Error(t, badArch)
	for _, want := range []string{"amd64", "arm64", "riscv64"} {
		assert.Contains(t, badArch.Error(), want)
	}
}

func writeLocalEntrypoint(t *testing.T, dir, name string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte("binary"), 0o644))
	return path
}

func TestPrepareLocalPluginWindowsEntrypoints(t *testing.T) {
	t.Parallel()

	inst := installer.NewInstaller()
	cfg := harnessspec.HarnessConfig{Name: "copilot"}
	platform := installer.Platform{OS: "windows", Arch: "amd64"}
	noEnv := func(string) (string, bool) { return "", false }

	t.Run("exe entrypoint", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		exePath := writeLocalEntrypoint(t, filepath.Join(base, "sofa-harness-copilot", "windows_amd64"), "sofa-harness-copilot.exe")

		prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{PluginDir: base, LookupEnv: noEnv})
		require.NoError(t, err)
		assert.Equal(t, "copilot", prep.Name)
		assert.Equal(t, exePath, prep.HostPath)
		assert.Equal(t, filepath.Dir(exePath), prep.HostDir)
		assert.Equal(t, "/.sofa/harness/sofa-harness-copilot.exe", prep.ContainerPath)

		if runtime.GOOS != "windows" {
			// Windows entrypoints must not be chmod-ed; prove the mode survives untouched.
			require.NoError(t, os.Chmod(exePath, 0o600))
			_, err = inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{PluginDir: base, LookupEnv: noEnv})
			require.NoError(t, err)
			info, statErr := os.Stat(exePath)
			require.NoError(t, statErr)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
	})

	t.Run("cmd entrypoint", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		cmdPath := writeLocalEntrypoint(t, filepath.Join(base, "sofa-harness-copilot"), "sofa-harness-copilot.cmd")

		prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{PluginDir: base, LookupEnv: noEnv})
		require.NoError(t, err)
		assert.Equal(t, cmdPath, prep.HostPath)
		assert.Equal(t, "/.sofa/harness/sofa-harness-copilot.cmd", prep.ContainerPath)
	})

	t.Run("exe preferred over cmd and bare name", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		dir := filepath.Join(base, "sofa-harness-copilot")
		exePath := writeLocalEntrypoint(t, dir, "sofa-harness-copilot.exe")
		writeLocalEntrypoint(t, dir, "sofa-harness-copilot.cmd")
		writeLocalEntrypoint(t, dir, "sofa-harness-copilot")

		prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{PluginDir: base, LookupEnv: noEnv})
		require.NoError(t, err)
		assert.Equal(t, exePath, prep.HostPath)
	})
}

func TestPrepareLocalPluginWindowsRejectsNonRegularEntrypoints(t *testing.T) {
	t.Parallel()

	inst := installer.NewInstaller()
	cfg := harnessspec.HarnessConfig{Name: "copilot"}
	platform := installer.Platform{OS: "windows", Arch: "amd64"}
	noEnv := func(string) (string, bool) { return "", false }

	t.Run("directory named exe rejected", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(base, "sofa-harness-copilot", "sofa-harness-copilot.exe"), 0o755))

		_, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{PluginDir: base, LookupEnv: noEnv})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "regular file")
	})

	t.Run("symlinked exe rejected and lower tier still resolves", func(t *testing.T) {
		t.Parallel()
		target := filepath.Join(t.TempDir(), "real-binary")
		require.NoError(t, os.WriteFile(target, []byte("bin"), 0o755))

		linkBase := t.TempDir()
		linkPath := filepath.Join(linkBase, "sofa-harness-copilot", "sofa-harness-copilot.exe")
		require.NoError(t, os.MkdirAll(filepath.Dir(linkPath), 0o755))
		if err := os.Symlink(target, linkPath); err != nil {
			t.Skipf("symlink creation not permitted on this host: %v", err)
		}

		// The symlinked candidate is rejected outright rather than silently skipped.
		_, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{PluginDir: linkBase, LookupEnv: noEnv})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "regular file")

		// A lower-precedence tier with a regular file still resolves normally.
		fallbackBase := t.TempDir()
		fallbackPath := writeLocalEntrypoint(t, filepath.Join(fallbackBase, ".sofa", "plugins", "sofa-harness-copilot"), "sofa-harness-copilot.exe")
		prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
			PluginDir:   filepath.Join(t.TempDir(), "missing"),
			WorkingDir:  fallbackBase,
			LookupEnv:   noEnv,
			UserHomeDir: t.TempDir(),
		})
		require.NoError(t, err)
		assert.Equal(t, fallbackPath, prep.HostPath)
	})
}

func newRemotePluginConfig(name, version string) harnessspec.HarnessConfig {
	return harnessspec.HarnessConfig{
		Name:      name,
		Source:    "github.com/org/sofa-harness-" + name,
		Version:   version,
		Signature: harnessspec.SignatureModeNone,
	}
}

// newRemotePluginLock builds a fresh lock file so parallel subtests never share the Assets map.
func newRemotePluginLock(cfg harnessspec.HarnessConfig, platformKey, assetName, digest string) harness.PluginLockFile {
	return harness.PluginLockFile{
		FormatVersion: harness.LockFormatVersion,
		Plugins: []harness.PluginLockEntry{
			{
				Name:              cfg.Name,
				Source:            cfg.Source,
				Version:           cfg.Version,
				VerifiedSignature: "none",
				Assets: map[string]harness.PluginAsset{
					platformKey: {Filename: assetName, SHA256: digest},
					// Lock validation requires a Linux baseline asset alongside host-only entries.
					"linux_amd64": {Filename: "sofa-harness-" + cfg.Name + "_linux_amd64.zip", SHA256: digest},
				},
			},
		},
	}
}

const fixtureDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestPrepareRemotePluginWindowsEntrypoints(t *testing.T) {
	t.Parallel()

	inst := installer.NewInstaller()
	cfg := newRemotePluginConfig("copilot", "1.2.3")
	lock := newRemotePluginLock(cfg, "windows_amd64", "sofa-harness-copilot_windows_amd64.zip", fixtureDigest)

	t.Run("verified cache hit resolves exe without fetching", func(t *testing.T) {
		t.Parallel()
		cacheRoot := t.TempDir()
		cacheDir := filepath.Join(cacheRoot, "github.com", "org", "sofa-harness-copilot", "1.2.3", "windows_amd64")
		require.NoError(t, os.MkdirAll(cacheDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ".verified.sha256"), []byte(fixtureDigest+"\n"), 0o644))
		cachedExe := filepath.Join(cacheDir, "sofa-harness-copilot.exe")
		require.NoError(t, os.WriteFile(cachedExe, []byte("MZ"), 0o644))

		prep, err := inst.Prepare(t.Context(), cfg, installer.Platform{OS: "windows", Arch: "amd64"}, installer.ResolveOptions{
			CacheRoot:      cacheRoot,
			LockFile:       lock,
			ReleaseFetcher: &fakeReleaseFetcher{err: errors.New("cache hit must not fetch")},
		})
		require.NoError(t, err)
		assert.Equal(t, cachedExe, prep.HostPath)
		assert.Equal(t, cacheDir, prep.HostDir)
		assert.Equal(t, "/.sofa/harness/sofa-harness-copilot.exe", prep.ContainerPath)
	})

	t.Run("verified cache hit resolves cmd without fetching", func(t *testing.T) {
		t.Parallel()
		cacheRoot := t.TempDir()
		cacheDir := filepath.Join(cacheRoot, "github.com", "org", "sofa-harness-copilot", "1.2.3", "windows_amd64")
		require.NoError(t, os.MkdirAll(cacheDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ".verified.sha256"), []byte(fixtureDigest), 0o644))
		cachedCmd := filepath.Join(cacheDir, "sofa-harness-copilot.cmd")
		require.NoError(t, os.WriteFile(cachedCmd, []byte("@echo off"), 0o644))

		prep, err := inst.Prepare(t.Context(), cfg, installer.Platform{OS: "windows", Arch: "amd64"}, installer.ResolveOptions{
			CacheRoot:      cacheRoot,
			LockFile:       lock,
			ReleaseFetcher: &fakeReleaseFetcher{err: errors.New("cache hit must not fetch")},
		})
		require.NoError(t, err)
		assert.Equal(t, cachedCmd, prep.HostPath)
		assert.Equal(t, "/.sofa/harness/sofa-harness-copilot.cmd", prep.ContainerPath)
	})

	t.Run("cache hit with symlinked exe is not trusted", func(t *testing.T) {
		t.Parallel()
		cacheRoot := t.TempDir()
		cacheDir := filepath.Join(cacheRoot, "github.com", "org", "sofa-harness-copilot", "1.2.3", "windows_amd64")
		require.NoError(t, os.MkdirAll(cacheDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ".verified.sha256"), []byte(fixtureDigest), 0o644))
		target := filepath.Join(t.TempDir(), "evil")
		require.NoError(t, os.WriteFile(target, []byte("MZ"), 0o755))
		if err := os.Symlink(target, filepath.Join(cacheDir, "sofa-harness-copilot.exe")); err != nil {
			t.Skipf("symlink creation not permitted on this host: %v", err)
		}

		// The hit is invalidated, so the (failing) fetcher is consulted instead.
		_, err := inst.Prepare(t.Context(), cfg, installer.Platform{OS: "windows", Arch: "amd64"}, installer.ResolveOptions{
			CacheRoot:      cacheRoot,
			LockFile:       lock,
			ReleaseFetcher: &fakeReleaseFetcher{err: errors.New("symlinked cache entry must not satisfy the hit")},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not satisfy")
	})

	for _, tc := range []struct {
		name          string
		entryName     string
		wantContainer string
	}{
		{name: "extracts exe from zip", entryName: "sofa-harness-copilot.exe", wantContainer: "/.sofa/harness/sofa-harness-copilot.exe"},
		{name: "extracts cmd from zip", entryName: "sofa-harness-copilot.cmd", wantContainer: "/.sofa/harness/sofa-harness-copilot.cmd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			zipBytes := buildTestZip(t, []zipEntrySpec{
				{name: tc.entryName, data: []byte("MZ"), mode: 0o644},
				{name: "extra/notes.txt", data: []byte("hi"), mode: 0o644},
			})
			sum := sha256.Sum256(zipBytes)
			localLock := newRemotePluginLock(cfg, "windows_amd64", "sofa-harness-copilot_windows_amd64.zip", hex.EncodeToString(sum[:]))

			prep, err := inst.Prepare(t.Context(), cfg, installer.Platform{OS: "windows", Arch: "amd64"}, installer.ResolveOptions{
				CacheRoot: t.TempDir(),
				LockFile:  localLock,
				ReleaseFetcher: &fakeReleaseFetcher{assets: map[string][]byte{
					"github.com/org/sofa-harness-copilot@v1.2.3/sofa-harness-copilot_windows_amd64.zip": zipBytes,
				}},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantContainer, prep.ContainerPath)
			assert.Equal(t, filepath.Join(prep.HostDir, tc.entryName), prep.HostPath)
			info, statErr := os.Stat(prep.HostPath)
			require.NoError(t, statErr)
			assert.True(t, info.Mode().IsRegular())
		})
	}
}

func TestPrepareRemotePluginDarwinAndLinuxRegression(t *testing.T) {
	t.Parallel()

	inst := installer.NewInstaller()

	for _, platform := range []installer.Platform{
		{OS: "darwin", Arch: "arm64"},
		{OS: "linux", Arch: "amd64"},
		{OS: "linux", Arch: "arm64"},
	} {
		t.Run(platform.Key(), func(t *testing.T) {
			t.Parallel()
			cfg := newRemotePluginConfig("antigravity", "0.4.0")
			zipBytes := buildTestZip(t, []zipEntrySpec{
				{name: "sofa-harness-antigravity", data: []byte("#!/bin/sh\n"), mode: 0o755},
			})
			sum := sha256.Sum256(zipBytes)
			lock := newRemotePluginLock(cfg, platform.Key(), "sofa-harness-antigravity_"+platform.Key()+".zip", hex.EncodeToString(sum[:]))

			prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
				CacheRoot: t.TempDir(),
				LockFile:  lock,
				ReleaseFetcher: &fakeReleaseFetcher{assets: map[string][]byte{
					"github.com/org/sofa-harness-antigravity@v0.4.0/sofa-harness-antigravity_" + platform.Key() + ".zip": zipBytes,
				}},
			})
			require.NoError(t, err)
			assert.Equal(t, "/.sofa/harness/sofa-harness-antigravity", prep.ContainerPath)
			assert.Equal(t, filepath.Join(prep.HostDir, "sofa-harness-antigravity"), prep.HostPath)
			if runtime.GOOS != "windows" {
				info, statErr := os.Stat(prep.HostPath)
				require.NoError(t, statErr)
				assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
			}
		})
	}
}

func TestLocalPluginDiscoveryPriorityAndLayout(t *testing.T) {
	t.Parallel()

	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	cfg := harnessspec.HarnessConfig{Name: "copilot"}

	cliDir := filepath.Join(t.TempDir(), "cli")
	envDir := filepath.Join(t.TempDir(), "env")
	workDir := filepath.Join(t.TempDir(), "work")
	homeDir := filepath.Join(t.TempDir(), "home")

	writeLocalPlugin := func(base string, subPlatform bool, content string) string {
		var exePath string
		if subPlatform {
			exePath = filepath.Join(base, "sofa-harness-copilot", platform.Key(), "sofa-harness-copilot")
		} else {
			exePath = filepath.Join(base, "sofa-harness-copilot", "sofa-harness-copilot")
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(exePath), 0o755))
		require.NoError(t, os.WriteFile(exePath, []byte(content), 0o644))
		return exePath
	}

	// Populate all four tiers to prove strict priority order:
	// 1. PluginDir > 2. SOFA_PLUGIN_DIR > 3. WorkingDir/.sofa/plugins > 4. UserHomeDir/.sofa/plugins
	cliExe := writeLocalPlugin(cliDir, true, "cli")
	envExe := writeLocalPlugin(envDir, false, "env")
	workExe := writeLocalPlugin(filepath.Join(workDir, ".sofa", "plugins"), false, "work")
	homeExe := writeLocalPlugin(filepath.Join(homeDir, ".sofa", "plugins"), false, "home")

	inst := installer.NewInstaller()
	lookupEnv := func(k string) (string, bool) {
		if k == "SOFA_PLUGIN_DIR" {
			return envDir, true
		}
		return "", false
	}

	// Tier 1: --plugin-dir wins.
	prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		PluginDir:   cliDir,
		WorkingDir:  workDir,
		UserHomeDir: homeDir,
		LookupEnv:   lookupEnv,
	})
	require.NoError(t, err)
	assert.Equal(t, "copilot", prep.Name)
	assert.Equal(t, filepath.Dir(cliExe), prep.HostDir)
	assert.Equal(t, "/.sofa/harness/sofa-harness-copilot", prep.ContainerPath)

	// Tier 2: SOFA_PLUGIN_DIR wins when PluginDir is empty.
	prep, err = inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		WorkingDir:  workDir,
		UserHomeDir: homeDir,
		LookupEnv:   lookupEnv,
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(envExe), prep.HostDir)

	// Tier 3: WorkingDir/.sofa/plugins wins when SOFA_PLUGIN_DIR is empty.
	prep, err = inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		WorkingDir:  workDir,
		UserHomeDir: homeDir,
		LookupEnv:   func(string) (string, bool) { return "", false },
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(workExe), prep.HostDir)

	// Tier 4: UserHomeDir/.sofa/plugins used when higher tiers are absent.
	prep, err = inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		UserHomeDir: homeDir,
		LookupEnv:   func(string) (string, bool) { return "", false },
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(homeExe), prep.HostDir)

	// Within same base dir, <platform.Key()>/sofa-harness-<name> beats flat sofa-harness-<name>.
	flatAndArchDir := filepath.Join(t.TempDir(), "both")
	writeLocalPlugin(flatAndArchDir, false, "flat")
	archExe := writeLocalPlugin(flatAndArchDir, true, "arch")
	prep, err = inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		PluginDir: flatAndArchDir,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(archExe), prep.HostDir)

	// Missing everywhere lists searched candidate paths.
	_, err = inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		PluginDir:   filepath.Join(t.TempDir(), "missing1"),
		WorkingDir:  filepath.Join(t.TempDir(), "missing2"),
		UserHomeDir: filepath.Join(t.TempDir(), "missing3"),
		LookupEnv:   func(string) (string, bool) { return "", false },
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing1")
	assert.Contains(t, err.Error(), "missing2")
	assert.Contains(t, err.Error(), "missing3")
}

func TestLocalPluginRejectsSymlinkAndDirectoryEntrypoint(t *testing.T) {
	t.Parallel()

	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	cfg := harnessspec.HarnessConfig{Name: "copilot"}
	inst := installer.NewInstaller()

	t.Run("directory entrypoint rejected", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		dirEntry := filepath.Join(base, "sofa-harness-copilot", "sofa-harness-copilot")
		require.NoError(t, os.MkdirAll(dirEntry, 0o755))

		_, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
			PluginDir: base,
			LookupEnv: func(string) (string, bool) { return "", false },
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "regular file")
	})

	t.Run("symlink entrypoint rejected", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		target := filepath.Join(t.TempDir(), "real-binary")
		require.NoError(t, os.WriteFile(target, []byte("bin"), 0o755))

		linkPath := filepath.Join(base, "sofa-harness-copilot", "sofa-harness-copilot")
		require.NoError(t, os.MkdirAll(filepath.Dir(linkPath), 0o755))
		if err := os.Symlink(target, linkPath); err != nil {
			t.Skipf("symlink creation not permitted on this host: %v", err)
		}

		_, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
			PluginDir: base,
			LookupEnv: func(string) (string, bool) { return "", false },
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "regular file")
	})
}

func TestRemotePluginCacheVerificationHitMissAndCorruption(t *testing.T) {
	t.Parallel()

	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	cfg := harnessspec.HarnessConfig{
		Name:    "antigravity",
		Source:  "github.com/org/sofa-harness-antigravity",
		Version: "0.2.0",
	}

	zipBytes := buildTestZip(t, []zipEntrySpec{
		{name: "sofa-harness-antigravity", data: []byte("#!/bin/sh\necho ok\n"), mode: 0o644},
		{name: "lib/helper.py", data: []byte("print('hi')\n"), mode: 0o644},
		{name: "bin/python", data: []byte("ELF"), mode: 0o755},
	})
	sum := sha256.Sum256(zipBytes)
	digest := hex.EncodeToString(sum[:])

	lockFile := harness.PluginLockFile{
		FormatVersion: harness.LockFormatVersion,
		Plugins: []harness.PluginLockEntry{
			{
				Name:              "antigravity",
				Source:            cfg.Source,
				Version:           cfg.Version,
				VerifiedSignature: "attestation",
				Assets: map[string]harness.PluginAsset{
					"linux_amd64": {
						Filename: "sofa-harness-antigravity_linux_amd64.zip",
						SHA256:   digest,
					},
				},
			},
		},
	}

	cacheRoot := t.TempDir()
	fetcher := &fakeReleaseFetcher{
		assets: map[string][]byte{
			"github.com/org/sofa-harness-antigravity@v0.2.0/sofa-harness-antigravity_linux_amd64.zip": zipBytes,
		},
	}
	inst := installer.NewInstaller()
	opts := installer.ResolveOptions{
		CacheRoot:      cacheRoot,
		LockFile:       lockFile,
		ReleaseFetcher: fetcher,
		LookupEnv: func(k string) (string, bool) {
			if k == "GITHUB_TOKEN" {
				return "tok-123", true
			}
			return "", false
		},
	}

	// 1. Cache miss downloads, verifies SHA-256, extracts, writes .verified.sha256.
	prep, err := inst.Prepare(t.Context(), cfg, platform, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, fetcher.calls)
	assert.Equal(t, []string{"tok-123"}, fetcher.tokens)
	assert.Equal(t, "/.sofa/harness/sofa-harness-antigravity", prep.ContainerPath)

	expectedCacheDir := filepath.Join(cacheRoot, "github.com", "org", "sofa-harness-antigravity", "0.2.0", "linux_amd64")
	assert.Equal(t, expectedCacheDir, prep.HostDir)

	marker, err := os.ReadFile(filepath.Join(prep.HostDir, ".verified.sha256"))
	require.NoError(t, err)
	assert.Equal(t, digest, string(bytes.TrimSpace(marker)))

	content, err := os.ReadFile(filepath.Join(prep.HostDir, "lib", "helper.py"))
	require.NoError(t, err)
	assert.Equal(t, "print('hi')\n", string(content))

	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(prep.HostDir, "sofa-harness-antigravity"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
		binInfo, err := os.Stat(filepath.Join(prep.HostDir, "bin", "python"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), binInfo.Mode().Perm())
	}

	// 2. Second call hits local cache without invoking ReleaseFetcher.
	prep2, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		CacheRoot:      cacheRoot,
		LockFile:       lockFile,
		ReleaseFetcher: &fakeReleaseFetcher{err: errors.New("network should not be called on cache hit")},
		LookupEnv:      opts.LookupEnv,
	})
	require.NoError(t, err)
	assert.Equal(t, prep, prep2)

	// 3. Corrupt .verified.sha256 triggers purge and re-fetch.
	require.NoError(t, os.WriteFile(filepath.Join(prep.HostDir, ".verified.sha256"), []byte("bad"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(prep.HostDir, "stale-extra.txt"), []byte("stale"), 0o644))
	prep3, err := inst.Prepare(t.Context(), cfg, platform, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, fetcher.calls)
	assert.Equal(t, prep.HostDir, prep3.HostDir)
	_, err = os.Stat(filepath.Join(prep3.HostDir, "stale-extra.txt"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestRemotePluginRejectsDigestMismatchAndUnsafeArchives(t *testing.T) {
	t.Parallel()

	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	cfg := harnessspec.HarnessConfig{
		Name:      "copilot",
		Source:    "github.com/org/sofa-harness-copilot",
		Version:   "1.0.0",
		Signature: harnessspec.SignatureModeNone,
	}

	makeOpts := func(t *testing.T, zipBytes []byte, lockedDigest string) (installer.ResolveOptions, string) {
		t.Helper()
		if lockedDigest == "" {
			sum := sha256.Sum256(zipBytes)
			lockedDigest = hex.EncodeToString(sum[:])
		}
		cacheRoot := t.TempDir()
		return installer.ResolveOptions{
			CacheRoot: cacheRoot,
			LockFile: harness.PluginLockFile{
				FormatVersion: harness.LockFormatVersion,
				Plugins: []harness.PluginLockEntry{
					{
						Name:              "copilot",
						Source:            cfg.Source,
						Version:           cfg.Version,
						VerifiedSignature: "none",
						Assets: map[string]harness.PluginAsset{
							"linux_amd64": {
								Filename: "sofa-harness-copilot_linux_amd64.zip",
								SHA256:   lockedDigest,
							},
						},
					},
				},
			},
			ReleaseFetcher: &fakeReleaseFetcher{
				assets: map[string][]byte{
					"github.com/org/sofa-harness-copilot@v1.0.0/sofa-harness-copilot_linux_amd64.zip": zipBytes,
				},
			},
		}, cacheRoot
	}

	inst := installer.NewInstaller()

	t.Run("tampered zip rejected before extraction", func(t *testing.T) {
		t.Parallel()
		opts, cacheRoot := makeOpts(t, []byte("tampered-bytes"), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		_, err := inst.Prepare(t.Context(), cfg, platform, opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sha256")
		entries, readErr := os.ReadDir(cacheRoot)
		require.NoError(t, readErr)
		assert.Empty(t, entries)
	})

	t.Run("missing platform asset in lockfile rejected", func(t *testing.T) {
		t.Parallel()
		opts := installer.ResolveOptions{
			CacheRoot: t.TempDir(),
			LockFile: harness.PluginLockFile{
				FormatVersion: harness.LockFormatVersion,
				Plugins: []harness.PluginLockEntry{
					{
						Name:              "copilot",
						Source:            cfg.Source,
						Version:           cfg.Version,
						VerifiedSignature: "none",
						Assets: map[string]harness.PluginAsset{
							"linux_arm64": {
								Filename: "sofa-harness-copilot_linux_arm64.zip",
								SHA256:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
							},
						},
					},
				},
			},
			ReleaseFetcher: &fakeReleaseFetcher{err: errors.New("should not fetch")},
		}
		_, err := inst.Prepare(t.Context(), cfg, platform, opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "linux_amd64")
	})

	unsafeZipCases := []struct {
		name    string
		entries []zipEntrySpec
	}{
		{
			name: "zip slip dotdot",
			entries: []zipEntrySpec{
				{name: "sofa-harness-copilot", data: []byte("ok"), mode: 0o755},
				{name: "../../evil.txt", data: []byte("bad"), mode: 0o644},
			},
		},
		{
			name: "backslash path",
			entries: []zipEntrySpec{
				{name: "sofa-harness-copilot", data: []byte("ok"), mode: 0o755},
				{name: `sub\evil.txt`, data: []byte("bad"), mode: 0o644},
			},
		},
		{
			name: "absolute path",
			entries: []zipEntrySpec{
				{name: "sofa-harness-copilot", data: []byte("ok"), mode: 0o755},
				{name: "/etc/passwd", data: []byte("bad"), mode: 0o644},
			},
		},
		{
			name: "drive prefix",
			entries: []zipEntrySpec{
				{name: "sofa-harness-copilot", data: []byte("ok"), mode: 0o755},
				{name: "C:/evil.txt", data: []byte("bad"), mode: 0o644},
			},
		},
		{
			name: "symlink entry",
			entries: []zipEntrySpec{
				{name: "sofa-harness-copilot", data: []byte("ok"), mode: 0o755},
				{name: "bad-link", data: []byte("/etc/passwd"), mode: os.ModeSymlink | 0o777},
			},
		},
		{
			name: "missing root entrypoint",
			entries: []zipEntrySpec{
				{name: "nested/sofa-harness-copilot", data: []byte("ok"), mode: 0o755},
			},
		},
	}

	for _, tc := range unsafeZipCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			zb := buildTestZip(t, tc.entries)
			opts, _ := makeOpts(t, zb, "")
			_, err := inst.Prepare(t.Context(), cfg, platform, opts)
			require.Error(t, err)
		})
	}

	t.Run("zip bomb single file limit rejected", func(t *testing.T) {
		t.Parallel()
		zb := buildTestZip(t, []zipEntrySpec{
			{name: "sofa-harness-copilot", data: bytes.Repeat([]byte("A"), 2048), mode: 0o755},
		})
		opts, _ := makeOpts(t, zb, "")
		opts.MaxSingleFileBytes = 1024
		_, err := inst.Prepare(t.Context(), cfg, platform, opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds")
	})

	t.Run("zip bomb total size limit rejected", func(t *testing.T) {
		t.Parallel()
		zb := buildTestZip(t, []zipEntrySpec{
			{name: "sofa-harness-copilot", data: bytes.Repeat([]byte("A"), 600), mode: 0o755},
			{name: "extra.bin", data: bytes.Repeat([]byte("B"), 600), mode: 0o644},
		})
		opts, _ := makeOpts(t, zb, "")
		opts.MaxTotalBytes = 1000
		_, err := inst.Prepare(t.Context(), cfg, platform, opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds")
	})

	t.Run("zip bomb entry count limit rejected", func(t *testing.T) {
		t.Parallel()
		zb := buildTestZip(t, []zipEntrySpec{
			{name: "sofa-harness-copilot", data: []byte("a"), mode: 0o755},
			{name: "f1", data: []byte("b"), mode: 0o644},
			{name: "f2", data: []byte("c"), mode: 0o644},
		})
		opts, _ := makeOpts(t, zb, "")
		opts.MaxEntries = 2
		_, err := inst.Prepare(t.Context(), cfg, platform, opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "entry count")
	})
}

func TestRemotePluginConcurrentInstallsSerializeCleanly(t *testing.T) {
	t.Parallel()

	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	cfg := harnessspec.HarnessConfig{
		Name:      "copilot",
		Source:    "127.0.0.1:18080/org/sofa-harness-copilot",
		Version:   "0.3.0",
		Signature: harnessspec.SignatureModeNone,
	}
	zb := buildTestZip(t, []zipEntrySpec{
		{name: "sofa-harness-copilot", data: []byte("elf"), mode: 0o755},
	})
	sum := sha256.Sum256(zb)
	digest := hex.EncodeToString(sum[:])

	var fetchCount atomic.Int32
	fetcher := &countingFetcher{
		data:  zb,
		count: &fetchCount,
	}
	inst := installer.NewInstaller()
	opts := installer.ResolveOptions{
		CacheRoot: t.TempDir(),
		LockFile: harness.PluginLockFile{
			FormatVersion: harness.LockFormatVersion,
			Plugins: []harness.PluginLockEntry{
				{
					Name:              "copilot",
					Source:            cfg.Source,
					Version:           cfg.Version,
					VerifiedSignature: "none",
					Assets: map[string]harness.PluginAsset{
						"linux_amd64": {Filename: "sofa-harness-copilot_linux_amd64.zip", SHA256: digest},
					},
				},
			},
		},
		ReleaseFetcher: fetcher,
	}

	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	errs := make(chan error, workers)
	dirs := make(chan string, workers)
	for range workers {
		go func() {
			defer wg.Done()
			prep, err := inst.Prepare(t.Context(), cfg, platform, opts)
			if err != nil {
				errs <- err
				return
			}
			dirs <- prep.HostDir
		}()
	}
	wg.Wait()
	close(errs)
	close(dirs)

	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), fetchCount.Load())

	var firstDir string
	for dir := range dirs {
		if firstDir == "" {
			firstDir = dir
		}
		assert.Equal(t, firstDir, dir)
	}
}

type countingFetcher struct {
	data  []byte
	count *atomic.Int32
}

func (f *countingFetcher) FetchReleaseAsset(_ context.Context, _, _, _, _, _, _ string) ([]byte, error) {
	f.count.Add(1)
	return f.data, nil
}

type zipEntrySpec struct {
	name string
	data []byte
	mode os.FileMode
}

func buildTestZip(t *testing.T, entries []zipEntrySpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, entry := range entries {
		hdr := &zip.FileHeader{
			Name:   entry.name,
			Method: zip.Deflate,
		}
		hdr.SetMode(entry.mode)
		w, err := zw.CreateHeader(hdr)
		require.NoError(t, err)
		_, err = w.Write(entry.data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestPrepareLocalPluginBrandDrivesDiscovery(t *testing.T) {
	t.Parallel()

	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	cfg := harnessspec.HarnessConfig{Name: "copilot"}
	r42Brand := brand.Config{
		AppName:          "r42",
		PubSubName:       "r42-pubsub",
		EventTopicPrefix: "r42",
		EnvVarPrefix:     "R42_VAR_",
		PlanExtension:    ".r42plan",
		ToolPrefix:       "r42_",
		ContainerRootDir: "/.r42",
	}

	workDir := filepath.Join(t.TempDir(), "work")
	homeDir := filepath.Join(t.TempDir(), "home")
	envDir := filepath.Join(t.TempDir(), "env")

	writePlugin := func(base, exe string) string {
		t.Helper()
		exePath := filepath.Join(base, exe, platform.Key(), exe)
		require.NoError(t, os.MkdirAll(filepath.Dir(exePath), 0o755))
		require.NoError(t, os.WriteFile(exePath, []byte("binary"), 0o644))
		return exePath
	}

	// A sofa-named plugin in the sofa state directory must never satisfy an r42 brand.
	writePlugin(filepath.Join(workDir, ".sofa", "plugins"), "sofa-harness-copilot")
	envExe := writePlugin(envDir, "r42-harness-copilot")

	inst := installer.NewInstaller()
	lookupEnv := func(k string) (string, bool) {
		switch k {
		case "R42_PLUGIN_DIR":
			return envDir, true
		case "SOFA_PLUGIN_DIR":
			return filepath.Join(workDir, ".sofa", "plugins"), true
		}
		return "", false
	}

	// R42_PLUGIN_DIR is honored and the container path follows the r42 state root.
	prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		Brand:       r42Brand,
		WorkingDir:  workDir,
		UserHomeDir: homeDir,
		LookupEnv:   lookupEnv,
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(envExe), prep.HostDir)
	assert.Equal(t, "r42-harness-copilot", filepath.Base(prep.HostPath))
	assert.Equal(t, "/.r42/harness/r42-harness-copilot", prep.ContainerPath)

	// WorkingDir/.r42/plugins is used when no environment override exists.
	workExe := writePlugin(filepath.Join(workDir, ".r42", "plugins"), "r42-harness-copilot")
	prep, err = inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		Brand:       r42Brand,
		WorkingDir:  workDir,
		UserHomeDir: homeDir,
		LookupEnv:   func(string) (string, bool) { return "", false },
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(workExe), prep.HostDir)

	// UserHomeDir/.r42/plugins is the final local fallback.
	homeExe := writePlugin(filepath.Join(homeDir, ".r42", "plugins"), "r42-harness-copilot")
	prep, err = inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		Brand:       r42Brand,
		UserHomeDir: homeDir,
		LookupEnv:   func(string) (string, bool) { return "", false },
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(homeExe), prep.HostDir)
}

func TestPrepareLocalPluginDefaultBrandKeepsSofaDiscovery(t *testing.T) {
	t.Parallel()

	platform := installer.Platform{OS: "linux", Arch: "amd64"}
	cfg := harnessspec.HarnessConfig{Name: "copilot"}
	workDir := filepath.Join(t.TempDir(), "work")
	exePath := filepath.Join(workDir, ".sofa", "plugins", "sofa-harness-copilot", platform.Key(), "sofa-harness-copilot")
	require.NoError(t, os.MkdirAll(filepath.Dir(exePath), 0o755))
	require.NoError(t, os.WriteFile(exePath, []byte("binary"), 0o644))

	inst := installer.NewInstaller()
	prep, err := inst.Prepare(t.Context(), cfg, platform, installer.ResolveOptions{
		WorkingDir: workDir,
		LookupEnv:  func(string) (string, bool) { return "", false },
	})
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(exePath), prep.HostDir)
	assert.Equal(t, "sofa-harness-copilot", filepath.Base(prep.HostPath))
	assert.Equal(t, "/.sofa/harness/sofa-harness-copilot", prep.ContainerPath)
}
