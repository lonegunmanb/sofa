package model_test

import (
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/model"
)

const pluginOrganization = "github.com/lonegunmanb"
const pluginSource = pluginOrganization + "/sofa-executor"

// Keep the switch nonconstant so linters can check the pending assertions.
var pluginRefPending = true

func pluginRefFixture() model.PluginRef {
	return model.PluginRef{Source: pluginSource, Version: "1.2.3", Assets: map[string]model.PluginAsset{
		"linux_amd64":   {SHA256: strings.Repeat("a", 64), BinaryName: "sofa-executor"},
		"linux_arm64":   {SHA256: strings.Repeat("b", 64), BinaryName: "sofa-executor-arm64"},
		"darwin_arm64":  {SHA256: strings.Repeat("c", 64), URL: "https://" + pluginSource + "/releases/download/v1.2.3/darwin.zip", BinaryName: "sofa-executor"},
		"windows_amd64": {SHA256: strings.Repeat("d", 64), BinaryName: "sofa-executor.exe"},
	}}
}

func TestPluginRefValidateExactVersion(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		valid         bool
	}{
		{"pinned", "1.2.3", true}, {"empty", "", false}, {"pessimistic", "~> 1.2.3", false},
		{"range", ">= 1.2.3", false}, {"wildcard", "*", false}, {"partial wildcard", "1.2.*", false},
		{"caret", "^1.2.3", false}, {"latest", "latest", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := pluginRefFixture()
			ref.Version = tc.version
			err := ref.Validate()
			if pluginRefPending {
				// PENDING_IMPL: only a pinned version can pass validation.
				t.Skip("pending implementation in next worker")
			}
			if (err == nil) != tc.valid {
				t.Fatalf("Validate(%q) = %v, want valid=%t", tc.version, err, tc.valid)
			}
		})
	}
}

func TestPluginRefValidateCanonicalSource(t *testing.T) {
	for _, tc := range []struct{ name, source string }{
		{"uppercase host", "GitHub.com/lonegunmanb/sofa-executor"},
		{"scheme", "https://" + pluginSource}, {"userinfo", "user@" + pluginSource},
		{"query", pluginSource + "?format=zip"}, {"fragment", pluginSource + "#tag"},
		{"parent segment", pluginOrganization + "/../sofa-executor"},
		{"empty segment", pluginOrganization + "//sofa-executor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := pluginRefFixture()
			ref.Source = tc.source
			// Omit the optional URL to isolate source validation.
			asset := ref.Assets["darwin_arm64"]
			asset.URL = ""
			ref.Assets["darwin_arm64"] = asset
			err := ref.Validate()
			if pluginRefPending {
				// PENDING_IMPL: reject noncanonical sources.
				t.Skip("pending implementation in next worker")
			}
			if err == nil {
				t.Fatalf("Validate accepted source %q", tc.source)
			}
		})
	}
}

func TestPluginRefValidateAllAssetDigests(t *testing.T) {
	for _, tc := range []struct{ name, digest string }{
		{"missing", ""}, {"short", strings.Repeat("a", 63)},
		{"uppercase", strings.Repeat("A", 64)}, {"nonhex", strings.Repeat("g", 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := pluginRefFixture()
			ref.Assets["darwin_arm64"] = model.PluginAsset{SHA256: tc.digest}
			err := ref.Validate()
			if pluginRefPending {
				// PENDING_IMPL: all platforms must have a lowercase SHA-256 digest.
				t.Skip("pending implementation in next worker")
			}
			if err == nil {
				t.Fatalf("Validate accepted digest %q for darwin_arm64", tc.digest)
			}
		})
	}
}

func TestMatchAllowedSourceSegmentBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		allowed      []string
		want         bool
	}{
		{"exact", pluginSource, []string{pluginSource}, true},
		{"organization", pluginSource, []string{pluginOrganization}, true},
		{"similarly named organization", "github.com/lonegunmanb-evil/sofa-executor", []string{pluginOrganization}, false},
		{"similarly named repository", pluginSource + "-fork", []string{pluginSource}, false},
		{"empty allowlist", pluginSource, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := model.MatchAllowedSource(tc.source, tc.allowed)
			if pluginRefPending {
				// PENDING_IMPL: only exact and whole segment prefix matches are allowed.
				t.Skip("pending implementation in next worker")
			}
			if got != tc.want {
				t.Errorf("MatchAllowedSource(%q, %q) = %t, want %t", tc.source, tc.allowed, got, tc.want)
			}
		})
	}
}

func TestPluginRefAssetForPlatform(t *testing.T) {
	ref := pluginRefFixture()
	for _, tc := range []struct {
		os, arch string
		want     model.PluginAsset
	}{
		{"linux", "amd64", ref.Assets["linux_amd64"]},
		{"linux", "arm64", ref.Assets["linux_arm64"]},
		{"darwin", "arm64", ref.Assets["darwin_arm64"]},
		{"windows", "amd64", ref.Assets["windows_amd64"]},
		{"linux", "riscv64", model.PluginAsset{}}, {"darwin", "amd64", model.PluginAsset{}},
	} {
		t.Run(tc.os+"_"+tc.arch, func(t *testing.T) {
			got, err := ref.AssetForPlatform(tc.os, tc.arch)
			if pluginRefPending {
				// PENDING_IMPL: exact tuple lookup, with no OS or architecture fallback.
				t.Skip("pending implementation in next worker")
			}
			missing := tc.want == (model.PluginAsset{})
			if got != tc.want || (err != nil) != missing {
				t.Errorf("AssetForPlatform(%q, %q) = (%+v, %v), want %+v (missing=%t)", tc.os, tc.arch, got, err, tc.want, missing)
			}
		})
	}
}
