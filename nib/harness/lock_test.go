package harness

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	harnessspec "github.com/lonegunmanb/sofa/nib/harness/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type prefixTestFetcher struct {
	checksums []byte
}

func (f prefixTestFetcher) FetchReleaseAsset(_ context.Context, _, _, _, _, filename, _ string) ([]byte, error) {
	if filename == "checksums.txt" {
		return f.checksums, nil
	}
	return nil, fmt.Errorf("unexpected asset %q", filename)
}

func lockFileWithAsset(assetFilename, digest string) PluginLockFile {
	return PluginLockFile{
		FormatVersion: LockFormatVersion,
		Plugins: []PluginLockEntry{{
			Name:              "copilot",
			Source:            "github.com/org/sofa-harness-copilot",
			Version:           "1.2.3",
			VerifiedSignature: "none",
			Assets: map[string]PluginAsset{
				"linux_amd64": {Filename: assetFilename, SHA256: digest},
			},
		}},
	}
}

func TestValidateLockFileAcceptsNibAndLegacyFilenames(t *testing.T) {
	t.Parallel()
	digest := strings.Repeat("a", 64)

	for _, filename := range []string{
		"nib-harness-copilot_linux_amd64.zip",
		"sofa-harness-copilot_linux_amd64.zip",
	} {
		t.Run(filename, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, ValidateLockFile(lockFileWithAsset(filename, digest)))
		})
	}
}

func TestValidateLockFileRejectsUnknownPrefixAndShowsBothFormats(t *testing.T) {
	t.Parallel()
	digest := strings.Repeat("a", 64)
	err := ValidateLockFile(lockFileWithAsset("other-harness-copilot_linux_amd64.zip", digest))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sofa-harness-copilot_linux_amd64.zip")
	assert.Contains(t, err.Error(), "nib-harness-copilot_linux_amd64.zip")

	err = ValidateLockFile(lockFileWithAsset("nib-harness-copilot_linux_amd64.zip", "short"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid lowercase SHA-256 digest")
}

func TestParseChecksumsDualPrefixPreference(t *testing.T) {
	t.Parallel()
	digestNib := strings.Repeat("a", 64)
	digestLegacy := strings.Repeat("b", 64)

	t.Run("nib preferred over legacy duplicate platform", func(t *testing.T) {
		t.Parallel()
		data := fmt.Sprintf("%s  sofa-harness-demo_linux_amd64.zip\n%s  nib-harness-demo_linux_amd64.zip\n",
			digestLegacy, digestNib)
		assets, err := parseChecksums("demo", []byte(data))
		require.NoError(t, err)
		assert.Equal(t, PluginAsset{Filename: "nib-harness-demo_linux_amd64.zip", SHA256: digestNib}, assets["linux_amd64"])
	})

	t.Run("legacy accepted when nib absent", func(t *testing.T) {
		t.Parallel()
		data := fmt.Sprintf("%s  sofa-harness-demo_linux_arm64.zip\n", digestLegacy)
		assets, err := parseChecksums("demo", []byte(data))
		require.NoError(t, err)
		assert.Equal(t, PluginAsset{Filename: "sofa-harness-demo_linux_arm64.zip", SHA256: digestLegacy}, assets["linux_arm64"])
	})

	t.Run("no matching prefix reports both formats", func(t *testing.T) {
		t.Parallel()
		data := fmt.Sprintf("%s  other-harness-demo_linux_amd64.zip\n", digestNib)
		_, err := parseChecksums("demo", []byte(data))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sofa-harness-demo<os>_<arch>.zip")
		assert.Contains(t, err.Error(), "nib-harness-demo<os>_<arch>.zip")
	})

	t.Run("duplicate filename rejected", func(t *testing.T) {
		t.Parallel()
		line := fmt.Sprintf("%s  nib-harness-demo_linux_amd64.zip\n", digestNib)
		_, err := parseChecksums("demo", []byte(line+line))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate filename")
	})
}

func TestResolveBinaryPrefixesOrderAndDedup(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{BinaryPrefixNib, BinaryPrefixLegacy}, ResolveBinaryPrefixes("", nil))
	assert.Equal(t, []string{"custom-harness-", BinaryPrefixNib, BinaryPrefixLegacy}, ResolveBinaryPrefixes("custom-harness-", nil))
	assert.Equal(
		t,
		[]string{"first-", "second-", BinaryPrefixNib, BinaryPrefixLegacy},
		ResolveBinaryPrefixes(" first- ", []string{"second-", "first-", "nib-harness-", " "}),
	)
}

func TestConfiguredBinaryPrefixLockCreationAndValidation(t *testing.T) {
	t.Parallel()
	const customPrefix = "custom-harness-"
	digestCustom := strings.Repeat("c", 64)
	digestNib := strings.Repeat("d", 64)
	checksums := fmt.Sprintf(
		"%s  %sdemo_linux_amd64.zip\n%s  nib-harness-demo_linux_amd64.zip\n",
		digestCustom, customPrefix, digestNib,
	)
	cfg := harnessspec.HarnessConfig{
		Name:      "demo",
		Source:    "github.com/org/custom-plugin",
		Version:   "1.2.3",
		Signature: harnessspec.SignatureModeNone,
	}
	noEnv := func(string) (string, bool) { return "", false }

	for _, opts := range []LockOptions{
		{BinaryPrefix: customPrefix, LookupEnv: noEnv},
		{BinaryPrefixes: []string{customPrefix}, LookupEnv: noEnv},
	} {
		entry, err := ResolveAndVerifyPluginWithOptions(
			t.Context(), cfg, prefixTestFetcher{checksums: []byte(checksums)}, nil, noEnv, opts,
		)
		require.NoError(t, err)
		assert.Equal(t, PluginAsset{Filename: customPrefix + "demo_linux_amd64.zip", SHA256: digestCustom}, entry.Assets["linux_amd64"])

		lockFile := PluginLockFile{FormatVersion: LockFormatVersion, Plugins: []PluginLockEntry{entry}}
		require.Error(t, ValidateLockFile(lockFile), "default validation must reject an unconfigured custom prefix")
		require.NoError(t, ValidateLockFileWithOptions(lockFile, opts))
		require.NoError(t, CanSatisfyHarnessLockWithOptions(cfg, lockFile, opts))
		assert.True(t, CanReuseCachedEntryWithOptions(cfg, entry, opts))

		stateDir := t.TempDir()
		require.NoError(t, WriteLockFile(filepath.Join(stateDir, LockFileName), lockFile))
		readBack, err := ReadLockFileWithOptions(stateDir, opts)
		require.NoError(t, err)
		assert.Equal(t, lockFile, readBack)
	}

	customOnly := fmt.Sprintf("%s  %sdemo_linux_amd64.zip\n", digestCustom, customPrefix)
	_, err := ResolveAndVerifyPlugin(
		t.Context(), cfg, prefixTestFetcher{checksums: []byte(customOnly)}, nil, noEnv,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "contains no release archives matching")
}
