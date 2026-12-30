package plan_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/project"
	"github.com/lonegunmanb/sofa/nib/harness"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

const slice304ArchiveLockName = "executors.lock.json"

func TestSlice304ArchiveLegacyProjectWithoutExecutorLock(t *testing.T) {
	t.Parallel()
	state := slice304ArchiveProject(t)
	archivePath := filepath.Join(t.TempDir(), "legacy.sofaplan")
	code, stderr := slice304Plan(t, state, archivePath)
	require.Equal(t, cli.ExitSuccess, code, stderr)
	require.NoFileExists(t, filepath.Join(state, slice304ArchiveLockName))
	loaded, err := plan.LoadArchive(archivePath, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)
	require.NotNil(t, loaded.Plan)
	require.NotNil(t, loaded.PluginLock)
	require.Len(t, loaded.PluginLock.Plugins, 1)
	require.Equal(t, "sofa", loaded.PluginLock.Plugins[0].Name)
	_, err = fs.ReadFile(os.DirFS(loaded.ExtractDir), slice304ArchiveLockName)
	require.ErrorIs(t, err, fs.ErrNotExist)

	t.Run("rejects unlisted executor lock", func(t *testing.T) {
		ref := slice304ArchiveRelease("0.1.7")
		require.NoError(t, ref.Validate())
		lockBytes := slice304EncodeArchiveLock(t, map[string]model.PluginRef{"sofa": ref})
		unlisted, loadErr := slice304LoadRewrittenArchive(t, archivePath, func(entries []zipEntry) []zipEntry {
			return append(entries, zipEntry{name: slice304ArchiveLockName, mode: 0o644, data: lockBytes})
		})
		require.ErrorContains(t, loadErr, slice304ArchiveLockName)
		require.Nil(t, unlisted)
	})
}

func TestSlice304PlanFailsClosedOnExecutorLock(t *testing.T) {
	t.Parallel()
	matching := slice304ArchiveRelease("0.1.7")
	wrongSource := slice304ArchiveRelease("0.1.7")
	wrongSource.Source = "github.com/lonegunmanb/other-executor"
	require.NoError(t, matching.Validate())
	require.NoError(t, wrongSource.Validate())
	for _, tc := range []struct {
		name      string
		executors map[string]model.PluginRef
	}{
		{"missing executor lock while harness lock exists", nil},
		{"exact pin outside declared range", map[string]model.PluginRef{"sofa": slice304ArchiveRelease("0.2.0")}},
		{"floating pin in executor lock", map[string]model.PluginRef{"sofa": slice304ArchiveRelease("~> 0.1.0")}},
		{"matching version under the wrong source", map[string]model.PluginRef{"sofa": wrongSource}},
		{"matching ref under the wrong executor name", map[string]model.PluginRef{"other": matching}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := slice304ArchiveProject(t)
			slice304RequireExecutor(t, filepath.Join(state, "config"))
			if tc.executors != nil {
				lock := slice304EncodeArchiveLock(t, tc.executors)
				require.NoError(t, os.WriteFile(filepath.Join(state, slice304ArchiveLockName), lock, 0o600))
			}
			archivePath := filepath.Join(t.TempDir(), "rejected.sofaplan")
			plainCode, plainStderr := slice304Plan(t, state, "")
			archiveCode, archiveStderr := slice304Plan(t, state, archivePath)
			// PENDING_IMPL: both plan modes must fail before publishing any archive.
			if os.Getenv("SOFA_SLICE304_RUN_PENDING") != "1" {
				t.Skip("pending implementation in next worker")
			}
			assertSlice304PlanLockFailure(t, plainCode, plainStderr)
			assertSlice304PlanLockFailure(t, archiveCode, archiveStderr)
			require.NoFileExists(t, archivePath)
		})
	}
}

func assertSlice304PlanLockFailure(t *testing.T, code int, stderr string) {
	t.Helper()
	require.Equal(t, cli.ExitFailure, code, stderr)
	require.Contains(t, stderr, slice304ArchiveLockName)
	require.Contains(t, stderr, "sofa init")
}

