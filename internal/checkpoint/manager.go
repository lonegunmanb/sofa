package checkpoint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
)

// ManagerConfig configures a checkpoint Manager for a single node execution identity.
type ManagerConfig struct {
	RunID       string
	NodeAddr    string
	RepoURL     string
	Auth        git.AuthConfig
	StateStore  NodeStateStore
	GitAdapter  git.Adapter
	BlobStore   blob.Store
	ArtifactSvc *artifact.Service
	// QCReprosDir is the optional per-node host directory backing /.sofa/qc-repros. When non-empty,
	// SaveCheckpoint snapshots its contents into BlobStore (if non-empty) and recovery restores
	// QCReprosSnapshot back into this directory. Legacy checkpoints without QCReprosSnapshot load
	// cleanly with no error.
	QCReprosDir string
}

// RecoveryResult describes a three-way-aligned checkpoint restored onto a new machine/epoch.
type RecoveryResult struct {
	Record               CheckpointRecord
	NewCheckpointBranch  string
	ChronologicalDiaries []CheckpointRecord
	DiaryPromptContext   string
}

// Manager orchestrates epoch-scoped two-phase checkpoint persistence and aligned cross-machine recovery.
type Manager struct {
	runID       string
	nodeAddr    string
	repoURL     string
	auth        git.AuthConfig
	stateStore  NodeStateStore
	gitAdapter  git.Adapter
	blobStore   blob.Store
	snapshots   *nibcheckpoint.SnapshotStore
	qcReprosDir string

	mu               sync.Mutex
	registeredEpochs map[uint64]string
}

// NewManager validates cfg and constructs a checkpoint Manager.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	if strings.TrimSpace(cfg.RunID) == "" {
		return nil, errors.New("checkpoint: run_id is required")
	}
	if strings.TrimSpace(cfg.NodeAddr) == "" {
		return nil, errors.New("checkpoint: node_addr is required")
	}
	if strings.TrimSpace(cfg.RepoURL) == "" {
		return nil, errors.New("checkpoint: repo_url is required")
	}
	if cfg.StateStore == nil {
		return nil, errors.New("checkpoint: state_store is required")
	}
	if cfg.GitAdapter == nil {
		return nil, errors.New("checkpoint: git_adapter is required")
	}
	if cfg.BlobStore == nil {
		return nil, errors.New("checkpoint: blob_store is required")
	}
	artSvc := cfg.ArtifactSvc
	if artSvc == nil {
		artSvc = artifact.NewService(cfg.BlobStore, artifact.ServiceOptions{})
	}
	return &Manager{
		runID:            strings.TrimSpace(cfg.RunID),
		nodeAddr:         strings.TrimSpace(cfg.NodeAddr),
		repoURL:          strings.TrimSpace(cfg.RepoURL),
		auth:             cfg.Auth,
		stateStore:       cfg.StateStore,
		gitAdapter:       cfg.GitAdapter,
		blobStore:        cfg.BlobStore,
		snapshots:        nibcheckpoint.NewSnapshotStoreWithService(artSvc),
		qcReprosDir:      strings.TrimSpace(cfg.QCReprosDir),
		registeredEpochs: make(map[uint64]string),
	}, nil
}

