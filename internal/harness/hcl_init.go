// Package harness owns the HCL-driven harness plugin lock initialization that
// cannot live in the standalone nib substrate. The pure lock data model,
// validation and OpenPGP verification remain in nib/harness.
package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/lonegunmanb/golden"
	"github.com/lonegunmanb/sofa/internal/config"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/module"
	nibharness "github.com/lonegunmanb/sofa/nib/harness"
	"github.com/zclconf/go-cty/cty"
)

func LockPlugins(ctx context.Context, stateDir string, opts nibharness.LockOptions) (nibharness.PluginLockFile, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	absState, err := filepath.Abs(stateDir)
	if err != nil {
		return nibharness.PluginLockFile{}, fmt.Errorf("resolve state directory: %w", err)
	}
	absState = filepath.Clean(absState)

	configs, err := collectHarnessConfigs(ctx, absState)
	if err != nil {
		return nibharness.PluginLockFile{}, err
	}

	var existingCache map[string]nibharness.PluginLockEntry
	if !opts.Upgrade {
		cached, cacheErr := nibharness.ReadLockFileWithOptions(absState, opts)
		if cacheErr == nil {
			existingCache = make(map[string]nibharness.PluginLockEntry, len(cached.Plugins))
			for _, entry := range cached.Plugins {
				existingCache[entry.Name] = entry
			}
		} else if !errors.Is(cacheErr, os.ErrNotExist) {
			return nibharness.PluginLockFile{}, cacheErr
		}
	}

	fetcher := opts.ReleaseFetcher
	if fetcher == nil {
		fetcher = nibharness.NewDefaultReleaseFetcher()
	}
	verifier := opts.AttestationVerifier
	if verifier == nil {
		verifier = nibharness.NewDefaultAttestationVerifier()
	}

	lockFile := nibharness.PluginLockFile{
		FormatVersion: nibharness.LockFormatVersion,
		Plugins:       []nibharness.PluginLockEntry{},
	}

	names := make([]string, 0, len(configs))
	for name, cfg := range configs {
		if cfg.Source == "" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		cfg := configs[name]
		if !opts.Upgrade {
			if cached, ok := existingCache[name]; ok && nibharness.CanReuseCachedEntryWithOptions(cfg.Pure(), cached, opts) {
				lockFile.Plugins = append(lockFile.Plugins, nibharness.CloneLockEntry(cached))
				continue
			}
		}
		entry, err := nibharness.ResolveAndVerifyPluginWithOptions(ctx, cfg.Pure(), fetcher, verifier, opts.LookupEnv, opts)
		if err != nil {
			return nibharness.PluginLockFile{}, err
		}
		lockFile.Plugins = append(lockFile.Plugins, entry)
	}

	if err := nibharness.WriteLockFile(filepath.Join(absState, nibharness.LockFileName), lockFile); err != nil {
		return nibharness.PluginLockFile{}, err
	}
	return lockFile, nil
}

func collectHarnessConfigs(ctx context.Context, stateDir string) (map[string]harnessspec.HarnessConfig, error) {
	configDir := filepath.Join(stateDir, "config")
	modulesDir := filepath.Join(stateDir, "modules")
	merged := make(map[string]harnessspec.HarnessConfig)
	visited := make(map[string]struct{})
	if err := walkActiveModuleConfigs(ctx, configDir, modulesDir, "", visited, merged); err != nil {
		return nil, err
	}
	return merged, nil
}

func walkActiveModuleConfigs(
	ctx context.Context,
	scanDir string,
	modulesDir string,
	addressPrefix string,
	visited map[string]struct{},
	merged map[string]harnessspec.HarnessConfig,
) error {
	cleanDir := filepath.Clean(scanDir)
	if _, seen := visited[cleanDir]; seen {
		return nil
	}
	visited[cleanDir] = struct{}{}

	loaded, diags, err := config.LoadDirectoryContext(ctx, scanDir)
	if err != nil {
		return fmt.Errorf("load configuration %q for harness locking: %w", scanDir, err)
	}
	if diags.HasErrors() {
		return diags
	}

	childLabels := make([]string, 0)
	for _, block := range loaded.Blocks {
		switch block.Type {
		case "harness":
			cfg, err := parseStaticHarnessConfig(block)
			if err != nil {
				return err
			}
			if existing, exists := merged[cfg.Name]; exists {
				combined, err := mergeHarnessConfigs(existing, cfg)
				if err != nil {
					return err
				}
				merged[cfg.Name] = combined
			} else {
				merged[cfg.Name] = cfg
			}
		case "module":
			label, ok := module.SingleLabel(block.Labels)
			if !ok {
				return fmt.Errorf("module block in %q must have exactly 1 label", scanDir)
			}
			childLabels = append(childLabels, label)
		}
	}

	sort.Strings(childLabels)
	for _, label := range childLabels {
		address := "module." + label
		if addressPrefix != "" {
			address = addressPrefix + "." + address
		}
		childDir, err := module.Directory(modulesDir, address)
		if err != nil {
			return err
		}
		if err := walkActiveModuleConfigs(ctx, childDir, modulesDir, address, visited, merged); err != nil {
			return err
		}
	}
	return nil
}

