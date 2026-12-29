package installer_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/plugin/installer"
)

func sha256Hex(contents string) string {
	sum := sha256.Sum256([]byte(contents))
	return fmt.Sprintf("%x", sum)
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

type staticFetcher struct {
	contents string
	calls    atomic.Int32
}

func (f *staticFetcher) Fetch(context.Context, model.PluginRef, model.PluginAsset) (io.ReadCloser, error) {
	f.calls.Add(1)
	return io.NopCloser(strings.NewReader(f.contents)), nil
}

type versionFetcher struct{}

func (versionFetcher) Fetch(_ context.Context, ref model.PluginRef, _ model.PluginAsset) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("version-" + ref.Version)), nil
}

type fetcherFunc func(context.Context, model.PluginRef, model.PluginAsset) (io.ReadCloser, error)

func (f fetcherFunc) Fetch(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
	return f(ctx, ref, asset)
}

func TestParallelColdVersionsCreateSharedCacheDirs(t *testing.T) {
	const source = "plugins.example.test/team/executor"
	for round := 0; round < 8; round++ {
		t.Run(fmt.Sprintf("round_%d", round), func(t *testing.T) {
			cache := &installer.CacheStore{
				CacheDir: t.TempDir(),
				Policy:   installer.TrustPolicy{AllowedSources: []string{source}},
				Fetcher:  versionFetcher{},
			}
			const count = 24
			start := make(chan struct{})
			type result struct {
				version string
				path    string
				err     error
			}
			results := make(chan result, count)
			for index := 0; index < count; index++ {
				version := fmt.Sprintf("1.2.%d", index)
				go func() {
					<-start
					contents := "version-" + version
					ref := model.PluginRef{Source: source, Version: version, Assets: map[string]model.PluginAsset{
						"linux_amd64": {SHA256: sha256Hex(contents)},
					}}
					path, err := cache.Ensure(t.Context(), ref, "linux", "amd64")
					results <- result{version: version, path: path, err: err}
				}()
			}
			close(start)
			seen := make(map[string]string, count)
			for index := 0; index < count; index++ {
				got := <-results
				require.NoError(t, got.err, "version %s", got.version)
				require.NotEmpty(t, got.path)
				require.Equal(t, "version-"+got.version, readFileString(t, got.path))
				if previous, duplicate := seen[got.path]; duplicate {
					require.Failf(t, "duplicate cache path", "versions %s and %s share %s", previous, got.version, got.path)
				}
				seen[got.path] = got.version
				if runtime.GOOS != "windows" {
					info, err := os.Stat(got.path)
					require.NoError(t, err)
					require.Equal(t, os.FileMode(0o555), info.Mode().Perm())
				}
			}
		})
	}
}

func TestSourceCacheIdentityIsolation(t *testing.T) {
	const sourceA = "plugins.example.test/team/my_group/runner"
	const sourceB = "plugins.example.test/team/my/group_runner"
	const contents = "identical inert bytes"
	fetcher := &staticFetcher{contents: contents}
	cache := &installer.CacheStore{
		CacheDir: t.TempDir(),
		Policy:   installer.TrustPolicy{AllowedSources: []string{sourceA, sourceB}},
		Fetcher:  fetcher,
	}
	refA := model.PluginRef{Source: sourceA, Version: "1.2.3", Assets: map[string]model.PluginAsset{
		"linux_amd64": {SHA256: sha256Hex(contents), BinaryName: "runner"},
	}}
	pathA, err := ensureLinux(t, cache, refA)
	require.NoError(t, err)
	require.Equal(t, contents, readFileString(t, pathA))
	require.EqualValues(t, 1, fetcher.calls.Load())

	cache.Policy.Offline = true
	refB := refA
	refB.Source = sourceB
	got, err := ensureLinux(t, cache, refB)
	require.ErrorIs(t, err, installer.ErrPluginNotCachedOffline)
	require.Empty(t, got)
	require.EqualValues(t, 1, fetcher.calls.Load(), "offline collision must not fetch")

	cache.Policy.Offline = false
	pathB, err := ensureLinux(t, cache, refB)
	require.NoError(t, err)
	require.NotEqual(t, pathA, pathB)
	require.Equal(t, contents, readFileString(t, pathB))
	require.EqualValues(t, 2, fetcher.calls.Load())
}

