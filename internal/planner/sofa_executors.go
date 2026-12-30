package planner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/golden"
	coreplan "github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/model"
)

// ExecutorRequirement is the exported view of a sofa.required_executors entry.
type ExecutorRequirement = coreplan.ExecutorRequirement

type executorRequirement = ExecutorRequirement

// ParseRequiredExecutors extracts the top-level sofa { required_executors { ... } }
// declarations from parsed sofa HCL blocks.
func ParseRequiredExecutors(blocks []*golden.HclBlock) (map[string]ExecutorRequirement, error) {
	return parseRequiredExecutors(blocks)
}

func parseRequiredExecutors(blocks []*golden.HclBlock) (map[string]ExecutorRequirement, error) {
	hclBlocks := make([]*hclsyntax.Block, 0, len(blocks))
	for _, block := range blocks {
		if block == nil {
			continue
		}
		hclBlocks = append(hclBlocks, &hclsyntax.Block{
			Type:   block.Type,
			Labels: block.Labels,
			Body:   block.Body,
		})
	}
	return coreplan.ParseSofaExecutorBlocks(hclBlocks)
}

// ExecutorLockFileName is the independent lockfile that pins declared required executors.
const ExecutorLockFileName = "executors.lock.json"

// ExecutorLockFile is the on-disk schema of executors.lock.json.
type ExecutorLockFile = coreplan.ExecutorLock

// ValidateExecutorLockFile checks the schema, the four-platform asset contract, and every pinned
// executor reference.
func ValidateExecutorLockFile(lock ExecutorLockFile) error {
	return coreplan.ValidateExecutorLock(lock)
}

// ValidateExecutorPluginRef enforces the immutable PluginRef invariants plus the Slice 304
// multi-platform executor asset contract.
func ValidateExecutorPluginRef(ref model.PluginRef) error {
	return coreplan.ValidateExecutorPluginRef(ref)
}

// ClonePluginRef returns a deep copy of ref so callers never share its mutable Assets map.
func ClonePluginRef(ref model.PluginRef) model.PluginRef {
	cloned := ref
	if ref.Assets != nil {
		cloned.Assets = make(map[string]model.PluginAsset, len(ref.Assets))
		for platform, asset := range ref.Assets {
			cloned.Assets[platform] = asset
		}
	}
	return cloned
}

func validateRequiredExecutorsLock(requirements map[string]ExecutorRequirement, configDir string) error {
	if len(requirements) == 0 {
		return nil
	}
	lockPath, err := findExecutorLockFile(configDir)
	if err != nil {
		return err
	}
	//nolint:gosec // G304: lock path is derived from the validated project configuration directory
	raw, err := os.ReadFile(lockPath)
	if err != nil {
		return fmt.Errorf("read %s: %w; run sofa init", ExecutorLockFileName, err)
	}
	lock, err := coreplan.DecodeExecutorLock(raw)
	if err != nil {
		return fmt.Errorf("%w; run sofa init", err)
	}
	if err := coreplan.ValidateExecutorLockAgainstRequirements(lock, requirements); err != nil {
		return fmt.Errorf("%w; run sofa init", err)
	}
	return nil
}

func findExecutorLockFile(configDir string) (string, error) {
	candidates := []string{filepath.Join(filepath.Dir(configDir), ExecutorLockFileName)}
	if filepath.Base(configDir) != "config" {
		candidates = append(candidates, filepath.Join(configDir, ExecutorLockFileName))
	}
	for _, candidate := range candidates {
		_, err := os.Stat(candidate)
		switch {
		case err == nil:
			return candidate, nil
		case errors.Is(err, os.ErrNotExist):
			continue
		default:
			return "", fmt.Errorf("inspect %s: %w", ExecutorLockFileName, err)
		}
	}
	return "", fmt.Errorf("required executors are not locked: missing %s; run sofa init", ExecutorLockFileName)
}

func excludeSofaBlocks(blocks []*golden.HclBlock) []*golden.HclBlock {
	filtered := make([]*golden.HclBlock, 0, len(blocks))
	for _, block := range blocks {
		if block != nil && block.Type == "sofa" {
			continue
		}
		filtered = append(filtered, block)
	}
	return filtered
}
