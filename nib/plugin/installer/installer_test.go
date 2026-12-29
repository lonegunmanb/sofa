package installer_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/plugin/installer"
)

const (
	organization    = "github.com/lonegunmanb"
	source          = organization + "/sofa-executor"
	binaryName      = "sofa-executor"
	binaryContents  = "inert locked plugin fixture"
	changedContents = "inert forged plugin fixture"
	fixtureTimeout  = 10 * time.Second
)

// Keep the switch nonconstant so linters can check the pending assertions.
var installerPending = true

func lockedRef(ext string) model.PluginRef {
	return model.PluginRef{Source: source, Version: "1.2.3", Assets: map[string]model.PluginAsset{
		"linux_amd64": {SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(binaryContents))), URL: "https://" + source + "/releases/download/v1.2.3/" + binaryName + ext},
	}}
}

func cacheFor(t *testing.T, fetcher installer.PluginFetcher) *installer.CacheStore {
	t.Helper()
	return &installer.CacheStore{CacheDir: t.TempDir(), Fetcher: fetcher, Policy: installer.TrustPolicy{
		AllowedSources: []string{organization}, DownloadTimeout: fixtureTimeout,
	}}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// loopbackClient keeps the logical URLs visible to the production HTTP client
// (including redirect checks) while sending every request to the local fixture.
func loopbackClient(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()
	endpoint, err := url.Parse(server.URL)
	require.NoError(t, err)
	return &http.Client{Timeout: fixtureTimeout, Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		local := req.Clone(req.Context())
		local.Host = req.URL.Host
		local.URL.Scheme, local.URL.Host = endpoint.Scheme, endpoint.Host
		resp, err := server.Client().Transport.RoundTrip(local)
		if resp != nil {
			resp.Request = req
		}
		return resp, err
	})}
}

type localFetcher struct{ client *http.Client }

func (f localFetcher) Fetch(ctx context.Context, _ model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("fixture returned HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func ensureLinux(t *testing.T, cache *installer.CacheStore, ref model.PluginRef) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), fixtureTimeout)
	defer cancel()
	return cache.Ensure(ctx, ref, "linux", "amd64")
}

func assertInstalled(t *testing.T, cache *installer.CacheStore, ref model.PluginRef, path string) {
	t.Helper()
	rel, err := filepath.Rel(cache.CacheDir, path)
	require.NoError(t, err)
	require.True(t, filepath.IsLocal(rel), "installed path %q is outside cache", path)
	suffix := filepath.Join(ref.Version, "linux_amd64", ref.Assets["linux_amd64"].SHA256, binaryName)
	require.True(t, strings.HasSuffix(rel, string(filepath.Separator)+suffix), "path %q must end in a source segment followed by %q", rel, suffix)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, binaryContents, string(data))
	stat, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, stat.Mode().IsRegular())
	if runtime.GOOS == "windows" {
		t.Cleanup(func() {
			// Clear the read-only attribute before TempDir removes the fixture.
			if err := os.Chmod(path, 0o755); err != nil && !os.IsNotExist(err) {
				t.Errorf("restore writable cache fixture: %v", err)
			}
		})
	} else {
		require.Equal(t, os.FileMode(0o555), stat.Mode().Perm())
	}
}

func assertNoCachedBinary(t *testing.T, cache *installer.CacheStore) {
	t.Helper()
	err := filepath.WalkDir(cache.CacheDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == binaryName {
			t.Errorf("failed install published %s", path)
		}
		return err
	})
	require.NoError(t, err)
}

func fixtureServer(t *testing.T, handler http.HandlerFunc) *http.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return loopbackClient(t, server)
}

type countedFetcher struct {
	installer.PluginFetcher
	calls atomic.Int32
}

func (f *countedFetcher) Fetch(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
	f.calls.Add(1)
	return f.PluginFetcher.Fetch(ctx, ref, asset)
}

func cacheWithFetchCounts(t *testing.T) (*installer.CacheStore, *countedFetcher, *atomic.Int32) {
	t.Helper()
	requests := new(atomic.Int32)
	client := fixtureServer(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, binaryContents)
	})
	fetcher := &countedFetcher{PluginFetcher: localFetcher{client: client}}
	return cacheFor(t, fetcher), fetcher, requests
}

