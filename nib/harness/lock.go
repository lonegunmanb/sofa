package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	harnessspec "github.com/lonegunmanb/sofa/nib/harness/spec"
)

const (
	// LockFileName is the deterministic harness plugin lockfile written inside the state directory.
	LockFileName = "plugins.lock.json"
	// LockFormatVersion is the schema version of plugins.lock.json.
	LockFormatVersion = 1
	// BinaryPrefixNib is the preferred harness plugin executable/archive prefix.
	BinaryPrefixNib = "nib-harness-"
	// BinaryPrefixLegacy is the legacy sofa harness plugin prefix kept for compatibility.
	BinaryPrefixLegacy = "sofa-harness-"
)

// DefaultBinaryPrefixes is the ordered prefix preference list used when probing
// local harness plugins, remote release assets, and lockfile entries.
func DefaultBinaryPrefixes() []string {
	return []string{BinaryPrefixNib, BinaryPrefixLegacy}
}

// ErrAttestationNotFound indicates a release has no GitHub artifact attestation
// (distinct from an invalid/forged attestation or network failure).
var ErrAttestationNotFound = errors.New("release attestation not found")

var (
	sha256HexPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hexUpperOrLower   = regexp.MustCompile(`^[0-9A-Fa-f]+$`)
	assetTokenPattern = regexp.MustCompile(`^[a-z0-9]+$`)
)

// PluginAsset describes a single platform release archive entry locked by SHA-256.
type PluginAsset struct {
	Filename string `json:"filename"`
	SHA256   string `json:"sha256"`
}

// PluginLockEntry records the verified release metadata and per-platform digests for a remote harness.
type PluginLockEntry struct {
	Name                  string                 `json:"name"`
	Source                string                 `json:"source"`
	Version               string                 `json:"version"`
	VerifiedSignature     string                 `json:"verified_signature"`
	SigningKeyFingerprint string                 `json:"signing_key_fingerprint,omitempty"`
	Assets                map[string]PluginAsset `json:"assets"`
}

// PluginLockFile is the persisted JSON structure of plugins.lock.json.
type PluginLockFile struct {
	FormatVersion int               `json:"format_version"`
	Plugins       []PluginLockEntry `json:"plugins"`
}

// ReleaseFetcher downloads named assets from a harness GitHub Release tag.
type ReleaseFetcher interface {
	FetchReleaseAsset(ctx context.Context, host, owner, repo, tag, filename, token string) ([]byte, error)
}

// AttestationVerifier verifies GitHub OIDC artifact attestations for checksums.txt.
type AttestationVerifier interface {
	VerifyAttestation(ctx context.Context, host, owner, repo, tag string, checksums []byte, token string) error
}

// LockOptions configures harness plugin scanning, verification, and lockfile caching.
type LockOptions struct {
	Upgrade             bool
	ReleaseFetcher      ReleaseFetcher
	AttestationVerifier AttestationVerifier
	LookupEnv           func(string) (string, bool)
	// BinaryPrefix overrides the preferred plugin executable/archive prefix.
	BinaryPrefix string
	// BinaryPrefixes configures additional prefixes probed in order.
	BinaryPrefixes []string
}

// ResolveBinaryPrefixes returns configured prefixes followed by the default nib/legacy
// fallback prefixes, preserving order and removing duplicates.
func ResolveBinaryPrefixes(binaryPrefix string, binaryPrefixes []string) []string {
	candidates := make([]string, 0, 2+len(binaryPrefixes))
	if prefix := strings.TrimSpace(binaryPrefix); prefix != "" {
		candidates = append(candidates, prefix)
	}
	for _, prefix := range binaryPrefixes {
		if trimmed := strings.TrimSpace(prefix); trimmed != "" {
			candidates = append(candidates, trimmed)
		}
	}
	candidates = append(candidates, DefaultBinaryPrefixes()...)
	seen := make(map[string]struct{}, len(candidates))
	prefixes := make([]string, 0, len(candidates))
	for _, prefix := range candidates {
		if _, dup := seen[prefix]; dup {
			continue
		}
		seen[prefix] = struct{}{}
		prefixes = append(prefixes, prefix)
	}
	return prefixes
}

