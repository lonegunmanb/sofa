package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-version"
	"github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/nib/model"
)

// ExecutorLockFileName is the independent executor lockfile, kept separate from plugins.lock.json.
const ExecutorLockFileName = planner.ExecutorLockFileName

const (
	defaultExecutorReleaseAPIBase = "https://api.github.com"
	defaultExecutorReleaseTimeout = 30 * time.Second
	maxExecutorReleaseListBytes   = 8 << 20
	maxExecutorChecksumsBytes     = 4 << 20
	executorChecksumsAssetName    = "checksums.txt"
)

// executorReleaseResolver lists candidate releases and their locked platform assets for a source.
// The constraint is the declared semver requirement; the default resolver filters release tags
// before loading checksum assets, while injected resolvers may return all candidates and rely on
// resolveExecutorRelease's compatibility filter.
type executorReleaseResolver func(context.Context, string, string) ([]model.PluginRef, error)

type executorReleaseResolverProvider interface {
	ResolveExecutorReleases(ctx context.Context, source string) ([]model.PluginRef, error)
}

var requiredExecutorPlatforms = [...]string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64"}

var (
	executorReleaseTransportMu sync.RWMutex
	executorReleaseTransport   http.RoundTripper
)

// SetExecutorReleaseTransport overrides the HTTP transport used by the default executor release
// resolver and returns a restore function. Passing nil restores http.DefaultTransport. Tests use
// this seam to serve release metadata from a local fixture without touching the network.
func SetExecutorReleaseTransport(transport http.RoundTripper) func() {
	executorReleaseTransportMu.Lock()
	previous := executorReleaseTransport
	executorReleaseTransport = transport
	executorReleaseTransportMu.Unlock()
	return func() {
		executorReleaseTransportMu.Lock()
		executorReleaseTransport = previous
		executorReleaseTransportMu.Unlock()
	}
}

func defaultExecutorReleaseResolver() executorReleaseResolver {
	executorReleaseTransportMu.RLock()
	transport := executorReleaseTransport
	executorReleaseTransportMu.RUnlock()
	resolver := &githubExecutorReleaseResolver{
		client: &http.Client{Timeout: defaultExecutorReleaseTimeout, Transport: transport},
	}
	return resolver.ResolveExecutorReleasesForConstraint
}

func executorResolverFromFetcher(fetcher any) executorReleaseResolver {
	provider, ok := fetcher.(executorReleaseResolverProvider)
	if !ok {
		return nil
	}
	return func(ctx context.Context, source, _ string) ([]model.PluginRef, error) {
		return provider.ResolveExecutorReleases(ctx, source)
	}
}

func lockProjectExecutors(ctx context.Context, state string, resolver executorReleaseResolver) error {
	if ctx == nil {
		ctx = context.Background()
	}
	configDir := filepath.Join(state, configDirectoryName)
	loaded, diags, err := config.LoadDirectoryContext(ctx, configDir)
	if err != nil {
		return fmt.Errorf("load configuration for executor locking: %w", err)
	}
	if diags.HasErrors() {
		return fmt.Errorf("load configuration for executor locking: %s", diags.Error())
	}
	requirements, err := planner.ParseRequiredExecutors(loaded.Blocks)
	if err != nil {
		return fmt.Errorf("parse required executors: %w", err)
	}
	if len(requirements) == 0 {
		return removeStaleExecutorLock(state)
	}
	if resolver == nil {
		return errors.New("required executors are declared but no executor release resolver is configured")
	}
	names := make([]string, 0, len(requirements))
	for name := range requirements {
		names = append(names, name)
	}
	sort.Strings(names)
	executors := make(map[string]model.PluginRef, len(requirements))
	for _, name := range names {
		ref, resolveErr := resolveExecutorRelease(ctx, resolver, name, requirements[name])
		if resolveErr != nil {
			return resolveErr
		}
		executors[name] = ref
	}
	return writeExecutorLockFile(state, executors)
}

func removeStaleExecutorLock(state string) error {
	path := filepath.Join(state, ExecutorLockFileName)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale %s: %w", ExecutorLockFileName, err)
	}
	return nil
}