func TestCacheStoreAdversarial(t *testing.T) {
	// Probe 1: caller_cancel_isolation overlaps callers of the same Ensure entry point.
	// Probe 2: platform_and_policy keeps distinct platform digests apart for one source and version.
	// Probe 3: cache_hit_tampering and offline verify on-disk integrity, including after reopening.
	// Probe 4: download_tampering checks rollback, caller_cancel_isolation checks shared waiting, and admission checks policy changes.
	// Probe 5: archive_checks and redirect_checks cross real ZIP/filesystem and loopback HTTP boundaries.
	t.Run("platform_and_policy", testPlatformAndPolicy)
	t.Run("admission", testAdmission)
	t.Run("download_tampering", testDownloadTampering)
	t.Run("cache_hit_tampering", testCacheHitTampering)
	t.Run("caller_cancel_isolation", testCallerCancelIsolation)
	t.Run("archive_checks", testArchiveChecks)
	t.Run("redirect_checks", testRedirectChecks)
	t.Run("offline", testOffline)
}

func testPlatformAndPolicy(t *testing.T) {
	t.Run("distinct platform cache keys", testPlatformCacheKeys)
	for _, tc := range []struct {
		name       string
		mutate     func(*model.PluginRef)
		goos, arch string
	}{
		{"segment boundary", func(ref *model.PluginRef) {
			ref.Source = "github.com/lonegunmanb-evil/sofa-executor"
			asset := ref.Assets["linux_amd64"]
			asset.URL = strings.Replace(asset.URL, source, ref.Source, 1)
			ref.Assets["linux_amd64"] = asset
		}, "linux", "amd64"},
		{"missing platform", func(*model.PluginRef) {}, "linux", "arm64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := fixtureServer(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				_, _ = io.WriteString(w, binaryContents)
			})
			ref := lockedRef("")
			tc.mutate(&ref)
			cache := cacheFor(t, installer.HTTPFileFetcher{Client: client})
			got, err := cache.Ensure(t.Context(), ref, tc.goos, tc.arch)
			if installerPending {
				// PENDING_IMPL: reject disallowed sources and missing platforms before fetching.
				t.Skip("pending implementation in next worker")
			}
			require.Error(t, err)
			require.Empty(t, got)
			require.Zero(t, calls.Load())
			assertNoCachedBinary(t, cache)
		})
	}
}

func testAdmission(t *testing.T) {
	t.Run("revoked source cannot reuse a warm cache", func(t *testing.T) {
		online, fetcher, requests := cacheWithFetchCounts(t)
		ref := lockedRef("")
		installed, err := ensureLinux(t, online, ref)
		if installerPending {
			// PENDING_IMPL: seed a cache entry and recheck admission under a new allowlist.
			t.Skip("pending implementation in next worker")
		}
		require.NoError(t, err)
		assertInstalled(t, online, ref, installed)
		require.EqualValues(t, 1, fetcher.calls.Load())
		require.EqualValues(t, 1, requests.Load())
		reopened := &installer.CacheStore{CacheDir: online.CacheDir, Policy: online.Policy, Fetcher: fetcher}
		reopened.Policy.AllowedSources = []string{organization + "/other-executor"}
		got, err := ensureLinux(t, reopened, ref)
		require.Error(t, err)
		require.Empty(t, got)
		require.EqualValues(t, 1, fetcher.calls.Load(), "denied cache reuse must not call Fetch")
		require.EqualValues(t, 1, requests.Load())
	})
	t.Run("missing locked version is rejected before fetch", func(t *testing.T) {
		cache, fetcher, requests := cacheWithFetchCounts(t)
		ref := lockedRef("")
		ref.Version = ""
		got, err := ensureLinux(t, cache, ref)
		if installerPending {
			// PENDING_IMPL: Ensure validates the lock before fetching or publishing anything.
			t.Skip("pending implementation in next worker")
		}
		require.Error(t, err)
		require.Empty(t, got)
		require.Zero(t, fetcher.calls.Load())
		require.Zero(t, requests.Load())
		assertNoCachedBinary(t, cache)
	})
}