func TestLongPluginSourceCachePath(t *testing.T) {
	const contents = "long source fixture"
	segment := func(letter string) string { return strings.Repeat(letter, 80) }
	longSource := "plugins.example.test/" + strings.Join([]string{segment("a"), segment("b"), segment("c"), segment("d")}, "/")
	require.Greater(t, len(longSource), 255)
	cache := &installer.CacheStore{
		CacheDir: t.TempDir(),
		Policy:   installer.TrustPolicy{AllowedSources: []string{longSource}},
		Fetcher:  &staticFetcher{contents: contents},
	}
	ref := model.PluginRef{Source: longSource, Version: "1.2.3", Assets: map[string]model.PluginAsset{
		"linux_amd64": {SHA256: sha256Hex(contents)},
	}}
	path, err := ensureLinux(t, cache, ref)
	require.NoError(t, err)
	require.Equal(t, contents, readFileString(t, path))
	rel, err := filepath.Rel(cache.CacheDir, path)
	require.NoError(t, err)
	require.True(t, filepath.IsLocal(rel))
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		require.LessOrEqual(t, len(part), 255, "cache path component %q exceeds filesystem limit", part)
	}
}

func TestPublishModeBoundaryAndRestoredMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode")
	}
	t.Run("publish boundary is already 0555", func(t *testing.T) {
		cache, _, _ := cacheWithFetchCounts(t)
		ref := lockedRef("")
		var observed []os.FileMode
		installer.SetAfterPublishRenameObserverForTest(cache, func(finalPath string) {
			info, err := os.Stat(finalPath)
			if err != nil {
				if os.IsNotExist(err) {
					return
				}
				t.Errorf("stat published binary %q: %v", finalPath, err)
				return
			}
			observed = append(observed, info.Mode().Perm())
		})
		installed, err := ensureLinux(t, cache, ref)
		require.NoError(t, err)
		require.NotEmpty(t, observed)
		for _, mode := range observed {
			require.Equal(t, os.FileMode(0o555), mode, "published binary must be 0555 at rename boundary")
		}
		info, err := os.Stat(installed)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o555), info.Mode().Perm())
	})
	t.Run("restored 0600 cache hit is repaired or rejected", func(t *testing.T) {
		for _, offline := range []bool{false, true} {
			t.Run(fmt.Sprintf("offline=%t", offline), func(t *testing.T) {
				cache, fetcher, requests := cacheWithFetchCounts(t)
				ref := lockedRef("")
				installed, err := ensureLinux(t, cache, ref)
				require.NoError(t, err)
				require.NoError(t, os.Chmod(installed, 0o600))
				cache.Policy.Offline = offline
				got, err := ensureLinux(t, cache, ref)
				if err == nil {
					info, statErr := os.Stat(got)
					require.NoError(t, statErr)
					require.Equal(t, os.FileMode(0o555), info.Mode().Perm())
				}
				require.EqualValues(t, 1, fetcher.calls.Load(), "mode-only cache hit must not refetch")
				require.EqualValues(t, 1, requests.Load())
			})
		}
	})
}

