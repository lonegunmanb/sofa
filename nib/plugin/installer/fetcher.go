package installer

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/lonegunmanb/sofa/nib/model"
)

// PluginFetcher opens a release artifact. The caller closes the returned body.
type PluginFetcher interface {
	Fetch(context.Context, model.PluginRef, model.PluginAsset) (io.ReadCloser, error)
}

// HTTPFileFetcher is the default fetcher. Client optionally supplies HTTP transport settings.
type HTTPFileFetcher struct {
	Client *http.Client
}

// Fetch opens the artifact for the selected asset.
func (f HTTPFileFetcher) Fetch(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ref.Validate(); err != nil {
		return nil, err
	}
	rawURL := asset.URL
	if rawURL == "" {
		goos, goarch, err := inferAssetPlatform(ref, asset)
		if err != nil {
			return nil, err
		}
		derived, err := derivePluginAssetURL(ref, goos, goarch, asset)
		if err != nil {
			return nil, err
		}
		rawURL = derived
	}
	if err := validatePluginAssetURL(rawURL, ref.Source); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build plugin asset request %q: %w", rawURL, err)
	}
	resp, err := f.clientFor(ref.Source).Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, fmt.Errorf("fetch plugin asset %q: %w", rawURL, err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("fetch plugin asset %q: unexpected HTTP status %s", rawURL, resp.Status)
	}
	return resp.Body, nil
}

func (f HTTPFileFetcher) clientFor(source string) *http.Client {
	var client http.Client
	if f.Client != nil {
		client = *f.Client
	}
	previous := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if previous != nil {
			if err := previous(req, via); err != nil {
				return err
			}
		}
		return validatePluginAssetURL(req.URL.String(), source)
	}
	return &client
}

// resolvePluginAssetURL returns the effective release URL for the selected
// asset, preserving explicit URLs and deriving a platform-specific implicit URL
// when PluginAsset.URL is empty.
func resolvePluginAssetURL(ref model.PluginRef, goos, goarch string, asset model.PluginAsset) (string, error) {
	if asset.URL != "" {
		if err := validatePluginAssetURL(asset.URL, ref.Source); err != nil {
			return "", err
		}
		return asset.URL, nil
	}
	return derivePluginAssetURL(ref, goos, goarch, asset)
}

// derivePluginAssetURL returns the implicit platform-specific release URL:
// https://<source>/releases/download/<vVersion>/<binary>_<goos>_<goarch>.
// The installed binary name is derived separately by effectiveBinaryName and
// remains <binary>; explicit PluginAsset.URL values are always preserved.
func derivePluginAssetURL(ref model.PluginRef, goos, goarch string, asset model.PluginAsset) (string, error) {
	if !isValidPlatformPart(goos) || !isValidPlatformPart(goarch) {
		return "", fmt.Errorf("invalid plugin platform %q_%q", goos, goarch)
	}
	binaryName := effectiveBinaryName(ref.Source, asset.BinaryName)
	version := ref.Version
	if !strings.HasPrefix(version, "v") {
		version = "v" + version
	}
	assetName := binaryName + "_" + goos + "_" + goarch
	rawURL := "https://" + ref.Source + "/releases/download/" + version + "/" + assetName
	if err := validatePluginAssetURL(rawURL, ref.Source); err != nil {
		return "", err
	}
	return rawURL, nil
}

func inferAssetPlatform(ref model.PluginRef, asset model.PluginAsset) (string, string, error) {
	matches := make([]string, 0, 1)
	for platform, candidate := range ref.Assets {
		if candidate.SHA256 == asset.SHA256 && candidate.BinaryName == asset.BinaryName {
			matches = append(matches, platform)
		}
	}
	if len(matches) == 0 {
		return "", "", fmt.Errorf("plugin %q implicit asset URL cannot be resolved because the asset is not present in the reference", ref.Source)
	}
	if len(matches) > 1 {
		sort.Strings(matches)
		return "", "", fmt.Errorf("plugin %q implicit asset URL is ambiguous across platforms %v; set an explicit URL or resolve through CacheStore", ref.Source, matches)
	}
	goos, goarch, ok := strings.Cut(matches[0], "_")
	if !ok || !isValidPlatformPart(goos) || !isValidPlatformPart(goarch) {
		return "", "", fmt.Errorf("plugin %q has invalid platform key %q", ref.Source, matches[0])
	}
	return goos, goarch, nil
}