// SaveCheckpoint executes the three-phase epoch-fenced checkpoint save protocol:
// pre-check writable_paths -> idempotent epoch branch registration -> Phase 1 pending diary ->
// Phase 2 Git commit/push + AppendFinalSHA + non-Git artifacts snapshot -> Phase 3 alignment verification + CompleteCheckpoint.
func (m *Manager) SaveCheckpoint(
	ctx context.Context,
	epoch uint64,
	workspaceDir string,
	artifactsDir string,
	writablePaths []string,
	diary session.DiaryInput,
) (CheckpointRecord, error) {
	if err := validateSaveCheckpointInput(ctx, epoch, workspaceDir, diary); err != nil {
		return CheckpointRecord{}, err
	}

	// Pre-check: never commit or record checkpoints with unauthorized workspace modifications or a
	// workspace the pre-stage guard rejects. Both run before BeginCheckpoint, so a rejected
	// workspace leaves zero PENDING checkpoint records behind.
	initialSHA, err := m.precheckCheckpoint(ctx, workspaceDir, writablePaths)
	if err != nil {
		return CheckpointRecord{}, err
	}

	ckptBranch := git.CheckpointBranchName(m.runID, m.nodeAddr, epoch)
	if err := m.ensureEpochBranchRegistered(ctx, epoch, ckptBranch, initialSHA); err != nil {
		return CheckpointRecord{}, err
	}

	// Phase 1: Persist StatusPending diary with initialSHA before mutating remote branch.
	seq, err := m.stateStore.BeginCheckpoint(ctx, epoch, ckptBranch, initialSHA, diary)
	if err != nil {
		return CheckpointRecord{}, err
	}

	// Phase 2: Commit (if dirty) and push to e<epoch>, append new FinalSHA if changed, and snapshot /.sofa/artifacts & /.sofa/qc-repros.
	commitMsg := formatCheckpointCommitMessage(m.runID, m.nodeAddr, epoch, seq, diary)
	finalSHA, artifactsSnap, qcReprosSnap, err := m.commitAndSnapshotCheckpoint(
		ctx, epoch, workspaceDir, artifactsDir, ckptBranch, initialSHA, seq, commitMsg,
	)
	if err != nil {
		return CheckpointRecord{}, err
	}

	// Phase 3: Three-way alignment verification (Git remote branch + BlobStore + epoch fence).
	if err := m.verifyAndCompleteCheckpoint(ctx, epoch, seq, ckptBranch, finalSHA, artifactsSnap, qcReprosSnap); err != nil {
		return CheckpointRecord{}, err
	}

	baseSHA := m.resolveCheckpointBaseSHA(ctx, epoch, seq, ckptBranch, initialSHA)
	return CheckpointRecord{
		Seq:               seq,
		Epoch:             epoch,
		Branch:            ckptBranch,
		BaseSHA:           baseSHA,
		InitialSHA:        initialSHA,
		FinalSHA:          finalSHA,
		ArtifactsSnapshot: cloneObjectMeta(artifactsSnap),
		QCReprosSnapshot:  cloneObjectMeta(qcReprosSnap),
		Diary:             cloneDiaryInput(diary),
		Status:            StatusComplete,
	}, nil
}

func (m *Manager) resolveCheckpointBaseSHA(ctx context.Context, epoch, seq uint64, branch, fallback string) string {
	records, err := m.stateStore.ListCheckpoints(ctx)
	if err == nil {
		for _, rec := range records {
			if rec.Seq == seq && git.IsValidCommitSHA(rec.BaseSHA) {
				return rec.BaseSHA
			}
		}
		for _, rec := range records {
			if rec.Epoch == epoch && rec.Branch == branch && git.IsValidCommitSHA(rec.BaseSHA) {
				return rec.BaseSHA
			}
		}
	}
	return fallback
}

func validateSaveCheckpointInput(ctx context.Context, epoch uint64, workspaceDir string, diary session.DiaryInput) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if epoch == 0 {
		return errors.New("checkpoint: epoch must be greater than 0")
	}
	if strings.TrimSpace(workspaceDir) == "" {
		return errors.New("checkpoint: workspace_dir is required")
	}
	return diary.Validate()
}

