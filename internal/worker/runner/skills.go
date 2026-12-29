package runner

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

type sessionSkillsInput struct {
	SkillDirectories []string
	Skills           []string
	DisabledSkills   []string
	BundleDir        string
	WorkspaceDir     string
	ImportsDir       string
	SandboxMounts    []sandboxspec.MountSpec
	StageRootDir     string
	// ContainerSkillsRoot is the container directory the sandbox mounts the staged skills under. It is
	// empty outside the shared node container, where the default "/.sofa/ro/skills" root applies.
	ContainerSkillsRoot string
	// HostMode relocates skill directories to absolute host paths and stages disabled skills into
	// absolute <StageRootDir>/dir-NN directories. Container mode ignores it.
	HostMode bool
}

type preparedSessionSkills struct {
	SkillDirectories []string
	Skills           []string
	DisabledSkills   []string
	HostSkillsDir    string
}

func prepareSessionSkills(in sessionSkillsInput) (preparedSessionSkills, error) {
	disabledSet, normalizedDisabled := normalizeDisabledSkills(in.DisabledSkills)
	relocatedDirs, err := relocateSkillDirectories(in)
	if err != nil {
		return preparedSessionSkills{}, err
	}

	hasHostRoot := strings.TrimSpace(in.WorkspaceDir) != "" ||
		strings.TrimSpace(in.BundleDir) != "" ||
		strings.TrimSpace(in.ImportsDir) != "" ||
		len(in.SandboxMounts) > 0
	state := &skillPreparationState{
		enabledByEffective: make(map[string]string),
		enabledByEntry:     make(map[string]string),
	}
	finalDirs := make([]string, len(relocatedDirs))
	stagedAny := false
	hasUnmappedDir := false

	for i, containerDir := range relocatedDirs {
		finalDir, staged, unmapped, err := prepareSkillDirectory(i, containerDir, in, disabledSet, state)
		if err != nil {
			return preparedSessionSkills{}, err
		}
		finalDirs[i] = finalDir
		stagedAny = stagedAny || staged
		hasUnmappedDir = hasUnmappedDir || unmapped
	}

	finalSkills := resolveFinalSkills(in.Skills, disabledSet, state, hasHostRoot, hasUnmappedDir)
	hostSkillsDir := ""
	if stagedAny {
		hostSkillsDir = in.StageRootDir
	}
	return preparedSessionSkills{
		SkillDirectories: finalDirs,
		Skills:           finalSkills,
		DisabledSkills:   normalizedDisabled,
		HostSkillsDir:    hostSkillsDir,
	}, nil
}

func normalizeDisabledSkills(rawSkills []string) (map[string]struct{}, []string) {
	disabledSet := make(map[string]struct{}, len(rawSkills))
	normalized := make([]string, 0, len(rawSkills))
	for _, raw := range rawSkills {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := disabledSet[trimmed]; dup {
			continue
		}
		disabledSet[trimmed] = struct{}{}
		normalized = append(normalized, trimmed)
	}
	return disabledSet, normalized
}

func relocateSkillDirectories(in sessionSkillsInput) ([]string, error) {
	relocatedDirs := make([]string, 0, len(in.SkillDirectories))
	seenDirs := make(map[string]struct{}, len(in.SkillDirectories))
	for _, raw := range in.SkillDirectories {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		var relocated string
		var err error
		if in.HostMode {
			relocated, err = relocateSkillDirectoryForHost(trimmed, in.BundleDir, in.WorkspaceDir, in.ImportsDir)
		} else {
			relocated, err = relocateSkillDirectory(trimmed, in.BundleDir)
		}
		if err != nil {
			return nil, err
		}
		if _, dup := seenDirs[relocated]; dup {
			continue
		}
		seenDirs[relocated] = struct{}{}
		relocatedDirs = append(relocatedDirs, relocated)
	}
	return relocatedDirs, nil
}

