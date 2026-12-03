package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
)

// hostQCStateDirs names the Work-phase state directories that must be replicated into the QC
// clone. They differ by runtime: a host Work phase keeps `.sofa/{artifacts,imports}` inside the
// workspace, while a container Work phase keeps them under the runner exec root.
type hostQCStateDirs struct {
	ArtifactsDir string
	ImportsDir   string
}

// hostQCWorkspace describes the disposable shallow clone that hosts the QC phase when the QC
// sandbox runs with `runtime = "host"`. The main workspace is never handed to QC.
type hostQCWorkspace struct {
	Round        int
	WorkspaceDir string
	ImportsDir   string
	ArtifactsDir string
	// Snapshot is the read-only baseline captured immediately after preparation, i.e. before any
	// gatekeeper or LLM QC session can observe or mutate the clone.
	Snapshot *hostWorkspaceSnapshot
	// SourceBaseline is the pre-QC identity of the Work state that is published afterwards: the
	// main workspace plus its artifact and import directories. Host QC cannot chroot, so a symlink
	// checked out by the clone can resolve back into the main workspace and let a gatekeeper or the
	// read-only QC session write through it. The baseline makes that write detectable before any
	// publication happens.
	SourceBaseline *hostQCSourceBaseline
}

// Root labels of the host-mounted trees a read-only QC round must not change. The frozen tamper
// message renders them as `<label>: <path>`.
const (
	hostQCWorkspaceRootLabel = "workspace"
	hostQCArtifactsRootLabel = "artifacts"
	hostQCImportsRootLabel   = "imports"
)

// hostQCSourceRoot is one watched directory of the Work state.
type hostQCSourceRoot struct {
	Label    string
	Dir      string
	Snapshot *hostWorkspaceSnapshot
}

// hostQCSourceBaseline is the ordered set of Work directories QC must not be able to change.
// Ordering is fixed (workspace, artifacts, imports) so the reported offender is deterministic.
type hostQCSourceBaseline struct {
	Roots []hostQCSourceRoot
}

type hostSnapshotKind uint8

const (
	hostEntryFile hostSnapshotKind = iota + 1
	hostEntryDir
	hostEntrySymlink
	hostEntryOther
)

// hostSnapshotEntry captures the tamper-relevant identity of one entry in the QC worktree.
type hostSnapshotEntry struct {
	Kind   hostSnapshotKind
	SHA256 string // regular files: content digest; symlinks: digest of the link target string
	Target string // symlinks: raw link target
	Mode   os.FileMode
}

// hostWorkspaceSnapshot is a deterministic digest of a QC workspace worktree.
type hostWorkspaceSnapshot struct {
	Entries map[string]hostSnapshotEntry
}

// prepareHostQCWorkspace builds the isolated QC workspace for a nesting-disabled run:
//
//   - <execRoot>/qc-workspace-r<n> is a `git clone --depth=1 --no-local` of the main workspace;
//   - uncommitted add/modify/delete changes are synced so QC sees exactly what the agent produced;
//   - the Work-phase artifact and import directories are copied so QC reads the same state that
//     will be published, regardless of whether Work ran on the host or in a container;
//   - `/.sofa/` is appended to the clone's `.git/info/exclude`;
//   - the read-only baseline snapshot is captured before any QC step runs.
//
// Container Work phases do not use this clone: the shared epoch container has exactly one workspace
// mount, so QC audits that workspace in place and is guarded by containerQCWorkspace snapshots.
//
// The Work state itself (workspace, artifacts, imports) is snapshotted before the clone is created
// so a later verification can prove QC never wrote back into it.
func (r *WorkerRunner) prepareHostQCWorkspace(ctx context.Context, execRoot, workspaceDir string, state hostQCStateDirs, round int) (*hostQCWorkspace, error) {
	gitHelper, err := hostWorkspaceGitFor(r.deps.GitAdapter)
	if err != nil {
		return nil, err
	}
	sourceBaseline, err := captureHostQCSourceBaseline(workspaceDir, state)
	if err != nil {
		return nil, fmt.Errorf("worker runner: prepare host qc workspace round %d: %w", round, err)
	}
	qcDir := filepath.Join(execRoot, fmt.Sprintf(qcWorkspaceDirFormat, round))
	if err := os.RemoveAll(qcDir); err != nil {
		return nil, fmt.Errorf("worker runner: prepare host qc workspace round %d: %w", round, err)
	}
	if err := gitHelper.CloneShallowSnapshot(ctx, workspaceDir, qcDir); err != nil {
		return nil, fmt.Errorf("worker runner: prepare host qc workspace round %d: %w", round, err)
	}
	if err := gitHelper.SyncWorktreeChanges(ctx, workspaceDir, qcDir); err != nil {
		return nil, fmt.Errorf("worker runner: prepare host qc workspace round %d: %w", round, err)
	}
	return r.finishHostQCWorkspace(ctx, gitHelper, qcDir, state, round, sourceBaseline)
}

