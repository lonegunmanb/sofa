package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/internal/module"
	"github.com/zclconf/go-cty/cty"
)

// NormalizeSkillDirectories validates and normalizes all known skill_directories
// entries on worker, dynamic_worker, serialized_worker, qc, and arbitrator expert configs
// across planned (and child modules), without mutating the input Plan.
func NormalizeSkillDirectories(planned *Plan, source ArchiveSource) (*Plan, error) {
	if planned == nil {
		return nil, fmt.Errorf("plan is nil")
	}
	_, bundleDirs, err := collectBundleEntries(planned, source)
	if err != nil {
		return nil, err
	}
	normalized, _, err := normalizeAndCollectSkillDirectories(planned, source, bundleDirs)
	if err != nil {
		return nil, err
	}
	return normalized, nil
}

type skillNormalizer struct {
	rootSourceDir string
	moduleSources map[string]string // moduleBundlePath -> abs source dir
	bundleDirs    map[string]bool
	extCollected  map[string]string // hash -> cleaned abs path
	extEntries    []archiveEntry
}

func normalizeAndCollectSkillDirectories(
	planned *Plan,
	source ArchiveSource,
	bundleDirs map[string]bool,
) (*Plan, []archiveEntry, error) {
	rootSourceDir, err := resolveRootSourceDir(planned, source)
	if err != nil {
		return nil, nil, err
	}
	n := &skillNormalizer{
		rootSourceDir: rootSourceDir,
		moduleSources: make(map[string]string),
		bundleDirs:    bundleDirs,
		extCollected:  make(map[string]string),
	}
	n.collectModuleSourceDirs(planned, "config", rootSourceDir, source)

	normalized, err := n.normalizePlan(planned, "config", rootSourceDir, source)
	if err != nil {
		return nil, nil, err
	}
	return normalized, n.extEntries, nil
}

func resolveRootSourceDir(planned *Plan, source ArchiveSource) (string, error) {
	raw := strings.TrimSpace(source.RootSourceDir)
	if raw == "" {
		raw = strings.TrimSpace(source.ConfigDir)
	}
	if raw == "" && planned != nil {
		raw = strings.TrimSpace(planned.directory)
	}
	if raw == "" {
		return "", fmt.Errorf("config directory is required")
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve root source directory %q: %w", raw, err)
	}
	return filepath.Clean(abs), nil
}

func (n *skillNormalizer) collectModuleSourceDirs(p *Plan, defaultBundleBase, parentSourceDir string, source ArchiveSource) {
	if p == nil {
		return
	}
	for _, node := range p.nodes {
		if node.Kind != "module" || node.Module == nil || node.Module.Plan == nil {
			continue
		}
		childBase := node.Module.BundlePath
		if childBase == "" {
			childBase = node.Module.Plan.BundlePath()
		}
		childSourceDir := resolveChildModuleSourceDir(node.Module, childBase, parentSourceDir, source)
		if childBase != "" && childSourceDir != "" {
			n.moduleSources[path.Clean(filepath.ToSlash(childBase))] = childSourceDir
		}
		n.collectModuleSourceDirs(node.Module.Plan, childBase, childSourceDir, source)
	}
}

func resolveChildModuleSourceDir(mod *ModuleSpec, childBundlePath, parentSourceDir string, source ArchiveSource) string {
	if mod == nil {
		return ""
	}
	if strings.TrimSpace(source.RootSourceDir) != "" {
		if dir := resolveLocalModuleDir(mod.Source, parentSourceDir); dir != "" {
			return dir
		}
		if dir := resolveModulesDirPath(childBundlePath, source.ModulesDir); dir != "" {
			return dir
		}
	}
	if mod.Plan != nil && strings.TrimSpace(mod.Plan.Directory()) != "" {
		if abs, err := filepath.Abs(mod.Plan.Directory()); err == nil {
			return filepath.Clean(abs)
		}
	}
	if dir := resolveModulesDirPath(childBundlePath, source.ModulesDir); dir != "" {
		return dir
	}
	if parentSourceDir != "" {
		return resolveLocalModuleDir(mod.Source, parentSourceDir)
	}
	return ""
}