func resolveExecutorRelease(
	ctx context.Context,
	resolver executorReleaseResolver,
	name string,
	requirement planner.ExecutorRequirement,
) (model.PluginRef, error) {
	constraint, err := version.NewConstraint(requirement.Version)
	if err != nil {
		return model.PluginRef{}, fmt.Errorf(
			"required executor %q has invalid version constraint %q: %w",
			name, requirement.Version, err,
		)
	}
	candidates, err := resolver(ctx, requirement.Source, requirement.Version)
	if err != nil {
		return model.PluginRef{}, fmt.Errorf("resolve executor %q releases from %s: %w", name, requirement.Source, err)
	}
	var best model.PluginRef
	var bestVersion *version.Version
	for _, candidate := range candidates {
		if candidate.Source != requirement.Source {
			continue
		}
		candidateVersion, parseErr := version.NewVersion(candidate.Version)
		if parseErr != nil || !constraint.Check(candidateVersion) {
			continue
		}
		if bestVersion != nil && !candidateVersion.GreaterThan(bestVersion) {
			continue
		}
		best = candidate
		bestVersion = candidateVersion
	}
	if bestVersion == nil {
		return model.PluginRef{}, fmt.Errorf(
			"no release for required executor %q (%s) satisfies version constraint %q",
			name, requirement.Source, requirement.Version,
		)
	}
	cloned := planner.ClonePluginRef(best)
	if err := planner.ValidateExecutorPluginRef(cloned); err != nil {
		return model.PluginRef{}, fmt.Errorf(
			"required executor %q release %s is invalid: %w", name, best.Version, err,
		)
	}
	return cloned, nil
}

type githubExecutorReleaseResolver struct {
	client *http.Client
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubRelease struct {
	TagName    string               `json:"tag_name"`
	Draft      bool                 `json:"draft"`
	Prerelease bool                 `json:"prerelease"`
	Assets     []githubReleaseAsset `json:"assets"`
}

// ResolveExecutorReleasesForConstraint lists releases and loads checksum assets only for release
// tags that satisfy constraint. Out-of-range releases must not fail or delay resolution of an
// eligible release.
func (r *githubExecutorReleaseResolver) ResolveExecutorReleasesForConstraint(
	ctx context.Context,
	source, constraintText string,
) ([]model.PluginRef, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var constraint *version.Constraints
	if strings.TrimSpace(constraintText) != "" {
		parsed, parseErr := version.NewConstraint(constraintText)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid executor version constraint %q: %w", constraintText, parseErr)
		}
		constraint = &parsed
	}
	host, owner, repo, err := splitExecutorReleaseSource(source)
	if err != nil {
		return nil, err
	}
	if host != "github.com" {
		return nil, fmt.Errorf(
			"default executor release resolver supports github.com sources, got %q", source,
		)
	}
	releasesURL := fmt.Sprintf(
		"%s/repos/%s/%s/releases?per_page=100",
		defaultExecutorReleaseAPIBase, url.PathEscape(owner), url.PathEscape(repo),
	)
	status, body, err := r.fetch(ctx, releasesURL, maxExecutorReleaseListBytes)
	if err != nil {
		return nil, fmt.Errorf("list releases for %s: %w", source, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("list releases for %s: unexpected HTTP %d", source, status)
	}
	var releases []githubRelease
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("decode releases for %s: %w", source, err)
	}
	candidates := make([]model.PluginRef, 0, len(releases))
	for _, release := range releases {
		if release.Draft {
			continue
		}
		if !executorReleaseMatchesConstraint(release.TagName, constraint) {
			continue
		}
		candidate, candidateErr := r.releaseCandidate(ctx, source, owner, repo, release)
		if candidateErr != nil {
			return nil, candidateErr
		}
		if candidate == nil {
			continue
		}
		candidates = append(candidates, *candidate)
	}
	return candidates, nil
}