func (m *Manager) precheckCheckpoint(ctx context.Context, workspaceDir string, writablePaths []string) (string, error) {
	changed, err := m.gitAdapter.StatusPaths(ctx, workspaceDir)
	if err != nil {
		return "", fmt.Errorf("checkpoint pre-check status: %w", err)
	}
	if limiter, ok := m.gitAdapter.(git.WorkspaceLimiter); ok && limiter != nil {
		if guardErr := limiter.ValidateWorkspaceLimits(ctx, workspaceDir); guardErr != nil {
			return "", guardErr
		}
	}
	unauthorized := git.FilterTrustedGitignore(git.FindUnauthorizedPaths(changed, writablePaths), workspaceDir)
	if len(unauthorized) > 0 {
		return "", fmt.Errorf("checkpoint blocked: unauthorized workspace paths outside writable_paths: %s", strings.Join(unauthorized, ", "))
	}

	initialSHA, err := m.gitAdapter.HeadSHA(ctx, workspaceDir)
	if err != nil {
		return "", fmt.Errorf("checkpoint read HEAD sha: %w", err)
	}
	if !git.IsValidCommitSHA(initialSHA) {
		return "", fmt.Errorf("%w: %q", git.ErrInvalidBaseSHA, initialSHA)
	}
	return initialSHA, nil
}

func (m *Manager) commitAndSnapshotCheckpoint(
	ctx context.Context,
	epoch uint64,
	workspaceDir, artifactsDir, ckptBranch, initialSHA string,
	seq uint64,
	commitMsg string,
) (string, *blob.ObjectMeta, *blob.ObjectMeta, error) {
	finalSHA, committed, err := m.gitAdapter.CommitAllAndPush(ctx, workspaceDir, m.repoURL, ckptBranch, commitMsg, m.auth)
	if err != nil {
		return "", nil, nil, fmt.Errorf("checkpoint commit and push: %w", err)
	}
	if !git.IsValidCommitSHA(finalSHA) {
		return "", nil, nil, fmt.Errorf("checkpoint commit returned invalid sha %q", finalSHA)
	}
	if committed && finalSHA != initialSHA {
		if err := m.stateStore.AppendFinalSHA(ctx, epoch, seq, finalSHA); err != nil {
			return "", nil, nil, err
		}
	}

	var artifactsSnap *blob.ObjectMeta
	if strings.TrimSpace(artifactsDir) != "" {
		ckptBlobKey := m.checkpointBlobKey(seq, epoch)
		artifactsSnap, err = m.snapshots.Save(ctx, ckptBlobKey, artifactsDir)
		if err != nil {
			return "", nil, nil, fmt.Errorf("checkpoint snapshot artifacts: %w", err)
		}
	}
	var qcReprosSnap *blob.ObjectMeta
	if m.qcReprosDir != "" {
		reprosBlobKey := m.qcReprosBlobKey(seq, epoch)
		qcReprosSnap, err = m.snapshots.Save(ctx, reprosBlobKey, m.qcReprosDir)
		if err != nil {
			return "", nil, nil, fmt.Errorf("checkpoint snapshot qc-repros: %w", err)
		}
	}
	return finalSHA, artifactsSnap, qcReprosSnap, nil
}

func (m *Manager) verifyAndCompleteCheckpoint(
	ctx context.Context,
	epoch, seq uint64,
	ckptBranch, finalSHA string,
	artifactsSnap, qcReprosSnap *blob.ObjectMeta,
) error {
	_, contains, err := m.gitAdapter.BranchContainsSHA(ctx, m.repoURL, ckptBranch, finalSHA, m.auth)
	if err != nil {
		return fmt.Errorf("checkpoint verify remote branch: %w", err)
	}
	if !contains {
		return fmt.Errorf("checkpoint alignment failed: remote branch %q does not contain sha %s", ckptBranch, finalSHA)
	}
	if artifactsSnap != nil {
		if err := m.verifyArtifactBlob(ctx, artifactsSnap.Key, artifactsSnap.SHA256); err != nil {
			return fmt.Errorf("checkpoint verify artifact blob %q: %w", artifactsSnap.Key, err)
		}
	}
	if qcReprosSnap != nil {
		if err := m.verifyArtifactBlob(ctx, qcReprosSnap.Key, qcReprosSnap.SHA256); err != nil {
			return fmt.Errorf("checkpoint verify qc-repros blob %q: %w", qcReprosSnap.Key, err)
		}
	}
	if ext, ok := m.stateStore.(QCReprosCheckpointStore); ok {
		return ext.CompleteCheckpointWithQCRepros(ctx, epoch, seq, finalSHA, artifactsSnap, qcReprosSnap)
	}
	return m.stateStore.CompleteCheckpoint(ctx, epoch, seq, finalSHA, artifactsSnap)
}