func resolveLocalModuleDir(source, parentSourceDir string) string {
	if !module.IsLocalSource(source) {
		return ""
	}
	cand := filepath.FromSlash(source)
	if !filepath.IsAbs(cand) && parentSourceDir != "" {
		cand = filepath.Join(parentSourceDir, cand)
	}
	abs, err := filepath.Abs(cand)
	if err != nil {
		return ""
	}
	return filepath.Clean(abs)
}

func resolveModulesDirPath(childBundlePath, modulesDir string) string {
	if !strings.HasPrefix(childBundlePath, "modules/") || strings.TrimSpace(modulesDir) == "" {
		return ""
	}
	rel := strings.TrimPrefix(childBundlePath, "modules/")
	abs, err := filepath.Abs(filepath.Join(modulesDir, filepath.FromSlash(rel)))
	if err != nil {
		return ""
	}
	return filepath.Clean(abs)
}

func (n *skillNormalizer) normalizePlan(p *Plan, defaultBundleBase, moduleSourceDir string, source ArchiveSource) (*Plan, error) {
	if p == nil {
		return nil, nil
	}
	base := p.bundlePath
	if base == "" {
		base = defaultBundleBase
	}
	nodes := p.Nodes()
	for i := range nodes {
		if err := n.normalizePlanNode(&nodes[i], base, moduleSourceDir, source); err != nil {
			return nil, err
		}
	}
	return &Plan{
		directory:           p.directory,
		bundlePath:          p.bundlePath,
		nodes:               nodes,
		outputs:             cloneOutputs(p.outputs),
		context:             cloneContext(p.context),
		localExpressions:    maps.Clone(p.localExpressions),
		deferredValidations: cloneDeferredValidations(p.deferredValidations),
		tools:               cloneTools(p.tools),
		pluginLock:          clonePluginLock(p.pluginLock),
	}, nil
}

