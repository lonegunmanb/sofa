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
	"strings"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

// hostQCStateDirs names the Work-phase state directories that must be replicated into the QC
// clone. They differ by runtime: a host Work phase keeps `.sofa/{artifacts,imports}` inside the
// workspace, while a container Work phase keeps them under the runner exec root.
type hostQCStateDirs struct {
	ArtifactsDir string
	ImportsDir   string
	// QCReprosDir, when non-empty, adds /.sofa/qc-repros to the container read-only tamper guard
	// for non-QC phases (Gatekeeper, Negotiation, DuoReview Experts). Ordinary QC audit rounds
	// leave it empty so QC can write new repro files.
	QCReprosDir string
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
	hostQCReprosRootLabel    = "qc-repros"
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
	// Root records the identity of the snapshot root itself. It is only populated for the
	// container-mode protected roots, where mutating or removing the root is fatal even when every
	// entry below it stays the same.
	Root *hostSnapshotEntry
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
// hostQCWorkspaceDirName keeps the frozen QC clone name and derives per-role clone names for the
// concurrent duo_review experts, so expert1 and expert2 can never share one workspace.
func hostQCWorkspaceDirName(role string, round int) string {
	role = strings.TrimSpace(role)
	if role == "" || role == "qc" {
		return fmt.Sprintf(qcWorkspaceDirFormat, round)
	}
	return fmt.Sprintf("%s-workspace-r%d", role, round)
}

func (r *WorkerRunner) prepareHostQCWorkspace(ctx context.Context, execRoot, role, workspaceDir string, state hostQCStateDirs, round int) (*hostQCWorkspace, error) {
	gitHelper, err := hostWorkspaceGitFor(r.deps.GitAdapter)
	if err != nil {
		return nil, err
	}
	sourceBaseline, err := captureHostQCSourceBaseline(workspaceDir, state)
	if err != nil {
		return nil, fmt.Errorf("worker runner: prepare host qc workspace round %d: %w", round, err)
	}
	qcDir := filepath.Join(execRoot, hostQCWorkspaceDirName(role, round))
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
					"worker runner: qc mutated the work workspace during read-only QC round %d: %s",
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
	return captureHostQCSourceRoots([]hostQCSourceRoot{
		{Label: hostQCWorkspaceRootLabel, Dir: workspaceDir},
		{Label: hostQCArtifactsRootLabel, Dir: state.ArtifactsDir},
		{Label: hostQCImportsRootLabel, Dir: state.ImportsDir},
	}, false)
}

// captureHostQCSourceRoots snapshots an ordered candidate set, skipping empty and duplicate
// directories so a state directory nested inside the workspace is never watched twice.
//
// withRootMetadata additionally records each root's own type and permission bits. Container QC uses
// it for the protected artifact/import roots: a chmod of the root, or replacing an empty root with a
// differently typed empty node, leaves every descendant entry identical but is still tampering.
func captureHostQCSourceRoots(candidates []hostQCSourceRoot, withRootMetadata bool) (*hostQCSourceBaseline, error) {
	baseline := &hostQCSourceBaseline{}
	for _, candidate := range candidates {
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
		if withRootMetadata {
			rootEntry, rootErr := hostRootSnapshotEntry(cleaned)
			if rootErr != nil {
				return nil, rootErr
			}
			snapshot.Root = &rootEntry
		}
		candidate.Dir = cleaned
		candidate.Snapshot = snapshot
		baseline.Roots = append(baseline.Roots, candidate)
	}
	return baseline, nil
}

// hostRootSnapshotEntry records the type, content identity and permission bits of one protected root
// itself, never dereferencing a symlink.
func hostRootSnapshotEntry(dir string) (hostSnapshotEntry, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return hostSnapshotEntry{}, err
	}
	mode := info.Mode()
	switch {
	case mode&os.ModeSymlink != 0:
		target, linkErr := os.Readlink(dir)
		if linkErr != nil {
			return hostSnapshotEntry{}, linkErr
		}
		return hostSnapshotEntry{Kind: hostEntrySymlink, SHA256: digestString(target), Target: target}, nil
	case mode.IsDir():
		return hostSnapshotEntry{Kind: hostEntryDir, Mode: mode.Perm()}, nil
	case mode.IsRegular():
		sum, sumErr := digestHostFile(dir)
		if sumErr != nil {
			return hostSnapshotEntry{}, sumErr
		}
		return hostSnapshotEntry{Kind: hostEntryFile, SHA256: sum, Mode: mode.Perm()}, nil
	default:
		return hostSnapshotEntry{Kind: hostEntryOther, Mode: mode.Perm()}, nil
	}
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
	in, err := os.Open(src) //nolint:gosec // G304: src is walked from a validated state/snapshot root
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) //nolint:gosec // G304: dest is derived from a trusted clone destination root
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
	f, err := os.Open(path) //nolint:gosec // G304: path is walked from the validated host workspace root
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
			return fmt.Errorf("worker runner: qc workspace tampered during read-only QC round %d", round)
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