func executorReleaseMatchesConstraint(tag string, constraint *version.Constraints) bool {
	if constraint == nil {
		return true
	}
	versionText := strings.TrimPrefix(strings.TrimSpace(tag), "v")
	if !isExecutorVersion(versionText) {
		return false
	}
	parsed, err := version.NewVersion(versionText)
	if err != nil {
		return false
	}
	return constraint.Check(parsed)
}

func (r *githubExecutorReleaseResolver) releaseCandidate(
	ctx context.Context,
	source, owner, repo string,
	release githubRelease,
) (*model.PluginRef, error) {
	tag := strings.TrimSpace(release.TagName)
	if tag == "" {
		return nil, nil
	}
	versionText := strings.TrimPrefix(tag, "v")
	if !isExecutorVersion(versionText) {
		return nil, nil
	}
	checksums, hasChecksums, err := r.fetchChecksums(ctx, source, owner, repo, tag, release)
	if err != nil {
		return nil, err
	}
	assets := make(map[string]model.PluginAsset, len(requiredExecutorPlatforms))
	if hasChecksums {
		for _, platform := range requiredExecutorPlatforms {
			assetName, downloadURL := findReleasePlatformAsset(release.Assets, repo, platform)
			if assetName == "" {
				assetName = inferPlatformAsset(checksums, repo, versionText, platform)
			}
			digest, ok := checksums[assetName]
			if assetName == "" || !ok {
				continue
			}
			if downloadURL == "" {
				downloadURL = fmt.Sprintf(
					"https://github.com/%s/%s/releases/download/%s/%s", owner, repo, tag, assetName,
				)
			}
			assets[platform] = model.PluginAsset{
				SHA256:     digest,
				URL:        downloadURL,
				BinaryName: executorBinaryName(repo, platform),
			}
		}
	}
	return &model.PluginRef{Source: source, Version: versionText, Assets: assets}, nil
}

func (r *githubExecutorReleaseResolver) fetchChecksums(
	ctx context.Context,
	source, owner, repo, tag string,
	release githubRelease,
) (map[string]string, bool, error) {
	checksumURL := ""
	for _, asset := range release.Assets {
		if asset.Name == executorChecksumsAssetName {
			checksumURL = strings.TrimSpace(asset.BrowserDownloadURL)
			break
		}
	}
	if checksumURL == "" {
		checksumURL = fmt.Sprintf(
			"https://github.com/%s/%s/releases/download/%s/%s", owner, repo, tag, executorChecksumsAssetName,
		)
	}
	status, body, err := r.fetch(ctx, checksumURL, maxExecutorChecksumsBytes)
	if err != nil {
		return nil, false, err
	}
	if status == http.StatusNotFound {
		return nil, false, nil
	}
	if status != http.StatusOK {
		return nil, false, fmt.Errorf("fetch checksums for %s %s: unexpected HTTP %d", source, tag, status)
	}
	checksums, err := parseExecutorChecksums(body)
	if err != nil {
		return nil, false, fmt.Errorf("checksums for %s %s: %w", source, tag, err)
	}
	return checksums, true, nil
}

func (r *githubExecutorReleaseResolver) fetch(ctx context.Context, rawURL string, maxBytes int64) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json, application/octet-stream")
	req.Header.Set("User-Agent", "sofa-init")
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if int64(len(data)) > maxBytes {
		return resp.StatusCode, nil, fmt.Errorf("response from %s exceeds %d bytes", rawURL, maxBytes)
	}
	return resp.StatusCode, data, nil
}

func splitExecutorReleaseSource(source string) (host, owner, repo string, err error) {
	parts := strings.Split(strings.TrimSpace(source), "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", fmt.Errorf(
			"default executor release resolver requires <host>/<owner>/<repo> source, got %q", source,
		)
	}
	return parts[0], parts[1], parts[2], nil
}

func isExecutorVersion(text string) bool {
	_, err := version.NewVersion(text)
	return err == nil
}

