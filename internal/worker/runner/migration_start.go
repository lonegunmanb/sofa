package runner

import (
	"context"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/session"
)

// migrationStartInfo reports the start commit the runner actually materialized for a clean-baseline
// rework. StartSHA is either the deterministic migration commit R1 or the clean target M1.
type migrationStartInfo struct {
	StartSHA      string
	Migrated      bool
	Conflicted    bool
	ConflictFiles []string
}

// resolveMigrationStart applies the Track 3b deterministic migration-start protocol after the runner
// has prepared a clean target workspace and extracted the read-only previous-baseline reference.
//
// The control-plane binding is authoritative: a bound R1 is never replaced. A fresh execution binds
// the deterministic candidate exactly once. When the previous net change cannot be replayed cleanly,
// the clean target M1 is bound instead and the conflict list is returned for the Work prompt.
func (r *WorkerRunner) resolveMigrationStart(ctx context.Context, req NodeExecutionRequest, workspaceDir, baseSHA, ckptBranch string, forbiddenPrefixes []string) (migrationStartInfo, error) {
	binder, ok := r.deps.ControlPlane.(MigrationStartBinder)
	if !ok {
		return migrationStartInfo{StartSHA: baseSHA}, nil
	}
	starter, ok := r.deps.GitAdapter.(git.MigrationStarter)
	if !ok {
		return migrationStartInfo{StartSHA: baseSHA}, nil
	}

	bound, hasBound, err := binder.GetMigrationStart(ctx, req.Epoch)
	if err != nil {
		return migrationStartInfo{}, err
	}
	if hasBound {
		return r.useBoundMigrationStart(ctx, req, starter, workspaceDir, baseSHA, ckptBranch, bound, forbiddenPrefixes)
	}

	ref := req.PreviousEpochReference
	if ref == nil || !ref.Valid() || !git.IsValidCommitSHA(baseSHA) {
		// Nothing restorable to migrate; the clean target is the correct start.
		return migrationStartInfo{StartSHA: baseSHA}, nil
	}
	cand, err := starter.BuildMigrationStart(ctx, workspaceDir, migrationStartRequest(req, baseSHA, ref, forbiddenPrefixes))
	if err != nil {
		return migrationStartInfo{}, err
	}
	winner, err := binder.BindMigrationStart(ctx, req.Epoch, req.RepoURL, ckptBranch, cand.StartSHA)
	if err != nil {
		return migrationStartInfo{}, err
	}
	if strings.TrimSpace(winner) == "" {
		winner = cand.StartSHA
	}
	info := migrationStartInfo{StartSHA: winner}
	if winner == cand.StartSHA {
		info.Migrated = cand.Migrated
		info.Conflicted = cand.Conflicted
		info.ConflictFiles = cand.ConflictFiles
	} else if winner == baseSHA {
		// Another process bound the clean target (a conflict fallback). Preserve the conflict list
		// when the local deterministic replay agrees on that fallback.
		info.Conflicted = cand.Conflicted && cand.StartSHA == baseSHA
		info.ConflictFiles = cand.ConflictFiles
	} else {
		// Another process bound a different R1. Identical inputs must agree, so fetch the winner
		// rather than silently rewriting it with the local candidate.
		available, aerr := starter.EnsureMigrationCommit(ctx, workspaceDir, req.RepoURL, ckptBranch, winner, req.Auth)
		if aerr != nil {
			return migrationStartInfo{}, aerr
		}
		if !available {
			return migrationStartInfo{}, fmt.Errorf("worker runner: first-writer migration start %s is unavailable and differs from deterministic candidate %s", winner, cand.StartSHA)
		}
	}
	if info.StartSHA != baseSHA {
		if err := starter.CheckoutCommit(ctx, workspaceDir, info.StartSHA); err != nil {
			return migrationStartInfo{}, err
		}
	}
	return info, nil
}