// finishHostQCWorkspace applies the parts of host QC preparation that are identical regardless of
// which clone strategy produced qcDir: state replication, the `.sofa` exclusion, and the read-only
// tamper snapshot.
func (r *WorkerRunner) finishHostQCWorkspace(ctx context.Context, gitHelper hostWorkspaceGit, qcDir string, state hostQCStateDirs, round int, sourceBaseline *hostQCSourceBaseline) (*hostQCWorkspace, error) {
	qcWS := &hostQCWorkspace{
		Round:          round,
		WorkspaceDir:   qcDir,
		ImportsDir:     filepath.Join(qcDir, filepath.FromSlash(workerspec.HostImportsRoot)),
		ArtifactsDir:   filepath.Join(qcDir, filepath.FromSlash(workerspec.HostArtifactsRoot)),
		SourceBaseline: sourceBaseline,
	}
	for _, pair := range []struct{ src, dest string }{
		{state.ArtifactsDir, qcWS.ArtifactsDir},
		{state.ImportsDir, qcWS.ImportsDir},
	} {
		if err := copyHostStateDir(pair.src, pair.dest); err != nil {
			return nil, fmt.Errorf("worker runner: prepare host qc workspace round %d: %w", round, err)
		}
	}
	if err := gitHelper.EnsureSofaExclude(ctx, qcDir); err != nil {
		return nil, fmt.Errorf("worker runner: prepare host qc workspace round %d: %w", round, err)
	}
	snapshot, err := snapshotHostWorkspace(qcDir)
	if err != nil {
		return nil, fmt.Errorf("worker runner: prepare host qc workspace round %d: %w", round, err)
	}
	qcWS.Snapshot = snapshot
	return qcWS, nil
}

// verifyUnchanged reports the frozen tamper error when the clone no longer matches the baseline
// captured during preparation.
func (w *hostQCWorkspace) verifyUnchanged() error {
	if w == nil || w.Snapshot == nil {
		return nil
	}
	return verifyHostWorkspaceUnchanged(w.Snapshot, w.WorkspaceDir, w.Round)
}

// verifySourceUnchanged reports the frozen error when QC changed any Work state that is published
// afterwards. A tracked symlink checked out into the clone can resolve back into the main
// workspace, so clone-only verification is not sufficient.
func (w *hostQCWorkspace) verifySourceUnchanged() error {
	if w == nil || w.SourceBaseline == nil {
		return nil
	}
	for _, root := range w.SourceBaseline.Roots {
		current, err := snapshotHostWorkspace(root.Dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf(
					"worker runner: qc mutated the work workspace during read-only QC round %d: %s: .",
					w.Round, root.Label)
			}
			return err
		}
		offender, changed := firstHostSnapshotOffender(root.Snapshot, current)
		if !changed {
			continue
		}
		return fmt.Errorf(
			"worker runner: qc mutated the work workspace during read-only QC round %d: %s: %s",
			w.Round, root.Label, offender)
	}
	return nil
}

// verifyIsolation verifies every isolation invariant host QC relies on: the disposable clone is
// untouched and the Work state that will be published is untouched.
func (w *hostQCWorkspace) verifyIsolation() error {
	if err := w.verifyUnchanged(); err != nil {
		return err
	}
	return w.verifySourceUnchanged()
}

// captureHostQCSourceBaseline snapshots the Work workspace and the artifact/import directories it
// will publish. Duplicate directories are snapshotted once, keeping the first (workspace) label.
func captureHostQCSourceBaseline(workspaceDir string, state hostQCStateDirs) (*hostQCSourceBaseline, error) {
	baseline := &hostQCSourceBaseline{}
	for _, candidate := range []hostQCSourceRoot{
		{Label: hostQCWorkspaceRootLabel, Dir: workspaceDir},
		{Label: hostQCArtifactsRootLabel, Dir: state.ArtifactsDir},
		{Label: hostQCImportsRootLabel, Dir: state.ImportsDir},
	} {
		cleaned := filepath.Clean(candidate.Dir)
		if cleaned == "" || cleaned == "." {
			continue
		}
		duplicate := false
		for _, seen := range baseline.Roots {
			if filepath.Clean(seen.Dir) == cleaned {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		snapshot, err := snapshotHostWorkspace(cleaned)
		if err != nil {
			return nil, err
		}
		candidate.Dir = cleaned
		candidate.Snapshot = snapshot
		baseline.Roots = append(baseline.Roots, candidate)
	}
	return baseline, nil
}

// copyHostStateDir copies a state directory into the clone. A missing source is an error rather
// than an empty destination, because QC must inspect the state that Work actually produced.
func copyHostStateDir(src, dest string) error {
	info, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("qc state source directory %q does not exist", src)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("state path %q is not a directory", src)
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return relErr
		}
		target := filepath.Join(dest, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("state path %q must not be a symlink", path)
		}
		info, statErr := entry.Info()
		if statErr != nil {
			return statErr
		}
		return copyHostFile(path, target, info.Mode().Perm())
	})
}

// copyHostFile copies a regular file preserving its permission bits.
func copyHostFile(src, dest string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dest, mode)
}

