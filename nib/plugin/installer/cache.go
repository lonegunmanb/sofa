package installer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sync/singleflight"

	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/lonegunmanb/sofa/nib/model"
)

// ErrPluginNotCachedOffline means that offline mode prevented fetching a missing artifact.
var ErrPluginNotCachedOffline = errors.New("plugin is not cached and installer is offline")

// CacheStore holds the configuration for the verified plugin cache.
type CacheStore struct {
	CacheDir string
	Policy   TrustPolicy
	Fetcher  PluginFetcher

	downloadGroup singleflight.Group

	// afterDownloadSubscribe observes the caller context and flight key after
	// DoChan registers the caller and returns its result channel, before Ensure
	// waits on that channel. Cache hits and context preflight do not invoke it.
	afterDownloadSubscribe func(caller context.Context, key string)
	// afterPublishRename observes the final path immediately after the verified
	// binary is published under its final name.
	afterPublishRename func(finalPath string)
}

// Ensure returns the path to a verified plugin binary for the requested platform.
func (s *CacheStore) Ensure(ctx context.Context, ref model.PluginRef, goos, goarch string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s == nil {
		return "", errors.New("plugin cache store is nil")
	}
	if err := ref.Validate(); err != nil {
		return "", err
	}
	allowed, err := s.Policy.Allows(ref.Source)
	if err != nil {
		return "", err
	}
	if !allowed {
		return "", fmt.Errorf("plugin source %q is not allowed by trust policy", ref.Source)
	}
	asset, err := ref.AssetForPlatform(goos, goarch)
	if err != nil {
		return "", err
	}
	assetURL, err := resolvePluginAssetURL(ref, goos, goarch, asset)
	if err != nil {
		return "", err
	}
	binaryName := effectiveBinaryName(ref.Source, asset.BinaryName)
	absCacheDir, err := resolveCacheDir(s.CacheDir)
	if err != nil {
		return "", err
	}
	relDir, err := cacheRelDir(ref.Source, ref.Version, goos, goarch, asset.SHA256)
	if err != nil {
		return "", err
	}
	finalPath := filepath.Join(absCacheDir, relDir, binaryName)
	hit, err := verifyCachedBinary(absCacheDir, filepath.Join(relDir, binaryName), finalPath, asset.SHA256)
	if err != nil {
		return "", err
	}
	if hit {
		return finalPath, nil
	}
	if s.Policy.Offline {
		return "", ErrPluginNotCachedOffline
	}
	fetcher := normalizePluginFetcher(s.Fetcher)
	flightURL := assetURL
	if !isBuiltInHTTPFetcher(fetcher) {
		flightURL = asset.URL
	}
	flightKey := s.flightKey(finalPath, flightURL)
	resultCh := s.downloadGroup.DoChan(flightKey, func() (any, error) {
		return s.downloadAndInstall(ref, asset, assetURL, binaryName, absCacheDir, relDir, finalPath)
	})
	if s.afterDownloadSubscribe != nil {
		s.afterDownloadSubscribe(ctx, flightKey)
	}
	select {
	case result := <-resultCh:
		if result.Err != nil {
			return "", result.Err
		}
		path, ok := result.Val.(string)
		if !ok || path == "" {
			return "", errors.New("plugin download returned an invalid path")
		}
		return path, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (s *CacheStore) flightKey(finalPath, assetURL string) string {
	fetcherType := "<default>"
	if s.Fetcher != nil {
		fetcherType = fmt.Sprintf("%T", s.Fetcher)
	}
	return finalPath + "\x00" + assetURL + "\x00" + s.Policy.downloadTimeout().String() + "\x00" + fetcherType
}

func (s *CacheStore) downloadAndInstall(
	ref model.PluginRef,
	asset model.PluginAsset,
	assetURL, binaryName, absCacheDir, relDir, finalPath string,
) (string, error) {
	hit, err := verifyCachedBinary(absCacheDir, filepath.Join(relDir, binaryName), finalPath, asset.SHA256)
	if err != nil {
		return "", err
	}
	if hit {
		return finalPath, nil
	}
	downloadCtx, cancel := context.WithTimeout(context.Background(), s.Policy.downloadTimeout())
	defer cancel()
	fetcher := normalizePluginFetcher(s.Fetcher)
	fetchAsset := asset
	if isBuiltInHTTPFetcher(fetcher) {
		fetchAsset.URL = assetURL
	}
	body, err := fetcher.Fetch(downloadCtx, ref, fetchAsset)
	if err != nil {
		return "", err
	}
	defer func() { _ = body.Close() }()
	if err := os.MkdirAll(absCacheDir, 0o750); err != nil {
		return "", fmt.Errorf("create plugin cache directory %q: %w", absCacheDir, err)
	}
	stagingDir, err := os.MkdirTemp(absCacheDir, ".tmp-")
	if err != nil {
		return "", fmt.Errorf("create plugin staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()
	downloadPath := filepath.Join(stagingDir, "download")
	actualSHA, err := writeBoundedDownload(downloadPath, body, harnessinstaller.DefaultMaxSingleFileBytes)
	if err != nil {
		return "", err
	}
	switch kind := detectArchiveKind(assetURL, readFilePrefix(downloadPath)); kind {
	case archiveNone:
		if actualSHA != asset.SHA256 {
			return "", fmt.Errorf("plugin asset %s sha256 mismatch: expected %s, got %s", ref.Source, asset.SHA256, actualSHA)
		}
		return s.publishBinary(absCacheDir, relDir, binaryName, downloadPath, finalPath)
	case archiveZIP, archiveTarGZ:
		extractDir := filepath.Join(stagingDir, "extract")
		if err := os.Mkdir(extractDir, 0o700); err != nil {
			return "", fmt.Errorf("create plugin extraction directory: %w", err)
		}
		if err := extractPluginArchive(extractDir, kind, downloadPath,
			harnessinstaller.DefaultMaxSingleFileBytes, harnessinstaller.DefaultMaxTotalBytes, harnessinstaller.DefaultMaxEntries); err != nil {
			return "", err
		}
		extractedPath, err := findExtractedBinary(extractDir, binaryName)
		if err != nil {
			return "", err
		}
		extractedSHA, err := hashFile(extractedPath)
		if err != nil {
			return "", err
		}
		if extractedSHA != asset.SHA256 {
			return "", fmt.Errorf("plugin asset %s extracted binary sha256 mismatch: expected %s, got %s", ref.Source, asset.SHA256, extractedSHA)
		}
		return s.publishBinary(absCacheDir, relDir, binaryName, extractedPath, finalPath)
	default:
		return "", errors.New("unsupported plugin archive kind")
	}
}

func normalizePluginFetcher(fetcher PluginFetcher) PluginFetcher {
	if fetcher == nil {
		return HTTPFileFetcher{}
	}
	if typed, ok := fetcher.(*HTTPFileFetcher); ok && typed == nil {
		return HTTPFileFetcher{}
	}
	return fetcher
}

func isBuiltInHTTPFetcher(fetcher PluginFetcher) bool {
	switch fetcher.(type) {
	case HTTPFileFetcher, *HTTPFileFetcher:
		return true
	default:
		return false
	}
}

func resolveCacheDir(cacheDir string) (string, error) {
	if strings.TrimSpace(cacheDir) == "" {
		return "", errors.New("plugin cache directory is required")
	}
	abs, err := filepath.Abs(cacheDir)
	if err != nil {
		return "", fmt.Errorf("resolve plugin cache directory %q: %w", cacheDir, err)
	}
	return filepath.Clean(abs), nil
}

func cacheRelDir(source, version, goos, goarch, sha string) (string, error) {
	sanitizedSource, err := sanitizeSourceSegment(source)
	if err != nil {
		return "", err
	}
	platform := goos + "_" + goarch
	for _, segment := range []string{sanitizedSource, version, platform, sha} {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, `/\:`) {
			return "", fmt.Errorf("invalid plugin cache path segment %q", segment)
		}
	}
	return filepath.Join(sanitizedSource, version, platform, sha), nil
}

func sanitizeSourceSegment(source string) (string, error) {
	canonical, err := model.NormalizePluginSource(source)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:]), nil
}

func verifyCachedBinary(absCacheDir, relPath, finalPath, expectedSHA string) (bool, error) {
	root, err := os.OpenRoot(absCacheDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("open plugin cache %q: %w", absCacheDir, err)
	}
	defer func() { _ = root.Close() }()
	info, err := lstatWithinRoot(root, relPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, fmt.Errorf("cached plugin binary %q must be a regular file", finalPath)
	}
	file, err := root.Open(relPath)
	if err != nil {
		return false, fmt.Errorf("open cached plugin binary %q: %w", finalPath, err)
	}
	defer func() { _ = file.Close() }()
	handleInfo, err := file.Stat()
	if err != nil {
		return false, fmt.Errorf("inspect cached plugin binary %q: %w", finalPath, err)
	}
	if !os.SameFile(info, handleInfo) {
		return false, fmt.Errorf("cached plugin binary %q changed while opening", finalPath)
	}
	actual, err := sha256Reader(file)
	if err != nil {
		return false, fmt.Errorf("hash cached plugin binary %q: %w", finalPath, err)
	}
	if actual != expectedSHA {
		return false, fmt.Errorf("cached plugin binary %q sha256 mismatch: expected %s, got %s", finalPath, expectedSHA, actual)
	}
	if runtime.GOOS != "windows" && handleInfo.Mode().Perm() != 0o555 {
		if err := file.Chmod(0o555); err != nil { //nolint:tmgocheck // POSIX-only cache binary must be read-only executable 0555; Windows is excluded above
			return false, fmt.Errorf("restore cached plugin binary permissions %q: %w", finalPath, err)
		}
		updated, statErr := file.Stat()
		if statErr != nil {
			return false, fmt.Errorf("inspect restored cached plugin binary %q: %w", finalPath, statErr)
		}
		if updated.Mode().Perm() != 0o555 {
			return false, fmt.Errorf("cached plugin binary %q permissions are %o, want 555", finalPath, updated.Mode().Perm())
		}
	}
	return true, nil
}

func lstatWithinRoot(root *os.Root, relPath string) (os.FileInfo, error) {
	clean := filepath.Clean(relPath)
	if clean == "." || clean == ".." || filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("invalid cache path %q", relPath)
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	prefix := ""
	for index, part := range parts {
		if part == "" || part == "." || part == ".." {
			return nil, fmt.Errorf("invalid cache path %q", relPath)
		}
		if prefix == "" {
			prefix = part
		} else {
			prefix = filepath.Join(prefix, part)
		}
		info, err := root.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("cache path %q component %q must not be a symlink", relPath, prefix)
		}
		if index < len(parts)-1 && !info.IsDir() {
			return nil, fmt.Errorf("cache path %q component %q is not a directory", relPath, prefix)
		}
		if index == len(parts)-1 {
			return info, nil
		}
	}
	return nil, fmt.Errorf("invalid cache path %q", relPath)
}