// qcWorkspaceRestorer is the narrow consumer boundary the container QC guard needs to roll a dirty
// audited workspace back to its pre-round state. The runner never execs Git itself; the host-side
// implementation lives in internal/git.
type qcWorkspaceRestorer interface {
	// CommitQCBoundary materializes the exact pre-round worktree and returns its restore anchor.
	CommitQCBoundary(ctx context.Context, workspaceDir string, round int) (git.QCBoundary, error)
	// RestoreWorkspaceToCommit resets the workspace to boundary.Anchor, preserving ignored caches,
	// rewinds HEAD to boundary.PreHead, and returns the reverted workspace-relative paths.
	RestoreWorkspaceToCommit(ctx context.Context, workspaceDir string, boundary git.QCBoundary) ([]string, error)
}

// errQCRestoreUnavailable reports a node whose Git adapter cannot restore the audited workspace. The
// guard still verifies the protected roots, and the missing restore is reported as a C7 warning so a
// silent skip can never look like a clean window.
var errQCRestoreUnavailable = errors.New("git adapter does not support container qc workspace restore")

// qcWorkspaceRestorerFor returns the restore surface of adapter, or nil when the adapter cannot
// restore (host-only fakes and pre-restore implementations).
func qcWorkspaceRestorerFor(adapter git.Adapter) qcWorkspaceRestorer {
	if adapter == nil {
		return nil
	}
	restorer, ok := adapter.(qcWorkspaceRestorer)
	if !ok {
		return nil
	}
	return restorer
}

// containerQCWorkspace guards a container-mode audited QC window. A container-mode node audits the
// shared node workspace in place instead of a disposable clone, because every session of the epoch
// execs into the same container. Two different rules apply to the trees the round can reach:
//
//   - the artifact and import directories are measurement state: any change there is tampering and
//     fails the node with the frozen error;
//   - the workspace is a worktree whose tooling legitimately writes `.gitignore`d build and test
//     caches, so its mutations are never fatal: the host restore rolls tracked edits and untracked
//     source files back to the pre-round QC boundary commit and only warns.
type containerQCWorkspace struct {
	Round        int
	WorkspaceDir string
	State        hostQCStateDirs
	// Baseline covers the artifact and import roots only; the workspace is restored, not compared.
	Baseline *hostQCSourceBaseline
	// Boundary is the pre-round restore anchor. It preserves the exact pre-round worktree, including
	// uncommitted Work changes, and keeps the synthetic boundary commit out of published history.
	Boundary git.QCBoundary
	// Restorer performs the host-side restore. Nil disables the restore (no Git restore surface).
	Restorer qcWorkspaceRestorer
	// BoundaryErr records why no restore anchor could be materialized. It is never fatal, but it is
	// always reported: the window ran without a trusted restore target.
	BoundaryErr error
	// StrictWorkspace, when set, additionally makes the workspace itself a fatal comparison. Only
	// the read-only duo_review experts enable it: ordinary QC keeps restoring workspace writes.
	StrictWorkspace *hostWorkspaceSnapshot
}

