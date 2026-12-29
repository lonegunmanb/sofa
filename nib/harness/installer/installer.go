package installer

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/harness"
	harnessspec "github.com/lonegunmanb/sofa/nib/harness/spec"
)

const (
	// DefaultMaxSingleFileBytes limits each unpacked plugin ZIP entry to 512 MiB.
	DefaultMaxSingleFileBytes int64 = 512 << 20
	// DefaultMaxTotalBytes limits total uncompressed plugin ZIP bytes to 1 GiB.
	DefaultMaxTotalBytes int64 = 1 << 30
	// DefaultMaxEntries limits total entries in a plugin ZIP archive.
	DefaultMaxEntries = 20000

	verifiedMarkerFile = ".verified.sha256"

	// pluginDirEnv is the primary environment variable searched for local harness plugins.
	pluginDirEnv = "NIB_PLUGIN_DIR"
	// compat: legacy plugin search path
	legacyPluginDirEnv = "SOFA_PLUGIN_DIR"
)

// Platform identifies a target harness plugin OS/architecture pair.
type Platform struct {
	OS   string
	Arch string
}

// Key returns the underscore-delimited asset key such as "linux_amd64".
func (p Platform) Key() string {
	return p.OS + "_" + p.Arch
}

// Validate enforces that the target platform is linux, darwin, or windows on amd64 or arm64.
func (p Platform) Validate() error {
	switch p.OS {
	case "linux", "darwin", "windows":
	default:
		return fmt.Errorf("harness target platform OS %q must be \"linux\", \"darwin\", or \"windows\"", p.OS)
	}
	switch p.Arch {
	case "amd64", "arm64":
		return nil
	default:
		return fmt.Errorf("harness target platform arch %q must be \"amd64\" or \"arm64\"", p.Arch)
	}
}

// pluginEntryCandidates returns the accepted entrypoint file names for exeName on targetOS.
func pluginEntryCandidates(exeName, targetOS string) []string {
	if targetOS == "windows" {
		return []string{exeName + ".exe", exeName + ".cmd", exeName}
	}
	return []string{exeName}
}

// probePluginEntrypoint resolves the first acceptable entrypoint named exeName inside dir, returning its
// absolute cleaned path. Symlinks and non-regular files are rejected rather than skipped. When chmodFn is
// non-nil and the target is not Windows, the entrypoint is made 0755 and any failure is returned to the
// caller so an unusable entrypoint is never reported as prepared.
func probePluginEntrypoint(dir, exeName, targetOS string, chmodFn func(string, os.FileMode) error) (string, bool, error) {
	for _, name := range pluginEntryCandidates(exeName, targetOS) {
		candidate := filepath.Join(dir, name)
		info, err := os.Lstat(candidate)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return "", false, fmt.Errorf("inspect entrypoint candidate %q: %w", candidate, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", false, fmt.Errorf("entrypoint %q must be a regular file (not a directory or symlink)", candidate)
		}
		// Windows entrypoints must never be chmod-ed.
		if chmodFn != nil && targetOS != "windows" {
			if err := chmodFn(candidate, 0o755); err != nil {
				return "", false, fmt.Errorf("set entrypoint %q mode 0755: %w", candidate, err)
			}
		}
		absPath, err := filepath.Abs(candidate)
		if err != nil {
			return "", false, fmt.Errorf("resolve entrypoint %q: %w", candidate, err)
		}
		return filepath.Clean(absPath), true, nil
	}
	return "", false, nil
}

// PreparedPlugin describes a verified host harness plugin directory ready to mount into a container.
type PreparedPlugin struct {
	Name string
	// HostDir is the absolute directory holding the plugin bundle.
	HostDir string
	// HostPath is the absolute entrypoint path on the host, with the platform-correct suffix.
	HostPath string
	// ContainerPath is the entrypoint path inside the container mount.
	ContainerPath string
}

