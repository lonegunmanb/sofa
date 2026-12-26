package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
)

// previousEpochRefDirName is the stable host directory a successful extraction is renamed to. In
// container mode the whole directory is bind-mounted read-only at /.sofa/prev_epoch.
const previousEpochRefDirName = "prev-epoch-ref"

// preparePreviousEpochReference materializes the newest restorable previous-baseline checkpoint on
// the host. Candidates are isolated in fresh attempt-seq-<N> directories so a failed restore never
// leaves half a tree behind. It deliberately calls GitAdapter.PrepareWorkspace directly and never
// RegisterCheckpointBranch: this reference is evidence, not a resumable epoch.
func (r *WorkerRunner) preparePreviousEpochReference(ctx context.Context, req NodeExecutionRequest, execRoot string) *session.PreviousEpochReference {
	return r.preparePreviousEpochReferenceTo(ctx, req, execRoot, filepath.Join(execRoot, previousEpochRefDirName))
}

// preparePreviousEpochReferenceTo materializes the newest restorable previous-baseline checkpoint
// into destRoot. Container mode publishes directly into the read-only dual-root tree so the
// directory can be mounted without a second copy; host mode keeps the legacy prev-epoch-ref name.
func (r *WorkerRunner) preparePreviousEpochReferenceTo(ctx context.Context, req NodeExecutionRequest, execRoot, destRoot string) *session.PreviousEpochReference {
	if len(req.PreviousBaselineCheckpoints) == 0 || r == nil || r.deps.GitAdapter == nil {
		return nil
	}
	if strings.TrimSpace(destRoot) == "" {
		destRoot = filepath.Join(execRoot, previousEpochRefDirName)
	}
	candidates := make([]checkpoint.CheckpointRecord, len(req.PreviousBaselineCheckpoints))
	copy(candidates, req.PreviousBaselineCheckpoints)
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Seq > candidates[j].Seq })

	_ = os.RemoveAll(destRoot)
	for _, rec := range candidates {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil
		}
		if rec.Status != checkpoint.StatusComplete || !git.IsValidCommitSHA(rec.FinalSHA) || strings.TrimSpace(rec.Branch) == "" {
			continue
		}
		sourceBase := strings.TrimSpace(rec.BaseSHA)
		if !git.IsValidCommitSHA(sourceBase) {
			sourceBase = strings.TrimSpace(rec.InitialSHA)
		}
		if !git.IsValidCommitSHA(sourceBase) {
			continue
		}
		attemptDir := filepath.Join(execRoot, fmt.Sprintf("attempt-seq-%d", rec.Seq))
		// The candidate directory is isolation, not a cache: stale bytes from an earlier attempt
		// must never leak into the read-only reference the resumed agent inspects.
		if err := os.RemoveAll(attemptDir); err != nil {
			emitPreviousEpochWarning(req, rec, fmt.Errorf("clear previous epoch attempt dir: %w", err))
			continue
		}
		if err := r.tryPreviousEpochCandidate(ctx, req, rec, attemptDir); err != nil {
			_ = os.RemoveAll(attemptDir)
			emitPreviousEpochWarning(req, rec, err)
			continue
		}
		_ = os.RemoveAll(destRoot)
		if err := os.Rename(attemptDir, destRoot); err != nil {
			_ = os.RemoveAll(attemptDir)
			emitPreviousEpochWarning(req, rec, fmt.Errorf("publish previous epoch reference: %w", err))
			continue
		}
		return &session.PreviousEpochReference{
			Seq:            rec.Seq,
			SourceBranch:   rec.Branch,
			SourceBaseSHA:  sourceBase,
			SourceFinalSHA: rec.FinalSHA,
			WorkspaceDir:   filepath.Join(destRoot, "workspace"),
			ArtifactsDir:   filepath.Join(destRoot, "artifacts"),
			HasArtifacts:   rec.ArtifactsSnapshot != nil,
		}
	}
	return nil
}

func (r *WorkerRunner) tryPreviousEpochCandidate(ctx context.Context, req NodeExecutionRequest, rec checkpoint.CheckpointRecord, attemptDir string) error {
	workspaceDir := filepath.Join(attemptDir, "workspace")
	artifactsDir := filepath.Join(attemptDir, "artifacts")
	if err := os.MkdirAll(workspaceDir, 0o700); err != nil {
		return fmt.Errorf("create previous workspace dir: %w", err)
	}
	if err := os.MkdirAll(artifactsDir, 0o700); err != nil {
		return fmt.Errorf("create previous artifacts dir: %w", err)
	}
	if rec.ArtifactsSnapshot != nil {
		if err := r.artifactService().RestoreStagingDir(ctx, *rec.ArtifactsSnapshot, artifactsDir); err != nil {
			return fmt.Errorf("%s: %w", previousArtifactFailureKind(err), err)
		}
	}
	if err := r.deps.GitAdapter.PrepareWorkspace(ctx, req.RepoURL, rec.Branch, rec.FinalSHA, workspaceDir, req.Auth); err != nil {
		return fmt.Errorf("prepare previous workspace: %w", err)
	}
	return nil
}

// previousArtifactFailureKind distinguishes a capability problem from a remotely missing object.
// The distinction matters because an unauthorized key is a control-plane minting bug, while a
// missing object is an ordinary "this historical candidate is gone, try the next one" signal.
func previousArtifactFailureKind(err error) string {
	switch {
	case errors.Is(err, blob.ErrPresignerUnavailable):
		return "previous artifact key is not authorized"
	case errors.Is(err, blob.ErrNotFound):
		return "previous artifact object is missing remotely"
	case errors.Is(err, blob.ErrDigestMismatch):
		return "previous artifact digest verification failed"
	default:
		return "previous artifact restore failed"
	}
}

func emitPreviousEpochWarning(req NodeExecutionRequest, rec checkpoint.CheckpointRecord, err error) {
	if req.OnEvent == nil {
		return
	}
	req.OnEvent(harnessruntime.Event{
		Kind:         harnessruntime.EventSessionWarning,
		ErrorMessage: fmt.Sprintf("previous epoch checkpoint seq %d is not available read-only: %v", rec.Seq, err),
	})
}

// previousEpochHostDir returns the single directory mounted at ContainerPreviousEpochDir.
func previousEpochHostDir(ref *session.PreviousEpochReference) string {
	if ref == nil || !ref.Valid() {
		return ""
	}
	// workspace and artifacts are siblings under prev-epoch-ref; mount their parent once.
	return filepath.Dir(ref.WorkspaceDir)
}
