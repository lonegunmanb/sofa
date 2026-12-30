package project

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	err := lockProjectExecutors(t.Context(), state, func(_ context.Context, source, _ string) ([]model.PluginRef, error) {
		sources = append(sources, source)
		return []model.PluginRef{
			slice304Release("0.2.0", '5'), slice304Release("0.1.7", 'a'), slice304Release("0.1.2", '1'),
		}, nil
	})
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
	err := lockProjectExecutors(t.Context(), state, func(context.Context, string, string) ([]model.PluginRef, error) {
		return nil, resolveErr
	})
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
	err := lockProjectExecutors(t.Context(), state, func(_ context.Context, source, _ string) ([]model.PluginRef, error) {
		sources = append(sources, source)
		return []model.PluginRef{slice304Release("0.2.0", '5'), slice304Release("0.0.9", '1')}, nil
	})
	require.Equal(t, []string{slice304Source}, sources)
	require.ErrorContains(t, err, "~> 0.1.0")
	require.NoFileExists(t, filepath.Join(state, slice304LockName))
	require.Equal(t, harnessBefore, slice304Read(t, harnessPath))
}

func testSlice304IncompleteRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		mutate func(*model.PluginRef)
	}{
		{
			name:   "missing windows platform",
			mutate: func(ref *model.PluginRef) { delete(ref.Assets, "windows_amd64") },
		},
		{
			name: "blank asset url",
			mutate: func(ref *model.PluginRef) {
				asset := ref.Assets["linux_amd64"]
				asset.URL = ""
				ref.Assets["linux_amd64"] = asset
			},
		},
		{
			name: "blank binary name",
			mutate: func(ref *model.PluginRef) {
				asset := ref.Assets["darwin_arm64"]
				asset.BinaryName = ""
				ref.Assets["darwin_arm64"] = asset
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := slice304ProjectState(t)
			slice304AddExecutorConfig(t, state)
			harnessPath := filepath.Join(state, harness.LockFileName)
			harnessBefore := slice304Read(t, harnessPath)
			candidate := slice304Release("0.1.7", 'a')
			tc.mutate(&candidate)
			require.NoError(t, candidate.Validate(), "generic PluginRef validation permits incomplete executor assets")

			var sources []string
			err := lockProjectExecutors(t.Context(), state, func(_ context.Context, source, _ string) ([]model.PluginRef, error) {
				sources = append(sources, source)
				return []model.PluginRef{candidate}, nil
			})
			require.Equal(t, []string{slice304Source}, sources)
			require.Error(t, err)
			require.NoFileExists(t, filepath.Join(state, slice304LockName))
			require.Equal(t, harnessBefore, slice304Read(t, harnessPath))
		})
	}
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

func TestQC304DefaultExecutorReleaseResolver(t *testing.T) {
	fixture := &slice304DefaultReleaseFixture{releases: []string{"v0.1.2", "v0.1.7", "v0.2.0"}}
	restore := SetExecutorReleaseTransport(fixture)
	defer restore()
	state := slice304ProjectState(t)
	slice304AddExecutorConfig(t, state)
	require.NoError(t, lockProjectExecutors(t.Context(), state, defaultExecutorReleaseResolver()))
	raw := slice304Read(t, filepath.Join(state, slice304LockName))
	var lock struct {
		FormatVersion int                        `json:"format_version"`
		Executors     map[string]model.PluginRef `json:"executors"`
	}
	require.NoError(t, json.Unmarshal(raw, &lock))
	require.Equal(t, 1, lock.FormatVersion)
	require.Len(t, lock.Executors, 1)
	ref := lock.Executors["sofa"]
	require.Equal(t, slice304Source, ref.Source)
	require.Equal(t, "0.1.7", ref.Version)
	require.Len(t, ref.Assets, 4)
	for _, platform := range []string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64"} {
		asset, ok := ref.Assets[platform]
		require.True(t, ok, "missing %s", platform)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("v0.1.7"+platform))), asset.SHA256)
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
	require.NotEmpty(t, fixture.calls)
	require.True(t, fixture.allExpected(t), "resolver made an unexpected external request")
}