// useBoundMigrationStart materializes an already-bound migration start. When the bound commit cannot
// be fetched, the deterministic candidate is rebuilt in memory and must reproduce the bound SHA
// exactly; otherwise the node fails without silently advancing its epoch.
func (r *WorkerRunner) useBoundMigrationStart(
	ctx context.Context,
	req NodeExecutionRequest,
	starter git.MigrationStarter,
	workspaceDir, baseSHA, ckptBranch, bound string,
	forbiddenPrefixes []string,
) (migrationStartInfo, error) {
	if bound == baseSHA {
		ref := req.PreviousEpochReference
		if ref == nil || !ref.Valid() {
			return migrationStartInfo{StartSHA: baseSHA}, nil
		}
		// Re-run the deterministic replay only to recover the conflict prompt; the binding itself is
		// an immutable M1 fallback.
		cand, err := starter.BuildMigrationStart(ctx, workspaceDir, migrationStartRequest(req, baseSHA, ref, forbiddenPrefixes))
		if err != nil {
			return migrationStartInfo{}, err
		}
		if cand.StartSHA != baseSHA {
			return migrationStartInfo{}, fmt.Errorf("worker runner: bound migration start %s disagrees with deterministic candidate %s", baseSHA, cand.StartSHA)
		}
		return migrationStartInfo{StartSHA: baseSHA, Conflicted: cand.Conflicted, ConflictFiles: cand.ConflictFiles}, nil
	}

	available, err := starter.EnsureMigrationCommit(ctx, workspaceDir, req.RepoURL, ckptBranch, bound, req.Auth)
	if err != nil {
		return migrationStartInfo{}, err
	}
	if !available {
		ref := req.PreviousEpochReference
		if ref == nil || !ref.Valid() {
			return migrationStartInfo{}, fmt.Errorf("worker runner: bound migration start %s is unavailable and the previous source commit cannot be fetched", bound)
		}
		cand, cerr := starter.BuildMigrationStart(ctx, workspaceDir, migrationStartRequest(req, baseSHA, ref, forbiddenPrefixes))
		if cerr != nil {
			return migrationStartInfo{}, cerr
		}
		if cand.StartSHA != bound {
			return migrationStartInfo{}, fmt.Errorf("worker runner: bound migration start %s disagrees with deterministic candidate %s", bound, cand.StartSHA)
		}
	}
	if err := starter.CheckoutCommit(ctx, workspaceDir, bound); err != nil {
		return migrationStartInfo{}, err
	}
	return migrationStartInfo{StartSHA: bound}, nil
}

func migrationStartRequest(req NodeExecutionRequest, targetSHA string, ref *session.PreviousEpochReference, forbiddenPrefixes []string) git.MigrationStartRequest {
	return git.MigrationStartRequest{
		RunID:             req.RunID,
		NodeAddr:          req.NodeAddr,
		Epoch:             req.Epoch,
		RepoURL:           req.RepoURL,
		SourceBranch:      ref.SourceBranch,
		SourceBaseSHA:     ref.SourceBaseSHA,
		SourceFinalSHA:    ref.SourceFinalSHA,
		TargetSHA:         targetSHA,
		WritablePaths:     req.Worker.WritablePaths,
		ForbiddenPrefixes: forbiddenPrefixes,
		Auth:              req.Auth,
	}
}

// formatMigrationConflictPrompt tells the resumed agent why it starts from the clean target and
// lists the files whose automatic replay conflicted.
func formatMigrationConflictPrompt(info migrationStartInfo) string {
	if !info.Conflicted {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Automatic Baseline Migration Skipped")
	b.WriteString("\nThe previous attempt's net changes could not be replayed onto the new base without conflicts. ")
	b.WriteString("You are starting from the clean new base commit, and the previous baseline remains available read-only through the previous-epoch tools.\n")
	if len(info.ConflictFiles) > 0 {
		b.WriteString("\nConflicting files:\n")
		for _, path := range info.ConflictFiles {
			fmt.Fprintf(&b, "- %s\n", path)
		}
	}
	b.WriteString("\nInspect the previous implementation and diff with the read-only previous-epoch tools, then reapply only the changes that still apply to the new base.\n")
	return strings.TrimSpace(b.String())
}