func testDownloadTampering(t *testing.T) {
	var requests atomic.Int32
	client := fixtureServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			_, _ = io.WriteString(w, changedContents)
			return
		}
		_, _ = io.WriteString(w, binaryContents)
	})
	cache := cacheFor(t, localFetcher{client: client})
	ref := lockedRef("")
	got, err := ensureLinux(t, cache, ref)
	if installerPending {
		// PENDING_IMPL: reject altered bytes, publish nothing, and permit a valid retry.
		t.Skip("pending implementation in next worker")
	}
	require.Error(t, err)
	require.Empty(t, got)
	require.EqualValues(t, 1, requests.Load())
	assertNoCachedBinary(t, cache)
	got, err = ensureLinux(t, cache, ref)
	require.NoError(t, err)
	assertInstalled(t, cache, ref, got)
	require.EqualValues(t, 2, requests.Load())
}

func testCacheHitTampering(t *testing.T) {
	var requests atomic.Int32
	client := fixtureServer(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, binaryContents)
	})
	cache := cacheFor(t, localFetcher{client: client})
	ref := lockedRef("")
	installed, err := ensureLinux(t, cache, ref)
	if installerPending {
		// PENDING_IMPL: populate the cache through Ensure before testing cache hits.
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, err)
	assertInstalled(t, cache, ref, installed)
	hit, err := ensureLinux(t, cache, ref)
	require.NoError(t, err)
	require.Equal(t, installed, hit)
	require.EqualValues(t, 1, requests.Load())
	corruptCachedBinary(t, installed)
	got, err := ensureLinux(t, cache, ref)
	require.Error(t, err, "cache hits must reverify the binary digest")
	require.Empty(t, got)
	require.EqualValues(t, 1, requests.Load(), "tampering must fail directly instead of downloading a replacement")
}

func corruptCachedBinary(t *testing.T, installed string) {
	t.Helper()
	// Preserve byte count, permissions, and mtime so metadata checks cannot detect the change.
	require.Len(t, changedContents, len(binaryContents))
	stat, err := os.Stat(installed)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(installed, 0o755))
	require.NoError(t, os.WriteFile(installed, []byte(changedContents), 0o755))
	require.NoError(t, os.Chmod(installed, stat.Mode().Perm()))
	require.NoError(t, os.Chtimes(installed, stat.ModTime(), stat.ModTime()))
	changed, err := os.Stat(installed)
	require.NoError(t, err)
	require.Equal(t, stat.Mode(), changed.Mode())
	require.Equal(t, stat.Size(), changed.Size())
}

func testPlatformCacheKeys(t *testing.T) {
	var requests atomic.Int32
	const armContents = "inert arm64 plugin fixture"
	client := fixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if strings.HasSuffix(r.URL.Path, "/arm64") {
			_, _ = io.WriteString(w, armContents)
			return
		}
		_, _ = io.WriteString(w, binaryContents)
	})
	cache := cacheFor(t, localFetcher{client: client})
	ref := lockedRef("")
	ref.Assets["linux_arm64"] = model.PluginAsset{SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(armContents))), URL: ref.Assets["linux_amd64"].URL + "/arm64"}
	amdPath, amdErr := ensureLinux(t, cache, ref)
	armPath, armErr := cache.Ensure(t.Context(), ref, "linux", "arm64")
	if installerPending {
		// PENDING_IMPL: two platforms for one release publish distinct verified binaries.
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, amdErr)
	require.NoError(t, armErr)
	require.NotEqual(t, amdPath, armPath)
	require.Contains(t, armPath, string(filepath.Separator)+filepath.Join("linux_arm64", ref.Assets["linux_arm64"].SHA256)+string(filepath.Separator))
	arm, err := os.ReadFile(armPath)
	require.NoError(t, err)
	require.Equal(t, armContents, string(arm))
	assertInstalled(t, cache, ref, amdPath)
	require.EqualValues(t, 2, requests.Load())
}

