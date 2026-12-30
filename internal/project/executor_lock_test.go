package project

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

const (
	slice304LockName = "executors.lock.json"
	slice304Source   = "github.com/lonegunmanb/sofa-executor"
	slice304HCL      = `
sofa {
  required_executors {
    sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }
  }
}
`
)

func TestSlice304ExecutorLockAdversarial(t *testing.T) {
	// Probe 1: rewrite the harness lock after the executor lock exists.
	// Probe 2: both lockfiles use the logical name sofa.
	// Probe 3: reload independent disk files and compare every platform asset.
	// Probe 4: lookup failure preserves both locks; unsuitable candidates publish no pin.
	// Probe 5: initialize a project from HCL and use the real lock writers.
	t.Parallel()
	t.Run("harness rewrite preserves executor bytes", func(t *testing.T) {
		t.Parallel()
		state := slice304ProjectState(t)
		path := filepath.Join(state, slice304LockName)
		initial := slice304SeedLock(t, path, slice304Release("0.1.7", 'a'))
		slice304RewriteHarness(t, state)
		require.Equal(t, initial, slice304Read(t, path))
	})
	t.Run("pins latest compatible release independently", testSlice304PinExecutorRelease)
	t.Run("resolution failure preserves existing locks", testSlice304ResolverError)
	t.Run("no compatible release leaves executor unlocked", testSlice304NoCompatibleRelease)
	t.Run("compatible release missing Windows leaves executor unlocked", testSlice304IncompleteRelease)
}

func testSlice304PinExecutorRelease(t *testing.T) {
	t.Parallel()
	state := slice304ProjectState(t)
	harnessPath := filepath.Join(state, harness.LockFileName)
	harnessBefore := slice304Read(t, harnessPath)
	path := filepath.Join(state, slice304LockName)
	slice304AddExecutorConfig(t, state)

	// Keep the oracle independent of the mutable Assets map returned by the resolver.
	want := slice304Release("0.1.7", 'a')
	var sources []string
	err := lockProjectExecutors(t.Context(), state, func(_ context.Context, source string) ([]model.PluginRef, error) {
		sources = append(sources, source)
		return []model.PluginRef{
			slice304Release("0.2.0", '5'), slice304Release("0.1.7", 'a'), slice304Release("0.1.2", '1'),
		}, nil
	})
	// PENDING_IMPL: resolve the constraint once and persist the complete compatible release.
	if os.Getenv("SOFA_SLICE304_RUN_PENDING") != "1" {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, err)
	require.Equal(t, []string{slice304Source}, sources)
	require.Equal(t, harnessBefore, slice304Read(t, harnessPath))
	lockedBytes := slice304Read(t, path)
	var lock struct {
		Executors map[string]model.PluginRef `json:"executors"`
	}
	require.NoError(t, json.Unmarshal(lockedBytes, &lock))
	require.Equal(t, map[string]model.PluginRef{"sofa": want}, lock.Executors)
	require.NoError(t, lock.Executors["sofa"].Validate())
	slice304RewriteHarness(t, state)
	require.Equal(t, lockedBytes, slice304Read(t, path))
}

func testSlice304ResolverError(t *testing.T) {
	t.Parallel()
	state := slice304ProjectState(t)
	slice304AddExecutorConfig(t, state)
	harnessPath := filepath.Join(state, harness.LockFileName)
	harnessBefore := slice304Read(t, harnessPath)
	path := filepath.Join(state, slice304LockName)
	// The existing pin does not satisfy the new constraint.
	initial := slice304SeedLock(t, path, slice304Release("0.2.0", '5'))
	resolveErr := errors.New("fixture executor release lookup failed")
	err := lockProjectExecutors(t.Context(), state, func(context.Context, string) ([]model.PluginRef, error) {
		return nil, resolveErr
	})
	// PENDING_IMPL: propagate the release lookup failure and leave both files unchanged.
	if os.Getenv("SOFA_SLICE304_RUN_PENDING") != "1" {
		t.Skip("pending implementation in next worker")
	}
	require.ErrorIs(t, err, resolveErr)
	require.Equal(t, initial, slice304Read(t, path))
	require.Equal(t, harnessBefore, slice304Read(t, harnessPath))
}

func testSlice304NoCompatibleRelease(t *testing.T) {
	t.Parallel()
	state := slice304ProjectState(t)
	slice304AddExecutorConfig(t, state)
	harnessPath := filepath.Join(state, harness.LockFileName)
	harnessBefore := slice304Read(t, harnessPath)
	var sources []string
	err := lockProjectExecutors(t.Context(), state, func(_ context.Context, source string) ([]model.PluginRef, error) {
		sources = append(sources, source)
		return []model.PluginRef{slice304Release("0.2.0", '5'), slice304Release("0.0.9", '1')}, nil
	})
	// PENDING_IMPL: reject all candidates when none satisfy the declared constraint.
	if os.Getenv("SOFA_SLICE304_RUN_PENDING") != "1" {
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, []string{slice304Source}, sources)
	require.ErrorContains(t, err, "~> 0.1.0")
	require.NoFileExists(t, filepath.Join(state, slice304LockName))
	require.Equal(t, harnessBefore, slice304Read(t, harnessPath))
}