// captureContainerQCGuard captures the container-mode QC window. A nil target (host runtime) or nil
// guard verifies nothing, so host-runtime nodes keep using hostQCWorkspace. The boundary commit runs
// before the round so the restore target describes exactly the state the round is about to audit.
func captureContainerQCGuard(target *NodeContainerTarget, workspaceDir string, state hostQCStateDirs, round int, restorer qcWorkspaceRestorer) (*containerQCWorkspace, error) {
	if target == nil {
		return nil, nil
	}
	roots := []hostQCSourceRoot{
		{Label: hostQCArtifactsRootLabel, Dir: state.ArtifactsDir},
		{Label: hostQCImportsRootLabel, Dir: state.ImportsDir},
	}
	if strings.TrimSpace(state.QCReprosDir) != "" {
		roots = append(roots, hostQCSourceRoot{Label: hostQCReprosRootLabel, Dir: state.QCReprosDir})
	}
	baseline, err := captureHostQCSourceRoots(roots, true)
	if err != nil {
		return nil, fmt.Errorf("worker runner: snapshot container qc round %d: %w", round, err)
	}
	guard := &containerQCWorkspace{
		Round:        round,
		WorkspaceDir: workspaceDir,
		State:        state,
		Baseline:     baseline,
		Restorer:     restorer,
	}
	if restorer == nil {
		guard.BoundaryErr = errQCRestoreUnavailable
		return guard, nil
	}
	boundary, boundaryErr := restorer.CommitQCBoundary(context.Background(), workspaceDir, round)
	if boundaryErr != nil {
		// A node must never fail because the reset anchor could not be materialized.
		guard.BoundaryErr = boundaryErr
		return guard, nil //nolint:nilerr // reset-anchor failure is recorded for the non-fatal restore path
	}
	if boundary.Empty() {
		guard.BoundaryErr = errors.New("git qc boundary commit: no restore anchor returned")
		return guard, nil
	}
	guard.Boundary = boundary
	return guard, nil
}

// captureStrictWorkspace enables the expert-only fatal workspace comparison.
func (w *containerQCWorkspace) captureStrictWorkspace() error {
	if w == nil {
		return nil
	}
	snapshot, err := snapshotHostWorkspace(w.WorkspaceDir)
	if err != nil {
		return fmt.Errorf("worker runner: snapshot container qc workspace round %d: %w", w.Round, err)
	}
	w.StrictWorkspace = snapshot
	return nil
}

// verifyStrict is verify plus a fatal workspace comparison, used only for read-only experts. Any
// write, create or delete inside the audited workspace fails the node instead of being restored.
func (w *containerQCWorkspace) verifyStrict() error {
	if err := w.verify(); err != nil {
		return err
	}
	if w == nil || w.StrictWorkspace == nil {
		return nil
	}
	return verifyHostWorkspaceUnchanged(w.StrictWorkspace, w.WorkspaceDir, w.Round)
}

// verify reports the frozen tamper error when the artifact or import directory changed during the
// guarded window. It never reports on the workspace: workspace mutations are restored instead.
func (w *containerQCWorkspace) verify() error {
	if w == nil || w.Baseline == nil {
		return nil
	}
	for _, root := range w.Baseline.Roots {
		current, err := snapshotHostWorkspace(root.Dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("worker runner: qc workspace tampered during read-only QC round %d: %s", w.Round, root.Label)
			}
			return err
		}
		if root.Snapshot != nil && root.Snapshot.Root != nil {
			currentRoot, rootErr := hostRootSnapshotEntry(root.Dir)
			if rootErr != nil {
				if errors.Is(rootErr, os.ErrNotExist) {
					return fmt.Errorf("worker runner: qc workspace tampered during read-only QC round %d: %s", w.Round, root.Label)
				}
				return rootErr
			}
			if currentRoot != *root.Snapshot.Root {
				return fmt.Errorf("worker runner: qc workspace tampered during read-only QC round %d: %s", w.Round, root.Label)
			}
		}
		offender, changed := firstHostSnapshotOffender(root.Snapshot, current)
		if !changed {
			continue
		}
		return fmt.Errorf("worker runner: qc workspace tampered during read-only QC round %d: %s: %s", w.Round, root.Label, offender)
	}
	return nil
}

// qcReprosGuard enforces host-side read-only immutability of a node's qc-repros directory across
// non-QC phases (Work, Gatekeeper, Negotiation, DuoReview Experts) in both shared-container and
// host modes.
type qcReprosGuard struct {
	dir      string
	phase    string
	snapshot *hostWorkspaceSnapshot
}

func captureQCReprosGuard(dir, phase string) (*qcReprosGuard, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil, nil
	}
	if _, err := os.Lstat(trimmed); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	snap, err := snapshotHostWorkspace(trimmed)
	if err != nil {
		return nil, fmt.Errorf("worker runner: snapshot qc-repros before %s: %w", phase, err)
	}
	return &qcReprosGuard{
		dir:      trimmed,
		phase:    phase,
		snapshot: snap,
	}, nil
}

