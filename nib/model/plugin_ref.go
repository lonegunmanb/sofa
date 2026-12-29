package model

import "errors"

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

var errPluginRefPending = errors.New("plugin reference validation and lookup are not implemented")

// Validate checks the pinned release and all of its assets.
func (PluginRef) Validate() error { return errPluginRefPending }

// AssetForPlatform looks up the asset for an exact OS and architecture.
func (PluginRef) AssetForPlatform(_, _ string) (PluginAsset, error) {
	return PluginAsset{}, errPluginRefPending
}

// MatchAllowedSource reports whether a source matches an allowed path boundary.
func MatchAllowedSource(_ string, _ []string) bool { return false }