// Prefixes returns the configured binary prefixes followed by the default fallbacks.
func (o LockOptions) Prefixes() []string {
	return ResolveBinaryPrefixes(o.BinaryPrefix, o.BinaryPrefixes)
}

// NewDefaultReleaseFetcher returns the default HTTP ReleaseFetcher used to download GitHub Release assets.
func NewDefaultReleaseFetcher() ReleaseFetcher {
	return &httpReleaseFetcher{client: &http.Client{Timeout: 30 * time.Second}}
}

// LockPlugins scans <stateDir>/config and <stateDir>/modules/** for harness declarations,
// verifies remote releases according to their signature policy, and atomically writes plugins.lock.json.
// ReadLockFile reads and validates <stateDir>/plugins.lock.json.

func readLockFileWithinRoot(stateDir string) ([]byte, error) {
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(LockFileName)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s must not be a symlink", LockFileName)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", LockFileName)
	}
	file, err := openLockFileNoFollow(root, LockFileName)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	handleInfo, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !handleInfo.Mode().IsRegular() || !os.SameFile(info, handleInfo) {
		return nil, fmt.Errorf("%s changed while opening", LockFileName)
	}
	return io.ReadAll(file)
}

func ReadLockFile(stateDir string) (PluginLockFile, error) {
	return ReadLockFileWithOptions(stateDir, LockOptions{})
}

// ReadLockFileWithOptions reads and validates <stateDir>/plugins.lock.json using opts prefixes.
func ReadLockFileWithOptions(stateDir string, opts LockOptions) (PluginLockFile, error) {
	lockPath := filepath.Join(stateDir, LockFileName)
	encoded, err := readLockFileWithinRoot(stateDir)
	if err != nil {
		return PluginLockFile{}, fmt.Errorf("read plugin lockfile %q: %w", lockPath, err)
	}
	var lockFile PluginLockFile
	if err := json.Unmarshal(encoded, &lockFile); err != nil {
		return PluginLockFile{}, fmt.Errorf("decode plugin lockfile %q: %w", lockPath, err)
	}
	if err := ValidateLockFileWithOptions(lockFile, opts); err != nil {
		return PluginLockFile{}, fmt.Errorf("invalid plugin lockfile %q: %w", lockPath, err)
	}
	if lockFile.Plugins == nil {
		lockFile.Plugins = []PluginLockEntry{}
	}
	return lockFile, nil
}

// ValidateLockFile verifies the schema version, entry invariants, and uniqueness of lockFile.
func ValidateLockFile(lockFile PluginLockFile) error {
	return ValidateLockFileWithOptions(lockFile, LockOptions{})
}

// ValidateLockFileWithOptions verifies lockFile using opts' configured binary prefixes.
func ValidateLockFileWithOptions(lockFile PluginLockFile, opts LockOptions) error {
	return validateLockFile(lockFile, opts.Prefixes())
}

func validateLockFile(lockFile PluginLockFile, prefixes []string) error {
	if lockFile.FormatVersion != LockFormatVersion {
		return fmt.Errorf("unsupported format_version %d", lockFile.FormatVersion)
	}
	seen := make(map[string]struct{}, len(lockFile.Plugins))
	for _, entry := range lockFile.Plugins {
		if err := validateLockEntry(entry, prefixes); err != nil {
			return err
		}
		if _, dup := seen[entry.Name]; dup {
			return fmt.Errorf("duplicate plugin entry %q", entry.Name)
		}
		seen[entry.Name] = struct{}{}
	}
	return nil
}