type skillPreparationState struct {
	enabledByEffective map[string]string
	enabledByEntry     map[string]string
}

func prepareSkillDirectory(
	index int,
	containerDir string,
	in sessionSkillsInput,
	disabledSet map[string]struct{},
	state *skillPreparationState,
) (string, bool, bool, error) {
	finalDir := containerDir
	hostDir, mapped, err := resolveHostSkillDir(in, containerDir)
	if err != nil {
		return "", false, false, err
	}
	if !mapped {
		return finalDir, false, true, nil
	}
	if in.HostMode {
		finalDir = hostDir
		// The lexical root check above cannot see a symlinked ancestor that resolves outside
		// every permitted root, so containment is re-checked on the resolved path before the
		// directory is read or forwarded to the harness.
		if err := verifyHostSkillContainment(containerDir, hostDir, hostSkillRoots(in)); err != nil {
			return "", false, false, err
		}
	}
	if !skillPathIsDirectory(hostDir) {
		// Lenient mode: missing or non-directory skill paths never fail the session.
		return finalDir, false, false, nil
	}
	entries, err := os.ReadDir(hostDir)
	if err != nil {
		return "", false, false, fmt.Errorf("read skill directory %q: %w", hostDir, err)
	}
	enabledSubdirs, excludedAny, err := scanSkillEntries(entries, hostDir, disabledSet, state)
	if err != nil {
		return "", false, false, err
	}
	if len(disabledSet) == 0 || !excludedAny {
		return finalDir, false, false, nil
	}
	finalDir, err = stageEnabledSkills(index, hostDir, enabledSubdirs, in)
	if err != nil {
		return "", false, false, err
	}
	return finalDir, true, false, nil
}