func (g *qcReprosGuard) verify() error {
	if g == nil || g.snapshot == nil {
		return nil
	}
	current, err := snapshotHostWorkspace(g.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("worker runner: qc-repros tampered during %s: directory removed", g.phase)
		}
		return err
	}
	offender, changed := firstHostSnapshotOffender(g.snapshot, current)
	if !changed {
		return nil
	}
	return fmt.Errorf("worker runner: qc-repros tampered during %s: %s", g.phase, offender)
}

// qcRestoreTimeout bounds one host-side workspace restore so a stuck Git command can never hang the
// node teardown.
const qcRestoreTimeout = 2 * time.Minute

// qcRestoreContext detaches the audited-window cleanup from the node context: a cancelled or stalled
// round must still get its workspace restored before the next phase publishes anything.
func qcRestoreContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), qcRestoreTimeout)
}

// containerQCRestoreWarningKind labels the non-fatal restore warnings emitted through the session
// warning channel.
const containerQCRestoreWarningKind = "container_qc_workspace_restore"

// qcRestoreOutcome reports what one container-mode window restore achieved.
type qcRestoreOutcome struct {
	// Restored lists the workspace-relative paths the host rolled back.
	Restored []string
	// Failed reports that the workspace was not rolled back: the boundary commit, the restore
	// surface or the restore itself was unavailable. It is always accompanied by one C7 warning and
	// never fails the node.
	Failed bool
}

// restoreWorkspace rolls the audited workspace back to the pre-round QC boundary commit and returns
// the restore outcome. Workspace mutations are never fatal: a failed or unavailable restore only
// warns, because ignored build and test caches, and even a wrong-epoch worktree, must not kill a
// healthy node. Every unavailable or failed path emits exactly one C7 warning, so a skipped restore
// can never be mistaken for a clean window.
func (w *containerQCWorkspace) restoreWorkspace(ctx context.Context, round int, warn func(kind, text string)) qcRestoreOutcome {
	if w == nil {
		return qcRestoreOutcome{}
	}
	failed := func(err error) qcRestoreOutcome {
		emitQCWorkspaceWarning(warn, fmt.Sprintf("worker runner: container qc round %d: restore workspace failed: %v", round, err))
		return qcRestoreOutcome{Failed: true}
	}
	if w.BoundaryErr != nil {
		return failed(w.BoundaryErr)
	}
	if w.Restorer == nil {
		return failed(errQCRestoreUnavailable)
	}
	if w.Boundary.Empty() {
		return failed(errors.New("git qc boundary commit: no restore anchor returned"))
	}
	restoreCtx, cancel := qcRestoreContext(ctx)
	defer cancel()
	restored, err := w.Restorer.RestoreWorkspaceToCommit(restoreCtx, w.WorkspaceDir, w.Boundary)
	if err != nil {
		return failed(err)
	}
	emitRestoredWorkspaceWarning(round, restored, warn)
	return qcRestoreOutcome{Restored: restored}
}

// emitRestoredWorkspaceWarning reports exactly one warning listing the reverted paths, sorted and
// de-duplicated, so the operator sees what the QC round touched without failing the node.
func emitRestoredWorkspaceWarning(round int, restored []string, warn func(kind, text string)) {
	if len(restored) == 0 {
		return
	}
	paths := make([]string, 0, len(restored))
	seen := make(map[string]struct{}, len(restored))
	for _, path := range restored {
		if _, dup := seen[path]; dup {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	emitQCWorkspaceWarning(warn, fmt.Sprintf("worker runner: container qc round %d restored workspace changes: %s", round, strings.Join(paths, ", ")))
}

func emitQCWorkspaceWarning(warn func(kind, text string), text string) {
	if warn == nil {
		return
	}
	warn(containerQCRestoreWarningKind, text)
}

// qcWorkspaceWarnFunc adapts a node execution request to the non-fatal QC restore warning sink. The
// text is emitted verbatim as a session warning so the operator sees who was reverted without the
// node failing.
func qcWorkspaceWarnFunc(req NodeExecutionRequest) func(kind, text string) {
	return func(_ string, text string) {
		if req.OnEvent == nil || strings.TrimSpace(text) == "" {
			return
		}
		req.OnEvent(harnessruntime.Event{
			TimestampUnixNano: time.Now().UnixNano(),
			Kind:              harnessruntime.EventSessionWarning,
			ErrorMessage:      text,
		})
	}
}