func ensureDirWithinRoot(root *os.Root, relDir string) error {
	clean := filepath.Clean(relDir)
	if clean == "." || clean == "" {
		return nil
	}
	if clean == ".." || filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("invalid plugin cache directory %q", relDir)
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	prefix := ""
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid plugin cache directory %q", relDir)
		}
		if prefix == "" {
			prefix = part
		} else {
			prefix = filepath.Join(prefix, part)
		}
		if err := ensureCacheDirComponent(root, prefix); err != nil {
			return err
		}
	}
	return nil
}

func ensureCacheDirComponent(root *os.Root, prefix string) error {
	info, err := root.Lstat(prefix)
	if err == nil {
		return validateCacheDirInfo(prefix, info)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect plugin cache directory %q: %w", prefix, err)
	}
	if err := root.Mkdir(prefix, 0o755); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("create plugin cache directory %q: %w", prefix, err)
		}
		info, inspectErr := root.Lstat(prefix)
		if inspectErr != nil {
			return fmt.Errorf("inspect plugin cache directory %q after concurrent create: %w", prefix, inspectErr)
		}
		return validateCacheDirInfo(prefix, info)
	}
	return nil
}

func validateCacheDirInfo(prefix string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("plugin cache directory %q must not be a symlink", prefix)
	}
	if !info.IsDir() {
		return fmt.Errorf("plugin cache path %q is not a directory", prefix)
	}
	return nil
}