func skillPathIsDirectory(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

func resolveHostSkillDir(in sessionSkillsInput, containerDir string) (string, bool, error) {
	var hostDir string
	var mapped bool
	if in.HostMode {
		hostDir, mapped = underHostSkillRoot(containerDir, in.BundleDir, in.WorkspaceDir, in.ImportsDir)
	}
	if !mapped {
		hostDir, mapped = mapContainerSkillDirToHost(containerDir, in.BundleDir, in.WorkspaceDir, in.ImportsDir, in.SandboxMounts)
	}
	if !mapped {
		// In host mode an absolute directory that escapes every permitted root (bundle,
		// workspace, imports, sandbox mount sources) is a configuration error: it would
		// otherwise be handed to the harness as an unvetted path outside the sandbox.
		if in.HostMode && filepath.IsAbs(containerDir) {
			return "", false, fmt.Errorf(
				"worker runner: skill_directories entry %q is outside the permitted host roots (bundle, workspace, imports, or a sandbox mount source)", containerDir)
		}
	}
	return hostDir, mapped, nil
}

func scanSkillEntries(
	entries []os.DirEntry,
	hostDir string,
	disabledSet map[string]struct{},
	state *skillPreparationState,
) ([]string, bool, error) {
	var enabledSubdirs []string
	excludedAny := false
	for _, ent := range entries {
		if ent.Type()&os.ModeSymlink != 0 || !ent.IsDir() {
			continue
		}
		entryName := ent.Name()
		skillMDPath := filepath.Join(hostDir, entryName, "SKILL.md")
		mdInfo, mdErr := os.Lstat(skillMDPath)
		if mdErr != nil || mdInfo.Mode()&os.ModeSymlink != 0 || !mdInfo.Mode().IsRegular() {
			continue
		}
		mdBytes, readErr := os.ReadFile(skillMDPath) //nolint:gosec // G304: skillMDPath verified non-symlink under hostDir above
		if readErr != nil {
			return nil, false, fmt.Errorf("read skill manifest %q: %w", skillMDPath, readErr)
		}
		effName := parseSkillFrontmatterName(string(mdBytes), entryName)
		if _, disabled := disabledSet[effName]; disabled {
			excludedAny = true
			continue
		}
		if _, disabled := disabledSet[entryName]; disabled {
			excludedAny = true
			continue
		}
		enabledSubdirs = append(enabledSubdirs, entryName)
		if _, exists := state.enabledByEffective[effName]; !exists {
			state.enabledByEffective[effName] = effName
		}
		if _, exists := state.enabledByEntry[entryName]; !exists {
			state.enabledByEntry[entryName] = effName
		}
	}
	return enabledSubdirs, excludedAny, nil
}

func stageEnabledSkills(index int, hostDir string, enabledSubdirs []string, in sessionSkillsInput) (string, error) {
	if strings.TrimSpace(in.StageRootDir) == "" {
		return "", fmt.Errorf("stage root directory is required to isolate disabled skills in %q", hostDir)
	}
	dirSlot := fmt.Sprintf("dir-%02d", index)
	destRoot := filepath.Join(in.StageRootDir, dirSlot)
	if err := os.RemoveAll(destRoot); err != nil {
		return "", fmt.Errorf("reset skill stage dir %q: %w", destRoot, err)
	}
	if err := os.MkdirAll(destRoot, 0o755); err != nil { //nolint:gosec // G301: staged skills are mounted read-only for non-root container users
		return "", fmt.Errorf("create skill stage dir %q: %w", destRoot, err)
	}
	for _, sub := range enabledSubdirs {
		srcSub := filepath.Join(hostDir, sub)
		dstSub := filepath.Join(destRoot, sub)
		if err := copyCleanSkillTree(srcSub, dstSub); err != nil {
			return "", fmt.Errorf("stage enabled skill %q: %w", sub, err)
		}
	}
	if in.HostMode {
		return destRoot, nil
	}
	root := sandboxruntime.ContainerSkillsDir
	if trimmed := strings.TrimSpace(in.ContainerSkillsRoot); trimmed != "" {
		root = strings.TrimRight(trimmed, "/")
	}
	return root + "/" + dirSlot, nil
}

func resolveFinalSkills(
	skills []string,
	disabledSet map[string]struct{},
	state *skillPreparationState,
	hasHostRoot, hasUnmappedDir bool,
) []string {
	finalSkills := make([]string, 0, len(skills))
	seenSkills := make(map[string]struct{}, len(skills))
	for _, raw := range skills {
		reqName := strings.TrimSpace(raw)
		if reqName == "" {
			continue
		}
		if _, isDisabled := disabledSet[reqName]; isDisabled {
			continue
		}
		resolved := reqName
		if hasHostRoot {
			if matched, ok := state.enabledByEffective[reqName]; ok {
				resolved = matched
			} else if matched, ok := state.enabledByEntry[reqName]; ok {
				resolved = matched
			} else if !hasUnmappedDir {
				// Lenient mode: missing requested skill is silently skipped when all dirs are host-mapped.
				continue
			}
			if _, isDisabled := disabledSet[resolved]; isDisabled {
				continue
			}
		}
		if _, dup := seenSkills[resolved]; dup {
			continue
		}
		seenSkills[resolved] = struct{}{}
		finalSkills = append(finalSkills, resolved)
	}
	return finalSkills
}

func relocateSkillDirectory(raw, bundleDir string) (string, error) {
	if err := validateSkillDirectorySyntax(raw); err != nil {
		return "", err
	}
	if strings.HasPrefix(raw, "/") {
		cleaned := canonicalizeQCReprosSkillDirectory(path.Clean(raw))
		return sandboxruntime.NormalizeLegacyContainerSystemPath(cleaned), nil
	}

	cleaned := path.Clean(raw)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" || cleaned == "." {
		return sandboxruntime.DefaultContainerWorkingDir, nil
	}
	if isBundleSkillRelative(cleaned) {
		return relocateContainerBundleSkill(cleaned, bundleDir), nil
	}
	return sandboxruntime.DefaultContainerWorkingDir + "/" + cleaned, nil
}

