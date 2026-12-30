package plan_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

func slice304ExecutorFixtureDigest(tag, platform string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(tag+"-"+platform)))
}

func TestQC304DefaultCLIInit(t *testing.T) {
	source, state := t.TempDir(), t.TempDir()
	slice304RequireExecutor(t, source)
	fixture := &slice304ExecutorReleaseFixture{
		t:         t,
		releases:  []string{"v0.2.0", "v0.1.7", "v0.1.2"},
		checksums: make(map[string]string),
	}
	for _, tag := range fixture.releases {
		var body strings.Builder
		for _, platform := range []string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64"} {
			fmt.Fprintf(&body, "%s  sofa-executor_%s.zip\n", slice304ExecutorFixtureDigest(tag, platform), platform)
		}
		fixture.checksums[tag] = body.String()
	}
	restore := project.SetExecutorReleaseTransport(fixture)
	defer restore()
	var stdout, stderr bytes.Buffer
	code := cli.Run(t.Context(), []string{"init", source, "--state-dir", state}, nil, &stdout, &stderr, cli.Options{})
	require.Equal(t, cli.ExitSuccess, code, stderr.String())
	raw, err := os.ReadFile(filepath.Join(state, slice304ArchiveLockName))
	require.NoError(t, err)
	lock, err := plan.DecodeExecutorLock(raw)
	require.NoError(t, err)
	require.Len(t, lock.Executors, 1)
	ref := lock.Executors["sofa"]
	require.Equal(t, "github.com/lonegunmanb/sofa-executor", ref.Source)
	require.Equal(t, "0.1.7", ref.Version)
	for _, platform := range []string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64"} {
		asset, ok := ref.Assets[platform]
		require.True(t, ok, "missing platform %s", platform)
		require.Equal(t, slice304ExecutorFixtureDigest("v0.1.7", platform), asset.SHA256)
		require.Equal(t,
			"https://github.com/lonegunmanb/sofa-executor/releases/download/v0.1.7/sofa-executor_"+platform+".zip",
			asset.URL,
		)
		wantBinary := "sofa-executor"
		if platform == "windows_amd64" {
			wantBinary = "sofa-executor.exe"
		}
		require.Equal(t, wantBinary, asset.BinaryName)
	}
	require.NotEmpty(t, fixture.requested())
	require.True(t, fixture.onlyExpectedHosts(), "default resolver must not make external calls")
}

func TestR2ExecutorInitIgnoresIncompatibleReleaseChecksums(t *testing.T) {
	source, state := t.TempDir(), t.TempDir()
	slice304RequireExecutor(t, source) // ~> 0.1.0
	var validChecksums strings.Builder
	for _, platform := range []string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64"} {
		fmt.Fprintf(&validChecksums, "%s  sofa-executor_%s.zip\n",
			slice304ExecutorFixtureDigest("v0.1.7", platform), platform)
	}
	fixture := &slice304ExecutorReleaseFixture{
		t:        t,
		releases: []string{"v0.2.0", "v0.1.7"},
		checksums: map[string]string{
			"v0.2.0": "checksums are generated with a new format in this major line\n",
			"v0.1.7": validChecksums.String(),
		},
	}
	t.Cleanup(project.SetExecutorReleaseTransport(fixture))
	var stdout, stderr bytes.Buffer
	code := cli.Run(t.Context(), []string{"init", source, "--state-dir", state}, nil, &stdout, &stderr, cli.Options{})
	require.Equal(t, cli.ExitSuccess, code, stderr.String())
	raw, err := os.ReadFile(filepath.Join(state, project.ExecutorLockFileName))
	require.NoError(t, err)
	lock, err := plan.DecodeExecutorLock(raw)
	require.NoError(t, err)
	require.Equal(t, "0.1.7", lock.Executors["sofa"].Version)
	require.Len(t, lock.Executors["sofa"].Assets, 4)
	for _, request := range fixture.requested() {
		require.NotContains(t, request, "/v0.2.0/",
			"out-of-range release checksums must not be requested")
	}
}

func TestR2ExecutorInitRejectsMalformedEligibleChecksums(t *testing.T) {
	source, state := t.TempDir(), t.TempDir()
	slice304RequireExecutor(t, source) // ~> 0.1.0
	fixture := &slice304ExecutorReleaseFixture{
		t:        t,
		releases: []string{"v0.2.0", "v0.1.7"},
		checksums: map[string]string{
			"v0.2.0": "checksums are generated with a new format in this major line\n",
			"v0.1.7": "not-a-sha  sofa-executor_linux_amd64.zip\n",
		},
	}
	t.Cleanup(project.SetExecutorReleaseTransport(fixture))
	var stdout, stderr bytes.Buffer
	code := cli.Run(t.Context(), []string{"init", source, "--state-dir", state}, nil, &stdout, &stderr, cli.Options{})
	require.NotEqual(t, cli.ExitSuccess, code)
	require.NoFileExists(t, filepath.Join(state, project.ExecutorLockFileName))
	for _, request := range fixture.requested() {
		require.NotContains(t, request, "/v0.2.0/",
			"out-of-range release checksums must not be requested")
	}
}