func (n *skillNormalizer) normalizePlanNode(
	node *NodeSpec,
	base, moduleSourceDir string,
	source ArchiveSource,
) error {
	var updated cty.Value
	var changed bool
	var err error
	switch node.Kind {
	case "worker":
		updated, changed, err = n.normalizeWorkerConfig(node.Address, node.CanonicalAddress, node.Config, base, moduleSourceDir)
	case "dynamic_worker", "serialized_worker":
		updated, changed, err = n.normalizeDynamicWorkerConfig(node.Address, node.CanonicalAddress, node.Config, base, moduleSourceDir)
	case "arbitrator":
		updated, changed, err = n.normalizeArbitratorConfig(node.Address, node.CanonicalAddress, node.Config, base, moduleSourceDir)
	case "module":
		return n.normalizeChildModulePlan(node, moduleSourceDir, source)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	if changed {
		node.Config = updated
	}
	return nil
}

func (n *skillNormalizer) normalizeChildModulePlan(
	node *NodeSpec,
	moduleSourceDir string,
	source ArchiveSource,
) error {
	if node.Module == nil || node.Module.Plan == nil {
		return nil
	}
	childBase := node.Module.BundlePath
	if childBase == "" {
		childBase = node.Module.Plan.BundlePath()
	}
	childSourceDir := resolveChildModuleSourceDir(node.Module, childBase, moduleSourceDir, source)
	childPlan, err := n.normalizePlan(node.Module.Plan, childBase, childSourceDir, source)
	if err != nil {
		return err
	}
	node.Module.Plan = childPlan
	return nil
}

// normalizeDynamicWorkerConfig normalizes skill_directories inside every decoded workers
// element (and each element's qc), preserving list order and value marks.
func (n *skillNormalizer) normalizeDynamicWorkerConfig(
	addr, canonicalAddr string,
	cfg cty.Value,
	moduleBundlePath, moduleSourceDir string,
) (cty.Value, bool, error) {
	if cfg == cty.NilVal || !cfg.IsKnown() || cfg.IsNull() {
		return cfg, false, nil
	}
	unmarked, cfgMarks := cfg.Unmark()
	if !unmarked.Type().IsObjectType() || !unmarked.Type().HasAttribute("workers") {
		return cfg, false, nil
	}
	workersVal := unmarked.GetAttr("workers")
	if workersVal == cty.NilVal || !workersVal.IsKnown() || workersVal.IsNull() {
		return cfg, false, nil
	}
	unmarkedWorkers, workersMarks := workersVal.Unmark()
	if !unmarkedWorkers.CanIterateElements() || unmarkedWorkers.LengthInt() == 0 {
		return cfg, false, nil
	}
	elements := make([]cty.Value, 0, unmarkedWorkers.LengthInt())
	changed := false
	for it := unmarkedWorkers.ElementIterator(); it.Next(); {
		_, element := it.Element()
		updated, elementChanged, err := n.normalizeWorkerConfig(addr, canonicalAddr, element, moduleBundlePath, moduleSourceDir)
		if err != nil {
			return cty.NilVal, false, err
		}
		if elementChanged {
			changed = true
		}
		elements = append(elements, updated)
	}
	if !changed {
		return cfg, false, nil
	}
	var rebuilt cty.Value
	if unmarkedWorkers.Type().IsTupleType() {
		rebuilt = cty.TupleVal(elements)
	} else {
		rebuilt = cty.ListVal(elements)
	}
	attrs := unmarked.AsValueMap()
	attrs["workers"] = rebuilt.WithMarks(workersMarks)
	return cty.ObjectVal(attrs).WithMarks(cfgMarks), true, nil
}

func (n *skillNormalizer) normalizeWorkerConfig(
	addr, canonicalAddr string,
	cfg cty.Value,
	moduleBundlePath, moduleSourceDir string,
) (cty.Value, bool, error) {
	if cfg == cty.NilVal || !cfg.IsKnown() || cfg.IsNull() {
		return cfg, false, nil
	}
	unmarked, cfgMarks := cfg.Unmark()
	if !unmarked.Type().IsObjectType() {
		return cfg, false, nil
	}

	displayAddr := canonicalAddr
	if displayAddr == "" {
		displayAddr = addr
	}

	var attrs map[string]cty.Value
	changed := false

	if unmarked.Type().HasAttribute("skill_directories") {
		updatedList, listChanged, err := n.normalizeSkillDirList(displayAddr, unmarked.GetAttr("skill_directories"), moduleBundlePath, moduleSourceDir)
		if err != nil {
			return cty.NilVal, false, err
		}
		if listChanged {
			attrs = unmarked.AsValueMap()
			attrs["skill_directories"] = updatedList
			changed = true
		}
	}

	if unmarked.Type().HasAttribute("qc") {
		updatedQC, qcChanged, err := n.normalizeQCConfig(displayAddr, unmarked.GetAttr("qc"), moduleBundlePath, moduleSourceDir)
		if err != nil {
			return cty.NilVal, false, err
		}
		if qcChanged {
			if attrs == nil {
				attrs = unmarked.AsValueMap()
			}
			attrs["qc"] = updatedQC
			changed = true
		}
	}

	if !changed {
		return cfg, false, nil
	}
	return cty.ObjectVal(attrs).WithMarks(cfgMarks), true, nil
}

func (n *skillNormalizer) normalizeQCConfig(
	displayAddr string,
	qcVal cty.Value,
	moduleBundlePath, moduleSourceDir string,
) (cty.Value, bool, error) {
	if qcVal == cty.NilVal || !qcVal.IsKnown() || qcVal.IsNull() {
		return qcVal, false, nil
	}
	qcUnmarked, qcMarks := qcVal.Unmark()
	if !qcUnmarked.Type().IsObjectType() {
		return qcVal, false, nil
	}

	var qcAttrs map[string]cty.Value
	if qcUnmarked.Type().HasAttribute("skill_directories") {
		updatedQCList, qcChanged, err := n.normalizeSkillDirList(displayAddr, qcUnmarked.GetAttr("skill_directories"), moduleBundlePath, moduleSourceDir)
		if err != nil {
			return cty.NilVal, false, err
		}
		if qcChanged {
			qcAttrs = qcUnmarked.AsValueMap()
			qcAttrs["skill_directories"] = updatedQCList
		}
	}
	// The inline duo-review snapshot carries its own copy of both experts' skill
	// directories, which the remote sandbox must resolve exactly like the node's.
	if qcUnmarked.Type().HasAttribute("arbitrator_config") {
		arbitratorVal := qcUnmarked.GetAttr("arbitrator_config")
		updatedArbitrator, arbitratorChanged, err := n.normalizeExpertSkillDirs(displayAddr+".arbitrator_config", arbitratorVal, moduleBundlePath, moduleSourceDir)
		if err != nil {
			return cty.NilVal, false, err
		}
		if arbitratorChanged {
			if qcAttrs == nil {
				qcAttrs = qcUnmarked.AsValueMap()
			}
			qcAttrs["arbitrator_config"] = updatedArbitrator
		}
	}
	if qcAttrs == nil {
		return qcVal, false, nil
	}
	return cty.ObjectVal(qcAttrs).WithMarks(qcMarks), true, nil
}

// normalizeArbitratorConfig normalizes skill_directories inside both expert blocks of an
// arbitrator node, preserving list order and value marks.
func (n *skillNormalizer) normalizeArbitratorConfig(
	addr, canonicalAddr string,
	cfg cty.Value,
	moduleBundlePath, moduleSourceDir string,
) (cty.Value, bool, error) {
	if cfg == cty.NilVal || !cfg.IsKnown() || cfg.IsNull() {
		return cfg, false, nil
	}
	unmarked, _ := cfg.Unmark()
	if !unmarked.Type().IsObjectType() {
		return cfg, false, nil
	}

	displayAddr := canonicalAddr
	if displayAddr == "" {
		displayAddr = addr
	}

	return n.normalizeExpertSkillDirs(displayAddr, cfg, moduleBundlePath, moduleSourceDir)
}

// normalizeExpertSkillDirs normalizes skill_directories of both inline expert snapshots in a
// planned arbitrator config or in a worker's `qc.arbitrator_config`.
func (n *skillNormalizer) normalizeExpertSkillDirs(
	displayAddr string,
	cfg cty.Value,
	moduleBundlePath, moduleSourceDir string,
) (cty.Value, bool, error) {
	if cfg == cty.NilVal || !cfg.IsKnown() || cfg.IsNull() {
		return cfg, false, nil
	}
	unmarked, cfgMarks := cfg.Unmark()
	if !unmarked.Type().IsObjectType() {
		return cfg, false, nil
	}

	var attrs map[string]cty.Value
	changed := false
	for _, expert := range []string{"expert1", "expert2"} {
		if !unmarked.Type().HasAttribute(expert) {
			continue
		}
		expertVal := unmarked.GetAttr(expert)
		if expertVal == cty.NilVal || !expertVal.IsKnown() || expertVal.IsNull() {
			continue
		}
		expertUnmarked, expertMarks := expertVal.Unmark()
		if !expertUnmarked.Type().IsObjectType() || !expertUnmarked.Type().HasAttribute("skill_directories") {
			continue
		}
		updatedList, listChanged, err := n.normalizeSkillDirList(
			displayAddr+"."+expert,
			expertUnmarked.GetAttr("skill_directories"),
			moduleBundlePath,
			moduleSourceDir,
		)
		if err != nil {
			return cty.NilVal, false, err
		}
		if !listChanged {
			continue
		}
		if attrs == nil {
			attrs = unmarked.AsValueMap()
		}
		expertAttrs := expertUnmarked.AsValueMap()
		expertAttrs["skill_directories"] = updatedList
		attrs[expert] = cty.ObjectVal(expertAttrs).WithMarks(expertMarks)
		changed = true
	}

	if !changed {
		return cfg, false, nil
	}
	return cty.ObjectVal(attrs).WithMarks(cfgMarks), true, nil
}

func (n *skillNormalizer) normalizeSkillDirList(
	nodeAddr string,
	list cty.Value,
	moduleBundlePath, moduleSourceDir string,
) (cty.Value, bool, error) {
	if list == cty.NilVal || !list.IsKnown() || list.IsNull() {
		return list, false, nil
	}
	unmarkedList, listMarks := list.Unmark()
	if !unmarkedList.CanIterateElements() || unmarkedList.LengthInt() == 0 {
		return list, false, nil
	}

	elems := make([]cty.Value, 0, unmarkedList.LengthInt())
	changed := false
	for it := unmarkedList.ElementIterator(); it.Next(); {
		_, item := it.Element()
		if !item.IsKnown() || item.IsNull() {
			elems = append(elems, item)
			continue
		}
		unmarkedItem, itemMarks := item.Unmark()
		if !unmarkedItem.Type().Equals(cty.String) {
			elems = append(elems, item)
			continue
		}
		raw := unmarkedItem.AsString()
		normalized, err := n.classifyAndCollectSkillDir(nodeAddr, raw, moduleBundlePath, moduleSourceDir)
		if err != nil {
			return cty.NilVal, false, err
		}
		if normalized != raw {
			changed = true
		}
		elems = append(elems, cty.StringVal(normalized).WithMarks(itemMarks))
	}

	if !changed {
		return list, false, nil
	}
	var rebuilt cty.Value
	if unmarkedList.Type().IsTupleType() {
		rebuilt = cty.TupleVal(elems)
	} else {
		rebuilt = cty.ListVal(elems)
	}
	return rebuilt.WithMarks(listMarks), true, nil
}

func (n *skillNormalizer) classifyAndCollectSkillDir(
	nodeAddr, raw, moduleBundlePath, moduleSourceDir string,
) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%s skill_directories entry %q is invalid: must not be empty", nodeAddr, raw)
	}
	slash := filepath.ToSlash(trimmed)

	if result, matched, err := classifyContainerSkillPath(slash, nodeAddr, raw); matched {
		return result, err
	}
	if result, matched, err := n.classifyHomeSkillPath(trimmed, slash, nodeAddr, raw); matched {
		return result, err
	}
	if result, matched, err := n.classifyAbsoluteSkillPath(trimmed, slash, nodeAddr, raw); matched {
		return result, err
	}

	modBase := moduleBundlePath
	if modBase == "" {
		modBase = "config"
	}
	if result, matched, err := n.classifyBundleSkillPath(slash, modBase, nodeAddr, raw, moduleSourceDir); matched {
		return result, err
	}

	// Relative paths resolved on the client against the module's source directory.
	return n.resolveClientRelativeSkillDir(nodeAddr, raw, slash, modBase, moduleSourceDir)
}

