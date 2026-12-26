package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

const (
	mountAliasBundle        = "b"
	mountAliasImports       = "i"
	mountAliasArtifacts     = "a"
	mountAliasSkills        = "s"
	mountAliasTools         = "t"
	mountAliasToolIPC       = "p"
	mountAliasWorkStore     = "sw"
	mountAliasQCStore       = "sq"
	mountAliasQCRepros      = "qr"
	mountAliasPlugin        = "pl"
	mountAliasPreviousEpoch = "pe"
	mountAliasExpert1Store  = "e1d"
	mountAliasExpert2Store  = "e2d"
)

// containerMountSources holds the short, epoch-owned host bind sources used in place of the
// longer staged dual-root paths. Every alias resolves through a private symlink to the matching
// <execRoot>/sofa-{ro,rw} directory, so mount targets, counts, and read-only isolation are
// unchanged while the rendered nerdctl/mounts label stays within containerd's 4096-byte cap.
type containerMountSources struct {
	bundleDir        string
	importsDir       string
	artifactsDir     string
	workToolsDir     string
	qcToolsDir       string
	skillsRoot       string
	workStoreDir     string
	qcStoreDir       string
	workToolIPCDir   string
	qcToolIPCDir     string
	qcReprosDir      string
	pluginSocketDir  string
	previousEpochDir string
	expert1Paths     expertRolePaths
	expert2Paths     expertRolePaths
}

// prepareContainerMountSources creates a short worker-private directory of symlinks into the
// staged dual-root trees for nerdctl-backed runtimes. Docker keeps the direct staged sources.
// If the host cannot create symlinks the caller falls back to the direct staged paths.
func prepareContainerMountSources(roots *runRoots, cfg *runConfig) error {
	if roots == nil || cfg == nil || cfg.workIsHost {
		return nil
	}
	if !sandboxspec.NerdctlMountBudgetAppliesForDriver(cfg.workSandbox.Runtime, cfg.workSandbox.Driver) {
		return nil
	}
	if strings.TrimSpace(roots.mountSourceDir) != "" {
		return nil
	}
	aliasRoot, err := makeShortMountSourceDir()
	if err != nil {
		return nil //nolint:nilerr // fall back to direct staged paths when short alias dir cannot be created
	}
	roots.mountSourceDir = aliasRoot
	tcpPlugin := sandboxruntime.RequiresTCPPluginTransport(cfg.hostOS, cfg.workSandbox.Runtime)
	if err := linkContainerMountSources(roots, aliasRoot, tcpPlugin); err != nil {
		roots.clearContainerMountSources()
		return nil //nolint:nilerr // fall back to direct staged paths when symlink aliases cannot be created
	}
	return nil
}

type mountAliasSpec struct {
	dest   *string
	name   string
	target string
}

func linkContainerMountSources(roots *runRoots, aliasRoot string, tcpPlugin bool) error {
	mounts := &roots.mountSources
	specs := []mountAliasSpec{
		{&mounts.bundleDir, mountAliasBundle, roots.bundleDir},
		{&mounts.importsDir, mountAliasImports, roots.importsDir},
		{&mounts.artifactsDir, mountAliasArtifacts, roots.artifactsDir},
		{&mounts.workStoreDir, mountAliasWorkStore, roots.workStoreDir},
		{&mounts.qcStoreDir, mountAliasQCStore, roots.qcStoreDir},
		{&mounts.qcReprosDir, mountAliasQCRepros, roots.qcReprosDir},
		{&mounts.previousEpochDir, mountAliasPreviousEpoch, roots.previousEpochDir},
		{&mounts.expert1Paths.StoreDir, mountAliasExpert1Store, roots.expert1Paths.StoreDir},
		{&mounts.expert2Paths.StoreDir, mountAliasExpert2Store, roots.expert2Paths.StoreDir},
	}
	if !tcpPlugin {
		specs = append(specs, mountAliasSpec{&mounts.pluginSocketDir, mountAliasPlugin, roots.pluginSocketDir})
	}
	if err := applyMountAliases(aliasRoot, specs); err != nil {
		return err
	}
	return linkRoleMountRoots(roots, aliasRoot)
}