func validateLockEntry(entry PluginLockEntry, prefixes []string) error {
	cfg := harnessspec.HarnessConfig{
		Name:    entry.Name,
		Source:  entry.Source,
		Version: entry.Version,
	}
	if strings.TrimSpace(entry.Source) == "" || strings.TrimSpace(entry.Version) == "" {
		return fmt.Errorf("plugin %q must have non-empty source and version", entry.Name)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("plugin %q: %w", entry.Name, err)
	}
	switch entry.VerifiedSignature {
	case string(harnessspec.SignatureModeNone), string(harnessspec.SignatureModeAttestation):
	case string(harnessspec.SignatureModePGP):
		fp := strings.TrimSpace(entry.SigningKeyFingerprint)
		if fp == "" || !hexUpperOrLower.MatchString(fp) {
			return fmt.Errorf("plugin %q with pgp signature must have a valid signing_key_fingerprint", entry.Name)
		}
	default:
		return fmt.Errorf("plugin %q has invalid verified_signature %q", entry.Name, entry.VerifiedSignature)
	}
	if err := validateLockedAssets(entry.Name, entry.Assets, prefixes); err != nil {
		return fmt.Errorf("plugin %q: %w", entry.Name, err)
	}
	return nil
}

func lockedAssetFilename(pluginName, platformKey, prefix string) string {
	return fmt.Sprintf("%s%s_%s.zip", prefix, pluginName, platformKey)
}

func isValidLockedAssetFilename(pluginName, platformKey, filename string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if filename == lockedAssetFilename(pluginName, platformKey, prefix) {
			return true
		}
	}
	return false
}

func formatExpectedLockedAssets(pluginName, platformKey string, prefixes []string) string {
	expected := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		expected = append(expected, fmt.Sprintf("%q", lockedAssetFilename(pluginName, platformKey, prefix)))
	}
	return strings.Join(expected, " or ")
}

func validateLockedAssets(pluginName string, assets map[string]PluginAsset, prefixes []string) error {
	if len(assets) == 0 {
		return fmt.Errorf("assets must not be empty")
	}
	for _, key := range slices.Sorted(maps.Keys(assets)) {
		asset := assets[key]
		parts := strings.Split(key, "_")
		if len(parts) != 2 || !assetTokenPattern.MatchString(parts[0]) || !assetTokenPattern.MatchString(parts[1]) {
			return fmt.Errorf("invalid asset platform key %q", key)
		}
		if !isValidLockedAssetFilename(pluginName, key, asset.Filename, prefixes) {
			return fmt.Errorf(
				"asset %q filename %q does not match expected %s",
				key, asset.Filename, formatExpectedLockedAssets(pluginName, key, prefixes),
			)
		}
		if !sha256HexPattern.MatchString(asset.SHA256) {
			return fmt.Errorf("asset %q has invalid lowercase SHA-256 digest %q", key, asset.SHA256)
		}
	}
	_, hasAMD64 := assets["linux_amd64"]
	_, hasARM64 := assets["linux_arm64"]
	if !hasAMD64 && !hasARM64 {
		return fmt.Errorf("assets must include at least linux_amd64 or linux_arm64")
	}
	return nil
}

// ResolveGitHubToken resolves a GitHub token from GITHUB_TOKEN_<NORMALIZED_HOST> then GITHUB_TOKEN.
func ResolveGitHubToken(host string, lookupEnv func(string) (string, bool)) string {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	if normalized := normalizeHostEnvSuffix(host); normalized != "" {
		if token, ok := lookupEnv("GITHUB_TOKEN_" + normalized); ok && token != "" {
			return token
		}
	}
	if token, ok := lookupEnv("GITHUB_TOKEN"); ok && token != "" {
		return token
	}
	return ""
}