type slice304ExecutorReleaseFixture struct {
	t         *testing.T
	mu        sync.Mutex
	requests  []string
	releases  []string
	checksums map[string]string
}

func (f *slice304ExecutorReleaseFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req.URL.String())
	f.mu.Unlock()
	if req.Method != http.MethodGet {
		return nil, fmt.Errorf("unexpected HTTP method %s", req.Method)
	}
	respond := func(status int, body string) *http.Response {
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}
	}
	switch req.URL.Host {
	case "api.github.com":
		if req.URL.Path != "/repos/lonegunmanb/sofa-executor/releases" || req.URL.Query().Get("per_page") != "100" {
			return nil, fmt.Errorf("unexpected release API request %s", req.URL.String())
		}
		payload := make([]map[string]any, 0, len(f.releases))
		for _, tag := range f.releases {
			payload = append(payload, map[string]any{
				"tag_name": tag,
				"assets": []map[string]string{{
					"name": "checksums.txt",
					"browser_download_url": "https://github.com/lonegunmanb/sofa-executor/releases/download/" +
						tag + "/checksums.txt",
				}},
			})
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		return respond(http.StatusOK, string(raw)), nil
	case "github.com":
		parts := strings.Split(strings.TrimPrefix(req.URL.Path, "/"), "/")
		if len(parts) != 6 || parts[0] != "lonegunmanb" || parts[1] != "sofa-executor" ||
			parts[2] != "releases" || parts[3] != "download" || parts[5] != "checksums.txt" {
			return nil, fmt.Errorf("unexpected release download request %s", req.URL.String())
		}
		body, ok := f.checksums[parts[4]]
		if !ok {
			return respond(http.StatusNotFound, "not found"), nil
		}
		return respond(http.StatusOK, body), nil
	default:
		return nil, fmt.Errorf("unexpected external release request %s", req.URL.String())
	}
}

func (f *slice304ExecutorReleaseFixture) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *slice304ExecutorReleaseFixture) onlyExpectedHosts() bool {
	for _, raw := range f.requested() {
		if !strings.HasPrefix(raw, "https://api.github.com/") && !strings.HasPrefix(raw, "https://github.com/") {
			return false
		}
	}
	return true
}

func TestQC304PlanRejectsIncompleteExecutorLock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*model.PluginRef)
		field  string
	}{
		{
			name:   "missing platform",
			mutate: func(ref *model.PluginRef) { delete(ref.Assets, "windows_amd64") },
			field:  "windows_amd64",
		},
		{
			name: "blank URL",
			mutate: func(ref *model.PluginRef) {
				asset := ref.Assets["linux_amd64"]
				asset.URL = "   "
				ref.Assets["linux_amd64"] = asset
			},
			field: "url",
		},
		{
			name: "blank BinaryName",
			mutate: func(ref *model.PluginRef) {
				asset := ref.Assets["darwin_arm64"]
				asset.BinaryName = ""
				ref.Assets["darwin_arm64"] = asset
			},
			field: "binary_name",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := slice304ArchiveProject(t)
			slice304RequireExecutor(t, filepath.Join(state, "config"))
			ref := slice304ArchiveRelease("0.1.7")
			tc.mutate(&ref)
			lock := slice304EncodeArchiveLock(t, map[string]model.PluginRef{"sofa": ref})
			require.NoError(t, os.WriteFile(filepath.Join(state, slice304ArchiveLockName), lock, 0600))
			archive := filepath.Join(t.TempDir(), "plan.sofaplan")
			code, stderr := slice304Plan(t, state, archive)
			assertSlice304PlanLockFailure(t, code, stderr)
			require.Contains(t, stderr, tc.field)
			require.NoFileExists(t, archive)
		})
	}
	t.Run("complete lock succeeds", func(t *testing.T) {
		state := slice304ArchiveProject(t)
		slice304RequireExecutor(t, filepath.Join(state, "config"))
		lock := slice304EncodeArchiveLock(t, map[string]model.PluginRef{"sofa": slice304ArchiveRelease("0.1.7")})
		require.NoError(t, os.WriteFile(filepath.Join(state, slice304ArchiveLockName), lock, 0600))
		archive := filepath.Join(t.TempDir(), "plan.sofaplan")
		code, stderr := slice304Plan(t, state, archive)
		require.Equal(t, cli.ExitSuccess, code, stderr)
		require.FileExists(t, archive)
	})
}