func TestImplicitAssetURLsArePlatformSpecific(t *testing.T) {
	const amdContents = "inert amd64 platform fixture"
	const armContents = "inert arm64 platform fixture"
	const amdPath = "/lonegunmanb/sofa-executor/releases/download/v1.2.3/sofa-executor_linux_amd64"
	const armPath = "/lonegunmanb/sofa-executor/releases/download/v1.2.3/sofa-executor_linux_arm64"
	var amdRequests, armRequests atomic.Int32
	client := fixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case amdPath:
			amdRequests.Add(1)
			_, _ = io.WriteString(w, amdContents)
		case armPath:
			armRequests.Add(1)
			_, _ = io.WriteString(w, armContents)
		default:
			http.NotFound(w, r)
		}
	})
	cache := cacheFor(t, installer.HTTPFileFetcher{Client: client})
	ref := model.PluginRef{Source: source, Version: "1.2.3", Assets: map[string]model.PluginAsset{
		"linux_amd64": {SHA256: sha256Hex(amdContents)},
		"linux_arm64": {SHA256: sha256Hex(armContents)},
	}}
	amdInstalled, err := ensureLinux(t, cache, ref)
	require.NoError(t, err)
	armInstalled, err := cache.Ensure(t.Context(), ref, "linux", "arm64")
	require.NoError(t, err)
	require.NotEqual(t, amdInstalled, armInstalled)
	require.Equal(t, binaryName, filepath.Base(amdInstalled))
	require.Equal(t, binaryName, filepath.Base(armInstalled))
	require.Equal(t, amdContents, readFileString(t, amdInstalled))
	require.Equal(t, armContents, readFileString(t, armInstalled))
	require.EqualValues(t, 1, amdRequests.Load())
	require.EqualValues(t, 1, armRequests.Load())
}

type forgeImplicitFetcher struct {
	inner installer.HTTPFileFetcher
	seen  atomic.Value
}

func (f *forgeImplicitFetcher) Fetch(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
	f.seen.Store(asset.URL)
	if asset.URL == "" {
		asset.URL = "https://" + ref.Source + "/artifacts/" + ref.Version + "/linux-amd64"
	}
	return f.inner.Fetch(ctx, ref, asset)
}

func TestCustomFetcherDerivesOmittedAssetURL(t *testing.T) {
	const artifactPath = "/lonegunmanb/sofa-executor/artifacts/1.2.3/linux-amd64"
	var requests atomic.Int32
	client := fixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != artifactPath {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, binaryContents)
	})
	fetcher := &forgeImplicitFetcher{inner: installer.HTTPFileFetcher{Client: client}}
	cache := cacheFor(t, fetcher)
	ref := model.PluginRef{Source: source, Version: "1.2.3", Assets: map[string]model.PluginAsset{
		"linux_amd64": {SHA256: sha256Hex(binaryContents)},
	}}
	installed, err := ensureLinux(t, cache, ref)
	require.NoError(t, err)
	assertInstalled(t, cache, ref, installed)
	require.EqualValues(t, 1, requests.Load())
	require.Equal(t, "", fetcher.seen.Load(), "custom fetcher must receive the omitted URL unchanged")

	cache.Policy.Offline = true
	hit, err := ensureLinux(t, cache, ref)
	require.NoError(t, err)
	require.Equal(t, installed, hit)
	require.EqualValues(t, 1, requests.Load())
}