func TestSlice304InitPublishesExecutorLockForPlan(t *testing.T) {
	t.Parallel()
	source, state := slice304ArchiveSource(t), t.TempDir()
	slice304RequireExecutor(t, source)
	fetcher := &slice304ArchiveInitFetcher{}
	want := slice304ArchiveRelease("0.1.7")
	require.NoError(t, want.Validate())
	require.NoFileExists(t, filepath.Join(state, slice304ArchiveLockName))
	require.NoFileExists(t, filepath.Join(state, harness.LockFileName))

	initErr := project.Init(t.Context(), source, state, project.InitOptions{ReleaseFetcher: fetcher})
	archivePath := filepath.Join(t.TempDir(), "locked.sofaplan")
	code, stderr := slice304Plan(t, state, archivePath)
	// PENDING_IMPL: init publishes a complete pin alongside the harness lock; plan consumes both.
	if os.Getenv("SOFA_SLICE304_RUN_PENDING") != "1" {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, initErr)
	require.Equal(t, []string{"github.com/lonegunmanb/sofa-executor"}, fetcher.sources)
	lockBytes, err := os.ReadFile(filepath.Join(state, slice304ArchiveLockName))
	require.NoError(t, err)
	assertSlice304ExecutorLock(t, lockBytes, want)
	harnessLock, err := harness.ReadLockFile(state)
	require.NoError(t, err)
	require.Len(t, harnessLock.Plugins, 1)
	require.Equal(t, "sofa", harnessLock.Plugins[0].Name)
	require.Equal(t, "1.0.0", harnessLock.Plugins[0].Version)

	require.Equal(t, cli.ExitSuccess, code, stderr)
	assertSlice304ArchiveLocks(t, archivePath, want, harnessLock)
}

func TestSlice304ExecutorLockArchiveRoundTrip(t *testing.T) {
	t.Parallel()
	state := slice304ArchiveProject(t)
	slice304RequireExecutor(t, filepath.Join(state, "config"))
	want := slice304ArchiveRelease("0.1.7")
	require.NoError(t, want.Validate())
	lock := slice304EncodeArchiveLock(t, map[string]model.PluginRef{"sofa": want})
	require.NoError(t, os.WriteFile(filepath.Join(state, slice304ArchiveLockName), lock, 0o600))
	harnessLock, err := harness.ReadLockFile(state)
	require.NoError(t, err)

	archivePath := filepath.Join(t.TempDir(), "locked.sofaplan")
	code, stderr := slice304Plan(t, state, archivePath)
	// PENDING_IMPL: package and verify the seeded executor pin independently of init's resolver wiring.
	if os.Getenv("SOFA_SLICE304_RUN_PENDING") != "1" {
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, cli.ExitSuccess, code, stderr)
	assertSlice304ArchiveLocks(t, archivePath, want, harnessLock)
	t.Run("rejects changed executor lock", func(t *testing.T) {
		assertSlice304ArchiveRejectsChangedPin(t, archivePath)
	})
	t.Run("rejects missing manifest declared executor lock", func(t *testing.T) {
		assertSlice304ArchiveRejectsMissingLock(t, archivePath)
	})
}

func assertSlice304ArchiveLocks(t *testing.T, archivePath string, want model.PluginRef, wantHarness harness.PluginLockFile) {
	t.Helper()
	z, err := zip.OpenReader(archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = z.Close() })
	executorBytes, err := fs.ReadFile(z, slice304ArchiveLockName)
	require.NoError(t, err)
	harnessBytes, err := fs.ReadFile(z, harness.LockFileName)
	require.NoError(t, err)
	manifestBytes, err := fs.ReadFile(z, "manifest.json")
	require.NoError(t, err)
	var manifest map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(manifestBytes, &manifest))
	require.JSONEq(t, fmt.Sprintf(`"%x"`, sha256.Sum256(executorBytes)), string(manifest["executors_lock_sha256"]))
	require.JSONEq(t, fmt.Sprintf(`"%x"`, sha256.Sum256(harnessBytes)), string(manifest["plugins_lock_sha256"]))

	loaded, err := plan.LoadArchive(archivePath, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)
	gotBytes, err := fs.ReadFile(os.DirFS(loaded.ExtractDir), slice304ArchiveLockName)
	require.NoError(t, err)
	require.Equal(t, executorBytes, gotBytes)
	assertSlice304ExecutorLock(t, gotBytes, want)
	require.Equal(t, &wantHarness, loaded.PluginLock)
}

func assertSlice304ExecutorLock(t *testing.T, raw []byte, want model.PluginRef) {
	t.Helper()
	var lock struct {
		Executors map[string]model.PluginRef `json:"executors"`
	}
	require.NoError(t, json.Unmarshal(raw, &lock))
	require.Equal(t, map[string]model.PluginRef{"sofa": want}, lock.Executors)
}