func TestQC304ArchiveRejectsNewPinOutsideBundledConstraint(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replacement string
	}{
		{name: "incompatible replacement lock", replacement: "0.2.0"},
		{name: "removed lock", replacement: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := slice304ArchiveProject(t)
			slice304RequireExecutor(t, filepath.Join(state, "config"))
			path := filepath.Join(state, slice304ArchiveLockName)
			require.NoError(t, os.WriteFile(path,
				slice304EncodeArchiveLock(t, map[string]model.PluginRef{"sofa": slice304ArchiveRelease("0.1.7")}), 0600))
			archive := filepath.Join(t.TempDir(), "good.sofaplan")
			code, stderr := slice304Plan(t, state, archive)
			require.Equal(t, cli.ExitSuccess, code, stderr)
			loaded, err := plan.LoadArchive(archive, t.TempDir(), plan.LoadArchiveOptions{})
			require.NoError(t, err)
			if tc.replacement == "" {
				require.NoError(t, os.Remove(path))
			} else {
				require.NoError(t, os.WriteFile(path,
					slice304EncodeArchiveLock(t, map[string]model.PluginRef{"sofa": slice304ArchiveRelease(tc.replacement)}), 0600))
			}
			out := filepath.Join(t.TempDir(), "invalid.sofaplan")
			err = plan.SaveArchive(out, loaded.Plan, plan.ArchiveSource{ConfigDir: filepath.Join(state, "config")})
			require.Error(t, err, "must not package a mismatched or unlocked executor pin")
			require.Contains(t, err.Error(), slice304ArchiveLockName)
			require.Contains(t, err.Error(), "sofa init")
			require.NoFileExists(t, out)
		})
	}
}

func TestQC304ExecutorDeclarationRejectsMisspelledBlock(t *testing.T) {
	for _, tc := range []struct {
		name     string
		raw      string
		contains []string
	}{
		{
			name: "singular required_executor block",
			raw: `sofa {
   required_executor {
     sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }
   }
 }`,
			contains: []string{"required_executor", "unsupported block"},
		},
		{
			name: "labeled required_executors block",
			raw: `sofa {
   required_executors "sofa" {
     sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }
   }
 }`,
			contains: []string{"required_executors", "labels"},
		},
		{
			name: "top-level required_executors block",
			raw: `required_executors {
  sofa = { source = "github.com/lonegunmanb/sofa-executor", version = "~> 0.1.0" }
}`,
			contains: []string{"required_executors"},
		},
		{
			name: "labeled executor block under required_executors",
			raw: `sofa {
   required_executors {
     sofa "executor" {
       source = "github.com/lonegunmanb/sofa-executor"
       version = "~> 0.1.0"
     }
   }
 }`,
			contains: []string{"required_executors", "unsupported block", "sofa"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := slice304ArchiveProject(t)
			require.NoError(t, os.WriteFile(filepath.Join(state, "config", "executors.sofa.hcl"), []byte(tc.raw), 0600))
			archive := filepath.Join(t.TempDir(), "plan.sofaplan")
			code, stderr := slice304Plan(t, state, archive)
			require.Equal(t, cli.ExitFailure, code, stderr)
			for _, expected := range tc.contains {
				require.Contains(t, stderr, expected)
			}
			require.NoFileExists(t, archive)
		})
	}
	t.Run("legacy project without sofa declaration stays valid", func(t *testing.T) {
		state := slice304ArchiveProject(t)
		archive := filepath.Join(t.TempDir(), "legacy.sofaplan")
		code, stderr := slice304Plan(t, state, archive)
		require.Equal(t, cli.ExitSuccess, code, stderr)
		require.FileExists(t, archive)
	})
}

func TestQC304RemovingDeclarationStopsBundlingExecutor(t *testing.T) {
	source, state := slice304ArchiveSource(t), t.TempDir()
	slice304RequireExecutor(t, source)
	fetcher := &slice304ArchiveInitFetcher{}
	require.NoError(t, project.Init(t.Context(), source, state, project.InitOptions{ReleaseFetcher: fetcher}))
	harnessBefore, err := os.ReadFile(filepath.Join(state, harness.LockFileName))
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(source, "executors.sofa.hcl")))
	require.NoError(t, project.Init(t.Context(), source, state, project.InitOptions{ReleaseFetcher: fetcher}))
	harnessAfter, err := os.ReadFile(filepath.Join(state, harness.LockFileName))
	require.NoError(t, err)
	require.Equal(t, harnessBefore, harnessAfter, "re-init without executors must not rewrite the harness lock")
	require.NoFileExists(t, filepath.Join(state, slice304ArchiveLockName))
	archive := filepath.Join(t.TempDir(), "plan.sofaplan")
	code, stderr := slice304Plan(t, state, archive)
	require.Equal(t, cli.ExitSuccess, code, stderr)
	loaded, err := plan.LoadArchive(archive, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)
	require.Empty(t, loaded.ExecutorLock)
	require.Empty(t, loaded.Manifest.ExecutorsLockSHA256)
	require.NotNil(t, loaded.PluginLock)
}