// RecoverLatestAligned scans checkpoints newest-to-oldest, discards incomplete or unaligned candidates,
// registers the new epoch branch from the aligned FinalSHA, checks out workspace code, restores
// /.sofa/artifacts, and returns chronological diary history up to the aligned checkpoint.
func (m *Manager) RecoverLatestAligned(
	ctx context.Context,
	newEpoch uint64,
	destWorkspaceDir string,
	destArtifactsDir string,
) (RecoveryResult, error) {
	if err := validateRecoveryInput(ctx, newEpoch, destWorkspaceDir); err != nil {
		return RecoveryResult{}, err
	}

	records, err := m.stateStore.ListCheckpoints(ctx)
	if err != nil {
		return RecoveryResult{}, err
	}
	if len(records) == 0 {
		return RecoveryResult{}, ErrNoAlignedCheckpoint
	}
	ordered := recordsNewestFirst(records)

	for _, rec := range ordered {
		result, found, err := m.recoverAlignedRecord(ctx, rec, ordered, newEpoch, destWorkspaceDir, destArtifactsDir)
		if err != nil {
			return RecoveryResult{}, err
		}
		if found {
			return result, nil
		}
	}

	return RecoveryResult{}, ErrNoAlignedCheckpoint
}

func validateRecoveryInput(ctx context.Context, newEpoch uint64, destWorkspaceDir string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if newEpoch == 0 {
		return errors.New("checkpoint: new_epoch must be greater than 0")
	}
	if strings.TrimSpace(destWorkspaceDir) == "" {
		return errors.New("checkpoint: dest_workspace_dir is required")
	}
	return nil
}

func recordsNewestFirst(records []CheckpointRecord) []CheckpointRecord {
	// Ensure descending Seq order regardless of custom NodeStateStore implementation.
	ordered := cloneRecordSlice(records)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].Seq > ordered[j].Seq
	})
	return ordered
}

// recoverAlignedRecord attempts one candidate. found=false means the candidate is incomplete or
// unaligned and the caller should fall back to the next older record.
func (m *Manager) recoverAlignedRecord(
	ctx context.Context,
	rec CheckpointRecord,
	ordered []CheckpointRecord,
	newEpoch uint64,
	destWorkspaceDir, destArtifactsDir string,
) (RecoveryResult, bool, error) {
	if rec.Status != StatusComplete || !git.IsValidCommitSHA(rec.FinalSHA) {
		return RecoveryResult{}, false, nil
	}

	_, contains, err := m.gitAdapter.BranchContainsSHA(ctx, m.repoURL, rec.Branch, rec.FinalSHA, m.auth)
	if err != nil {
		return RecoveryResult{}, false, fmt.Errorf("recovery verify remote branch %q: %w", rec.Branch, err)
	}
	if !contains {
		return RecoveryResult{}, false, nil
	}

	if rec.ArtifactsSnapshot != nil {
		readErr := m.verifyArtifactBlob(ctx, rec.ArtifactsSnapshot.Key, rec.ArtifactsSnapshot.SHA256)
		if errors.Is(readErr, blob.ErrNotFound) || errors.Is(readErr, blob.ErrDigestMismatch) {
			// A missing or corrupted snapshot is a fallback signal, never a license to restore
			// the wrong tree. Unauthorized keys and transport failures stay hard errors.
			return RecoveryResult{}, false, nil
		}
		if readErr != nil {
			return RecoveryResult{}, false, fmt.Errorf("recovery read artifact blob %q: %w", rec.ArtifactsSnapshot.Key, readErr)
		}
	}
	if rec.QCReprosSnapshot != nil {
		readErr := m.verifyArtifactBlob(ctx, rec.QCReprosSnapshot.Key, rec.QCReprosSnapshot.SHA256)
		if errors.Is(readErr, blob.ErrNotFound) || errors.Is(readErr, blob.ErrDigestMismatch) {
			return RecoveryResult{}, false, nil
		}
		if readErr != nil {
			return RecoveryResult{}, false, fmt.Errorf("recovery read qc-repros blob %q: %w", rec.QCReprosSnapshot.Key, readErr)
		}
	}

	newBranch := git.CheckpointBranchName(m.runID, m.nodeAddr, newEpoch)
	if err := m.fenceRecoveryBranch(ctx, newEpoch, rec, newBranch); err != nil {
		return RecoveryResult{}, false, err
	}
	if err := m.gitAdapter.PrepareWorkspace(ctx, m.repoURL, rec.Branch, rec.FinalSHA, destWorkspaceDir, m.auth); err != nil {
		return RecoveryResult{}, false, fmt.Errorf("recovery prepare workspace: %w", err)
	}
	if err := m.restoreRecoveredArtifacts(ctx, rec, destArtifactsDir); err != nil {
		return RecoveryResult{}, false, err
	}
	if err := m.restoreRecoveredQCRepros(ctx, rec); err != nil {
		return RecoveryResult{}, false, err
	}

	chronological := chronologicalThrough(ordered, rec.Seq)
	return RecoveryResult{
		Record:               rec.Clone(),
		NewCheckpointBranch:  newBranch,
		ChronologicalDiaries: chronological,
		DiaryPromptContext:   FormatDiaryPromptContext(chronological),
	}, true, nil
}