// ResolveOptions configures local discovery, remote lock verification, and cache extraction limits.
type ResolveOptions struct {
	PluginDir          string
	WorkingDir         string
	UserHomeDir        string
	CacheRoot          string
	LockFile           harness.PluginLockFile
	ReleaseFetcher     harness.ReleaseFetcher
	LookupEnv          func(string) (string, bool)
	MaxSingleFileBytes int64
	MaxTotalBytes      int64
	MaxEntries         int
	// BinaryPrefix overrides the preferred plugin executable/archive prefix.
	BinaryPrefix string
	// BinaryPrefixes configures additional prefixes probed in order.
	BinaryPrefixes []string
}

// binaryPrefixes returns configured prefixes followed by the default nib/legacy
// fallback prefixes, preserving order and removing duplicates.
func binaryPrefixes(opts ResolveOptions) []string {
	return harness.ResolveBinaryPrefixes(opts.BinaryPrefix, opts.BinaryPrefixes)
}

func pluginExeNames(pluginName string, prefixes []string) []string {
	names := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		names = append(names, prefix+pluginName)
	}
	return names
}

// Installer resolves local development harness plugins and caches/verifies locked remote plugins.
type Installer struct {
	mu         sync.Mutex
	locks      map[string]*sync.Mutex
	fetcher    harness.ReleaseFetcher
	maxSingle  int64
	maxTotal   int64
	maxEntries int
	// chmod applies entrypoint permissions; injectable so permission failures are testable.
	chmod func(string, os.FileMode) error
}

// NewInstaller creates an Installer with safe default archive bounds and HTTP release fetcher.
func NewInstaller() *Installer {
	return &Installer{
		locks:      make(map[string]*sync.Mutex),
		fetcher:    harness.NewDefaultReleaseFetcher(),
		maxSingle:  DefaultMaxSingleFileBytes,
		maxTotal:   DefaultMaxTotalBytes,
		maxEntries: DefaultMaxEntries,
		chmod:      os.Chmod,
	}
}

// chmodFn returns the configured entrypoint permission hook, defaulting to os.Chmod.
func (i *Installer) chmodFn() func(string, os.FileMode) error {
	if i != nil && i.chmod != nil {
		return i.chmod
	}
	return os.Chmod
}

// Prepare resolves and verifies the harness plugin for cfg and platform, returning the host directory
// to mount read-only at /.sofa/harness/ and the container entrypoint path.
func (i *Installer) Prepare(ctx context.Context, cfg harnessspec.HarnessConfig, platform Platform, opts ResolveOptions) (PreparedPlugin, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PreparedPlugin{}, err
	}
	if err := platform.Validate(); err != nil {
		return PreparedPlugin{}, err
	}
	cfgCopy := cfg.Clone()
	if err := cfgCopy.Validate(); err != nil {
		return PreparedPlugin{}, err
	}

	if cfgCopy.Source == "" {
		return prepareLocalPlugin(cfgCopy, platform, opts, i.chmodFn())
	}
	return i.prepareRemotePlugin(ctx, cfgCopy, platform, opts)
}

func prepareLocalPlugin(cfg harnessspec.HarnessConfig, platform Platform, opts ResolveOptions, chmodFn func(string, os.FileMode) error) (PreparedPlugin, error) {
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}

	var bases []string
	if dir := strings.TrimSpace(opts.PluginDir); dir != "" {
		bases = append(bases, dir)
	}
	if envDir, ok := lookupEnv(pluginDirEnv); ok && strings.TrimSpace(envDir) != "" {
		bases = append(bases, strings.TrimSpace(envDir))
	}
	if envDir, ok := lookupEnv(legacyPluginDirEnv); ok && strings.TrimSpace(envDir) != "" {
		bases = append(bases, strings.TrimSpace(envDir))
	}
	if workDir := strings.TrimSpace(opts.WorkingDir); workDir != "" {
		bases = append(bases, filepath.Join(workDir, ".sofa", "plugins"))
	}
	if homeDir := resolveHomeDir(opts.UserHomeDir); homeDir != "" {
		bases = append(bases, filepath.Join(homeDir, ".sofa", "plugins"))
	}

	prefixes := binaryPrefixes(opts)
	exeNames := pluginExeNames(cfg.Name, prefixes)
	platformKey := platform.Key()
	searched := make([]string, 0, len(bases)*len(exeNames)*2*3)

	for _, base := range bases {
		for _, exeName := range exeNames {
			candidateNames := pluginEntryCandidates(exeName, platform.OS)
			dirs := []string{
				filepath.Join(base, exeName, platformKey),
				filepath.Join(base, exeName),
			}
			for _, dir := range dirs {
				for _, name := range candidateNames {
					searched = append(searched, filepath.Join(dir, name))
				}
				hit, found, err := probePluginEntrypoint(dir, exeName, platform.OS, chmodFn)
				if err != nil {
					return PreparedPlugin{}, fmt.Errorf("harness %q %w", cfg.Name, err)
				}
				if !found {
					continue
				}
				return PreparedPlugin{
					Name:          cfg.Name,
					HostDir:       filepath.Dir(hit),
					HostPath:      hit,
					ContainerPath: "/.sofa/harness/" + filepath.Base(hit),
				}, nil
			}
		}
	}

	return PreparedPlugin{}, fmt.Errorf(
		"local harness plugin %q for %s not found; searched: %s",
		cfg.Name, platformKey, strings.Join(searched, ", "),
	)
}