func (s *CacheStore) publishBinary(absCacheDir, relDir, binaryName, sourcePath, finalPath string) (string, error) {
	root, err := os.OpenRoot(absCacheDir)
	if err != nil {
		return "", fmt.Errorf("open plugin cache root %q: %w", absCacheDir, err)
	}
	defer func() { _ = root.Close() }()
	if err := ensureDirWithinRoot(root, relDir); err != nil {
		return "", err
	}
	sourceRel, err := filepath.Rel(absCacheDir, sourcePath)
	if err != nil {
		return "", fmt.Errorf("resolve staged plugin binary %q: %w", sourcePath, err)
	}
	targetRel := filepath.Join(relDir, binaryName)
	if err := root.Chmod(sourceRel, 0o555); err != nil {
		return "", fmt.Errorf("set plugin binary permissions %q: %w", finalPath, err)
	}
	if err := root.Rename(sourceRel, targetRel); err != nil {
		return "", fmt.Errorf("publish plugin binary %q: %w", finalPath, err)
	}
	if s.afterPublishRename != nil {
		s.afterPublishRename(finalPath)
	}
	return finalPath, nil
}

func writeBoundedDownload(destPath string, body io.Reader, maxBytes int64) (string, error) {
	root, err := os.OpenRoot(filepath.Dir(destPath))
	if err != nil {
		return "", fmt.Errorf("open plugin staging root %q: %w", filepath.Dir(destPath), err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(filepath.Base(destPath), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create plugin download file: %w", err)
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, hasher), io.LimitReader(body, maxBytes+1))
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", fmt.Errorf("download plugin asset: %w", err)
	}
	if written > maxBytes {
		return "", fmt.Errorf("plugin asset exceeds maximum size %d bytes", maxBytes)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func readFilePrefix(path string) []byte {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(filepath.Base(path))
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	buf := make([]byte, 8)
	n, _ := io.ReadFull(file, buf)
	return buf[:n]
}

func hashFile(path string) (string, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("open plugin binary directory %q: %w", filepath.Dir(path), err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(filepath.Base(path))
	if err != nil {
		return "", fmt.Errorf("open plugin binary %q: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	return sha256Reader(file)
}

func sha256Reader(reader io.Reader) (string, error) {
	hasher := sha256.New()
	if _, err := io.Copy(hasher, reader); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func findExtractedBinary(extractDir, binaryName string) (string, error) {
	rootPath := filepath.Join(extractDir, binaryName)
	if info, err := os.Lstat(rootPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", fmt.Errorf("extracted plugin binary %q must be a regular file", rootPath)
		}
		return rootPath, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("inspect extracted plugin binary %q: %w", rootPath, err)
	}
	var matches []string
	err := filepath.WalkDir(extractDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != binaryName {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("extracted plugin binary %q must be a regular file", path)
		}
		matches = append(matches, path)
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("plugin archive did not contain binary %q", binaryName)
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("plugin archive contains multiple files named %q", binaryName)
	}
	return matches[0], nil
}
