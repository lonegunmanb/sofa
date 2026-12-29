package model

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// PluginAsset describes the locked binary for one OS and architecture.
type PluginAsset struct {
	SHA256     string `json:"sha256"`
	URL        string `json:"url,omitempty"`
	BinaryName string `json:"binary_name,omitempty"`
}

// PluginRef identifies an exact plugin release and its platform assets.
type PluginRef struct {
	Source  string                 `json:"source"`
	Version string                 `json:"version"`
	Assets  map[string]PluginAsset `json:"assets"`
}

const (
	maxPluginSourceBytes     = 512
	maxPluginVersionBytes    = 128
	maxPluginBinaryNameBytes = 128
	maxPluginPlatformPart    = 32
)

var (
	exactPluginVersionPattern = regexp.MustCompile(`^v?(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(?:\+(?:[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)
	pluginPlatformKeyPattern  = regexp.MustCompile(`^[a-z0-9]+_[a-z0-9]+$`)
	pluginSHA256Pattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Validate checks the pinned release and all of its assets.
func (p PluginRef) Validate() error {
	if _, err := canonicalPluginSource(p.Source, false); err != nil {
		return err
	}
	if err := validatePluginVersion(p.Version); err != nil {
		return err
	}
	if len(p.Assets) == 0 {
		return fmt.Errorf("plugin %q must declare at least one platform asset", p.Source)
	}
	platforms := make([]string, 0, len(p.Assets))
	for platform := range p.Assets {
		platforms = append(platforms, platform)
	}
	sort.Strings(platforms)
	for _, platform := range platforms {
		asset := p.Assets[platform]
		if !pluginPlatformKeyPattern.MatchString(platform) {
			return fmt.Errorf("plugin %q asset platform key %q must be <os>_<arch>", p.Source, platform)
		}
		osPart, archPart, ok := strings.Cut(platform, "_")
		if !ok || !isPluginPlatformPart(osPart) || !isPluginPlatformPart(archPart) {
			return fmt.Errorf("plugin %q asset platform key %q must be <os>_<arch> with each part at most %d bytes", p.Source, platform, maxPluginPlatformPart)
		}
		if err := validatePluginAsset(platform, asset); err != nil {
			return fmt.Errorf("plugin %q asset %q: %w", p.Source, platform, err)
		}
	}
	return nil
}

// AssetForPlatform looks up the asset for an exact OS and architecture.
func (p PluginRef) AssetForPlatform(goos, goarch string) (PluginAsset, error) {
	if !isPluginPlatformPart(goos) || !isPluginPlatformPart(goarch) {
		return PluginAsset{}, fmt.Errorf("invalid plugin platform %q_%q", goos, goarch)
	}
	platform := goos + "_" + goarch
	asset, ok := p.Assets[platform]
	if !ok {
		return PluginAsset{}, fmt.Errorf("plugin %q %s has no asset for platform %q", p.Source, p.Version, platform)
	}
	if err := validatePluginAsset(platform, asset); err != nil {
		return PluginAsset{}, fmt.Errorf("plugin %q asset %q: %w", p.Source, platform, err)
	}
	return asset, nil
}

// NormalizePluginSource validates a plugin source and canonicalizes its host to lowercase.
func NormalizePluginSource(raw string) (string, error) {
	return canonicalPluginSource(raw, true)
}

// MatchAllowedSource reports whether a source matches an allowed path boundary.
func MatchAllowedSource(source string, allowed []string) bool {
	if source == "" {
		return false
	}
	for _, candidate := range allowed {
		if candidate == "" {
			continue
		}
		if source == candidate || strings.HasPrefix(source, candidate+"/") {
			return true
		}
	}
	return false
}

func canonicalPluginSource(raw string, lowerHost bool) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("plugin source is required")
	}
	if strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("plugin source must not contain surrounding whitespace")
	}
	if len(raw) > maxPluginSourceBytes {
		return "", fmt.Errorf("plugin source exceeds %d bytes", maxPluginSourceBytes)
	}
	if strings.ContainsAny(raw, "\\?#@:") {
		return "", fmt.Errorf("plugin source %q must not contain scheme, userinfo, port, query, fragment, or backslash", raw)
	}
	if strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") {
		return "", fmt.Errorf("plugin source %q must not start or end with a slash", raw)
	}
	segments := strings.Split(raw, "/")
	if len(segments) < 2 {
		return "", fmt.Errorf("plugin source %q must include a host and repository path", raw)
	}
	host := segments[0]
	if lowerHost {
		host = strings.ToLower(host)
	}
	if host == "" || host != strings.ToLower(host) {
		return "", fmt.Errorf("plugin source %q host must be lowercase", raw)
	}
	if err := validatePluginHost(host); err != nil {
		return "", fmt.Errorf("plugin source %q: %w", raw, err)
	}
	segments[0] = host
	for _, segment := range segments[1:] {
		if err := validatePluginPathSegment(segment); err != nil {
			return "", fmt.Errorf("plugin source %q: %w", raw, err)
		}
	}
	return strings.Join(segments, "/"), nil
}

func validatePluginHost(host string) error {
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return fmt.Errorf("host label %q is invalid", label)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("host label %q must not start or end with a hyphen", label)
		}
		for index := 0; index < len(label); index++ {
			if !isPluginHostByte(label[index]) {
				return fmt.Errorf("host label %q contains an unsupported character", label)
			}
		}
	}
	return nil
}

func isPluginHostByte(value byte) bool {
	return (value >= 'a' && value <= 'z') || (value >= '0' && value <= '9') || value == '-'
}

func validatePluginPathSegment(segment string) error {
	if segment == "" || segment == "." || segment == ".." {
		return fmt.Errorf("path segment %q is not allowed", segment)
	}
	if len(segment) > 128 {
		return fmt.Errorf("path segment %q exceeds 128 bytes", segment)
	}
	for index := 0; index < len(segment); index++ {
		if !isPluginPathByte(segment[index]) {
			return fmt.Errorf("path segment %q contains an unsupported character", segment)
		}
	}
	return nil
}

func isPluginPathByte(value byte) bool {
	return (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z') ||
		(value >= '0' && value <= '9') || value == '.' || value == '_' || value == '-'
}

func validatePluginVersion(version string) error {
	if version == "" {
		return fmt.Errorf("plugin version is required")
	}
	if len(version) > maxPluginVersionBytes {
		return fmt.Errorf("plugin version exceeds %d bytes", maxPluginVersionBytes)
	}
	if !exactPluginVersionPattern.MatchString(version) {
		return fmt.Errorf("plugin version %q must be an exact semantic version", version)
	}
	return nil
}

func validatePluginAsset(platform string, asset PluginAsset) error {
	if !pluginSHA256Pattern.MatchString(asset.SHA256) {
		return fmt.Errorf("sha256 must be 64 lowercase hexadecimal characters")
	}
	if asset.BinaryName != "" {
		if err := validatePluginBinaryName(asset.BinaryName); err != nil {
			return err
		}
	}
	return nil
}

func validatePluginBinaryName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("binary_name must be a non-empty file name")
	}
	if len(name) > maxPluginBinaryNameBytes {
		return fmt.Errorf("binary_name exceeds %d bytes", maxPluginBinaryNameBytes)
	}
	for index := 0; index < len(name); index++ {
		if !isPluginPathByte(name[index]) {
			return fmt.Errorf("binary_name %q contains an unsupported character", name)
		}
	}
	return nil
}

func isPluginPlatformPart(part string) bool {
	if part == "" || len(part) > maxPluginPlatformPart {
		return false
	}
	for index := 0; index < len(part); index++ {
		if !isPluginLowerAlphaNumeric(part[index]) {
			return false
		}
	}
	return true
}

func isPluginLowerAlphaNumeric(value byte) bool {
	return (value >= 'a' && value <= 'z') || (value >= '0' && value <= '9')
}