func (i *Installer) prepareRemotePlugin(ctx context.Context, cfg harnessspec.HarnessConfig, platform Platform, opts ResolveOptions) (PreparedPlugin, error) {
	asset, err := resolveRemotePluginAsset(cfg, platform, opts)
	if err != nil {
		return PreparedPlugin{}, err
	}
	cacheDir, err := resolveRemotePluginCacheDir(cfg, platform, opts)
	if err != nil {
		return PreparedPlugin{}, err
	}

	unlock := i.lockTarget(cacheDir)
	defer unlock()

	exeNames := pluginExeNames(cfg.Name, binaryPrefixes(opts))
	if hit, ok := isVerifiedCacheHitAny(cacheDir, exeNames, platform.OS, asset.SHA256); ok {
		return PreparedPlugin{
			Name:          cfg.Name,
			HostDir:       filepath.Dir(hit),
			HostPath:      hit,
			ContainerPath: "/.sofa/harness/" + filepath.Base(hit),
		}, nil
	}

	// Missing or corrupt cache marker: purge any stale target directory before fetching.
	if err := removePluginCacheDir(cacheDir); err != nil {
		return PreparedPlugin{}, fmt.Errorf("purge stale plugin cache %q: %w", cacheDir, err)
	}

	zipBytes, err := i.fetchVerifiedPluginArchive(ctx, cfg, asset, opts)
	if err != nil {
		return PreparedPlugin{}, err
	}
	return i.installRemotePluginArchive(cfg, asset, platform, zipBytes, cacheDir, opts)
}

func resolveRemotePluginAsset(
	cfg harnessspec.HarnessConfig,
	platform Platform,
	opts ResolveOptions,
) (harness.PluginAsset, error) {
	lockFile := opts.LockFile
	lockOpts := harness.LockOptions{
		BinaryPrefix:   opts.BinaryPrefix,
		BinaryPrefixes: opts.BinaryPrefixes,
	}
	if lockFile.FormatVersion != 0 || len(lockFile.Plugins) > 0 {
		if err := harness.ValidateLockFileWithOptions(lockFile, lockOpts); err != nil {
			return harness.PluginAsset{}, err
		}
	}
	if err := harness.CanSatisfyHarnessLockWithOptions(cfg, lockFile, lockOpts); err != nil {
		return harness.PluginAsset{}, err
	}

	var lockedEntry *harness.PluginLockEntry
	for idx := range lockFile.Plugins {
		if lockFile.Plugins[idx].Name == cfg.Name {
			lockedEntry = &lockFile.Plugins[idx]
			break
		}
	}
	if lockedEntry == nil {
		return harness.PluginAsset{}, fmt.Errorf("harness %q is missing from plugins.lock.json", cfg.Name)
	}
	platformKey := platform.Key()
	asset, ok := lockedEntry.Assets[platformKey]
	if !ok {
		return harness.PluginAsset{}, fmt.Errorf("harness %q lockfile entry has no asset for platform %q", cfg.Name, platformKey)
	}
	return asset, nil
}