func TestCustomFetcherFlightIsolationBetweenOmittedAndExplicitURLs(t *testing.T) {
	const derivedPath = "/lonegunmanb/sofa-executor/artifacts/1.2.3/linux-amd64"
	const explicitPath = "/lonegunmanb/sofa-executor/releases/download/v1.2.3/" + binaryName + "_linux_amd64"
	implicitStarted, releaseImplicit := make(chan struct{}), make(chan struct{})
	var implicitOnce sync.Once
	var derivedRequests, explicitRequests atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), fixtureTimeout)
	defer cancel()
	client := fixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case derivedPath:
			derivedRequests.Add(1)
			implicitOnce.Do(func() { close(implicitStarted) })
			select {
			case <-releaseImplicit:
			case <-ctx.Done():
			}
			http.NotFound(w, r)
		case explicitPath:
			explicitRequests.Add(1)
			_, _ = io.WriteString(w, binaryContents)
		default:
			http.NotFound(w, r)
		}
	})
	inner := installer.HTTPFileFetcher{Client: client}
	cache := cacheFor(t, fetcherFunc(func(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
		if asset.URL == "" {
			asset.URL = "https://github.com" + derivedPath
		}
		return inner.Fetch(ctx, ref, asset)
	}))
	implicit, explicit := lockedRef(""), lockedRef("")
	implicitAsset := implicit.Assets["linux_amd64"]
	implicitAsset.URL = ""
	implicit.Assets["linux_amd64"] = implicitAsset
	explicitAsset := explicit.Assets["linux_amd64"]
	explicitAsset.URL = "https://github.com" + explicitPath
	explicit.Assets["linux_amd64"] = explicitAsset

	explicitCtx, stopExplicit := context.WithCancel(ctx)
	defer stopExplicit()
	joined := make(chan downloadSubscription, 2)
	installer.SetDownloadSubscriptionObserverForTest(cache, func(caller context.Context, key string) {
		if caller == explicitCtx {
			select {
			case joined <- downloadSubscription{caller: caller, key: key}:
			case <-ctx.Done():
			}
		}
	})
	implicitResult := asyncEnsure(ctx, cache, implicit)
	select {
	case <-implicitStarted:
	case got := <-implicitResult:
		t.Fatalf("omitted URL never reached the custom route: %+v", got)
	case <-ctx.Done():
		t.Fatalf("waiting for omitted URL request: %v", ctx.Err())
	}
	explicitResult := asyncEnsure(explicitCtx, cache, explicit)
	awaitSubscription(t, explicitCtx, joined, explicitResult)
	var explicitGot ensureResult
	select {
	case explicitGot = <-explicitResult:
	case <-time.After(2 * time.Second):
		close(releaseImplicit)
		awaitEnsure(t, ctx, implicitResult)
		t.Fatal("explicit URL was blocked by the unrelated implicit flight")
	}
	close(releaseImplicit)
	implicitGot := awaitEnsure(t, ctx, implicitResult)
	require.ErrorContains(t, implicitGot.err, "404")
	require.NoError(t, explicitGot.err)
	assertInstalled(t, cache, explicit, explicitGot.path)
	require.EqualValues(t, 1, derivedRequests.Load())
	require.EqualValues(t, 1, explicitRequests.Load(), "explicit caller must fetch its own route without retry")
}

func TestAssetURLAdmissionIndependentOfCacheState(t *testing.T) {
	const validURL = "https://" + source + "/releases/download/v1.2.3/" + binaryName
	const invalidURL = "http://" + source + "/releases/download/v1.2.3/" + binaryName
	var requests atomic.Int32
	client := fixtureServer(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, binaryContents)
	})
	fetcher := installer.HTTPFileFetcher{Client: client}
	online := cacheFor(t, fetcher)
	ref := lockedRef("")
	asset := ref.Assets["linux_amd64"]
	asset.URL = validURL
	ref.Assets["linux_amd64"] = asset
	installed, err := ensureLinux(t, online, ref)
	require.NoError(t, err)
	assertInstalled(t, online, ref, installed)
	require.EqualValues(t, 1, requests.Load())

	asset.URL = invalidURL
	ref.Assets["linux_amd64"] = asset
	got, err := ensureLinux(t, online, ref)
	require.Error(t, err)
	require.Empty(t, got)
	require.EqualValues(t, 1, requests.Load())

	online.Policy.Offline = true
	got, err = ensureLinux(t, online, ref)
	require.Error(t, err)
	require.Empty(t, got)
	require.EqualValues(t, 1, requests.Load())
	online.Policy.Offline = false

	cold := &installer.CacheStore{CacheDir: t.TempDir(), Policy: online.Policy, Fetcher: fetcher}
	got, err = ensureLinux(t, cold, ref)
	require.Error(t, err)
	require.Empty(t, got)
	require.EqualValues(t, 1, requests.Load())
	assertNoCachedBinary(t, cold)
}