func (m *Manager) restoreRecoveredArtifacts(ctx context.Context, rec CheckpointRecord, destArtifactsDir string) error {
	if rec.ArtifactsSnapshot == nil {
		return nil
	}
	if strings.TrimSpace(destArtifactsDir) == "" {
		return errors.New("checkpoint: dest_artifacts_dir is required to restore snapshot")
	}
	if err := m.snapshots.Restore(ctx, *rec.ArtifactsSnapshot, destArtifactsDir); err != nil {
		return fmt.Errorf("recovery restore artifacts: %w", err)
	}
	return nil
}

func (m *Manager) restoreRecoveredQCRepros(ctx context.Context, rec CheckpointRecord) error {
	if rec.QCReprosSnapshot == nil || m.qcReprosDir == "" {
		return nil
	}
	if err := m.snapshots.Restore(ctx, *rec.QCReprosSnapshot, m.qcReprosDir); err != nil {
		return fmt.Errorf("recovery restore qc-repros: %w", err)
	}
	return nil
}

func chronologicalThrough(ordered []CheckpointRecord, maxSeq uint64) []CheckpointRecord {
	var chronological []CheckpointRecord
	for _, cand := range ordered {
		if cand.Seq <= maxSeq && cand.Status == StatusComplete {
			chronological = append(chronological, cand.Clone())
		}
	}
	sort.Slice(chronological, func(i, j int) bool {
		return chronological[i].Seq < chronological[j].Seq
	})
	return chronological
}