func TestSlice304ExecutorBindingLifecycle(t *testing.T) {
	loadVersioned := func(t *testing.T, version string) (string, model.PluginRef) {
		t.Helper()
		state := slice304ArchiveProject(t)
		slice304RequireExecutor(t, filepath.Join(state, "config"))
		pin := slice304ArchiveRelease(version)
		lock := slice304EncodeArchiveLock(t, map[string]model.PluginRef{"sofa": pin})
		archive := filepath.Join(t.TempDir(), version+".sofaplan")
		code, stderr := slice304PlanWithLock(t, state, archive, lock)
		require.Equal(t, cli.ExitSuccess, code, stderr)
		raw, err := os.ReadFile(archive)
		require.NoError(t, err)
		_, err = plan.LoadArchive(archive, t.TempDir(), plan.LoadArchiveOptions{})
		require.NoError(t, err)
		return fmt.Sprintf("%x", sha256.Sum256(raw)), pin
	}
	digest17, want17 := loadVersioned(t, "0.1.7")
	digest12, want12 := loadVersioned(t, "0.1.2")
	got17, ok := plan.ExecutorBindingForPlan(digest17)
	require.True(t, ok)
	require.Equal(t, want17, got17)
	got12, ok := plan.ExecutorBindingForPlan(digest12)
	require.True(t, ok)
	require.Equal(t, want12, got12)
	// Mutating the returned map must not poison the cache.
	got17.Assets["linux_amd64"] = model.PluginAsset{}
	again, ok := plan.ExecutorBindingForPlan(strings.ToUpper(digest17))
	require.True(t, ok)
	require.Equal(t, want17, again)

	legacyDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(legacyDir, "workflow.sofa.hcl"),
		[]byte(`output "status" { value = "ready" }`), 0600))
	p, err := plan.New(plan.Args{BundlePath: "config"})
	require.NoError(t, err)
	legacyArchive := filepath.Join(t.TempDir(), "legacy.sofaplan")
	require.NoError(t, plan.SaveArchive(legacyArchive, p, plan.ArchiveSource{ConfigDir: legacyDir}))
	raw, err := os.ReadFile(legacyArchive)
	require.NoError(t, err)
	_, err = plan.LoadArchive(legacyArchive, t.TempDir(), plan.LoadArchiveOptions{})
	require.NoError(t, err)
	_, ok = plan.ExecutorBindingForPlan(fmt.Sprintf("%x", sha256.Sum256(raw)))
	require.False(t, ok, "unversioned archives must not resolve an executor pin")
	_, ok = plan.ExecutorBindingForPlan(strings.Repeat("0", 64))
	require.False(t, ok, "unknown digests must not resolve an executor pin")
	_, ok = plan.ExecutorBindingForPlan("")
	require.False(t, ok)
}

func slice304PlanWithLock(t *testing.T, state, out string, lock []byte) (int, string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(state, slice304ArchiveLockName), lock, 0600))
	return slice304Plan(t, state, out)
}

func TestQC304InitInjectionSeamWinsOverDefaultTransport(t *testing.T) {
	source, state := t.TempDir(), t.TempDir()
	slice304RequireExecutor(t, source)
	forbidden := &slice304RecordingTransport{}
	restore := project.SetExecutorReleaseTransport(forbidden)
	defer restore()
	fetcher := &slice304ArchiveInitFetcher{}
	var stdout, stderr bytes.Buffer
	code := cli.Run(t.Context(), []string{"init", source, "--state-dir", state},
		nil, &stdout, &stderr, cli.Options{ReleaseFetcher: fetcher})
	require.Equal(t, cli.ExitSuccess, code, stderr.String())
	require.Equal(t, []string{"github.com/lonegunmanb/sofa-executor"}, fetcher.sources)
	require.Empty(t, forbidden.urls, "injected resolver must win over the default release transport")
}

type slice304RecordingTransport struct {
	mu   sync.Mutex
	urls []string
}

func (r *slice304RecordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.urls = append(r.urls, req.URL.String())
	r.mu.Unlock()
	return nil, fmt.Errorf("unexpected default release transport request %s", req.URL.String())
}