func normalizeHostEnvSuffix(host string) string {
	var b strings.Builder
	b.Grow(len(host))
	for i := 0; i < len(host); i++ {
		c := host[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - ('a' - 'A'))
		case (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// CanSatisfyHarnessLock verifies whether cfg (when referencing a remote release) is satisfied
// by an entry in lockFile under the exact same signature rules as LockPlugins.
func CanSatisfyHarnessLock(cfg harnessspec.HarnessConfig, lockFile PluginLockFile) error {
	return CanSatisfyHarnessLockWithOptions(cfg, lockFile, LockOptions{})
}

// CanSatisfyHarnessLockWithOptions verifies whether cfg is satisfied by lockFile using opts prefixes.
func CanSatisfyHarnessLockWithOptions(cfg harnessspec.HarnessConfig, lockFile PluginLockFile, opts LockOptions) error {
	if cfg.Source == "" {
		return nil
	}
	prefixes := opts.Prefixes()
	for _, entry := range lockFile.Plugins {
		if entry.Name != cfg.Name {
			continue
		}
		if entry.Source != cfg.Source || entry.Version != cfg.Version {
			return fmt.Errorf(
				"harness %q lockfile mismatch (locked %s@%s, configured %s@%s); update plugins.lock.json",
				cfg.Name, entry.Source, entry.Version, cfg.Source, cfg.Version,
			)
		}
		if !canReuseCachedEntryWithPrefixes(cfg, entry, prefixes) {
			return fmt.Errorf(
				"harness %q lockfile entry does not satisfy signature policy %q; update plugins.lock.json",
				cfg.Name, cfg.Signature,
			)
		}
		return nil
	}
	return fmt.Errorf("harness %q (%s@%s) is not locked in plugins.lock.json; update plugins.lock.json", cfg.Name, cfg.Source, cfg.Version)
}

func canReuseCachedEntry(cfg harnessspec.HarnessConfig, entry PluginLockEntry) bool {
	return canReuseCachedEntryWithPrefixes(cfg, entry, DefaultBinaryPrefixes())
}

func canReuseCachedEntryWithPrefixes(cfg harnessspec.HarnessConfig, entry PluginLockEntry, prefixes []string) bool {
	if entry.Name != cfg.Name || entry.Source != cfg.Source || entry.Version != cfg.Version {
		return false
	}
	if validateLockEntry(entry, prefixes) != nil {
		return false
	}
	switch cfg.Signature {
	case harnessspec.SignatureModeNone:
		return entry.VerifiedSignature == string(harnessspec.SignatureModeNone) ||
			entry.VerifiedSignature == string(harnessspec.SignatureModePGP) ||
			entry.VerifiedSignature == string(harnessspec.SignatureModeAttestation)
	case harnessspec.SignatureModeAttestation:
		return entry.VerifiedSignature == string(harnessspec.SignatureModeAttestation)
	case harnessspec.SignatureModePGP:
		if entry.VerifiedSignature != string(harnessspec.SignatureModePGP) {
			return false
		}
		fp, err := primaryKeyFingerprint(cfg.SigningKey)
		return err == nil && strings.EqualFold(entry.SigningKeyFingerprint, fp)
	case harnessspec.SignatureModeAuto:
		if entry.VerifiedSignature == string(harnessspec.SignatureModeAttestation) {
			return true
		}
		if entry.VerifiedSignature == string(harnessspec.SignatureModePGP) && strings.TrimSpace(cfg.SigningKey) != "" {
			fp, err := primaryKeyFingerprint(cfg.SigningKey)
			return err == nil && strings.EqualFold(entry.SigningKeyFingerprint, fp)
		}
		return false
	default:
		return false
	}
}

func cloneLockEntry(entry PluginLockEntry) PluginLockEntry {
	cloned := entry
	cloned.Assets = maps.Clone(entry.Assets)
	return cloned
}

func resolveAndVerifyPlugin(
	ctx context.Context,
	cfg harnessspec.HarnessConfig,
	fetcher ReleaseFetcher,
	verifier AttestationVerifier,
	lookupEnv func(string) (string, bool),
	prefixes []string,
) (PluginLockEntry, error) {
	tag := "v" + cfg.Version
	token := ResolveGitHubToken(cfg.SourceHost, lookupEnv)

	checksumsBytes, err := fetcher.FetchReleaseAsset(ctx, cfg.SourceHost, cfg.SourceOwner, cfg.SourceRepo, tag, "checksums.txt", token)
	if err != nil {
		return PluginLockEntry{}, fmt.Errorf("harness %q fetch checksums.txt: %w", cfg.Name, redactTokenErr(err, token))
	}

	assets, err := parseChecksumsWithPrefixes(cfg.Name, checksumsBytes, prefixes)
	if err != nil {
		return PluginLockEntry{}, fmt.Errorf("harness %q: %w", cfg.Name, err)
	}

	verifiedSig := ""
	fingerprint := ""

	switch cfg.Signature {
	case harnessspec.SignatureModeNone:
		verifiedSig = string(harnessspec.SignatureModeNone)
	case harnessspec.SignatureModeAttestation:
		if err := verifier.VerifyAttestation(ctx, cfg.SourceHost, cfg.SourceOwner, cfg.SourceRepo, tag, checksumsBytes, token); err != nil {
			return PluginLockEntry{}, fmt.Errorf("harness %q verify attestation: %w", cfg.Name, redactTokenErr(err, token))
		}
		verifiedSig = string(harnessspec.SignatureModeAttestation)
	case harnessspec.SignatureModePGP:
		sigBytes, err := fetcher.FetchReleaseAsset(ctx, cfg.SourceHost, cfg.SourceOwner, cfg.SourceRepo, tag, "checksums.txt.sig", token)
		if err != nil {
			return PluginLockEntry{}, fmt.Errorf("harness %q fetch checksums.txt.sig: %w", cfg.Name, redactTokenErr(err, token))
		}
		fp, err := verifyPGPSignature(cfg.SigningKey, checksumsBytes, sigBytes)
		if err != nil {
			return PluginLockEntry{}, fmt.Errorf("harness %q verify PGP signature: %w", cfg.Name, err)
		}
		verifiedSig = string(harnessspec.SignatureModePGP)
		fingerprint = fp
	case harnessspec.SignatureModeAuto:
		err := verifier.VerifyAttestation(ctx, cfg.SourceHost, cfg.SourceOwner, cfg.SourceRepo, tag, checksumsBytes, token)
		if err == nil {
			verifiedSig = string(harnessspec.SignatureModeAttestation)
			break
		}
		if errors.Is(err, ErrAttestationNotFound) && strings.TrimSpace(cfg.SigningKey) != "" {
			sigBytes, fetchErr := fetcher.FetchReleaseAsset(ctx, cfg.SourceHost, cfg.SourceOwner, cfg.SourceRepo, tag, "checksums.txt.sig", token)
			if fetchErr != nil {
				return PluginLockEntry{}, fmt.Errorf("harness %q fetch checksums.txt.sig fallback: %w", cfg.Name, redactTokenErr(fetchErr, token))
			}
			fp, pgpErr := verifyPGPSignature(cfg.SigningKey, checksumsBytes, sigBytes)
			if pgpErr != nil {
				return PluginLockEntry{}, fmt.Errorf("harness %q verify PGP fallback signature: %w", cfg.Name, pgpErr)
			}
			verifiedSig = string(harnessspec.SignatureModePGP)
			fingerprint = fp
			break
		}
		return PluginLockEntry{}, fmt.Errorf("harness %q verify attestation: %w", cfg.Name, redactTokenErr(err, token))
	default:
		return PluginLockEntry{}, fmt.Errorf("harness %q has unsupported signature mode %q", cfg.Name, cfg.Signature)
	}

	return PluginLockEntry{
		Name:                  cfg.Name,
		Source:                cfg.Source,
		Version:               cfg.Version,
		VerifiedSignature:     verifiedSig,
		SigningKeyFingerprint: fingerprint,
		Assets:                assets,
	}, nil
}

func checksumAssetPlatform(harnessName, filename string, prefixes []string) (platform string, prefixRank int, ok bool) {
	const suffix = ".zip"
	for rank, prefix := range prefixes {
		assetPrefix := prefix + harnessName + "_"
		if !strings.HasPrefix(filename, assetPrefix) || !strings.HasSuffix(filename, suffix) {
			continue
		}
		platform = strings.TrimSuffix(strings.TrimPrefix(filename, assetPrefix), suffix)
		parts := strings.Split(platform, "_")
		if len(parts) != 2 || !assetTokenPattern.MatchString(parts[0]) || !assetTokenPattern.MatchString(parts[1]) {
			continue
		}
		return parts[0] + "_" + parts[1], rank, true
	}
	return "", 0, false
}

func parseChecksums(harnessName string, data []byte) (map[string]PluginAsset, error) {
	return parseChecksumsWithPrefixes(harnessName, data, DefaultBinaryPrefixes())
}

func parseChecksumsWithPrefixes(harnessName string, data []byte, prefixes []string) (map[string]PluginAsset, error) {
	const suffix = ".zip"

	seenFilenames := make(map[string]struct{})
	assets := make(map[string]PluginAsset)
	assetRanks := make(map[string]int)

	lines := strings.Split(string(data), "\n")
	for lineIdx, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("checksums.txt line %d is malformed", lineIdx+1)
		}
		digest := strings.ToLower(fields[0])
		if !sha256HexPattern.MatchString(digest) {
			return nil, fmt.Errorf("checksums.txt line %d has invalid SHA-256 digest %q", lineIdx+1, fields[0])
		}
		filename := strings.TrimPrefix(fields[1], "*")
		if filename == "" {
			return nil, fmt.Errorf("checksums.txt line %d has empty filename", lineIdx+1)
		}
		if _, dup := seenFilenames[filename]; dup {
			return nil, fmt.Errorf("checksums.txt contains duplicate filename %q", filename)
		}
		seenFilenames[filename] = struct{}{}

		key, rank, ok := checksumAssetPlatform(harnessName, filename, prefixes)
		if !ok {
			continue
		}
		if existingRank, exists := assetRanks[key]; exists && existingRank <= rank {
			continue
		}
		assetRanks[key] = rank
		assets[key] = PluginAsset{
			Filename: filename,
			SHA256:   digest,
		}
	}

	if len(assets) == 0 {
		formats := make([]string, 0, len(prefixes))
		for _, prefix := range prefixes {
			formats = append(formats, fmt.Sprintf("%s%s<os>_<arch>%s", prefix, harnessName, suffix))
		}
		return nil, fmt.Errorf("checksums.txt contains no release archives matching %s", strings.Join(formats, " or "))
	}
	_, hasAMD64 := assets["linux_amd64"]
	_, hasARM64 := assets["linux_arm64"]
	if !hasAMD64 && !hasARM64 {
		return nil, fmt.Errorf("checksums.txt must include at least linux_amd64 or linux_arm64 archive")
	}
	return assets, nil
}

func primaryKeyFingerprint(armoredKey string) (string, error) {
	keyring, err := openpgp.ReadArmoredKeyRing(strings.NewReader(armoredKey))
	if err != nil {
		return "", fmt.Errorf("parse OpenPGP signing_key: %w", err)
	}
	if len(keyring) == 0 || keyring[0].PrimaryKey == nil {
		return "", fmt.Errorf("OpenPGP signing_key contains no primary key")
	}
	return strings.ToUpper(hex.EncodeToString(keyring[0].PrimaryKey.Fingerprint)), nil
}

func verifyPGPSignature(armoredKey string, checksums, signature []byte) (string, error) {
	keyring, err := openpgp.ReadArmoredKeyRing(strings.NewReader(armoredKey))
	if err != nil {
		return "", fmt.Errorf("parse OpenPGP signing_key: %w", err)
	}
	if len(keyring) == 0 {
		return "", fmt.Errorf("OpenPGP signing_key keyring is empty")
	}

	var signer *openpgp.Entity
	if _, armorErr := armor.Decode(bytes.NewReader(signature)); armorErr == nil {
		signer, err = openpgp.CheckArmoredDetachedSignature(keyring, bytes.NewReader(checksums), bytes.NewReader(signature), nil)
	} else {
		signer, err = openpgp.CheckDetachedSignature(keyring, bytes.NewReader(checksums), bytes.NewReader(signature), nil)
	}
	if err != nil {
		return "", fmt.Errorf("detached PGP verification failed: %w", err)
	}
	if signer == nil || signer.PrimaryKey == nil {
		return "", fmt.Errorf("detached PGP verification produced no signer key")
	}
	return strings.ToUpper(hex.EncodeToString(signer.PrimaryKey.Fingerprint)), nil
}

func writeLockFile(path string, lockFile PluginLockFile) error {
	if lockFile.Plugins == nil {
		lockFile.Plugins = []PluginLockEntry{}
	}
	sort.Slice(lockFile.Plugins, func(i, j int) bool {
		return lockFile.Plugins[i].Name < lockFile.Plugins[j].Name
	})

	encoded, err := json.MarshalIndent(lockFile, "", "  ")
	if err != nil {
		return fmt.Errorf("encode plugin lockfile: %w", err)
	}
	encoded = append(encoded, '\n')

	temporary, err := os.CreateTemp(filepath.Dir(path), ".sofa-lock-")
	if err != nil {
		return fmt.Errorf("create plugin lockfile temporary file: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()

	if err = temporary.Chmod(0o600); err == nil {
		_, err = temporary.Write(encoded)
	}
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write plugin lockfile temporary file: %w", err)
	}
	if err = os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("activate plugin lockfile: %w", err)
	}
	return nil
}

type httpReleaseFetcher struct {
	client *http.Client
}

func (f *httpReleaseFetcher) FetchReleaseAsset(
	ctx context.Context,
	host, owner, repo, tag, filename, token string,
) ([]byte, error) {
	urlStr := fmt.Sprintf("%s://%s/%s/%s/releases/download/%s/%s",
		schemeForHost(host), host, owner, repo, tag, filename,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, redactTokenErr(err, token)
	}
	req.Header.Set("Accept", "application/octet-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, redactTokenErr(err, token)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP %d downloading %s", resp.StatusCode, filename)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, redactTokenErr(err, token)
	}
	return body, nil
}