// RecoverCheckpointExact restores one specific complete checkpoint record and never falls back to
// an older or newer Seq. approve_e2 uses it so a lost artifact blob fails the run instead of
// silently publishing the previous checkpoint's tree.
func (m *Manager) RecoverCheckpointExact(
	ctx context.Context,
	newEpoch, seq uint64,
	destWorkspaceDir string,
	destArtifactsDir string,
) (RecoveryResult, error) {
	if err := validateRecoverCheckpointExactInput(ctx, newEpoch, seq, destWorkspaceDir); err != nil {
		return RecoveryResult{}, err
	}

	records, err := m.stateStore.ListCheckpoints(ctx)
	if err != nil {
		return RecoveryResult{}, err
	}
	rec, err := findCheckpointRecord(records, seq)
	if err != nil {
		return RecoveryResult{}, err
	}

	_, contains, err := m.gitAdapter.BranchContainsSHA(ctx, m.repoURL, rec.Branch, rec.FinalSHA, m.auth)
	if err != nil {
		return RecoveryResult{}, fmt.Errorf("recovery verify exact record branch %q: %w", rec.Branch, err)
	}
	if !contains {
		return RecoveryResult{}, fmt.Errorf("checkpoint: exact record seq %d remote branch %q does not contain %s", seq, rec.Branch, rec.FinalSHA)
	}

	newBranch := git.CheckpointBranchName(m.runID, m.nodeAddr, newEpoch)
	if err := m.fenceRecoveryBranch(ctx, newEpoch, rec, newBranch); err != nil {
		return RecoveryResult{}, err
	}
	if err := m.gitAdapter.PrepareWorkspace(ctx, m.repoURL, rec.Branch, rec.FinalSHA, destWorkspaceDir, m.auth); err != nil {
		return RecoveryResult{}, fmt.Errorf("recovery prepare exact workspace: %w", err)
	}
	if err := restoreExactArtifacts(ctx, m.snapshots, rec, destArtifactsDir); err != nil {
		return RecoveryResult{}, err
	}
	if err := m.restoreRecoveredQCRepros(ctx, rec); err != nil {
		return RecoveryResult{}, err
	}

	ordered := cloneRecordSlice(records)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })
	chronological := chronologicalThrough(ordered, rec.Seq)

	return RecoveryResult{
		Record:               rec.Clone(),
		NewCheckpointBranch:  newBranch,
		ChronologicalDiaries: chronological,
		DiaryPromptContext:   FormatDiaryPromptContext(chronological),
	}, nil
}

func validateRecoverCheckpointExactInput(ctx context.Context, newEpoch, seq uint64, destWorkspaceDir string) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if newEpoch == 0 {
		return errors.New("checkpoint: new_epoch must be greater than 0")
	}
	if seq == 0 {
		return errors.New("checkpoint: seq must be greater than 0")
	}
	if strings.TrimSpace(destWorkspaceDir) == "" {
		return errors.New("checkpoint: dest_workspace_dir is required")
	}
	return nil
}

func findCheckpointRecord(records []CheckpointRecord, seq uint64) (CheckpointRecord, error) {
	for i := range records {
		if records[i].Seq != seq {
			continue
		}
		rec := records[i]
		if rec.Status != StatusComplete || !git.IsValidCommitSHA(rec.FinalSHA) {
			return CheckpointRecord{}, fmt.Errorf("checkpoint: exact record seq %d is not complete (status %s, final_sha %q)", seq, rec.Status, rec.FinalSHA)
		}
		return rec, nil
	}
	return CheckpointRecord{}, fmt.Errorf("checkpoint: exact record seq %d not found", seq)
}

func restoreExactArtifacts(
	ctx context.Context,
	snapshots *nibcheckpoint.SnapshotStore,
	rec CheckpointRecord,
	destArtifactsDir string,
) error {
	if rec.ArtifactsSnapshot != nil {
		if strings.TrimSpace(destArtifactsDir) == "" {
			return errors.New("checkpoint: dest_artifacts_dir is required to restore snapshot")
		}
		if err := resetStagingDir(destArtifactsDir); err != nil {
			return err
		}
		if err := snapshots.Restore(ctx, *rec.ArtifactsSnapshot, destArtifactsDir); err != nil {
			return fmt.Errorf("recovery restore exact artifacts: %w", err)
		}
		return nil
	}
	if strings.TrimSpace(destArtifactsDir) != "" {
		// HasArtifacts=false must not leak a stale staging tree into the approved publication.
		if err := resetStagingDir(destArtifactsDir); err != nil {
			return err
		}
	}
	return nil
}

// resetStagingDir clears and recreates a local artifact staging directory.
func resetStagingDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("checkpoint: clear staging directory %q: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("checkpoint: create staging directory %q: %w", dir, err)
	}
	return nil
}