// snapshotHostWorkspace records the type, identity and permission bits of every entry in the
// worktree below root. Only the root Git metadata directory is excluded; a nested `.git` directory
// inside the worktree (for example below `.sofa/artifacts`) is ordinary auditable content.
//
// Symlinks are recorded by their link target string and are never dereferenced.
func snapshotHostWorkspace(root string) (*hostWorkspaceSnapshot, error) {
	snap := &hostWorkspaceSnapshot{Entries: map[string]hostSnapshotEntry{}}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}
		key := filepath.ToSlash(rel)
		if key == ".git" && entry.IsDir() {
			return filepath.SkipDir
		}
		switch {
		case entry.Type()&os.ModeSymlink != 0:
			target, linkErr := os.Readlink(path)
			if linkErr != nil {
				return linkErr
			}
			snap.Entries[key] = hostSnapshotEntry{
				Kind:   hostEntrySymlink,
				SHA256: digestString(target),
				Target: target,
			}
			return nil
		case entry.IsDir():
			info, infoErr := entry.Info()
			if infoErr != nil {
				return infoErr
			}
			snap.Entries[key] = hostSnapshotEntry{Kind: hostEntryDir, Mode: info.Mode().Perm()}
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		if !info.Mode().IsRegular() {
			snap.Entries[key] = hostSnapshotEntry{Kind: hostEntryOther, Mode: info.Mode().Perm()}
			return nil
		}
		sum, sumErr := digestHostFile(path)
		if sumErr != nil {
			return sumErr
		}
		snap.Entries[key] = hostSnapshotEntry{Kind: hostEntryFile, SHA256: sum, Mode: info.Mode().Perm()}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

func digestString(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func digestHostFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// verifyHostWorkspaceUnchanged compares the current worktree with the baseline and reports the
// lexicographically smallest offending path so failures are deterministic.
func verifyHostWorkspaceUnchanged(before *hostWorkspaceSnapshot, root string, round int) error {
	after, err := snapshotHostWorkspace(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("worker runner: qc workspace tampered during read-only QC round %d: .", round)
		}
		return err
	}
	offender, changed := firstHostSnapshotOffender(before, after)
	if !changed {
		return nil
	}
	return fmt.Errorf("worker runner: qc workspace tampered during read-only QC round %d: %s", round, offender)
}

// firstHostSnapshotOffender returns the lexicographically smallest entry that was added, removed or
// modified between two snapshots, so tamper reports are deterministic.
func firstHostSnapshotOffender(before, after *hostWorkspaceSnapshot) (string, bool) {
	if before == nil {
		return "", false
	}
	var offenders []string
	for rel, want := range before.Entries {
		got, ok := after.Entries[rel]
		if !ok || got != want {
			offenders = append(offenders, rel)
		}
	}
	for rel := range after.Entries {
		if _, ok := before.Entries[rel]; !ok {
			offenders = append(offenders, rel)
		}
	}
	if len(offenders) == 0 {
		return "", false
	}
	sort.Strings(offenders)
	return offenders[0], true
}

// containerQCWorkspace guards a container-mode read-only QC round. A container-mode node audits the
// shared node workspace in place instead of a disposable clone, because every session of the epoch
// execs into the same container. The guard therefore snapshots the host-mounted trees the QC round
// can reach - the node workspace plus the artifact and import directories - before the round runs
// and compares them afterwards, so a gatekeeper or QC session that writes through the mount is
// rejected before anything is published.
type containerQCWorkspace struct {
	Round        int
	WorkspaceDir string
	State        hostQCStateDirs
	Baseline     *hostQCSourceBaseline
}

// captureContainerQCGuard snapshots the container-mode QC window. A nil target (host runtime) or nil
// guard verifies nothing, so host-runtime nodes keep using hostQCWorkspace.
func captureContainerQCGuard(target *NodeContainerTarget, workspaceDir string, state hostQCStateDirs, round int) (*containerQCWorkspace, error) {
	if target == nil {
		return nil, nil
	}
	baseline, err := captureHostQCSourceBaseline(workspaceDir, state)
	if err != nil {
		return nil, fmt.Errorf("worker runner: snapshot container qc round %d: %w", round, err)
	}
	return &containerQCWorkspace{
		Round:        round,
		WorkspaceDir: workspaceDir,
		State:        state,
		Baseline:     baseline,
	}, nil
}

// verify reports the frozen tamper error when the shared workspace, the artifact directory or the
// import directory changed during the guarded window.
func (w *containerQCWorkspace) verify() error {
	if w == nil || w.Baseline == nil {
		return nil
	}
	for _, root := range w.Baseline.Roots {
		current, err := snapshotHostWorkspace(root.Dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("worker runner: qc workspace tampered during read-only QC round %d: %s: .", w.Round, root.Label)
			}
			return err
		}
		offender, changed := firstHostSnapshotOffender(root.Snapshot, current)
		if !changed {
			continue
		}
		return fmt.Errorf("worker runner: qc workspace tampered during read-only QC round %d: %s: %s", w.Round, root.Label, offender)
	}
	return nil
}