func TestQC304DefaultResolverRejectsBadReleaseMetadata(t *testing.T) {
	t.Run("non github source", func(t *testing.T) {
		resolver := defaultExecutorReleaseResolver()
		_, err := resolver(t.Context(), "gitlab.com/lonegunmanb/sofa-executor", "")
		require.ErrorContains(t, err, "github.com")
	})
	t.Run("malformed checksums", func(t *testing.T) {
		fixture := &slice304DefaultReleaseFixture{
			releases:         []string{"v0.1.7"},
			checksumOverride: map[string]string{"v0.1.7": "not-a-sha  sofa-executor_linux_amd64.zip\n"},
		}
		restore := SetExecutorReleaseTransport(fixture)
		defer restore()
		resolver := defaultExecutorReleaseResolver()
		_, err := resolver(t.Context(), slice304Source, "~> 0.1.0")
		require.ErrorContains(t, err, "checksums")
	})
	t.Run("unexpected external host", func(t *testing.T) {
		fixture := &slice304DefaultReleaseFixture{
			releases:         []string{"v0.1.7"},
			checksumOverride: map[string]string{"v0.1.7": "https://evil.example.invalid/checksums.txt"},
		}
		restore := SetExecutorReleaseTransport(fixture)
		defer restore()
		resolver := defaultExecutorReleaseResolver()
		_, err := resolver(t.Context(), slice304Source, "~> 0.1.0")
		require.ErrorContains(t, err, "unexpected external")
	})
}

func TestR2DefaultResolverFiltersIncompatibleReleaseChecksums(t *testing.T) {
	t.Run("incompatible malformed release is ignored", func(t *testing.T) {
		fixture := &slice304DefaultReleaseFixture{
			releases: []string{"v0.2.0", "v0.1.7"},
			checksumOverride: map[string]string{
				"v0.2.0": "checksums are generated with a new format in this major line\n",
			},
		}
		restore := SetExecutorReleaseTransport(fixture)
		defer restore()
		state := slice304ProjectState(t)
		slice304AddExecutorConfig(t, state)
		require.NoError(t, lockProjectExecutors(t.Context(), state, defaultExecutorReleaseResolver()))
		raw := slice304Read(t, filepath.Join(state, slice304LockName))
		var lock struct {
			Executors map[string]model.PluginRef `json:"executors"`
		}
		require.NoError(t, json.Unmarshal(raw, &lock))
		require.Equal(t, "0.1.7", lock.Executors["sofa"].Version)
		require.Len(t, lock.Executors["sofa"].Assets, 4)
		for _, call := range fixture.requested() {
			require.NotContains(t, call, "/v0.2.0/",
				"out-of-range release checksums must not be requested")
		}
	})
	t.Run("malformed only eligible release fails without publishing lock", func(t *testing.T) {
		fixture := &slice304DefaultReleaseFixture{
			releases: []string{"v0.2.0", "v0.1.7"},
			checksumOverride: map[string]string{
				"v0.2.0": "checksums are generated with a new format in this major line\n",
				"v0.1.7": "not-a-sha  sofa-executor_linux_amd64.zip\n",
			},
		}
		restore := SetExecutorReleaseTransport(fixture)
		defer restore()
		state := slice304ProjectState(t)
		slice304AddExecutorConfig(t, state)
		err := lockProjectExecutors(t.Context(), state, defaultExecutorReleaseResolver())
		require.ErrorContains(t, err, "checksums")
		require.NoFileExists(t, filepath.Join(state, slice304LockName))
		for _, call := range fixture.requested() {
			require.NotContains(t, call, "/v0.2.0/",
				"out-of-range release checksums must not be requested")
		}
	})
}

type slice304DefaultReleaseFixture struct {
	mu               sync.Mutex
	calls            []string
	releases         []string
	checksumOverride map[string]string
}

func (f *slice304DefaultReleaseFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req.URL.String())
	f.mu.Unlock()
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
		if req.URL.Path != "/repos/lonegunmanb/sofa-executor/releases" {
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
		if body, ok := f.checksumOverride[parts[4]]; ok {
			if strings.HasPrefix(body, "https://") {
				return nil, fmt.Errorf("unexpected external host %s", body)
			}
			return respond(http.StatusOK, body), nil
		}
		var body strings.Builder
		for _, platform := range []string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64"} {
			fmt.Fprintf(&body, "%x  sofa-executor_%s.zip\n",
				sha256.Sum256([]byte(parts[4]+platform)), platform)
		}
		return respond(http.StatusOK, body.String()), nil
	default:
		return nil, fmt.Errorf("unexpected external host %s", req.URL.Host)
	}
}

func (f *slice304DefaultReleaseFixture) allExpected(t *testing.T) bool {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, call := range f.calls {
		if !strings.HasPrefix(call, "https://api.github.com/") && !strings.HasPrefix(call, "https://github.com/") {
			return false
		}
	}
	return true
}

func (f *slice304DefaultReleaseFixture) requested() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}