func parseStaticHarnessConfig(block *golden.HclBlock) (harnessspec.HarnessConfig, error) {
	name, ok := module.SingleLabel(block.Labels)
	if !ok {
		return harnessspec.HarnessConfig{}, fmt.Errorf("harness block must have exactly 1 label")
	}

	attrs := block.Attributes()
	values := make(map[string]string, 4)
	for _, attrName := range []string{"source", "version", "signature", "signing_key"} {
		attr, exists := attrs[attrName]
		if !exists {
			continue
		}
		if len(attr.Expr.Variables()) != 0 {
			return harnessspec.HarnessConfig{}, fmt.Errorf(
				"harness %q %s must be a static literal without variable references during init",
				name, attrName,
			)
		}
		val, diags := attr.Expr.Value(&hcl.EvalContext{})
		if diags.HasErrors() {
			return harnessspec.HarnessConfig{}, diags
		}
		unmarked, _ := val.UnmarkDeep()
		if unmarked.IsNull() {
			continue
		}
		if !unmarked.IsWhollyKnown() || !unmarked.Type().Equals(cty.String) {
			return harnessspec.HarnessConfig{}, fmt.Errorf("harness %q %s must be a known string or null", name, attrName)
		}
		s := unmarked.AsString()
		if s == "" || (attrName == "signing_key" && strings.TrimSpace(s) == "") {
			return harnessspec.HarnessConfig{}, fmt.Errorf("harness %q %s must not be empty", name, attrName)
		}
		values[attrName] = s
	}

	cfg := harnessspec.HarnessConfig{
		Name:       name,
		Source:     values["source"],
		Version:    values["version"],
		Signature:  harnessspec.SignatureMode(values["signature"]),
		SigningKey: values["signing_key"],
	}
	if err := cfg.Validate(); err != nil {
		return harnessspec.HarnessConfig{}, fmt.Errorf("harness %q: %w", name, err)
	}
	if strings.TrimSpace(cfg.SigningKey) != "" {
		if _, err := nibharness.PrimaryKeyFingerprint(cfg.SigningKey); err != nil {
			return harnessspec.HarnessConfig{}, fmt.Errorf("harness %q signing_key: %w", name, err)
		}
	}
	return cfg, nil
}

func mergeHarnessConfigs(existing, candidate harnessspec.HarnessConfig) (harnessspec.HarnessConfig, error) {
	if (existing.Source == "") != (candidate.Source == "") {
		return harnessspec.HarnessConfig{}, fmt.Errorf(
			"harness %q has conflicting local and remote declarations",
			existing.Name,
		)
	}
	if existing.Source == "" {
		return existing, nil
	}
	if existing.Source != candidate.Source || existing.Version != candidate.Version {
		return harnessspec.HarnessConfig{}, fmt.Errorf(
			"harness %q has conflicting source/version declarations (%s@%s vs %s@%s)",
			existing.Name, existing.Source, existing.Version, candidate.Source, candidate.Version,
		)
	}

	keyA := strings.TrimSpace(existing.SigningKey)
	keyB := strings.TrimSpace(candidate.SigningKey)
	mergedKey := keyA
	if keyA != "" && keyB != "" && !signingKeysMatch(keyA, keyB) {
		return harnessspec.HarnessConfig{}, fmt.Errorf("harness %q has conflicting signing_key declarations", existing.Name)
	}
	if mergedKey == "" {
		mergedKey = keyB
	}

	sig, err := mergeSignatureModes(existing.Name, existing.Signature, candidate.Signature)
	if err != nil {
		return harnessspec.HarnessConfig{}, err
	}
	result := existing.Clone()
	result.Signature = sig
	if sig == harnessspec.SignatureModeAttestation || sig == harnessspec.SignatureModeNone {
		result.SigningKey = ""
	} else {
		result.SigningKey = mergedKey
	}
	if err := result.Validate(); err != nil {
		return harnessspec.HarnessConfig{}, fmt.Errorf("harness %q: %w", existing.Name, err)
	}
	return result, nil
}

func signingKeysMatch(a, b string) bool {
	if a == b {
		return true
	}
	fpA, errA := nibharness.PrimaryKeyFingerprint(a)
	fpB, errB := nibharness.PrimaryKeyFingerprint(b)
	return errA == nil && errB == nil && fpA == fpB
}

func mergeSignatureModes(name string, a, b harnessspec.SignatureMode) (harnessspec.SignatureMode, error) {
	if a == b {
		return a, nil
	}
	if (a == harnessspec.SignatureModeAttestation && b == harnessspec.SignatureModePGP) ||
		(a == harnessspec.SignatureModePGP && b == harnessspec.SignatureModeAttestation) {
		return "", fmt.Errorf("harness %q has incompatible signature policies %q and %q", name, a, b)
	}
	rank := func(m harnessspec.SignatureMode) int {
		switch m {
		case harnessspec.SignatureModeAttestation, harnessspec.SignatureModePGP:
			return 3
		case harnessspec.SignatureModeAuto:
			return 2
		case harnessspec.SignatureModeNone:
			return 1
		default:
			return 0
		}
	}
	if rank(a) >= rank(b) {
		return a, nil
	}
	return b, nil
}