func testOffline(t *testing.T) {
	ref := lockedRef("")
	t.Run("cache miss never fetches", func(t *testing.T) {
		cache, fetcher, requests := cacheWithFetchCounts(t)
		cache.Policy.Offline = true
		got, err := ensureLinux(t, cache, ref)
		if installerPending {
			// PENDING_IMPL: a cold offline cache returns the dedicated sentinel.
			t.Skip("pending implementation in next worker")
		}
		require.ErrorIs(t, err, installer.ErrPluginNotCachedOffline)
		require.Empty(t, got)
		require.Zero(t, fetcher.calls.Load())
		require.Zero(t, requests.Load())
		assertNoCachedBinary(t, cache)
	})
	for _, tc := range []struct {
		name    string
		corrupt bool
	}{
		{"verified cache survives reopening", false},
		{"altered cache fails verification after reopening", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			online, fetcher, requests := cacheWithFetchCounts(t)
			installed, err := ensureLinux(t, online, ref)
			if installerPending {
				// PENDING_IMPL: seed a cache entry for verification by a new offline store.
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			assertInstalled(t, online, ref, installed)
			require.EqualValues(t, 1, fetcher.calls.Load())
			require.EqualValues(t, 1, requests.Load())
			if tc.corrupt {
				corruptCachedBinary(t, installed)
			}
			offline := &installer.CacheStore{CacheDir: online.CacheDir, Policy: online.Policy, Fetcher: fetcher}
			offline.Policy.Offline = true
			hit, err := ensureLinux(t, offline, ref)
			if tc.corrupt {
				require.Error(t, err, "offline cache hits must reverify the binary digest")
				require.Empty(t, hit)
			} else {
				require.NoError(t, err)
				require.Equal(t, installed, hit)
			}
			require.EqualValues(t, 1, fetcher.calls.Load(), "offline cache reuse must not call Fetch")
			require.EqualValues(t, 1, requests.Load())
		})
	}
}

type ensureResult struct {
	path string
	err  error
}

func asyncEnsure(ctx context.Context, cache *installer.CacheStore, ref model.PluginRef) <-chan ensureResult {
	result := make(chan ensureResult, 1)
	go func() {
		path, err := cache.Ensure(ctx, ref, "linux", "amd64")
		result <- ensureResult{path, err}
	}()
	return result
}

func awaitEnsure(t *testing.T, ctx context.Context, result <-chan ensureResult) ensureResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-ctx.Done():
		t.Fatalf("waiting for Ensure: %v", ctx.Err())
	}
	return ensureResult{}
}

type downloadSubscription struct {
	caller context.Context
	key    string
}

func awaitSubscription(t *testing.T, caller context.Context, joined <-chan downloadSubscription, result <-chan ensureResult) string {
	t.Helper()
	select {
	case sub := <-joined:
		require.True(t, caller == sub.caller, "subscription must match the Ensure caller")
		return sub.key
	case got := <-result:
		t.Fatalf("Ensure returned before registering for the shared download: %+v", got)
	case <-caller.Done():
		t.Fatalf("waiting for the caller to register for the shared download: %v", caller.Err())
	}
	return ""
}

func testCallerCancelIsolation(t *testing.T) {
	var requests atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	ctx, stop := context.WithTimeout(t.Context(), fixtureTimeout)
	client := fixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			_, _ = io.WriteString(w, binaryContents)
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	})
	defer stop()
	cache := cacheFor(t, localFetcher{client: client})
	joined := make(chan downloadSubscription, 2)
	installer.SetDownloadSubscriptionObserverForTest(cache, func(caller context.Context, key string) {
		select {
		case joined <- downloadSubscription{caller: caller, key: key}:
		case <-ctx.Done():
		}
	})
	ref := lockedRef("")
	leader, cancelLeader := context.WithCancel(ctx)
	defer cancelLeader()
	first := asyncEnsure(leader, cache, ref)
	select {
	case <-started:
	case result := <-first:
		if installerPending {
			// PENDING_IMPL: the stub returns before entering the shared download.
			t.Skip("pending implementation in next worker")
		}
		t.Fatalf("first Ensure returned before download started: %+v", result)
	case <-ctx.Done():
		t.Fatalf("waiting for the download to start: %v", ctx.Err())
	}
	firstKey := awaitSubscription(t, leader, joined, first)
	require.NotEmpty(t, firstKey)
	second := asyncEnsure(ctx, cache, ref)
	secondKey := awaitSubscription(t, ctx, joined, second)
	require.Equal(t, firstKey, secondKey)
	cancelLeader()
	canceled := awaitEnsure(t, ctx, first)
	require.ErrorIs(t, canceled.err, context.Canceled)
	require.Empty(t, canceled.path)
	close(release)
	kept := awaitEnsure(t, ctx, second)
	require.NoError(t, kept.err)
	assertInstalled(t, cache, ref, kept.path)
	require.EqualValues(t, 1, requests.Load(), "both callers must share a single download")
}