// FormatDiaryPromptContext renders chronological checkpoint records (Seq, Epoch, FinalSHA, and
// structured diary sections) into prompt context for resumed/recovered agent sessions.
func FormatDiaryPromptContext(records []CheckpointRecord) string {
	if len(records) == 0 {
		return ""
	}
	ordered := cloneRecordSlice(records)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].Seq < ordered[j].Seq
	})

	var b strings.Builder
	b.WriteString("## Recovered Checkpoint Diary History\n")
	for _, rec := range ordered {
		fmt.Fprintf(&b, "\n### Checkpoint #%d (Epoch %d, Commit %s)\n", rec.Seq, rec.Epoch, rec.FinalSHA)
		writeDiarySection(&b, "Completed", rec.Diary.Completed)
		writeDiarySection(&b, "Decisions", rec.Diary.Decisions)
		writeDiarySection(&b, "Hypotheses", rec.Diary.Hypotheses)
		writeDiarySection(&b, "Test Evidence", rec.Diary.TestEvidence)
		writeDiarySection(&b, "Open Questions", rec.Diary.OpenQuestions)
		writeDiarySection(&b, "Next Steps", rec.Diary.NextSteps)
	}
	return strings.TrimSpace(b.String())
}

// verifyArtifactBlob streams the object through Get and drains it so the presigned store performs
// its end-to-end SHA-256 verification. It deliberately avoids Stat/HEAD: a zero-credential store
// built from presigned_get_urls has no HeadURLMinter, but the GET capability is all recovery needs.
func (m *Manager) verifyArtifactBlob(ctx context.Context, key, expectedSHA256 string) error {
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("%w: artifact blob key is empty", blob.ErrInvalidKey)
	}
	if !blob.IsValidSHA256Hex(expectedSHA256) {
		return fmt.Errorf("%w: invalid snapshot sha256 %q", blob.ErrDigestMismatch, expectedSHA256)
	}
	rc, _, err := m.blobStore.Get(ctx, key, expectedSHA256)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(io.Discard, rc)
	closeErr := rc.Close()
	return errors.Join(copyErr, closeErr)
}

// fenceRecoveryBranch enforces the Track 3b branch fences before a recovered workspace is
// prepared.
//
// Same-epoch recovery (rec.Branch == newBranch) must not re-register the epoch branch: the atomic
// migration-start binding already registered it with the pinned start as its base, and a second
// registration at the checkpoint SHA would conflict. The remote branch tip must equal the recorded
// checkpoint SHA, so a crashed process that pushed an unrecorded commit P2 fails before the agent
// starts.
//
// Cross-epoch recovery may restore an ancestor C1 from the superseded branch, but the new target
// branch is probed independently: it must be absent or already exactly at C1. Only then is it
// registered and initialized at C1.
func (m *Manager) fenceRecoveryBranch(ctx context.Context, newEpoch uint64, rec CheckpointRecord, newBranch string) error {
	if rec.Branch == newBranch {
		tip, _, err := m.gitAdapter.BranchContainsSHA(ctx, m.repoURL, newBranch, rec.FinalSHA, m.auth)
		if err != nil {
			return fmt.Errorf("recovery probe same-epoch branch %q: %w", newBranch, err)
		}
		if tip != rec.FinalSHA {
			if tip == "" {
				return fmt.Errorf("checkpoint: same-epoch recovery refused: remote branch %q is missing; recorded checkpoint tip is %s", newBranch, rec.FinalSHA)
			}
			return fmt.Errorf("checkpoint: same-epoch recovery refused: remote branch %q tip %s does not match recorded checkpoint tip %s", newBranch, tip, rec.FinalSHA)
		}
		m.markEpochBranchRegistered(newEpoch, newBranch)
		return nil
	}

	tip, _, err := m.gitAdapter.BranchContainsSHA(ctx, m.repoURL, newBranch, rec.FinalSHA, m.auth)
	if err != nil {
		return fmt.Errorf("recovery probe cross-epoch branch %q: %w", newBranch, err)
	}
	if tip != "" && tip != rec.FinalSHA {
		return fmt.Errorf("checkpoint: cross-epoch recovery refused: new branch %q already points at %s; expected absent or %s", newBranch, tip, rec.FinalSHA)
	}
	pinnedBase := strings.TrimSpace(rec.BaseSHA)
	if !git.IsValidCommitSHA(pinnedBase) {
		pinnedBase = rec.FinalSHA
	}
	if err := m.stateStore.RegisterCheckpointBranch(ctx, newEpoch, m.repoURL, newBranch, pinnedBase); err != nil {
		return err
	}
	m.markEpochBranchRegistered(newEpoch, newBranch)
	return nil
}