type httpAttestationVerifier struct {
	client *http.Client
}

type attestationResponse struct {
	Attestations []struct {
		Bundle struct {
			DSSEEnvelope struct {
				PayloadType string `json:"payloadType"`
				Payload     string `json:"payload"`
				Signatures  []struct {
					Sig string `json:"sig"`
				} `json:"signatures"`
			} `json:"dsseEnvelope"`
		} `json:"bundle"`
	} `json:"attestations"`
}

func (v *httpAttestationVerifier) VerifyAttestation(
	ctx context.Context,
	host, owner, repo, _ string,
	checksums []byte,
	token string,
) error {
	sum := sha256.Sum256(checksums)
	digestHex := hex.EncodeToString(sum[:])

	resp, err := v.fetchAttestationResponse(ctx, host, owner, repo, digestHex, token)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return ErrAttestationNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected HTTP %d querying attestations", resp.StatusCode)
	}

	var payload attestationResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&payload); err != nil {
		return fmt.Errorf("decode attestation response: %w", err)
	}
	if len(payload.Attestations) == 0 {
		return ErrAttestationNotFound
	}
	if attestationMatchesDigest(payload, digestHex) {
		return nil
	}
	return fmt.Errorf("no attestation bundle matched checksums.txt sha256:%s", digestHex)
}

