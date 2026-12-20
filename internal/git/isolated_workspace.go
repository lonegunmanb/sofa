package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// worktreeMirrorSkippedRoots are the top-level entries that SyncWorktreeFiles never copies and
// never deletes: `.git` belongs to the destination repository, and `.sofa` is host-only
// bookkeeping that must not become committable state.
var worktreeMirrorSkippedRoots = []string{".git", ".sofa"}

func skipMirrorRoot(p string) bool {
	return slices.Contains(worktreeMirrorSkippedRoots, p)
}

// CloneLocalIsolated performs a full-history `git clone --no-local --no-hardlinks` of srcRepoDir
// into dstDir and then applies isolatedRepoInitCommands (including core.autocrlf=false) so the
// clone is immediately usable as an independent working tree.
//
// The clone keeps the complete BaseSHA..HEAD history of the source branch: unlike
// CloneShallowSnapshot this never passes --depth. The copy is physically independent, so a
// container that corrupts the clone's pack files cannot reach the trusted source objects; an
// inode/pack overlap (or a shared objects alternates file) is reported as an error.
func (a *CLIAdapter) CloneLocalIsolated(ctx context.Context, srcRepoDir, dstDir string) (err error) {
	if strings.TrimSpace(srcRepoDir) == "" || strings.TrimSpace(dstDir) == "" {
		return errors.New("git isolated clone: source repository and destination directories are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	srcAbs, err := filepath.Abs(srcRepoDir)
	if err != nil {
		return fmt.Errorf("git isolated clone: resolve source %q: %w", srcRepoDir, err)
	}
	srcInfo, statErr := os.Stat(srcAbs)
	if statErr != nil {
		return fmt.Errorf("git isolated clone: source repository %q does not exist", srcRepoDir)
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("git isolated clone: source repository %q is not a directory", srcRepoDir)
	}
	dstAbs, err := filepath.Abs(dstDir)
	if err != nil {
		return fmt.Errorf("git isolated clone: resolve destination %q: %w", dstDir, err)
	}
	if ensureContained(srcAbs, dstAbs) == nil {
		return fmt.Errorf("git isolated clone: destination %q must not be inside the source repository %q", dstDir, srcRepoDir)
	}
	if existing, existErr := os.Stat(dstAbs); existErr == nil {
		if !existing.IsDir() {
			return fmt.Errorf("git isolated clone: destination %q exists and is not a directory", dstDir)
		}
		entries, readErr := os.ReadDir(dstAbs)
		if readErr != nil {
			return fmt.Errorf("git isolated clone: inspect destination %q: %w", dstDir, readErr)
		}
		if len(entries) > 0 {
			return fmt.Errorf("git isolated clone: destination %q already exists and is not empty", dstDir)
		}
	} else if !errors.Is(existErr, fs.ErrNotExist) {
		return fmt.Errorf("git isolated clone: inspect destination %q: %w", dstDir, existErr)
	} else {
		// The destination is created by this call, so a rejected clone must not be left behind.
		// A pre-existing (caller-owned) directory is never removed.
		defer func() {
			if err == nil {
				return
			}
			if rmErr := os.RemoveAll(dstAbs); rmErr != nil {
				err = errors.Join(err, fmt.Errorf("git isolated clone %q: remove rejected clone: %w", dstDir, rmErr))
			}
		}()
	}

	cloneArgs := []string{
		"-c", "core.autocrlf=false",
		"clone", "--no-local", "--no-hardlinks",
		fileURLForPath(srcAbs), dstAbs,
	}
	if _, _, _, cloneErr := a.runGit(ctx, "", nil, nil, cloneArgs...); cloneErr != nil {
		return fmt.Errorf("git isolated clone %q -> %q: %w", srcRepoDir, dstDir, cloneErr)
	}
	for _, args := range isolatedRepoInitCommands("") {
		if _, _, _, initErr := a.runGit(ctx, dstAbs, nil, nil, args...); initErr != nil {
			return fmt.Errorf("git isolated clone %q: configure clone: %w", dstDir, initErr)
		}
	}
	return verifyIsolatedObjects(srcAbs, dstAbs)
}

// verifyIsolatedObjects proves the clone does not physically share objects with its source.
// Object paths are content addressed, so the only possible shared inodes are identical relative
// paths; the comparison is therefore a single map lookup per source object rather than a
// quadratic scan.
func verifyIsolatedObjects(srcRepoDir, dstRepoDir string) error {
	srcObjects := filepath.Join(srcRepoDir, ".git", "objects")
	dstObjects := filepath.Join(dstRepoDir, ".git", "objects")
	if info, err := os.Stat(srcObjects); err != nil || !info.IsDir() {
		return fmt.Errorf("git isolated clone: source repository %q has no .git/objects directory", srcRepoDir)
	}
	if _, err := os.Stat(filepath.Join(dstObjects, "info", "alternates")); err == nil {
		return fmt.Errorf("git isolated clone %q: .git/objects/info/alternates shares objects with another repository", dstRepoDir)
	}
	if _, err := os.Stat(filepath.Join(dstRepoDir, ".git", "shallow")); err == nil {
		return fmt.Errorf("git isolated clone %q: produced a shallow clone", dstRepoDir)
	}
	dstInfos, err := objectFileInfos(dstObjects)
	if err != nil {
		return err
	}
	var shared []string
	walkErr := filepath.WalkDir(srcObjects, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(srcObjects, p)
		if relErr != nil {
			return relErr
		}
		dstInfo, ok := dstInfos[rel]
		if !ok {
			return nil
		}
		srcInfo, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		if os.SameFile(srcInfo, dstInfo) {
			shared = append(shared, filepath.ToSlash(rel))
		}
		return nil
	})
	if walkErr != nil {
		return fmt.Errorf("git isolated clone: inspect source objects %q: %w", srcObjects, walkErr)
	}
	if len(shared) > 0 {
		slices.Sort(shared)
		return fmt.Errorf("git isolated clone %q: shares %d object file(s) with %q: %s",
			dstRepoDir, len(shared), srcRepoDir, strings.Join(shared, ", "))
	}
	return nil
}

func objectFileInfos(objectsDir string) (map[string]os.FileInfo, error) {
	infos := make(map[string]os.FileInfo)
	err := filepath.WalkDir(objectsDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(objectsDir, p)
		if relErr != nil {
			return relErr
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		infos[rel] = info
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("git isolated clone: inspect %q: %w", objectsDir, err)
	}
	return infos, nil
}

// SyncWorktreeFiles mirrors srcWorktree into dstWorktree. Regular files are copied with their
// permission bits, directories are created, and any file or directory that exists only in
// dstWorktree is deleted, so the destination ends up as an exact copy of the source worktree.
// The top-level `.git` and `.sofa` entries on both sides are never copied or deleted, and the
// destination is type-reconciled before each write, so a destination symlink is never followed
// (a tracked `alias -> .git` cannot be used to write through into `.git`). Ordinary entry-type
// transitions on the source side (file <-> directory <-> symlink) are mirrored.
// Untracked entries matched by the source worktree's hierarchical .gitignore files are skipped,
// while paths tracked in the trusted destination repository and their ancestor directories are
// never skipped. A symlink whose resolved target leaves the source worktree is rejected; a
// contained absolute target is re-expressed as a relative link so the copy stays self-contained.
func (a *CLIAdapter) SyncWorktreeFiles(ctx context.Context, srcWorktree, dstWorktree string) error {
	if strings.TrimSpace(srcWorktree) == "" || strings.TrimSpace(dstWorktree) == "" {
		return errors.New("git worktree mirror: source and destination directories are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	srcAbs, dstAbs, err := resolveMirrorWorktreePaths(srcWorktree, dstWorktree)
	if err != nil {
		return err
	}

	srcRoot, err := os.OpenRoot(srcAbs)
	if err != nil {
		return fmt.Errorf("git worktree mirror: open source %q: %w", srcWorktree, err)
	}
	defer func() { _ = srcRoot.Close() }()

	tracked, err := a.mirrorTrackedPaths(ctx, dstAbs)
	if err != nil {
		return err
	}
	ignorer := newMirrorIgnoreMatcher(srcRoot, tracked)
	var dstRoot *os.Root
	if len(tracked.files) > 0 {
		dstRoot, err = os.OpenRoot(dstAbs)
		if err != nil {
			return fmt.Errorf("git worktree mirror: open destination %q: %w", dstWorktree, err)
		}
	}
	defer func() {
		if dstRoot != nil {
			_ = dstRoot.Close()
		}
	}()
	// A container_nesting Work directory is hostile input: mirroring a 5 GB build output into the
	// trusted repo before the checkpoint guard sees it would already have copied the bytes. The
	// preflight walks the source through srcRoot with the same ignore and tracked-path decisions as
	// the mirror, compares tracked entries against the trusted destination, and never invokes Git
	// in the untrusted worktree.
	if guardErr := validateMirrorSourceLimits(ctx, srcRoot, dstRoot, ignorer); guardErr != nil {
		return fmt.Errorf("git worktree mirror: %w", guardErr)
	}
	if err := os.MkdirAll(dstAbs, 0o755); err != nil { //nolint:gosec // G301: mirror worktree stays traversable by non-root sandbox users
		return fmt.Errorf("git worktree mirror: create destination %q: %w", dstWorktree, err)
	}
	if dstRoot == nil {
		dstRoot, err = os.OpenRoot(dstAbs)
		if err != nil {
			return fmt.Errorf("git worktree mirror: open destination %q: %w", dstWorktree, err)
		}
	}

	present, err := mirrorSourceWorktree(ctx, srcAbs, srcWorktree, dstWorktree, srcRoot, dstRoot, ignorer)
	if err != nil {
		return err
	}
	return pruneMirrorDestination(srcWorktree, dstWorktree, dstRoot, present, ignorer)
}

func resolveMirrorWorktreePaths(srcWorktree, dstWorktree string) (string, string, error) {
	srcAbs, err := filepath.Abs(srcWorktree)
	if err != nil {
		return "", "", fmt.Errorf("git worktree mirror: resolve source %q: %w", srcWorktree, err)
	}
	if info, statErr := os.Stat(srcAbs); statErr != nil || !info.IsDir() {
		return "", "", fmt.Errorf("git worktree mirror: source worktree %q does not exist", srcWorktree)
	}
	dstAbs, err := filepath.Abs(dstWorktree)
	if err != nil {
		return "", "", fmt.Errorf("git worktree mirror: resolve destination %q: %w", dstWorktree, err)
	}
	return srcAbs, dstAbs, nil
}

// validateMirrorSourceLimits enforces the pre-copy size and count limits using only the source
// filesystem and the mirror's ignore/tracked decisions. Like ValidateWorkspaceLimits, the limits
// apply only to untracked or modified paths: tracked entries identical to the trusted destination
// are excluded from both checks. It never spawns Git in the source worktree.
func validateMirrorSourceLimits(ctx context.Context, srcRoot, dstRoot *os.Root, ignorer *mirrorIgnoreMatcher) error {
	tracker := &mirrorLimitTracker{
		staged:         make([]ChangedPath, 0),
		visitedTracked: make(map[string]struct{}),
	}
	walkErr := fs.WalkDir(srcRoot.FS(), ".", func(p string, d fs.DirEntry, entryErr error) error {
		if entryErr != nil {
			return entryErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		skip, skipErr := shouldSkipMirrorEntry(ignorer, p, d)
		if skipErr != nil {
			return skipErr
		}
		if skip {
			return skipMirrorEntryResult(d)
		}
		if d.IsDir() {
			return nil
		}
		return tracker.observeSourceEntry(srcRoot, dstRoot, ignorer, p, d)
	})
	if walkErr != nil {
		return fmt.Errorf("validate source worktree: %w", walkErr)
	}
	tracker.observeDeletedTracked(ignorer)
	return tracker.limitError()
}

// mirrorLimitTracker accumulates the pre-copy workspace limits while the source is walked.
type mirrorLimitTracker struct {
	staged         []ChangedPath
	oversized      []OversizedWorkspaceFile
	oversizedCount int
	visitedTracked map[string]struct{}
}

func (t *mirrorLimitTracker) observeSourceEntry(
	srcRoot, dstRoot *os.Root,
	ignorer *mirrorIgnoreMatcher,
	p string,
	d fs.DirEntry,
) error {
	if _, tracked := ignorer.tracked.files[p]; tracked {
		t.visitedTracked[p] = struct{}{}
		unchanged, err := mirrorTrackedEntryUnchanged(srcRoot, dstRoot, p, d)
		if err != nil {
			return err
		}
		if unchanged {
			return nil
		}
	}
	t.staged = append(t.staged, ChangedPath{Path: p})
	if !d.Type().IsRegular() {
		return nil
	}
	info, err := d.Info()
	if err != nil {
		return err
	}
	if info.Size() <= MaxStagedFileBytes {
		return nil
	}
	t.oversizedCount++
	if len(t.oversized) < maxReportedOversizedFiles {
		t.oversized = append(t.oversized, OversizedWorkspaceFile{Path: p, Size: info.Size()})
	}
	return nil
}

func (t *mirrorLimitTracker) observeDeletedTracked(ignorer *mirrorIgnoreMatcher) {
	for rel := range ignorer.tracked.files {
		if guardedWorkspaceSkipPath(rel) {
			continue
		}
		if _, seen := t.visitedTracked[rel]; seen {
			continue
		}
		t.staged = append(t.staged, ChangedPath{Path: rel})
	}
}

func (t *mirrorLimitTracker) limitError() error {
	if len(t.staged) > MaxStagedFiles {
		return &WorkspaceLimitError{
			ChangedFiles:   len(t.staged),
			FileLimit:      MaxStagedFiles,
			MaxFileBytes:   MaxStagedFileBytes,
			TopDirectories: summarizeWorkspaceDirectories(t.staged),
			SamplePaths:    sampleWorkspacePaths(t.staged),
		}
	}
	if t.oversizedCount > 0 {
		return &WorkspaceLimitError{
			ChangedFiles:   len(t.staged),
			FileLimit:      MaxStagedFiles,
			MaxFileBytes:   MaxStagedFileBytes,
			OversizedCount: t.oversizedCount,
			OversizedFiles: t.oversized,
		}
	}
	return nil
}

// mirrorTrackedEntryUnchanged reports whether a tracked source entry matches the trusted
// destination checkout at the same path. Type, Git-relevant executable mode, and content must
// match; a missing or differently typed destination entry is treated as changed.
func mirrorTrackedEntryUnchanged(srcRoot, dstRoot *os.Root, p string, d fs.DirEntry) (bool, error) {
	if dstRoot == nil {
		return false, nil
	}
	rel := filepath.FromSlash(p)
	dstInfo, err := dstRoot.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("git worktree mirror: stat destination %q: %w", p, err)
	}
	srcInfo, err := d.Info()
	if err != nil {
		return false, fmt.Errorf("git worktree mirror: stat source %q: %w", p, err)
	}
	if srcInfo.Mode()&fs.ModeSymlink != 0 {
		return mirrorSymlinkUnchanged(srcRoot, dstRoot, p, rel, dstInfo)
	}
	if !srcInfo.Mode().IsRegular() {
		return false, nil
	}
	if !dstInfo.Mode().IsRegular() || !mirrorModesMatch(srcInfo.Mode(), dstInfo.Mode()) {
		return false, nil
	}
	if srcInfo.Size() != dstInfo.Size() {
		return false, nil
	}
	return mirrorFileContentsEqual(srcRoot, dstRoot, filepath.FromSlash(p), rel)
}

func mirrorSymlinkUnchanged(srcRoot, dstRoot *os.Root, p, rel string, dstInfo fs.FileInfo) (bool, error) {
	if dstInfo.Mode()&fs.ModeSymlink == 0 {
		return false, nil
	}
	srcTarget, err := srcRoot.Readlink(filepath.FromSlash(p))
	if err != nil {
		return false, fmt.Errorf("git worktree mirror: read source symlink %q: %w", p, err)
	}
	dstTarget, err := dstRoot.Readlink(rel)
	if err != nil {
		return false, fmt.Errorf("git worktree mirror: read destination symlink %q: %w", p, err)
	}
	return srcTarget == dstTarget, nil
}

// mirrorModesMatch compares the Git executable bit on hosts that report it. Windows defaults to
// core.filemode=false, so type and content alone determine whether a tracked file changed there.
func mirrorModesMatch(srcMode, dstMode fs.FileMode) bool {
	if runtime.GOOS == "windows" {
		return true
	}
	return (srcMode.Perm()&0o100 != 0) == (dstMode.Perm()&0o100 != 0)
}

const mirrorCompareBufferBytes = 32 * 1024

func mirrorFileContentsEqual(srcRoot, dstRoot *os.Root, srcRel, dstRel string) (bool, error) {
	srcFile, err := srcRoot.Open(srcRel)
	if err != nil {
		return false, fmt.Errorf("git worktree mirror: open source %q: %w", srcRel, err)
	}
	defer func() { _ = srcFile.Close() }()
	dstFile, err := dstRoot.Open(dstRel)
	if err != nil {
		return false, fmt.Errorf("git worktree mirror: open destination %q: %w", dstRel, err)
	}
	defer func() { _ = dstFile.Close() }()
	return mirrorReadersEqual(srcFile, dstFile)
}

func mirrorReadersEqual(a, b io.Reader) (bool, error) {
	bufA := make([]byte, mirrorCompareBufferBytes)
	bufB := make([]byte, mirrorCompareBufferBytes)
	for {
		na, errA := io.ReadFull(a, bufA)
		nb, errB := io.ReadFull(b, bufB)
		if na != nb || !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		doneA, doneB := mirrorReadComplete(errA), mirrorReadComplete(errB)
		if errA != nil && !doneA {
			return false, errA
		}
		if errB != nil && !doneB {
			return false, errB
		}
		if doneA || doneB {
			return doneA && doneB, nil
		}
	}
}

func mirrorReadComplete(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func mirrorSourceWorktree(
	ctx context.Context,
	srcAbs, srcWorktree, dstWorktree string,
	srcRoot, dstRoot *os.Root,
	ignorer *mirrorIgnoreMatcher,
) (map[string]struct{}, error) {
	present := make(map[string]struct{})
	walkErr := fs.WalkDir(srcRoot.FS(), ".", func(p string, d fs.DirEntry, entryErr error) error {
		if entryErr != nil {
			return entryErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		skip, skipErr := shouldSkipMirrorEntry(ignorer, p, d)
		if skipErr != nil {
			return skipErr
		}
		if skip {
			return skipMirrorEntryResult(d)
		}
		present[p] = struct{}{}
		rel := filepath.FromSlash(p)
		switch {
		case d.IsDir():
			// The destination entry must become a real directory before any child is written.
			// MkdirAll alone would accept an existing symlink to a directory (for example a tracked
			// `alias -> .git`) and every later child write would follow it into `.git`, so the entry
			// is type-reconciled first. Reconciliation uses Lstat/RemoveAll, which never follow a
			// destination symlink.
			if err := reconcileDestinationEntry(dstRoot, rel, destWantsDir); err != nil {
				return err
			}
			return dstRoot.MkdirAll(rel, 0o755)
		case d.Type()&fs.ModeSymlink != 0:
			return mirrorWorktreeSymlink(srcAbs, srcRoot, dstRoot, p, rel)
		case d.Type().IsRegular():
			return mirrorWorktreeFile(srcRoot, dstRoot, p, rel)
		default:
			return fmt.Errorf("git worktree mirror: unsupported file type %s at %q", d.Type(), p)
		}
	})
	if walkErr != nil {
		return nil, fmt.Errorf("git worktree mirror %q -> %q: %w", srcWorktree, dstWorktree, walkErr)
	}
	return present, nil
}

func pruneMirrorDestination(
	srcWorktree, dstWorktree string,
	dstRoot *os.Root,
	present map[string]struct{},
	ignorer *mirrorIgnoreMatcher,
) error {
	stale := make([]string, 0)
	preserved := make(map[string]struct{})
	pruneErr := fs.WalkDir(dstRoot.FS(), ".", func(p string, d fs.DirEntry, entryErr error) error {
		if entryErr != nil {
			return entryErr
		}
		if p == "." {
			return nil
		}
		skip, skipErr := shouldSkipMirrorEntry(ignorer, p, d)
		if skipErr != nil {
			return skipErr
		}
		if skip {
			addMirrorPreservedPath(preserved, p)
			return skipMirrorEntryResult(d)
		}
		if _, ok := present[p]; !ok {
			stale = append(stale, p)
		}
		return nil
	})
	if pruneErr != nil {
		return fmt.Errorf("git worktree mirror %q -> %q: %w", srcWorktree, dstWorktree, pruneErr)
	}
	// WalkDir visits lexicographically, so reversing removes children before their parents. Remove
	// entries individually instead of RemoveAll so a directory still holding a skipped descendant is
	// never recursively deleted; its ancestors are preserved as well.
	slices.Reverse(stale)
	for _, p := range stale {
		if _, ok := preserved[p]; ok {
			continue
		}
		if err := dstRoot.Remove(filepath.FromSlash(p)); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("git worktree mirror %q -> %q: remove %q: %w", srcWorktree, dstWorktree, p, err)
		}
	}
	return nil
}

// addMirrorPreservedPath records a skipped path and every ancestor directory so pruning cannot
// remove a parent that still contains ignored or bookkeeping content.
func addMirrorPreservedPath(preserved map[string]struct{}, rel string) {
	for rel != "" && rel != "." && rel != "/" {
		preserved[rel] = struct{}{}
		rel = path.Dir(rel)
	}
}

// shouldSkipMirrorEntry reports whether a walk entry is excluded from mirroring and pruning. The
// hardcoded roots are always skipped; other entries are skipped only when ignored by the source
// .gitignore hierarchy and not protected by a tracked destination path.
func shouldSkipMirrorEntry(ignorer *mirrorIgnoreMatcher, p string, d fs.DirEntry) (bool, error) {
	if skipMirrorRoot(p) {
		return true, nil
	}
	return ignorer.shouldSkip(p, d.IsDir())
}

// skipMirrorEntryResult stops descending into skipped directories before their children can
// encounter irregular entries or unreadable contents.
func skipMirrorEntryResult(d fs.DirEntry) error {
	if d.IsDir() {
		return fs.SkipDir
	}
	return nil
}

// destEntryKind is the destination shape a mirror step requires at a given relative path.
type destEntryKind int

const (
	destWantsDir destEntryKind = iota
	destWantsFile
	destWantsSymlink
)

// reconcileDestinationEntry makes the destination entry at rel match want without ever following a
// destination symlink. A pre-existing entry of a different type is removed first, so ordinary
// source-side transitions (file -> directory, directory -> file, file -> symlink, symlink ->
// directory, ...) mirror correctly instead of failing with ENOTDIR or EEXIST.
//
// Removal uses RemoveAll on the Lstat result, so a symlink is unlinked rather than dereferenced.
func reconcileDestinationEntry(dstRoot *os.Root, rel string, want destEntryKind) error {
	fi, err := dstRoot.Lstat(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	switch want {
	case destWantsDir:
		if fi.IsDir() {
			return nil
		}
	case destWantsFile:
		if fi.Mode().IsRegular() {
			return nil
		}
	case destWantsSymlink:
		// A symlink is always recreated below; there is no valid pre-existing shape.
	}
	return dstRoot.RemoveAll(rel)
}

func mirrorWorktreeFile(srcRoot, dstRoot *os.Root, p, rel string) error {
	info, err := srcRoot.Lstat(p)
	if err != nil {
		return err
	}
	if err := reconcileDestinationEntry(dstRoot, rel, destWantsFile); err != nil {
		return err
	}
	in, err := srcRoot.Open(p)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := dstRoot.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, copyErr := io.Copy(out, in); copyErr != nil {
		_ = out.Close()
		return copyErr
	}
	if closeErr := out.Close(); closeErr != nil {
		return closeErr
	}
	// OpenFile keeps the mode of an existing file, so the source permissions are re-applied.
	if chmodErr := dstRoot.Chmod(rel, info.Mode().Perm()); chmodErr != nil {
		return chmodErr
	}
	return nil
}

func mirrorWorktreeSymlink(srcAbs string, srcRoot, dstRoot *os.Root, p, rel string) error {
	target, err := srcRoot.Readlink(p)
	if err != nil {
		return err
	}
	linkDir := filepath.Dir(filepath.Join(srcAbs, filepath.FromSlash(p)))
	resolved := target
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(linkDir, target)
	}
	evaluated, evalErr := filepath.EvalSymlinks(resolved)
	if evalErr != nil {
		return fmt.Errorf("git worktree mirror: symlink %q does not resolve inside the worktree: %w", filepath.FromSlash(p), evalErr)
	}
	if containsErr := ensureContained(srcAbs, evaluated); containsErr != nil {
		return fmt.Errorf("git worktree mirror: symlink %q escapes the worktree %q: target resolves to %q",
			filepath.FromSlash(p), srcAbs, evaluated)
	}
	linkTarget := target
	if filepath.IsAbs(linkTarget) {
		relative, relErr := filepath.Rel(linkDir, evaluated)
		if relErr != nil {
			return fmt.Errorf("git worktree mirror: rebase symlink %q: %w", filepath.FromSlash(p), relErr)
		}
		linkTarget = relative
	}
	if err := reconcileDestinationEntry(dstRoot, rel, destWantsSymlink); err != nil {
		return err
	}
	if symErr := dstRoot.Symlink(filepath.ToSlash(linkTarget), rel); symErr != nil {
		return fmt.Errorf("git worktree mirror: create symlink %q: %w", rel, symErr)
	}
	return nil
}

// FastForwardWorktree advances repoDir to the current HEAD of srcRepoDir without re-cloning:
// `git fetch --no-tags <fileURL> HEAD` followed by `git reset --hard FETCH_HEAD` and
// `git clean -fd`. Callers fall back to deleting and re-cloning when this fails, which is how a
// container-corrupted .git directory is repaired.
func (a *CLIAdapter) FastForwardWorktree(ctx context.Context, repoDir, srcRepoDir string) error {
	if strings.TrimSpace(repoDir) == "" || strings.TrimSpace(srcRepoDir) == "" {
		return errors.New("git fast-forward: repository and source directories are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	repoAbs, err := filepath.Abs(repoDir)
	if err != nil {
		return fmt.Errorf("git fast-forward: resolve repository %q: %w", repoDir, err)
	}
	srcAbs, err := filepath.Abs(srcRepoDir)
	if err != nil {
		return fmt.Errorf("git fast-forward: resolve source %q: %w", srcRepoDir, err)
	}
	if _, _, _, fetchErr := a.runGit(ctx, repoAbs, nil, nil, "fetch", "--no-tags", fileURLForPath(srcAbs), "HEAD"); fetchErr != nil {
		return fmt.Errorf("git fast-forward %q: fetch from %q: %w", repoDir, srcRepoDir, fetchErr)
	}
	if _, _, _, resetErr := a.runGit(ctx, repoAbs, nil, nil, "reset", "--hard", "FETCH_HEAD"); resetErr != nil {
		return fmt.Errorf("git fast-forward %q: reset to FETCH_HEAD: %w", repoDir, resetErr)
	}
	if _, _, _, cleanErr := a.runGit(ctx, repoAbs, nil, nil, "clean", "-fd"); cleanErr != nil {
		return fmt.Errorf("git fast-forward %q: clean: %w", repoDir, cleanErr)
	}
	return nil
}

// ResetHardClean discards every uncommitted change in repoDir, including untracked files and
// directories, leaving the worktree at its current HEAD.
func (a *CLIAdapter) ResetHardClean(ctx context.Context, repoDir string) error {
	if strings.TrimSpace(repoDir) == "" {
		return errors.New("git reset: repository directory is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	repoAbs, err := filepath.Abs(repoDir)
	if err != nil {
		return fmt.Errorf("git reset: resolve repository %q: %w", repoDir, err)
	}
	if _, _, _, resetErr := a.runGit(ctx, repoAbs, nil, nil, "reset", "--hard", "HEAD"); resetErr != nil {
		return fmt.Errorf("git reset %q: %w", repoDir, resetErr)
	}
	if _, _, _, cleanErr := a.runGit(ctx, repoAbs, nil, nil, "clean", "-fd"); cleanErr != nil {
		return fmt.Errorf("git reset %q: clean: %w", repoDir, cleanErr)
	}
	return nil
}