// canonicalizeQCReprosSkillDirectory maps the legacy sofa QC repros root and its slash-delimited
// children onto the canonical dual-root writable path. nib no longer owns domain-specific path
// aliases, so the sofa boundary restores the historical mapping here.
func canonicalizeQCReprosSkillDirectory(cleaned string) string {
	if cleaned == ContainerQCReprosDir {
		return ContainerDualRootQCReprosDir
	}
	if strings.HasPrefix(cleaned, ContainerQCReprosDir+"/") {
		return ContainerDualRootQCReprosDir + strings.TrimPrefix(cleaned, ContainerQCReprosDir)
	}
	return cleaned
}

func validateSkillDirectorySyntax(raw string) error {
	if strings.Contains(raw, `\`) {
		return fmt.Errorf("worker runner: skill_directories entry %q must use '/' separators", raw)
	}
	if len(raw) >= 2 && isASCIIAlphaByte(raw[0]) && raw[1] == ':' {
		return fmt.Errorf("worker runner: skill_directories entry %q must not contain a drive prefix", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return fmt.Errorf("worker runner: skill_directories entry %q must not contain '..'", raw)
		}
	}
	return nil
}

func relocateContainerBundleSkill(cleaned, bundleDir string) string {
	bundleRoot := sandboxruntime.ContainerROBundleDir
	trimmedBundle := strings.TrimSpace(bundleDir)
	if trimmedBundle != "" {
		direct := filepath.Join(trimmedBundle, filepath.FromSlash(cleaned))
		if _, err := os.Stat(direct); err != nil {
			if cleaned == "config" {
				if info, bErr := os.Stat(trimmedBundle); bErr == nil && info.IsDir() {
					return bundleRoot
				}
			} else if strings.HasPrefix(cleaned, "config/") {
				stripped := strings.TrimPrefix(cleaned, "config/")
				if _, sErr := os.Stat(filepath.Join(trimmedBundle, filepath.FromSlash(stripped))); sErr == nil {
					return bundleRoot + "/" + stripped
				}
			}
		}
	}
	return bundleRoot + "/" + cleaned
}

// relocateSkillDirectoryForHost maps a skill_directories entry to an absolute host path.
//
//   - config/..., modules/..., external_skills/... -> <BundleDir>/...
//   - .sofa/imports/... (relative or absolute) -> <ImportsDir>/...
//   - any other relative path -> <WorkspaceDir>/...
//   - container-shaped absolute paths that are still passed through are returned unchanged and are
//     later host-mapped by mapContainerSkillDirToHost.
func relocateSkillDirectoryForHost(raw, bundleDir, workspaceDir, importsDir string) (string, error) {
	if filepath.IsAbs(raw) && !strings.HasPrefix(raw, "/") {
		for _, seg := range strings.Split(filepath.ToSlash(raw), "/") {
			if seg == ".." {
				return "", fmt.Errorf("worker runner: skill_directories entry %q must not contain '..'", raw)
			}
		}
		return filepath.Clean(raw), nil
	}
	if err := validateSkillDirectorySyntax(raw); err != nil {
		return "", err
	}
	if strings.HasPrefix(raw, "/") {
		return path.Clean(raw), nil
	}

	cleaned := path.Clean(raw)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" || cleaned == "." {
		return filepath.Clean(workspaceDir), nil
	}
	if cleaned == workerspec.HostImportsRoot || strings.HasPrefix(cleaned, workerspec.HostImportsRoot+"/") {
		return relocateHostImportsSkill(cleaned, importsDir), nil
	}
	if isBundleSkillRelative(cleaned) {
		return relocateHostBundleSkill(cleaned, bundleDir), nil
	}
	return filepath.Join(filepath.Clean(workspaceDir), filepath.FromSlash(cleaned)), nil
}

func relocateHostImportsSkill(cleaned, importsDir string) string {
	rel := strings.TrimPrefix(cleaned, workerspec.HostImportsRoot)
	rel = strings.TrimPrefix(rel, "/")
	base := filepath.Clean(importsDir)
	if rel == "" {
		return base
	}
	return filepath.Join(base, filepath.FromSlash(rel))
}

func relocateHostBundleSkill(cleaned, bundleDir string) string {
	base := filepath.Clean(bundleDir)
	direct := filepath.Join(base, filepath.FromSlash(cleaned))
	if _, err := os.Stat(direct); err == nil {
		return direct
	}
	if cleaned == "config" {
		if info, statErr := os.Stat(base); statErr == nil && info.IsDir() {
			return base
		}
	} else if strings.HasPrefix(cleaned, "config/") {
		stripped := strings.TrimPrefix(cleaned, "config/")
		if _, statErr := os.Stat(filepath.Join(base, filepath.FromSlash(stripped))); statErr == nil {
			return filepath.Join(base, filepath.FromSlash(stripped))
		}
	}
	return direct
}

func isBundleSkillRelative(cleaned string) bool {
	return cleaned == "config" ||
		strings.HasPrefix(cleaned, "config/") ||
		cleaned == "modules" ||
		strings.HasPrefix(cleaned, "modules/") ||
		cleaned == "external_skills" ||
		strings.HasPrefix(cleaned, "external_skills/")
}

func mapContainerPrefixToHost(containerDir, prefix, hostDir string) (string, bool) {
	if containerDir == prefix {
		return hostDir, true
	}
	if !strings.HasPrefix(containerDir, prefix+"/") {
		return "", false
	}
	rel := strings.TrimPrefix(containerDir, prefix+"/")
	return filepath.Join(hostDir, filepath.FromSlash(rel)), true
}

func mapContainerSkillDirToHost(containerDir, bundleDir, workspaceDir, importsDir string, mounts []sandboxspec.MountSpec) (string, bool) {
	if trimmed := strings.TrimSpace(bundleDir); trimmed != "" {
		for _, prefix := range []string{sandboxruntime.ContainerROBundleDir, "/.sofa/bundle"} {
			if mapped, ok := mapContainerPrefixToHost(containerDir, prefix, trimmed); ok {
				return mapped, true
			}
		}
	}
	if trimmed := strings.TrimSpace(workspaceDir); trimmed != "" {
		if mapped, ok := mapContainerPrefixToHost(containerDir, sandboxruntime.DefaultContainerWorkingDir, trimmed); ok {
			return mapped, true
		}
	}
	if trimmed := strings.TrimSpace(importsDir); trimmed != "" {
		for _, prefix := range []string{sandboxruntime.ContainerROImportsDir, "/.sofa/imports"} {
			if mapped, ok := mapContainerPrefixToHost(containerDir, prefix, trimmed); ok {
				return mapped, true
			}
		}
	}
	for _, m := range mounts {
		target := path.Clean(strings.TrimSpace(m.Target))
		src := strings.TrimSpace(m.Source)
		if target == "" || target == "." || src == "" {
			continue
		}
		if mapped, ok := mapContainerPrefixToHost(containerDir, target, src); ok {
			return mapped, true
		}
	}
	return "", false
}

// underHostSkillRoot reports whether dir is already an absolute host path inside one of the
// host-mode skill roots, so host relocation results are used verbatim instead of being treated as
// container paths.
// hostSkillRoots returns the host directories a skill directory may live in, in a deterministic
// order (bundle, workspace, imports, then sandbox mount sources).
func hostSkillRoots(in sessionSkillsInput) []string {
	roots := make([]string, 0, 3+len(in.SandboxMounts))
	for _, root := range []string{in.BundleDir, in.WorkspaceDir, in.ImportsDir} {
		if trimmed := strings.TrimSpace(root); trimmed != "" {
			roots = append(roots, filepath.Clean(trimmed))
		}
	}
	for _, m := range in.SandboxMounts {
		if src := strings.TrimSpace(m.Source); src != "" {
			roots = append(roots, filepath.Clean(src))
		}
	}
	return roots
}

// verifyHostSkillContainment rejects a host skill directory whose resolved location escapes every
// permitted root. A directory such as <bundle>/skills/link/sub passes the lexical check even when
// link is a symlink to a directory outside the sandbox, so the resolved path must be contained as
// well before the directory is read or forwarded as a SkillDirectories entry.
//
// A path that cannot be resolved (missing, unreadable) stays lenient: it is skipped by the caller
// exactly like an unmapped skill directory.
func verifyHostSkillContainment(entry, hostDir string, roots []string) error {
	resolved, err := filepath.EvalSymlinks(hostDir)
	if err != nil {
		return nil //nolint:nilerr // unresolvable skill directories are skipped leniently by the caller
	}
	resolved = filepath.Clean(resolved)
	for _, root := range roots {
		rootPath := filepath.Clean(root)
		if resolvedRoot, rootErr := filepath.EvalSymlinks(rootPath); rootErr == nil {
			rootPath = filepath.Clean(resolvedRoot)
		}
		if !filepath.IsAbs(rootPath) {
			continue
		}
		rel, relErr := filepath.Rel(rootPath, resolved)
		if relErr != nil {
			continue
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return nil
	}
	return fmt.Errorf("worker runner: skill_directories entry %q is outside the permitted host roots (bundle, workspace, imports, or a sandbox mount source)", entry)
}

func underHostSkillRoot(dir string, roots ...string) (string, bool) {
	cleaned := filepath.Clean(dir)
	if !filepath.IsAbs(cleaned) {
		return "", false
	}
	for _, root := range roots {
		base := filepath.Clean(strings.TrimSpace(root))
		if base == "" || !filepath.IsAbs(base) {
			continue
		}
		rel, err := filepath.Rel(base, cleaned)
		if err != nil {
			continue
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return cleaned, true
	}
	return "", false
}

func parseSkillFrontmatterName(content, fallbackDirName string) string {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return fallbackDirName
	}
	rest := normalized[len("---\n"):]
	endIdx := strings.Index(rest, "\n---")
	var block string
	if endIdx >= 0 {
		after := rest[endIdx+len("\n---"):]
		if after != "" && !strings.HasPrefix(after, "\n") {
			return fallbackDirName
		}
		block = rest[:endIdx]
	} else {
		return fallbackDirName
	}

	for _, line := range strings.Split(block, "\n") {
		if !strings.HasPrefix(line, "name:") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "name:"))
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		val = strings.TrimSpace(val)
		if val != "" {
			return val
		}
	}
	return fallbackDirName
}

func copyCleanSkillTree(srcDir, dstDir string) error {
	info, err := os.Lstat(srcDir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil { //nolint:gosec // G301: staged skills are mounted read-only for non-root container users
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if ent.Type()&os.ModeSymlink != 0 {
			continue
		}
		srcPath := filepath.Join(srcDir, ent.Name())
		dstPath := filepath.Join(dstDir, ent.Name())
		entryInfo, lerr := os.Lstat(srcPath)
		if lerr != nil {
			return lerr
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if entryInfo.IsDir() {
			if err := copyCleanSkillTree(srcPath, dstPath); err != nil {
				return err
			}
			continue
		}
		if !entryInfo.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(srcPath) //nolint:gosec // G304: srcPath is walked from a non-symlink skill tree under srcDir
		if err != nil {
			return err
		}
		mode := fs.FileMode(0o644)
		if entryInfo.Mode().Perm()&0o111 != 0 || bytes.HasPrefix(data, []byte("#!")) {
			mode = 0o755
		}
		if err := os.WriteFile(dstPath, data, mode); err != nil { //nolint:gosec // G703: dstPath joins a vetted ReadDir entry name under destDir; symlinks rejected
			return err
		}
		if err := os.Chmod(dstPath, mode); err != nil {
			return err
		}
	}
	return nil
}

func isASCIIAlphaByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