func isValidPlatformPart(part string) bool {
	if part == "" || len(part) > 32 {
		return false
	}
	for index := 0; index < len(part); index++ {
		value := part[index]
		if (value < 'a' || value > 'z') && (value < '0' || value > '9') {
			return false
		}
	}
	return true
}

func effectiveBinaryName(source, binaryName string) string {
	if binaryName != "" {
		return binaryName
	}
	parts := strings.Split(source, "/")
	return parts[len(parts)-1]
}

func validatePluginAssetURL(rawURL, source string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("plugin asset URL %q is invalid: %w", rawURL, err)
	}
	if parsed.Scheme != "https" {
		return fmt.Errorf("plugin asset URL %q must use https", rawURL)
	}
	if parsed.Opaque != "" {
		return fmt.Errorf("plugin asset URL %q must be hierarchical", rawURL)
	}
	if parsed.User != nil {
		return fmt.Errorf("plugin asset URL %q must not contain userinfo", rawURL)
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return fmt.Errorf("plugin asset URL %q must not contain query or fragment", rawURL)
	}
	host := parsed.Host
	if host == "" || strings.Contains(host, ":") || host != strings.ToLower(host) {
		return fmt.Errorf("plugin asset URL %q has an invalid host", rawURL)
	}
	sourceHost, sourcePath, err := splitPluginSource(source)
	if err != nil {
		return err
	}
	if host != sourceHost {
		return fmt.Errorf("plugin asset URL %q host %q does not match source host %q", rawURL, host, sourceHost)
	}
	if !urlPathHasSourcePrefix(parsed.Path, sourcePath) {
		return fmt.Errorf("plugin asset URL %q path does not belong to source %q", rawURL, source)
	}
	return nil
}

func splitPluginSource(source string) (string, []string, error) {
	canonical, err := model.NormalizePluginSource(source)
	if err != nil {
		return "", nil, err
	}
	parts := strings.Split(canonical, "/")
	return parts[0], parts[1:], nil
}