func pluginZIP(t *testing.T, extraName string, extraMode os.FileMode) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	binary, err := zw.Create(binaryName)
	require.NoError(t, err)
	_, err = io.WriteString(binary, binaryContents)
	require.NoError(t, err)
	if extraName != "" {
		h := &zip.FileHeader{Name: extraName, Method: zip.Store}
		h.SetMode(extraMode)
		extra, err := zw.CreateHeader(h)
		require.NoError(t, err)
		_, err = io.WriteString(extra, "unused-fixture-entry")
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func testArchiveChecks(t *testing.T) {
	for _, tc := range []struct {
		name, entry string
		mode        os.FileMode
	}{
		{"valid ZIP", "", 0},
		{"ZIP rejects parent segments", "metadata/../fixture-note", 0o644},
		{"ZIP rejects symlink entries", "metadata-link", os.ModeSymlink | 0o777},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The extra entries contain inert bytes and name only locations within the fixture.
			// Every archive contains the same valid locked binary before the extra entry.
			archive := pluginZIP(t, tc.entry, tc.mode)
			var requests atomic.Int32
			client := fixtureServer(t, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/zip")
				_, _ = w.Write(archive)
			})
			cache := cacheFor(t, installer.HTTPFileFetcher{Client: client})
			ref := lockedRef(".zip")
			path, err := ensureLinux(t, cache, ref)
			if installerPending {
				// PENDING_IMPL: a valid archive installs, and any unsafe entry prevents publication.
				t.Skip("pending implementation in next worker")
			}
			require.EqualValues(t, 1, requests.Load())
			if tc.entry == "" {
				require.NoError(t, err)
				assertInstalled(t, cache, ref, path)
				return
			}
			require.Error(t, err)
			require.Empty(t, path)
			assertNoCachedBinary(t, cache)
		})
	}
}

func testRedirectChecks(t *testing.T) {
	const start = "https://" + source + "/releases/download/v1.2.3/start"
	const finish = "/releases/download/v1.2.3/finish"
	for _, tc := range []struct {
		name, initial, location string
		starts, follows         int32
	}{
		{"same HTTPS origin", start, "https://" + source + finish, 1, 1},
		{"different host", start, "https://downloads.example.test/fixture/finish", 1, 0},
		{"different port", start, "https://github.com:8443/lonegunmanb/sofa-executor" + finish, 1, 0},
		{"non-HTTPS redirect", start, "http://" + source + finish, 1, 0},
		{"non-HTTPS asset URL", "http://" + source + "/releases/download/v1.2.3/start", "", 0, 0},
		{"asset URL outside source host", "https://downloads.example.test/fixture/start", "", 0, 0},
		{"asset URL outside source path boundary", "https://" + source + "-notes/releases/download/v1.2.3/start", "", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var starts, follows atomic.Int32
			client := fixtureServer(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/start") {
					starts.Add(1)
					w.Header().Set("Location", tc.location)
					w.WriteHeader(http.StatusFound)
					return
				}
				follows.Add(1)
				_, _ = io.WriteString(w, binaryContents)
			})
			cache := cacheFor(t, installer.HTTPFileFetcher{Client: client})
			ref := lockedRef("")
			asset := ref.Assets["linux_amd64"]
			asset.URL = tc.initial
			ref.Assets["linux_amd64"] = asset
			got, err := ensureLinux(t, cache, ref)
			if installerPending {
				// PENDING_IMPL: only allowed HTTPS origins may be contacted, before and after redirects.
				t.Skip("pending implementation in next worker")
			}
			require.Equal(t, tc.starts, starts.Load())
			require.Equal(t, tc.follows, follows.Load())
			if tc.follows != 0 {
				require.NoError(t, err)
				assertInstalled(t, cache, ref, got)
				return
			}
			require.Error(t, err)
			require.Empty(t, got)
			assertNoCachedBinary(t, cache)
		})
	}
}