func resolveRemotePluginCacheDir(
	cfg harnessspec.HarnessConfig,
	platform Platform,
	opts ResolveOptions,
) (string, error) {
	cacheRoot := strings.TrimSpace(opts.CacheRoot)
	if cacheRoot == "" {
		homeDir := resolveHomeDir(opts.UserHomeDir)
		if homeDir == "" {
			return "", errors.New("harness cache root could not be resolved (UserHomeDir unavailable)")
		}
		cacheRoot = filepath.Join(homeDir, ".sofa", "cache", "plugins")
	}
	absCacheRoot, err := filepath.Abs(cacheRoot)
	if err != nil {
		return "", fmt.Errorf("resolve harness cache root %q: %w", cacheRoot, err)
	}
	absCacheRoot = filepath.Clean(absCacheRoot)

	hostSegment := sanitizeHostDirSegment(cfg.SourceHost)
	platformKey := platform.Key()
	for _, seg := range []string{hostSegment, cfg.SourceOwner, cfg.SourceRepo, cfg.Version, platformKey} {
		if err := validateCacheSegment(seg); err != nil {
			return "", fmt.Errorf("harness %q cache path: %w", cfg.Name, err)
		}
	}
	return filepath.Join(absCacheRoot, hostSegment, cfg.SourceOwner, cfg.SourceRepo, cfg.Version, platformKey), nil
}

func (i *Installer) fetchVerifiedPluginArchive(
	ctx context.Context,
	cfg harnessspec.HarnessConfig,
	asset harness.PluginAsset,
	opts ResolveOptions,
) ([]byte, error) {
	fetcher := opts.ReleaseFetcher
	if fetcher == nil && i != nil {
		fetcher = i.fetcher
	}
	if fetcher == nil {
		fetcher = harness.NewDefaultReleaseFetcher()
	}

	token := harness.ResolveGitHubToken(cfg.SourceHost, opts.LookupEnv)
	tag := "v" + cfg.Version
	zipBytes, err := fetcher.FetchReleaseAsset(ctx, cfg.SourceHost, cfg.SourceOwner, cfg.SourceRepo, tag, asset.Filename, token)
	if err != nil {
		return nil, fmt.Errorf("download harness %q asset %q: %w", cfg.Name, asset.Filename, redactSecret(err, token))
	}

	sum := sha256.Sum256(zipBytes)
	actualSHA := hex.EncodeToString(sum[:])
	if actualSHA != asset.SHA256 {
		return nil, fmt.Errorf(
			"harness %q asset %q sha256 mismatch: expected %s, got %s",
			cfg.Name, asset.Filename, asset.SHA256, actualSHA,
		)
	}
	return zipBytes, nil
}