func classifyContainerSkillPath(slash, nodeAddr, raw string) (string, bool, error) {
	isContainer := slash == "/workspace" || strings.HasPrefix(slash, "/workspace/") ||
		slash == "/.sofa/imports" || strings.HasPrefix(slash, "/.sofa/imports/")
	if !isContainer {
		return "", false, nil
	}
	cleaned := path.Clean(slash)
	if cleaned != "/workspace" && !strings.HasPrefix(cleaned, "/workspace/") &&
		cleaned != "/.sofa/imports" && !strings.HasPrefix(cleaned, "/.sofa/imports/") {
		return "", true, fmt.Errorf("%s skill_directories entry %q escapes container path", nodeAddr, raw)
	}
	return raw, true, nil
}

func (n *skillNormalizer) classifyHomeSkillPath(trimmed, slash, nodeAddr, raw string) (string, bool, error) {
	if trimmed != "~" && !strings.HasPrefix(trimmed, "~/") && !strings.HasPrefix(trimmed, `~\`) {
		return "", false, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", true, fmt.Errorf("%s skill_directories entry %q cannot resolve user home directory: %w", nodeAddr, raw, err)
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(slash, "~"), "/")
	absClient := filepath.Clean(filepath.Join(home, filepath.FromSlash(rel)))
	result, err := n.collectExternalSkillDir(nodeAddr, raw, absClient)
	return result, true, err
}

func (n *skillNormalizer) classifyAbsoluteSkillPath(trimmed, slash, nodeAddr, raw string) (string, bool, error) {
	isAbsolute := filepath.IsAbs(trimmed) || strings.HasPrefix(slash, "/") ||
		(len(slash) >= 2 && isASCIIAlpha(slash[0]) && slash[1] == ':')
	if !isAbsolute {
		return "", false, nil
	}
	hostPath := filepath.FromSlash(trimmed)
	absClient, err := filepath.Abs(hostPath)
	if err != nil {
		return "", true, fmt.Errorf("%s skill_directories entry %q is invalid: %w", nodeAddr, raw, err)
	}
	result, err := n.collectExternalSkillDir(nodeAddr, raw, filepath.Clean(absClient))
	return result, true, err
}

func (n *skillNormalizer) classifyBundleSkillPath(
	slash, modBase, nodeAddr, raw, moduleSourceDir string,
) (string, bool, error) {
	if strings.HasPrefix(slash, "./") || strings.HasPrefix(slash, "../") || slash == "." || slash == ".." {
		return "", false, nil
	}
	if slash == modBase || strings.HasPrefix(slash, modBase+"/") {
		relFromMod := strings.TrimPrefix(strings.TrimPrefix(slash, modBase), "/")
		if relFromMod == "" {
			relFromMod = "."
		}
		result, err := n.resolveClientRelativeSkillDir(nodeAddr, raw, relFromMod, modBase, moduleSourceDir)
		return result, true, err
	}
	if slash == "config" || strings.HasPrefix(slash, "config/") ||
		slash == "modules" || strings.HasPrefix(slash, "modules/") {
		cleaned := path.Clean(slash)
		if cleaned == "config" || strings.HasPrefix(cleaned, "config/") ||
			cleaned == "modules" || strings.HasPrefix(cleaned, "modules/") {
			if err := n.requireBundleDir(nodeAddr, raw, cleaned); err != nil {
				return "", true, err
			}
			return cleaned, true, nil
		}
	}
	return "", false, nil
}

func (n *skillNormalizer) resolveClientRelativeSkillDir(
	nodeAddr, raw, relSlash, modBase, moduleSourceDir string,
) (string, error) {
	if moduleSourceDir == "" {
		moduleSourceDir = n.rootSourceDir
	}
	candidate := filepath.Join(moduleSourceDir, filepath.FromSlash(relSlash))
	absClient, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("%s skill_directories entry %q is invalid: %w", nodeAddr, raw, err)
	}
	absClient = filepath.Clean(absClient)

	// Check current module's bundle tree first.
	if rel, ok := relativeWithinDir(moduleSourceDir, absClient); ok {
		bundleRel := joinBundleRel(modBase, rel)
		if err := n.requireBundleDir(nodeAddr, raw, bundleRel); err != nil {
			return "", err
		}
		return bundleRel, nil
	}

	// Check root bundle tree (e.g. child module referencing ../shared-skills inside config/).
	if rel, ok := relativeWithinDir(n.rootSourceDir, absClient); ok {
		bundleRel := joinBundleRel("config", rel)
		if err := n.requireBundleDir(nodeAddr, raw, bundleRel); err != nil {
			return "", err
		}
		return bundleRel, nil
	}

	// Check any active child module's bundle tree in deterministic order.
	modKeys := make([]string, 0, len(n.moduleSources))
	for k := range n.moduleSources {
		modKeys = append(modKeys, k)
	}
	sort.Strings(modKeys)
	for _, modBundle := range modKeys {
		if rel, ok := relativeWithinDir(n.moduleSources[modBundle], absClient); ok {
			bundleRel := joinBundleRel(modBundle, rel)
			if err := n.requireBundleDir(nodeAddr, raw, bundleRel); err != nil {
				return "", err
			}
			return bundleRel, nil
		}
	}

	// Escaped the bundle tree -> external local path.
	return n.collectExternalSkillDir(nodeAddr, raw, absClient)
}

func (n *skillNormalizer) requireBundleDir(nodeAddr, raw, bundleRel string) error {
	expected := "bundle/" + bundleRel
	if !n.bundleDirs[expected] {
		return fmt.Errorf("%s references missing skill directory %q (expected %q in archive bundle)", nodeAddr, raw, expected)
	}
	return nil
}

func (n *skillNormalizer) collectExternalSkillDir(nodeAddr, raw, absClient string) (string, error) {
	cleaned := filepath.Clean(absClient)
	linfo, err := os.Lstat(cleaned)
	if err != nil {
		return "", fmt.Errorf("%s skill_directories entry %q (%s) does not exist: %w", nodeAddr, raw, cleaned, err)
	}
	if linfo.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%s skill_directories entry %q (%s) is a symlink, which is not allowed", nodeAddr, raw, cleaned)
	}
	if !linfo.IsDir() {
		return "", fmt.Errorf("%s skill_directories entry %q (%s) is not a directory", nodeAddr, raw, cleaned)
	}

	sum := sha256.Sum256([]byte(cleaned))
	hash := hex.EncodeToString(sum[:])[:16]
	bundleRel := "external_skills/" + hash

	if prev, exists := n.extCollected[hash]; exists {
		if prev != cleaned {
			return "", fmt.Errorf("%s skill_directories entry %q (%s) hash collision with %s", nodeAddr, raw, cleaned, prev)
		}
		return bundleRel, nil
	}

	bundlePrefix := "bundle/" + bundleRel
	walked, _, err := walkCleanBundleDir(cleaned, bundlePrefix, false, nil)
	if err != nil {
		return "", fmt.Errorf("%s skill_directories entry %q (%s): %w", nodeAddr, raw, cleaned, err)
	}
	n.extCollected[hash] = cleaned
	n.extEntries = append(n.extEntries, archiveEntry{
		name:  bundlePrefix + "/",
		isDir: true,
		mode:  archiveDirMode,
	})
	n.extEntries = append(n.extEntries, walked...)
	return bundleRel, nil
}

func relativeWithinDir(baseDir, targetPath string) (string, bool) {
	if baseDir == "" || targetPath == "" {
		return "", false
	}
	rel, err := filepath.Rel(baseDir, targetPath)
	if err != nil {
		if evalBase, errB := filepath.EvalSymlinks(baseDir); errB == nil {
			if evalTarget, errT := filepath.EvalSymlinks(targetPath); errT == nil {
				rel, err = filepath.Rel(evalBase, evalTarget)
			}
		}
	}
	if err != nil {
		return "", false
	}
	slashRel := filepath.ToSlash(rel)
	if slashRel == ".." || strings.HasPrefix(slashRel, "../") || filepath.IsAbs(rel) {
		return "", false
	}
	return slashRel, true
}

func joinBundleRel(base, rel string) string {
	if rel == "" || rel == "." {
		return base
	}
	return path.Clean(base + "/" + rel)
}