func TestFlightIsolationByEffectiveFetchInputs(t *testing.T) {
	const oldPath = "/lonegunmanb/sofa-executor/releases/download/v1.2.3/old"
	const newPath = "/lonegunmanb/sofa-executor/releases/download/v1.2.3/new"
	oldStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	var oldOnce sync.Once
	var oldRequests, newRequests atomic.Int32
	client := fixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case oldPath:
			oldRequests.Add(1)
			oldOnce.Do(func() { close(oldStarted) })
			select {
			case <-releaseOld:
			case <-r.Context().Done():
				return
			}
			http.NotFound(w, r)
		case newPath:
			newRequests.Add(1)
			_, _ = io.WriteString(w, binaryContents)
		default:
			http.NotFound(w, r)
		}
	})
	cache := cacheFor(t, installer.HTTPFileFetcher{Client: client})
	oldRef := lockedRef("")
	oldAsset := oldRef.Assets["linux_amd64"]
	oldAsset.URL = "https://github.com" + oldPath
	oldRef.Assets["linux_amd64"] = oldAsset
	newRef := lockedRef("")
	newAsset := newRef.Assets["linux_amd64"]
	newAsset.URL = "https://github.com" + newPath
	newRef.Assets["linux_amd64"] = newAsset

	ctx, cancel := context.WithTimeout(t.Context(), fixtureTimeout)
	defer cancel()
	oldResult := asyncEnsure(ctx, cache, oldRef)
	select {
	case <-oldStarted:
	case got := <-oldResult:
		t.Fatalf("old URL Ensure returned before request started: %+v", got)
	case <-ctx.Done():
		t.Fatalf("waiting for old URL request: %v", ctx.Err())
	}
	newResult := asyncEnsure(ctx, cache, newRef)
	select {
	case gotNew := <-newResult:
		require.NoError(t, gotNew.err)
		assertInstalled(t, cache, newRef, gotNew.path)
	case <-time.After(2 * time.Second):
		close(releaseOld)
		t.Fatal("replacement URL was blocked by unrelated in-flight old URL")
	}
	close(releaseOld)
	gotOld := awaitEnsure(t, ctx, oldResult)
	require.Error(t, gotOld.err)
	require.Empty(t, gotOld.path)
	require.EqualValues(t, 1, oldRequests.Load())
	require.EqualValues(t, 1, newRequests.Load())
}

func TestFlightIsolationAcrossStoresSharingCacheDir(t *testing.T) {
	cacheDir := t.TempDir()
	policy := installer.TrustPolicy{AllowedSources: []string{organization}, DownloadTimeout: fixtureTimeout}
	blockedStarted := make(chan struct{})
	releaseBlocked := make(chan struct{})
	var blockedOnce sync.Once
	blockingFetcher := fetcherFunc(func(ctx context.Context, _ model.PluginRef, _ model.PluginAsset) (io.ReadCloser, error) {
		blockedOnce.Do(func() { close(blockedStarted) })
		select {
		case <-releaseBlocked:
			return nil, errors.New("blocked store failed")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	blockedStore := &installer.CacheStore{CacheDir: cacheDir, Policy: policy, Fetcher: blockingFetcher}
	workingStore := &installer.CacheStore{CacheDir: cacheDir, Policy: policy, Fetcher: &staticFetcher{contents: binaryContents}}
	ref := lockedRef("")

	ctx, cancel := context.WithTimeout(t.Context(), fixtureTimeout)
	defer cancel()
	blockedResult := asyncEnsure(ctx, blockedStore, ref)
	select {
	case <-blockedStarted:
	case got := <-blockedResult:
		t.Fatalf("blocked store returned before starting: %+v", got)
	case <-ctx.Done():
		t.Fatalf("waiting for blocked store request: %v", ctx.Err())
	}
	workingResult := asyncEnsure(ctx, workingStore, ref)
	select {
	case got := <-workingResult:
		require.NoError(t, got.err)
		assertInstalled(t, workingStore, ref, got.path)
	case <-time.After(2 * time.Second):
		close(releaseBlocked)
		t.Fatal("working store was blocked by another store's in-flight download")
	}
	close(releaseBlocked)
	gotBlocked := awaitEnsure(t, ctx, blockedResult)
	require.Error(t, gotBlocked.err)
	require.Empty(t, gotBlocked.path)
}