func parseExecutorChecksums(raw []byte) (map[string]string, error) {
	checksums := make(map[string]string)
	for index, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("checksums.txt line %d is malformed", index+1)
		}
		digest := strings.ToLower(fields[0])
		if !isLowerHexSHA256(digest) {
			return nil, fmt.Errorf("checksums.txt line %d has invalid SHA-256 digest %q", index+1, fields[0])
		}
		filename := strings.TrimPrefix(fields[1], "*")
		if filename == "" {
			return nil, fmt.Errorf("checksums.txt line %d has empty filename", index+1)
		}
		if _, duplicate := checksums[filename]; duplicate {
			return nil, fmt.Errorf("checksums.txt contains duplicate filename %q", filename)
		}
		checksums[filename] = digest
	}
	return checksums, nil
}

func isLowerHexSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for index := 0; index < len(value); index++ {
		ch := value[index]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

var executorPlatformTokens = map[string][]string{
	"linux_amd64":   {"linux_amd64", "linux-amd64"},
	"linux_arm64":   {"linux_arm64", "linux-arm64"},
	"darwin_arm64":  {"darwin_arm64", "darwin-arm64"},
	"windows_amd64": {"windows_amd64", "windows-amd64"},
}

func findReleasePlatformAsset(assets []githubReleaseAsset, repo, platform string) (string, string) {
	type match struct {
		name     string
		url      string
		priority int
	}
	matches := make([]match, 0)
	for _, asset := range assets {
		name := strings.TrimSpace(asset.Name)
		if name == "" || !hasPlatformAssetPrefix(name, repo) || !assetMatchesPlatform(name, platform) {
			continue
		}
		matches = append(matches, match{
			name:     name,
			url:      strings.TrimSpace(asset.BrowserDownloadURL),
			priority: platformAssetPriority(name),
		})
	}
	if len(matches) == 0 {
		return "", ""
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].priority != matches[j].priority {
			return matches[i].priority < matches[j].priority
		}
		return matches[i].name < matches[j].name
	})
	return matches[0].name, matches[0].url
}

func hasPlatformAssetPrefix(name, repo string) bool {
	return strings.HasPrefix(name, repo+"_") || strings.HasPrefix(name, repo+"-")
}

func assetMatchesPlatform(name, platform string) bool {
	for _, token := range executorPlatformTokens[platform] {
		if strings.Contains(name, token) {
			return true
		}
	}
	return false
}

func platformAssetPriority(name string) int {
	switch {
	case strings.HasSuffix(name, ".zip"):
		return 0
	case strings.HasSuffix(name, ".tar.gz"), strings.HasSuffix(name, ".tgz"):
		return 1
	default:
		return 2
	}
}

func inferPlatformAsset(checksums map[string]string, repo, versionText, platform string) string {
	candidates := make([]string, 0, 12)
	for _, token := range executorPlatformTokens[platform] {
		candidates = append(candidates,
			repo+"_"+token+".zip",
			repo+"_"+token+".tar.gz",
			repo+"_"+token+".tgz",
			repo+"_"+token,
			repo+"_"+versionText+"_"+token+".zip",
			repo+"-"+token+".zip",
			repo+"-"+token,
		)
	}
	for _, candidate := range candidates {
		if _, ok := checksums[candidate]; ok {
			return candidate
		}
	}
	return ""
}

func executorBinaryName(repo, platform string) string {
	if strings.HasPrefix(platform, "windows_") {
		return repo + ".exe"
	}
	return repo
}

func writeExecutorLockFile(state string, executors map[string]model.PluginRef) error {
	lock := planner.ExecutorLockFile{FormatVersion: 1, Executors: executors}
	if err := planner.ValidateExecutorLockFile(lock); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", ExecutorLockFileName, err)
	}
	encoded = append(encoded, '\n')
	tmpFile, err := os.CreateTemp(state, ".executors.lock-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary %s: %w", ExecutorLockFileName, err)
	}
	tmpPath := tmpFile.Name()
	writeErr := writeExecutorLockTemp(tmpFile, encoded)
	if writeErr == nil {
		writeErr = os.Rename(tmpPath, filepath.Join(state, ExecutorLockFileName))
	}
	if writeErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write %s: %w", ExecutorLockFileName, writeErr)
	}
	return nil
}

func writeExecutorLockTemp(file *os.File, data []byte) error {
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	return errors.Join(writeErr, closeErr)
}