func (i *Installer) installRemotePluginArchive(
	cfg harnessspec.HarnessConfig,
	asset harness.PluginAsset,
	platform Platform,
	zipBytes []byte,
	cacheDir string,
	opts ResolveOptions,
) (PreparedPlugin, error) {
	exeNames := pluginExeNames(cfg.Name, binaryPrefixes(opts))
	absCacheDir, err := filepath.Abs(cacheDir)
	if err != nil {
		return PreparedPlugin{}, fmt.Errorf("resolve harness cache %q: %w", cacheDir, err)
	}
	absCacheDir = filepath.Clean(absCacheDir)
	cacheBase := filepath.Base(absCacheDir)
	if cacheBase == "." || cacheBase == ".." || strings.ContainsAny(cacheBase, `/\`) {
		return PreparedPlugin{}, fmt.Errorf("invalid harness cache directory name %q", cacheBase)
	}
	parentRoot, parentResolved, err := ensureTrustedPluginCacheParent(filepath.Dir(absCacheDir))
	if err != nil {
		return PreparedPlugin{}, err
	}
	defer func() { _ = parentRoot.Close() }()
	stagingName, err := addTempPluginDir(parentRoot, ".tmp-", 0o700)
	if err != nil {
		return PreparedPlugin{}, fmt.Errorf("create harness staging directory: %w", err)
	}
	stagingDir := filepath.Join(parentResolved, stagingName)
	if err := securePluginCachePath(stagingDir, 0o700, true); err != nil {
		_ = parentRoot.RemoveAll(stagingName)
		return PreparedPlugin{}, fmt.Errorf("secure harness staging directory: %w", err)
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = parentRoot.RemoveAll(stagingName)
		}
	}()

	hitName, err := i.preparePluginStaging(cfg, asset, platform, zipBytes, stagingDir, exeNames, opts)
	if err != nil {
		return PreparedPlugin{}, err
	}

	if err := parentRoot.RemoveAll(cacheBase); err != nil {
		return PreparedPlugin{}, fmt.Errorf("clear stale harness cache %q: %w", cacheDir, err)
	}
	if err := parentRoot.Rename(stagingName, cacheBase); err != nil {
		return PreparedPlugin{}, fmt.Errorf("activate harness cache %q: %w", cacheDir, err)
	}
	cleanupStaging = false
	installedCacheDir := filepath.Join(parentResolved, cacheBase)
	validatedCacheDir, err := validateTrustedPluginInstalledCache(installedCacheDir, hitName)
	if err != nil {
		return PreparedPlugin{}, err
	}

	return PreparedPlugin{
		Name:          cfg.Name,
		HostDir:       validatedCacheDir,
		HostPath:      filepath.Join(validatedCacheDir, hitName),
		ContainerPath: "/.sofa/harness/" + hitName,
	}, nil
}

func (i *Installer) preparePluginStaging(
	cfg harnessspec.HarnessConfig,
	asset harness.PluginAsset,
	platform Platform,
	zipBytes []byte,
	stagingDir string,
	exeNames []string,
	opts ResolveOptions,
) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return "", fmt.Errorf("open harness %q archive %q: %w", cfg.Name, asset.Filename, err)
	}
	maxSingle, maxTotal, maxEntries := i.archiveLimits(opts)
	if err := extractPluginZipToDir(stagingDir, zr, maxSingle, maxTotal, maxEntries); err != nil {
		return "", fmt.Errorf("extract harness %q archive %q: %w", cfg.Name, asset.Filename, err)
	}
	hit, found, probeErr := probePluginEntrypoints(stagingDir, exeNames, platform.OS, i.chmodFn())
	if probeErr != nil || !found {
		return "", fmt.Errorf("harness %q archive %q did not produce a regular file %q at bundle root", cfg.Name, asset.Filename, strings.Join(exeNames, `" or "`))
	}
	hitName := filepath.Base(hit)
	if hitName == "." || hitName == ".." || strings.ContainsAny(hitName, `/\`) {
		return "", fmt.Errorf("invalid harness entrypoint name %q", hitName)
	}
	if err := writeTrustedPluginStagingFiles(stagingDir, hitName, asset.SHA256); err != nil {
		return "", err
	}
	return hitName, nil
}

func writeTrustedPluginStagingFiles(stagingDir, hitName, digest string) error {
	stagingRoot, err := os.OpenRoot(stagingDir)
	if err != nil {
		return fmt.Errorf("open harness staging root: %w", err)
	}
	defer func() { _ = stagingRoot.Close() }()
	if err := stagingRoot.WriteFile(verifiedMarkerFile, []byte(digest+"\n"), 0o600); err != nil {
		return fmt.Errorf("write harness cache verification marker: %w", err)
	}
	for _, item := range []struct {
		name  string
		label string
	}{
		{name: verifiedMarkerFile, label: "plugin cache marker"},
		{name: hitName, label: "plugin cache entrypoint"},
	} {
		file, openErr := openTrustedPluginFileInDir(stagingRoot, stagingDir, item.name, item.label)
		if openErr != nil {
			return fmt.Errorf("verify extracted %s: %w", item.label, openErr)
		}
		info, statErr := file.Stat()
		_ = file.Close()
		if statErr != nil {
			return fmt.Errorf("inspect extracted %s: %w", item.label, statErr)
		}
		if err := securePluginCachePath(filepath.Join(stagingDir, item.name), info.Mode().Perm(), false); err != nil {
			return fmt.Errorf("secure extracted %s: %w", item.label, err)
		}
	}
	return nil
}

func (i *Installer) lockTarget(key string) func() {
	if i == nil {
		return func() {}
	}
	i.mu.Lock()
	if i.locks == nil {
		i.locks = make(map[string]*sync.Mutex)
	}
	mu, ok := i.locks[key]
	if !ok {
		mu = &sync.Mutex{}
		i.locks[key] = mu
	}
	i.mu.Unlock()

	mu.Lock()
	return mu.Unlock
}

func (i *Installer) archiveLimits(opts ResolveOptions) (int64, int64, int) {
	maxSingle := DefaultMaxSingleFileBytes
	maxTotal := DefaultMaxTotalBytes
	maxEntries := DefaultMaxEntries
	if i != nil {
		if i.maxSingle > 0 {
			maxSingle = i.maxSingle
		}
		if i.maxTotal > 0 {
			maxTotal = i.maxTotal
		}
		if i.maxEntries > 0 {
			maxEntries = i.maxEntries
		}
	}
	if opts.MaxSingleFileBytes > 0 {
		maxSingle = opts.MaxSingleFileBytes
	}
	if opts.MaxTotalBytes > 0 {
		maxTotal = opts.MaxTotalBytes
	}
	if opts.MaxEntries > 0 {
		maxEntries = opts.MaxEntries
	}
	return maxSingle, maxTotal, maxEntries
}

func probePluginEntrypoints(dir string, exeNames []string, targetOS string, chmodFn func(string, os.FileMode) error) (string, bool, error) {
	for _, exeName := range exeNames {
		hit, found, err := probePluginEntrypoint(dir, exeName, targetOS, chmodFn)
		if err != nil {
			return "", false, err
		}
		if found {
			return hit, true, nil
		}
	}
	return "", false, nil
}

func isVerifiedCacheHit(cacheDir, exeName, targetOS, expectedSHA string) (string, bool) {
	return isVerifiedCacheHitAny(cacheDir, []string{exeName}, targetOS, expectedSHA)
}

func validateTrustedPluginInstalledCache(cacheDir, hitName string) (string, error) {
	root, resolved, err := openTrustedPluginCacheDir(cacheDir)
	if err != nil {
		return "", fmt.Errorf("verify installed harness cache %q: %w", cacheDir, err)
	}
	defer func() { _ = root.Close() }()
	for _, item := range []struct {
		name  string
		label string
	}{
		{name: verifiedMarkerFile, label: "plugin cache marker"},
		{name: hitName, label: "plugin cache entrypoint"},
	} {
		file, err := openTrustedPluginFileInDir(root, resolved, item.name, item.label)
		if err != nil {
			return "", fmt.Errorf("verify installed %s: %w", item.label, err)
		}
		if err := file.Close(); err != nil {
			return "", fmt.Errorf("verify installed %s: %w", item.label, err)
		}
	}
	return resolved, nil
}

func isVerifiedCacheHitAny(cacheDir string, exeNames []string, targetOS, expectedSHA string) (string, bool) {
	root, resolved, err := openTrustedPluginCacheDir(cacheDir)
	if err != nil {
		return "", false
	}
	defer func() { _ = root.Close() }()
	marker, err := readTrustedPluginMarker(root, resolved, verifiedMarkerFile)
	if err != nil || marker != expectedSHA {
		return "", false
	}
	trustedChmod := func(path string, mode os.FileMode) error {
		base := filepath.Base(path)
		file, openErr := openTrustedPluginFileInDir(root, resolved, base, "plugin cache entrypoint")
		if openErr != nil {
			return openErr
		}
		if closeErr := file.Close(); closeErr != nil {
			return closeErr
		}
		return securePluginCachePath(filepath.Join(resolved, base), mode, false)
	}
	hit, found, err := probePluginEntrypoints(resolved, exeNames, targetOS, trustedChmod)
	if err != nil || !found {
		return "", false
	}
	hitName := filepath.Base(hit)
	if hitName == "." || hitName == ".." || strings.ContainsAny(hitName, `/\`) {
		return "", false
	}
	file, err := openTrustedPluginFileInDir(root, resolved, hitName, "plugin cache entrypoint")
	if err != nil {
		return "", false
	}
	if err := file.Close(); err != nil {
		return "", false
	}
	return filepath.Join(resolved, hitName), true
}

// ExtractZipToDir extracts a ZIP archive into stagingDir with bounded per-file,
// total-byte, and entry-count limits. Every entry is validated through
// ValidateArchiveEntryPath and written through an os.Root so path traversal,
// symlinks, and non-regular files are rejected.
func ExtractZipToDir(stagingDir string, zr *zip.Reader, maxSingle, maxTotal int64, maxEntries int) error {
	if len(zr.File) > maxEntries {
		return fmt.Errorf("archive entry count %d exceeds maximum %d", len(zr.File), maxEntries)
	}
	if maxSingle < 0 || maxTotal < 0 {
		return fmt.Errorf("invalid archive extraction limits: single=%d total=%d", maxSingle, maxTotal)
	}

	root, err := os.OpenRoot(stagingDir)
	if err != nil {
		return fmt.Errorf("open staging root %q: %w", stagingDir, err)
	}
	defer func() { _ = root.Close() }()

	seen := make(map[string]struct{}, len(zr.File))
	var totalBytes int64

	for _, f := range zr.File {
		relName, isDir, err := ValidateArchiveEntryPath(f.Name, f.Mode())
		if err != nil {
			return err
		}
		if _, dup := seen[relName]; dup {
			return fmt.Errorf("duplicate archive entry %q", relName)
		}
		seen[relName] = struct{}{}

		if isDir {
			dirRel := strings.TrimSuffix(relName, "/")
			if err := root.MkdirAll(dirRel, 0o755); err != nil {
				return fmt.Errorf("create extracted directory %q: %w", dirRel, err)
			}
			continue
		}
		if totalBytes > maxTotal {
			return fmt.Errorf("archive total uncompressed size exceeds maximum %d bytes", maxTotal)
		}
		remaining := maxTotal - totalBytes
		if err := validateZipEntrySize(f, maxSingle, remaining, maxTotal); err != nil {
			return err
		}
		written, err := extractZipRegularFile(root, f, relName, maxSingle, remaining)
		if err != nil {
			return err
		}
		totalBytes += written
		if totalBytes > maxTotal {
			return fmt.Errorf("archive total uncompressed size exceeds maximum %d bytes", maxTotal)
		}
	}
	return nil
}

func validateZipEntrySize(f *zip.File, maxSingle, remaining, maxTotal int64) error {
	if f.UncompressedSize64 > uint64(maxSingle) { //nolint:gosec // G115: maxSingle is validated non-negative before this comparison
		return fmt.Errorf("archive entry %q exceeds maximum single file size %d bytes", f.Name, maxSingle)
	}
	if f.UncompressedSize64 > uint64(remaining) { //nolint:gosec // G115: remaining is derived from non-negative maxTotal and totalBytes
		return fmt.Errorf("archive total uncompressed size exceeds maximum %d bytes", maxTotal)
	}
	return nil
}

func extractZipRegularFile(root *os.Root, f *zip.File, relName string, maxSingle, remaining int64) (int64, error) {
	if parent := path.Dir(relName); parent != "." && parent != "" {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return 0, fmt.Errorf("create extracted parent %q: %w", parent, err)
		}
	}
	perm := os.FileMode(0o644)
	if f.Mode().Perm()&0o111 != 0 {
		perm = 0o755
	}
	return extractZipEntryFile(root, f, relName, perm, maxSingle, remaining)
}

func extractPluginZipToDir(stagingDir string, zr *zip.Reader, maxSingle, maxTotal int64, maxEntries int) error {
	return ExtractZipToDir(stagingDir, zr, maxSingle, maxTotal, maxEntries)
}

func extractZipEntryFile(root *os.Root, f *zip.File, destRel string, perm os.FileMode, maxSingle, maxRemaining int64) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, fmt.Errorf("open archive entry %q: %w", f.Name, err)
	}
	defer func() { _ = rc.Close() }()
	return ExtractArchiveEntryFileBounded(root, rc, f.Name, destRel, perm, maxSingle, maxRemaining)
}

// ExtractArchiveEntryFile writes at most maxSingle bytes from r into root at
// destRel with perm, returning the number of bytes written. Partial output is
// removed on any write or size-limit failure.
func ExtractArchiveEntryFile(root *os.Root, r io.Reader, entryName, destRel string, perm os.FileMode, maxSingle int64) (int64, error) {
	return ExtractArchiveEntryFileBounded(root, r, entryName, destRel, perm, maxSingle, maxSingle)
}

// ExtractArchiveEntryFileBounded writes at most min(maxSingle, maxRemaining)
// bytes from r into root at destRel with perm, returning the number of bytes
// written. Partial output is removed on any write or size-limit failure.
func ExtractArchiveEntryFileBounded(root *os.Root, r io.Reader, entryName, destRel string, perm os.FileMode, maxSingle, maxRemaining int64) (int64, error) {
	if maxSingle < 0 || maxRemaining < 0 {
		return 0, fmt.Errorf("invalid extraction limits for %q: single=%d remaining=%d", entryName, maxSingle, maxRemaining)
	}
	limit := maxSingle
	if maxRemaining < limit {
		limit = maxRemaining
	}
	out, err := root.OpenFile(destRel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return 0, fmt.Errorf("create extracted file %q: %w", destRel, err)
	}
	written, copyErr := io.Copy(out, io.LimitReader(r, limit))
	var probe [1]byte
	extra, probeErr := 0, error(nil)
	if copyErr == nil {
		extra, probeErr = io.ReadFull(r, probe[:])
	}
	closeErr := out.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = root.Remove(destRel)
		return 0, fmt.Errorf("write extracted file %q: %w", destRel, err)
	}
	if probeErr != nil && !errors.Is(probeErr, io.EOF) {
		_ = root.Remove(destRel)
		return 0, fmt.Errorf("read archive entry %q: %w", entryName, probeErr)
	}
	if extra > 0 {
		_ = root.Remove(destRel)
		if limit == maxSingle {
			return 0, fmt.Errorf("archive entry %q exceeds maximum single file size %d bytes", entryName, maxSingle)
		}
		return 0, fmt.Errorf("archive entry %q exceeds remaining total extraction budget of %d bytes", entryName, maxRemaining)
	}
	_ = root.Chmod(destRel, perm)
	return written, nil
}

// ValidateArchiveEntryPath validates an archive entry name and mode, returning
// the cleaned relative path, whether the entry is a directory, and any error.
// Absolute paths, drive prefixes, backslashes, dot or empty segments, symlinks,
// and non-regular file types are rejected.
func ValidateArchiveEntryPath(rawName string, mode os.FileMode) (string, bool, error) {
	if rawName == "" {
		return "", false, fmt.Errorf("archive entry name must not be empty")
	}
	if strings.Contains(rawName, `\`) {
		return "", false, fmt.Errorf("archive entry %q must not contain backslashes", rawName)
	}
	if strings.HasPrefix(rawName, "/") {
		return "", false, fmt.Errorf("archive entry %q must not be absolute", rawName)
	}
	if len(rawName) >= 2 && isASCIIAlpha(rawName[0]) && rawName[1] == ':' {
		return "", false, fmt.Errorf("archive entry %q must not contain a drive prefix", rawName)
	}

	if mode&os.ModeSymlink != 0 {
		return "", false, fmt.Errorf("archive entry %q is a symlink, which is forbidden", rawName)
	}
	isDir := strings.HasSuffix(rawName, "/") || mode.IsDir()
	if mode&os.ModeType != 0 && mode&os.ModeType != os.ModeDir {
		return "", false, fmt.Errorf("archive entry %q has unsupported non-regular file mode %v", rawName, mode)
	}

	trimmed := strings.TrimSuffix(rawName, "/")
	if trimmed == "" {
		return "", false, fmt.Errorf("archive entry %q has an empty path", rawName)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false, fmt.Errorf("archive entry %q contains unsafe path segment %q", rawName, seg)
		}
	}
	if isDir {
		return trimmed + "/", true, nil
	}
	return trimmed, false, nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func sanitizeHostDirSegment(host string) string {
	return strings.ReplaceAll(host, ":", "_")
}

func validateCacheSegment(seg string) error {
	if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `/\:`) {
		return fmt.Errorf("invalid cache path segment %q", seg)
	}
	return nil
}

func resolveHomeDir(override string) string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(home)
}

func redactSecret(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	if !strings.Contains(err.Error(), secret) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), secret, "<redacted>"))
}