func (v *httpAttestationVerifier) fetchAttestationResponse(
	ctx context.Context,
	host, owner, repo, digestHex, token string,
) (*http.Response, error) {
	var urlStr string
	switch {
	case host == "github.com":
		urlStr = fmt.Sprintf("https://api.github.com/repos/%s/%s/attestations/sha256:%s", owner, repo, digestHex)
	case isLoopbackHost(host):
		urlStr = fmt.Sprintf("http://%s/repos/%s/%s/attestations/sha256:%s", host, owner, repo, digestHex)
	default:
		urlStr = fmt.Sprintf("https://%s/api/v3/repos/%s/%s/attestations/sha256:%s", host, owner, repo, digestHex)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, redactTokenErr(err, token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, redactTokenErr(err, token)
	}
	return resp, nil
}

func attestationMatchesDigest(payload attestationResponse, digestHex string) bool {
	for _, att := range payload.Attestations {
		env := att.Bundle.DSSEEnvelope
		if env.PayloadType != "application/vnd.in-toto+json" || env.Payload == "" {
			continue
		}
		hasSig := false
		for _, s := range env.Signatures {
			if strings.TrimSpace(s.Sig) != "" {
				hasSig = true
				break
			}
		}
		if !hasSig {
			continue
		}
		rawStatement, err := base64.StdEncoding.DecodeString(env.Payload)
		if err != nil {
			continue
		}
		var statement struct {
			Subject []struct {
				Digest map[string]string `json:"digest"`
			} `json:"subject"`
		}
		if err := json.Unmarshal(rawStatement, &statement); err != nil {
			continue
		}
		for _, subj := range statement.Subject {
			if strings.EqualFold(subj.Digest["sha256"], digestHex) {
				return true
			}
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	hostname := host
	if colon := strings.IndexByte(host, ':'); colon >= 0 {
		hostname = host[:colon]
	}
	return hostname == "localhost" || hostname == "127.0.0.1"
}

func schemeForHost(host string) string {
	if isLoopbackHost(host) {
		return "http"
	}
	return "https"
}

func redactTokenErr(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	if !strings.Contains(err.Error(), token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "<redacted>"))
}

// NewDefaultAttestationVerifier returns the default GitHub OIDC attestation verifier.
func NewDefaultAttestationVerifier() AttestationVerifier {
	return &httpAttestationVerifier{client: &http.Client{Timeout: 30 * time.Second}}
}

// CanReuseCachedEntry reports whether a cached lock entry satisfies cfg without re-fetching.
func CanReuseCachedEntry(cfg harnessspec.HarnessConfig, entry PluginLockEntry) bool {
	return canReuseCachedEntry(cfg, entry)
}

// CanReuseCachedEntryWithOptions reports whether a cached lock entry satisfies cfg using opts prefixes.
func CanReuseCachedEntryWithOptions(cfg harnessspec.HarnessConfig, entry PluginLockEntry, opts LockOptions) bool {
	return canReuseCachedEntryWithPrefixes(cfg, entry, opts.Prefixes())
}

// CloneLockEntry deep-copies a lock entry.
func CloneLockEntry(entry PluginLockEntry) PluginLockEntry {
	return cloneLockEntry(entry)
}

// WriteLockFile atomically persists a lock file.
func WriteLockFile(path string, lockFile PluginLockFile) error {
	return writeLockFile(path, lockFile)
}

// ResolveAndVerifyPlugin resolves and verifies one remote harness release.
func ResolveAndVerifyPlugin(
	ctx context.Context,
	cfg harnessspec.HarnessConfig,
	fetcher ReleaseFetcher,
	verifier AttestationVerifier,
	lookupEnv func(string) (string, bool),
) (PluginLockEntry, error) {
	return resolveAndVerifyPlugin(ctx, cfg, fetcher, verifier, lookupEnv, DefaultBinaryPrefixes())
}

// ResolveAndVerifyPluginWithOptions resolves one remote release using opts' configured prefixes.
func ResolveAndVerifyPluginWithOptions(
	ctx context.Context,
	cfg harnessspec.HarnessConfig,
	fetcher ReleaseFetcher,
	verifier AttestationVerifier,
	lookupEnv func(string) (string, bool),
	opts LockOptions,
) (PluginLockEntry, error) {
	return resolveAndVerifyPlugin(ctx, cfg, fetcher, verifier, lookupEnv, opts.Prefixes())
}

// PrimaryKeyFingerprint returns the fingerprint of an armored OpenPGP primary key.
func PrimaryKeyFingerprint(armoredKey string) (string, error) {
	return primaryKeyFingerprint(armoredKey)
}