func testSlice304IncompleteRelease(t *testing.T) {
	t.Parallel()
	state := slice304ProjectState(t)
	slice304AddExecutorConfig(t, state)
	harnessPath := filepath.Join(state, harness.LockFileName)
	harnessBefore := slice304Read(t, harnessPath)
	candidate := slice304Release("0.1.7", 'a')
	delete(candidate.Assets, "windows_amd64")
	require.NoError(t, candidate.Validate(), "generic PluginRef validation permits a subset of platforms")

	var sources []string
	err := lockProjectExecutors(t.Context(), state, func(_ context.Context, source string) ([]model.PluginRef, error) {
		sources = append(sources, source)
		return []model.PluginRef{candidate}, nil
	})
	// PENDING_IMPL: a compatible version without all four assets must not publish a pin.
	if os.Getenv("SOFA_SLICE304_RUN_PENDING") != "1" {
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, []string{slice304Source}, sources)
	require.Error(t, err)
	require.NoFileExists(t, filepath.Join(state, slice304LockName))
	require.Equal(t, harnessBefore, slice304Read(t, harnessPath))
}

func slice304ProjectState(t *testing.T) string {
	t.Helper()
	source, state := t.TempDir(), t.TempDir()
	slice304WriteHarnessConfig(t, source, "1.0.0")
	require.NoError(t, Init(t.Context(), source, state, InitOptions{ReleaseFetcher: slice304HarnessFetcher{}}))
	lock, err := harness.ReadLockFile(state)
	require.NoError(t, err)
	require.Len(t, lock.Plugins, 1)
	require.Equal(t, "sofa", lock.Plugins[0].Name)
	require.Equal(t, "1.0.0", lock.Plugins[0].Version)
	require.NoFileExists(t, filepath.Join(state, slice304LockName))
	return state
}

func slice304WriteHarnessConfig(t *testing.T, dir, version string) {
	t.Helper()
	hcl := `harness "sofa" {
  source = "github.com/lonegunmanb/sofa-harness-sofa"
  version = "` + version + `"
  signature = "none"
}
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness.sofa.hcl"), []byte(hcl), 0o600))
}

func slice304RewriteHarness(t *testing.T, state string) {
	t.Helper()
	path := filepath.Join(state, harness.LockFileName)
	before := slice304Read(t, path)
	slice304WriteHarnessConfig(t, filepath.Join(state, configDirectoryName), "2.0.0")
	require.NoError(t, lockProjectPlugins(t.Context(), state, true, InitOptions{ReleaseFetcher: slice304HarnessFetcher{}}))
	require.NotEqual(t, before, slice304Read(t, path), "fixture must cause an actual rewrite")
	lock, err := harness.ReadLockFile(state)
	require.NoError(t, err)
	require.Len(t, lock.Plugins, 1)
	require.Equal(t, "sofa", lock.Plugins[0].Name)
	require.Equal(t, "2.0.0", lock.Plugins[0].Version)
}

func slice304AddExecutorConfig(t *testing.T, state string) {
	t.Helper()
	path := filepath.Join(state, configDirectoryName, "executors.sofa.hcl")
	require.NoError(t, os.WriteFile(path, []byte(slice304HCL), 0o600))
}

func slice304Read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func slice304SeedLock(t *testing.T, path string, ref model.PluginRef) []byte {
	t.Helper()
	require.NoError(t, ref.Validate())
	data, err := json.MarshalIndent(map[string]any{
		"format_version": 1, "executors": map[string]model.PluginRef{"sofa": ref},
	}, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return data
}

func slice304Release(version string, firstDigest byte) model.PluginRef {
	ref := model.PluginRef{Source: slice304Source, Version: version, Assets: make(map[string]model.PluginAsset)}
	for i, platform := range []string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64"} {
		name := "sofa-executor"
		if platform == "windows_amd64" {
			name += ".exe"
		}
		ref.Assets[platform] = model.PluginAsset{
			SHA256:     strings.Repeat(string(firstDigest+byte(i)), 64),
			URL:        "https://releases.example.invalid/" + version + "/" + platform + ".zip",
			BinaryName: name,
		}
	}
	return ref
}

type slice304HarnessFetcher struct{}

func (slice304HarnessFetcher) FetchReleaseAsset(_ context.Context, _, _, _, _, filename, _ string) ([]byte, error) {
	if filename != "checksums.txt" {
		return nil, errors.New("unexpected harness fixture asset: " + filename)
	}
	return []byte(strings.Repeat("e", 64) + "  sofa-harness-sofa_linux_amd64.zip\n"), nil
}