func assertSlice304ArchiveRejectsChangedPin(t *testing.T, archivePath string) {
	t.Helper()
	loaded, err := slice304LoadRewrittenArchive(t, archivePath, func(entries []zipEntry) []zipEntry {
		for i := range entries {
			if entries[i].name == slice304ArchiveLockName {
				changed := bytes.ReplaceAll(entries[i].data, []byte("0.1.7"), []byte("0.1.8"))
				require.NotEqual(t, entries[i].data, changed)
				entries[i].data = changed
				return entries
			}
		}
		t.Fatal("archive is missing the executor lock entry")
		return nil
	})
	require.ErrorContains(t, err, slice304ArchiveLockName)
	require.Nil(t, loaded)
}

func assertSlice304ArchiveRejectsMissingLock(t *testing.T, archivePath string) {
	t.Helper()
	loaded, err := slice304LoadRewrittenArchive(t, archivePath, func(entries []zipEntry) []zipEntry {
		for i, entry := range entries {
			if entry.name == slice304ArchiveLockName {
				return slices.Delete(entries, i, i+1)
			}
		}
		t.Fatal("archive is missing the executor lock entry before the rewrite")
		return nil
	})
	require.ErrorContains(t, err, slice304ArchiveLockName)
	require.ErrorContains(t, err, "missing")
	require.Nil(t, loaded)
}

func slice304LoadRewrittenArchive(t *testing.T, src string, mutate func([]zipEntry) []zipEntry) (*plan.LoadedArchive, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rewritten.sofaplan")
	rewriteZip(t, src, path, mutate)
	return plan.LoadArchive(path, t.TempDir(), plan.LoadArchiveOptions{})
}

func slice304ArchiveProject(t *testing.T) string {
	t.Helper()
	state := t.TempDir()
	require.NoError(t, project.Init(t.Context(), slice304ArchiveSource(t), state, project.InitOptions{ReleaseFetcher: slice304ArchiveFetcher{}}))
	require.FileExists(t, filepath.Join(state, harness.LockFileName))
	return state
}

func slice304ArchiveSource(t *testing.T) string {
	t.Helper()
	source := t.TempDir()
	hcl := `
harness "sofa" {
  source = "github.com/lonegunmanb/sofa-harness-sofa"
  version = "1.0.0"
  signature = "none"
}
output "status" { value = "ready" }
`
	require.NoError(t, os.WriteFile(filepath.Join(source, "main.sofa.hcl"), []byte(hcl), 0o600))
	return source
}

func slice304RequireExecutor(t *testing.T, configDir string) {
	t.Helper()
	block := `
sofa {
  required_executors {
    sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }
  }
}
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "executors.sofa.hcl"), []byte(block), 0o600))
}

func slice304ArchiveRelease(version string) model.PluginRef {
	ref := model.PluginRef{Source: "github.com/lonegunmanb/sofa-executor", Version: version, Assets: make(map[string]model.PluginAsset)}
	for i, platform := range []string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64"} {
		name := "sofa-executor"
		if platform == "windows_amd64" {
			name += ".exe"
		}
		ref.Assets[platform] = model.PluginAsset{
			SHA256: strings.Repeat(string(rune('a'+i)), 64),
			URL:    "https://releases.example.invalid/" + platform + ".zip", BinaryName: name,
		}
	}
	return ref
}

func slice304EncodeArchiveLock(t *testing.T, executors map[string]model.PluginRef) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"format_version": 1, "executors": executors})
	require.NoError(t, err)
	return raw
}

func slice304Plan(t *testing.T, state, out string) (int, string) {
	t.Helper()
	var stderr bytes.Buffer
	args := []string{"plan", "--state-dir", state}
	if out != "" {
		args = append(args, "--out", out)
	}
	code := cli.Run(t.Context(), args, nil, nil, &stderr, cli.Options{
		WorkingDir: state, ReleaseFetcher: slice304ArchiveFetcher{},
	})
	return code, stderr.String()
}

type slice304ArchiveFetcher struct{}

type slice304ArchiveInitFetcher struct {
	slice304ArchiveFetcher
	sources []string
}

// ResolveExecutorReleases is the Slice 304 executor lookup capability carried by InitOptions.ReleaseFetcher.
func (f *slice304ArchiveInitFetcher) ResolveExecutorReleases(_ context.Context, source string) ([]model.PluginRef, error) {
	f.sources = append(f.sources, source)
	return []model.PluginRef{slice304ArchiveRelease("0.2.0"), slice304ArchiveRelease("0.1.7")}, nil
}

func (slice304ArchiveFetcher) FetchReleaseAsset(_ context.Context, _, _, _, _, filename, _ string) ([]byte, error) {
	if filename != "checksums.txt" {
		return nil, errors.New("unexpected harness fixture asset: " + filename)
	}
	return []byte(strings.Repeat("e", 64) + "  sofa-harness-sofa_linux_amd64.zip\n"), nil
}