func applyMountAliases(aliasRoot string, specs []mountAliasSpec) error {
	for _, spec := range specs {
		shortPath, err := linkMountAlias(aliasRoot, spec.name, spec.target)
		if err != nil {
			return err
		}
		*spec.dest = shortPath
	}
	return nil
}

func linkMountAlias(aliasRoot, name, target string) (string, error) {
	if strings.TrimSpace(target) == "" {
		return "", nil
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	aliasPath := filepath.Join(aliasRoot, name)
	if err := os.Symlink(filepath.Clean(absTarget), aliasPath); err != nil {
		return "", err
	}
	return aliasPath, nil
}

func linkRoleMountRoots(roots *runRoots, aliasRoot string) error {
	mounts := &roots.mountSources
	// Keep sibling role trees under one short parent alias so the launcher's role-mount
	// consolidation (/.sofa/skills, /.sofa/tools, /.sofa/tool-ipc) preserves the exact legacy
	// mount count and targets while still shortening every bind source.
	skillsRoot, err := linkMountAlias(aliasRoot, mountAliasSkills, roots.skillsRoot)
	if err != nil {
		return err
	}
	if skillsRoot != "" {
		mounts.skillsRoot = skillsRoot
		mounts.expert1Paths.SkillsDir = filepath.Join(skillsRoot, sandboxruntime.NodeExpert1Role)
		mounts.expert2Paths.SkillsDir = filepath.Join(skillsRoot, sandboxruntime.NodeExpert2Role)
	}
	toolsTarget := ""
	if trimmed := strings.TrimSpace(roots.workToolsDir); trimmed != "" {
		toolsTarget = filepath.Dir(trimmed)
	}
	toolsRoot, err := linkMountAlias(aliasRoot, mountAliasTools, toolsTarget)
	if err != nil {
		return err
	}
	if toolsRoot != "" {
		mounts.workToolsDir = filepath.Join(toolsRoot, sandboxruntime.NodeWorkRole)
		mounts.qcToolsDir = filepath.Join(toolsRoot, sandboxruntime.NodeQCRole)
		mounts.expert1Paths.ToolsDir = filepath.Join(toolsRoot, sandboxruntime.NodeExpert1Role)
		mounts.expert2Paths.ToolsDir = filepath.Join(toolsRoot, sandboxruntime.NodeExpert2Role)
	}
	toolIPCRoot, err := linkMountAlias(aliasRoot, mountAliasToolIPC, roots.toolIPCRoot)
	if err != nil {
		return err
	}
	if toolIPCRoot != "" {
		mounts.workToolIPCDir = filepath.Join(toolIPCRoot, sandboxruntime.NodeWorkRole)
		mounts.qcToolIPCDir = filepath.Join(toolIPCRoot, sandboxruntime.NodeQCRole)
		mounts.expert1Paths.ToolIPCDir = filepath.Join(toolIPCRoot, sandboxruntime.NodeExpert1Role)
		mounts.expert2Paths.ToolIPCDir = filepath.Join(toolIPCRoot, sandboxruntime.NodeExpert2Role)
	}
	return nil
}

func (s *runRoots) clearContainerMountSources() {
	if strings.TrimSpace(s.mountSourceDir) != "" {
		_ = os.RemoveAll(s.mountSourceDir)
	}
	s.mountSourceDir = ""
	s.mountSources = containerMountSources{}
}

func makeShortMountSourceDir() (string, error) {
	base := filepath.Clean(os.TempDir())
	dir, err := os.MkdirTemp(base, "sofa-ms-")
	if err != nil {
		return "", fmt.Errorf("create short mount source dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: worker-private alias dir must stay owner-traversable at 0700
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("restrict short mount source dir %q: %w", dir, err)
	}
	return dir, nil
}

func preferShortMountSource(shortPath, stagedPath string) string {
	if strings.TrimSpace(shortPath) != "" {
		return shortPath
	}
	return stagedPath
}

// stageBundleLinkFn is a seam for tests to force the cross-device / unsupported-hardlink
// fallback path without depending on the host filesystem layout.
var stageBundleLinkFn = os.Link

// stageBundleDir stages an external .sofaplan bundle directory into the read-only dual-root
// tree. It rejects symlinks anywhere in the source tree, prefers same-filesystem hardlinks,
// and falls back to streaming copies when linking is unavailable (for example across mounts).
func stageBundleDir(srcBundleDir, destBundleDir string) error {
	src := strings.TrimSpace(srcBundleDir)
	if src == "" {
		return nil
	}
	dest := strings.TrimSpace(destBundleDir)
	if dest == "" {
		return errors.New("stage bundle: destination directory is required")
	}
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("stage bundle: inspect source %q: %w", src, err)
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("stage bundle: source %q is a symlink", src)
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("stage bundle: source %q is not a directory", src)
	}
	if err := os.MkdirAll(dest, 0o755); err != nil { //nolint:gosec // G301: staged bundle directories are mounted read-only for non-root container users
		return fmt.Errorf("stage bundle: create destination %q: %w", dest, err)
	}
	if err := os.Chmod(dest, 0o755); err != nil { //nolint:gosec // G302: staged bundle directories are mounted read-only for non-root container users
		return fmt.Errorf("stage bundle: open destination %q: %w", dest, err)
	}
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		return stageBundleEntry(src, dest, path, entry)
	})
}