func (m *Manager) ensureEpochBranchRegistered(ctx context.Context, epoch uint64, ckptBranch, initialSHA string) error {
	m.mu.Lock()
	alreadyCached := m.registeredEpochs[epoch] == ckptBranch
	m.mu.Unlock()
	if alreadyCached {
		return nil
	}

	// Also skip re-registration if this epoch already has records in the store (e.g., new Manager on same epoch).
	existing, err := m.stateStore.ListCheckpoints(ctx)
	if err != nil {
		return err
	}
	for _, rec := range existing {
		if rec.Epoch == epoch && rec.Branch == ckptBranch {
			m.markEpochBranchRegistered(epoch, ckptBranch)
			return nil
		}
	}

	if err := m.stateStore.RegisterCheckpointBranch(ctx, epoch, m.repoURL, ckptBranch, initialSHA); err != nil {
		return err
	}
	m.markEpochBranchRegistered(epoch, ckptBranch)
	return nil
}

func (m *Manager) markEpochBranchRegistered(epoch uint64, ckptBranch string) {
	m.mu.Lock()
	m.registeredEpochs[epoch] = ckptBranch
	m.mu.Unlock()
}

func (m *Manager) checkpointBlobKey(seq, epoch uint64) string {
	return fmt.Sprintf("runs/%s/checkpoints/%s/seq-%06d-e%d-artifacts.zip",
		sanitizeBlobRunSegment(m.runID),
		sanitizeBlobNodeSegment(m.nodeAddr),
		seq,
		epoch,
	)
}

func (m *Manager) qcReprosBlobKey(seq, epoch uint64) string {
	return fmt.Sprintf("runs/%s/checkpoints/%s/seq-%06d-e%d-qc-repros.zip",
		sanitizeBlobRunSegment(m.runID),
		sanitizeBlobNodeSegment(m.nodeAddr),
		seq,
		epoch,
	)
}

func sanitizeBlobRunSegment(runID string) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(runID); i++ {
		c := runID[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "run"
	}
	return out
}

func sanitizeBlobNodeSegment(nodeAddr string) string {
	sum := sha256.Sum256([]byte(nodeAddr))
	shortHash := hex.EncodeToString(sum[:4])

	var b strings.Builder
	prevUnderscore := false
	for i := 0; i < len(nodeAddr); i++ {
		c := nodeAddr[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
			prevUnderscore = false
			continue
		}
		if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	prefix := strings.Trim(b.String(), "_-")
	if prefix == "" {
		prefix = "node"
	}
	if len(prefix) > 64 {
		prefix = strings.TrimRight(prefix[:64], "_-")
		if prefix == "" {
			prefix = "node"
		}
	}
	return prefix + "_" + shortHash
}

func formatCheckpointCommitMessage(runID, nodeAddr string, epoch, seq uint64, diary session.DiaryInput) string {
	summary := "checkpoint"
	if len(diary.Completed) > 0 {
		summary = strings.TrimSpace(diary.Completed[0])
	} else if len(diary.NextSteps) > 0 {
		summary = strings.TrimSpace(diary.NextSteps[0])
	}
	return fmt.Sprintf("sofa(ckpt): run=%s node=%s epoch=%d seq=%d - %s", runID, nodeAddr, epoch, seq, summary)
}

func writeDiarySection(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "- %s:\n", title)
	for _, item := range items {
		fmt.Fprintf(b, "  - %s\n", strings.TrimSpace(item))
	}
}
