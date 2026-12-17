package run

import (
	"context"
	"sort"
	"time"

	gitx "github.com/lonegunmanb/sofa/internal/git/substrate"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
)

// DefaultDeleteBatchTimeout bounds one remote branch cleanup batch.
const DefaultDeleteBatchTimeout = 60 * time.Second

type remoteBranchBatchDeleter interface {
	DeleteRemoteBranches(
		ctx context.Context, repoURL string, branches []string, auth nibexecutor.AuthConfig,
	) ([]string, error)
}

type deleteBranchGroup struct {
	repoURL string
	targets []gitx.BranchTarget
}

func groupDeleteBranchTargets(targets []gitx.BranchTarget) []deleteBranchGroup {
	groups := make([]deleteBranchGroup, 0)
	indexByRepo := make(map[string]int)
	for _, target := range targets {
		key := gitx.NormalizeRepoURL(target.RepoURL)
		if idx, ok := indexByRepo[key]; ok {
			groups[idx].targets = append(groups[idx].targets, target)
			continue
		}
		indexByRepo[key] = len(groups)
		groups = append(groups, deleteBranchGroup{repoURL: target.RepoURL, targets: []gitx.BranchTarget{target}})
	}
	sort.SliceStable(groups, func(i, j int) bool {
		return gitx.NormalizeRepoURL(groups[i].repoURL) < gitx.NormalizeRepoURL(groups[j].repoURL)
	})
	return groups
}

func branchNamesFromTargets(targets []gitx.BranchTarget) []string {
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		names = append(names, target.Branch)
	}
	return names
}

func branchTargetsForNames(targets []gitx.BranchTarget, names []string) []gitx.BranchTarget {
	byBranch := make(map[string]gitx.BranchTarget, len(targets))
	for _, target := range targets {
		byBranch[target.Branch] = target
	}
	out := make([]gitx.BranchTarget, 0, len(names))
	for _, name := range names {
		if target, ok := byBranch[name]; ok {
			out = append(out, target)
			continue
		}
		out = append(out, gitx.BranchTarget{Branch: name})
	}
	return out
}

func (a *RunActor) deleteBatchTimeout() time.Duration {
	if a != nil && a.opts.DeleteBatchTimeout > 0 {
		return a.opts.DeleteBatchTimeout
	}
	return DefaultDeleteBatchTimeout
}

func (a *RunActor) deleteRemoteBranchGroup(
	ctx context.Context, repoURL string, branches []string, auth nibexecutor.AuthConfig,
) ([]string, error) {
	if batch, ok := a.opts.GitAdapter.(remoteBranchBatchDeleter); ok {
		batchCtx, cancel := context.WithTimeout(ctx, a.deleteBatchTimeout())
		defer cancel()
		return batch.DeleteRemoteBranches(batchCtx, repoURL, branches, auth)
	}
	deleted := make([]string, 0, len(branches))
	for _, branch := range branches {
		branchCtx, cancel := context.WithTimeout(ctx, a.deleteBatchTimeout())
		err := a.opts.GitAdapter.DeleteRemoteBranch(branchCtx, repoURL, branch, auth)
		cancel()
		if err != nil {
			return deleted, err
		}
		deleted = append(deleted, branch)
	}
	return deleted, nil
}

func (a *RunActor) pruneDeletedLedgerBranches(ctx context.Context, repoURL string, branches []string) error {
	if len(branches) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pruneCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.deleteBatchTimeout())
	defer cancel()
	a.mu.Lock()
	defer a.mu.Unlock()
	st, exists, err := a.loadStateLocked(pruneCtx)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	ledgerChanged := pruneLedgerSnapshotBranches(&st.Ledger, repoURL, branches)
	tombstonesChanged := recordDeletedBranches(&st, repoURL, branches)
	if !ledgerChanged && !tombstonesChanged {
		return nil
	}
	return a.saveStateLocked(pruneCtx, st)
}

func branchAlreadyDeleted(st *persistedRunState, repoURL, branch string) bool {
	if st == nil || len(st.DeletedBranches) == 0 {
		return false
	}
	cleanBranch, err := gitx.NormalizeBranchName(branch)
	if err != nil {
		return false
	}
	normalizedRepo := gitx.NormalizeRepoURL(repoURL)
	for _, deleted := range st.DeletedBranches {
		if gitx.NormalizeRepoURL(deleted.RepoURL) == normalizedRepo && deleted.Branch == cleanBranch {
			return true
		}
	}
	return false
}

func recordDeletedBranches(st *persistedRunState, repoURL string, branches []string) bool {
	if st == nil || len(branches) == 0 {
		return false
	}
	normalizedRepo := gitx.NormalizeRepoURL(repoURL)
	existing := make(map[string]struct{}, len(st.DeletedBranches))
	for _, deleted := range st.DeletedBranches {
		existing[gitx.NormalizeRepoURL(deleted.RepoURL)+"\x00"+deleted.Branch] = struct{}{}
	}
	changed := false
	for _, branch := range branches {
		cleanBranch, err := gitx.NormalizeBranchName(branch)
		if err != nil {
			continue
		}
		key := normalizedRepo + "\x00" + cleanBranch
		if _, ok := existing[key]; ok {
			continue
		}
		existing[key] = struct{}{}
		st.DeletedBranches = append(st.DeletedBranches, gitx.BranchTarget{
			RepoURL: normalizedRepo,
			Branch:  cleanBranch,
		})
		changed = true
	}
	if changed {
		sort.Slice(st.DeletedBranches, func(i, j int) bool {
			if st.DeletedBranches[i].RepoURL != st.DeletedBranches[j].RepoURL {
				return st.DeletedBranches[i].RepoURL < st.DeletedBranches[j].RepoURL
			}
			return st.DeletedBranches[i].Branch < st.DeletedBranches[j].Branch
		})
	}
	return changed
}

func pruneLedgerSnapshotBranches(snap *gitx.LedgerSnapshot, repoURL string, branches []string) bool {
	if snap == nil || len(snap.Entries) == 0 {
		return false
	}
	normRepo := gitx.NormalizeRepoURL(repoURL)
	deleted := make(map[string]struct{}, len(branches))
	for _, branch := range branches {
		clean, err := gitx.NormalizeBranchName(branch)
		if err != nil {
			continue
		}
		deleted[clean] = struct{}{}
	}
	kept := make([]gitx.BranchEntry, 0, len(snap.Entries))
	changed := false
	for _, entry := range snap.Entries {
		keep := true
		if gitx.NormalizeRepoURL(entry.RepoURL) == normRepo {
			if _, ok := deleted[entry.Branch]; ok {
				keep = false
			}
		}
		if keep {
			kept = append(kept, entry)
			continue
		}
		changed = true
	}
	if changed {
		snap.Entries = kept
	}
	return changed
}