func urlPathHasSourcePrefix(urlPath string, sourceSegments []string) bool {
	if !strings.HasPrefix(urlPath, "/") || strings.HasSuffix(urlPath, "/") {
		return false
	}
	segments := strings.Split(strings.TrimPrefix(urlPath, "/"), "/")
	if len(segments) < len(sourceSegments) {
		return false
	}
	for index, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || strings.Contains(segment, `\`) {
			return false
		}
		if index < len(sourceSegments) && segment != sourceSegments[index] {
			return false
		}
	}
	return true
}

type archiveKind int

const (
	archiveNone archiveKind = iota
	archiveZIP
	archiveTarGZ
)

func detectArchiveKind(rawURL string, sample []byte) archiveKind {
	pathPart := rawURL
	if parsed, err := url.Parse(rawURL); err == nil {
		pathPart = parsed.Path
	}
	lower := strings.ToLower(pathPart)
	if strings.HasSuffix(lower, ".zip") {
		return archiveZIP
	}
	if strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") {
		return archiveTarGZ
	}
	if len(sample) >= 4 && sample[0] == 'P' && sample[1] == 'K' &&
		((sample[2] == 3 && sample[3] == 4) || (sample[2] == 5 && sample[3] == 6) || (sample[2] == 7 && sample[3] == 8)) {
		return archiveZIP
	}
	if len(sample) >= 2 && sample[0] == 0x1f && sample[1] == 0x8b {
		return archiveTarGZ
	}
	return archiveNone
}

func extractPluginArchive(stagingDir string, kind archiveKind, archivePath string, maxSingle, maxTotal int64, maxEntries int) error {
	root, err := os.OpenRoot(filepath.Dir(archivePath))
	if err != nil {
		return fmt.Errorf("open plugin archive directory %q: %w", filepath.Dir(archivePath), err)
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(filepath.Base(archivePath))
	if err != nil {
		return fmt.Errorf("open plugin archive %q: %w", archivePath, err)
	}
	defer func() { _ = file.Close() }()
	switch kind {
	case archiveZIP:
		info, statErr := file.Stat()
		if statErr != nil {
			return fmt.Errorf("inspect plugin ZIP archive %q: %w", archivePath, statErr)
		}
		zr, zipErr := zip.NewReader(file, info.Size())
		if zipErr != nil {
			return fmt.Errorf("open plugin ZIP archive %q: %w", archivePath, zipErr)
		}
		return harnessinstaller.ExtractZipToDir(stagingDir, zr, maxSingle, maxTotal, maxEntries)
	case archiveTarGZ:
		gz, gzipErr := gzip.NewReader(file)
		if gzipErr != nil {
			return fmt.Errorf("open plugin gzip archive %q: %w", archivePath, gzipErr)
		}
		defer func() { _ = gz.Close() }()
		return extractTarGzToDir(stagingDir, tar.NewReader(gz), maxSingle, maxTotal, maxEntries)
	default:
		return fmt.Errorf("unsupported plugin archive kind")
	}
}

func extractTarGzToDir(stagingDir string, tr *tar.Reader, maxSingle, maxTotal int64, maxEntries int) error {
	if maxSingle < 0 || maxTotal < 0 {
		return fmt.Errorf("invalid archive extraction limits: single=%d total=%d", maxSingle, maxTotal)
	}
	root, err := os.OpenRoot(stagingDir)
	if err != nil {
		return fmt.Errorf("open staging root %q: %w", stagingDir, err)
	}
	defer func() { _ = root.Close() }()
	seen := make(map[string]struct{})
	var totalBytes int64
	for entries := 1; ; entries++ {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			return nil
		}
		if nextErr != nil {
			return fmt.Errorf("read plugin tar archive: %w", nextErr)
		}
		if entries > maxEntries {
			return fmt.Errorf("archive entry count %d exceeds maximum %d", entries, maxEntries)
		}
		if totalBytes > maxTotal {
			return fmt.Errorf("archive total uncompressed size exceeds maximum %d bytes", maxTotal)
		}
		remaining := maxTotal - totalBytes
		written, err := extractTarEntry(root, tr, hdr, seen, maxSingle, remaining)
		if err != nil {
			return err
		}
		totalBytes += written
		if totalBytes > maxTotal {
			return fmt.Errorf("archive total uncompressed size exceeds maximum %d bytes", maxTotal)
		}
	}
}

func extractTarEntry(root *os.Root, tr *tar.Reader, hdr *tar.Header, seen map[string]struct{}, maxSingle, maxRemaining int64) (int64, error) {
	if err := validateTarHeader(hdr); err != nil {
		return 0, err
	}
	mode := os.FileMode(hdr.Mode & 0o777)
	if hdr.Typeflag == tar.TypeDir {
		mode |= os.ModeDir
	}
	relName, isDir, err := harnessinstaller.ValidateArchiveEntryPath(hdr.Name, mode)
	if err != nil {
		return 0, err
	}
	if _, duplicate := seen[relName]; duplicate {
		return 0, fmt.Errorf("duplicate archive entry %q", relName)
	}
	seen[relName] = struct{}{}
	if isDir {
		dirRel := strings.TrimSuffix(relName, "/")
		if err := root.MkdirAll(filepath.FromSlash(dirRel), 0o750); err != nil {
			return 0, fmt.Errorf("create extracted directory %q: %w", dirRel, err)
		}
		return 0, nil
	}
	if hdr.Size < 0 {
		return 0, fmt.Errorf("archive entry %q has negative size %d", hdr.Name, hdr.Size)
	}
	if hdr.Size > maxSingle {
		return 0, fmt.Errorf("archive entry %q exceeds maximum single file size %d bytes", hdr.Name, maxSingle)
	}
	if hdr.Size > maxRemaining {
		return 0, fmt.Errorf("archive total uncompressed size exceeds maximum remaining %d bytes", maxRemaining)
	}
	if parent := path.Dir(relName); parent != "." && parent != "" {
		if err := root.MkdirAll(filepath.FromSlash(parent), 0o750); err != nil {
			return 0, fmt.Errorf("create extracted parent %q: %w", parent, err)
		}
	}
	perm := os.FileMode(0o644)
	if hdr.Mode&0o111 != 0 {
		perm = 0o755
	}
	return harnessinstaller.ExtractArchiveEntryFileBounded(root, tr, hdr.Name, filepath.FromSlash(relName), perm, maxSingle, maxRemaining)
}

func validateTarHeader(hdr *tar.Header) error {
	switch hdr.Typeflag {
	case tar.TypeReg, tar.TypeRegA, tar.TypeDir:
		if hdr.Linkname != "" {
			return fmt.Errorf("archive entry %q must not have a link target", hdr.Name)
		}
		return nil
	case tar.TypeSymlink:
		return fmt.Errorf("archive entry %q is a symlink, which is forbidden", hdr.Name)
	case tar.TypeLink:
		return fmt.Errorf("archive entry %q is a hard link, which is forbidden", hdr.Name)
	default:
		return fmt.Errorf("archive entry %q has unsupported tar type %q", hdr.Name, hdr.Typeflag)
	}
}