func stageBundleEntry(srcRoot, destRoot, path string, entry os.DirEntry) error {
	rel, err := filepath.Rel(srcRoot, path)
	if err != nil {
		return fmt.Errorf("stage bundle: resolve %q: %w", path, err)
	}
	if rel == "." {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("stage bundle: inspect %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("stage bundle: symlink %q is not allowed", path)
	}
	destPath := filepath.Join(destRoot, rel)
	switch {
	case info.IsDir():
		return stageBundleDirEntry(destPath)
	case info.Mode().IsRegular():
		return stageBundleFileEntry(path, destPath, info.Mode())
	default:
		return fmt.Errorf("stage bundle: unsupported file type %q", path)
	}
}

func stageBundleDirEntry(destPath string) error {
	if err := os.MkdirAll(destPath, 0o755); err != nil { //nolint:gosec // G301: staged bundle directories are mounted read-only for non-root container users
		return fmt.Errorf("stage bundle: create directory %q: %w", destPath, err)
	}
	if err := os.Chmod(destPath, 0o755); err != nil { //nolint:gosec // G302: staged bundle directories are mounted read-only for non-root container users
		return fmt.Errorf("stage bundle: open directory %q: %w", destPath, err)
	}
	return nil
}

func stageBundleFileEntry(srcPath, destPath string, srcMode os.FileMode) error {
	mode := normalizeBundleFileMode(srcMode)
	if err := stageBundleDirEntry(filepath.Dir(destPath)); err != nil {
		return err
	}
	// A hardlink shares its inode with the source bundle, so only link when the source already has
	// the desired normalized mode. Otherwise normalization must happen on a private copy.
	var linkErr error
	if srcMode.Perm() == mode {
		linkErr = stageBundleLinkFn(srcPath, destPath)
		if linkErr == nil {
			return nil
		}
	}
	if copyErr := copyBundleFile(srcPath, destPath, mode); copyErr != nil {
		if linkErr != nil {
			return fmt.Errorf("stage bundle: link %q to %q failed (%w); copy failed: %w", srcPath, destPath, linkErr, copyErr)
		}
		return fmt.Errorf("stage bundle: copy %q to %q: %w", srcPath, destPath, copyErr)
	}
	return nil
}

func normalizeBundleFileMode(mode os.FileMode) os.FileMode {
	if mode.Perm()&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func copyBundleFile(srcPath, destPath string, mode os.FileMode) error {
	src, err := os.Open(srcPath) //nolint:gosec // G304: srcPath is a validated non-symlink file inside the bundle tree
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) //nolint:gosec // G304: destPath is a validated path inside the staged bundle tree
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(destPath)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(destPath)
		return err
	}
	return os.Chmod(destPath, mode)
}
