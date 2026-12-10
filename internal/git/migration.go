package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// MigrationStartRequest describes the deterministic replay of a superseded execution's net
// change onto a new target base.
//
// SourceBaseSHA..SourceFinalSHA is the net change of the previous baseline; TargetSHA is the new
// clean base (M1). WritablePaths/ForbiddenPrefixes are the same authorization predicates the
// checkpoint pre-stage guard uses, so a migration can never smuggle an unauthorized path into the
// new epoch.
type MigrationStartRequest struct {
	RunID             string
	NodeAddr          string
	Epoch             uint64
	RepoURL           string
	SourceBranch      string
	SourceBaseSHA     string
	SourceFinalSHA    string
	TargetSHA         string
	WritablePaths     []string
	ForbiddenPrefixes []string
	Auth              AuthConfig
}

// MigrationStartResult reports the deterministic starting commit of a migration. When the filtered
// 3-way merge is clean but empty, StartSHA is the unchanged TargetSHA and Migrated is false.
type MigrationStartResult struct {
	StartSHA      string
	Migrated      bool
	Conflicted    bool
	ConflictFiles []string
	Details       string
}

// MigrationStarter is the narrow host-side Git boundary for deterministic single-commit baseline
// migration. It is deliberately not part of Adapter so existing host-only fakes stay untouched.
type MigrationStarter interface {
	// BuildMigrationStart 3-way merges the filtered net change onto TargetSHA inside an isolated
	// temporary index and returns the deterministic start commit. The real index/worktree is never
	// mutated; a conflict leaves TargetSHA as the clean starting point.
	BuildMigrationStart(ctx context.Context, workspaceDir string, req MigrationStartRequest) (MigrationStartResult, error)
	// CheckoutCommit materializes commitSHA into the prepared workspace.
	CheckoutCommit(ctx context.Context, workspaceDir, commitSHA string) error
	// EnsureMigrationCommit reports whether commitSHA is available locally, fetching fetchBranch
	// from repoURL when it is not. It returns (false, nil) when the commit cannot be fetched.
	EnsureMigrationCommit(ctx context.Context, workspaceDir, repoURL, fetchBranch, commitSHA string, auth AuthConfig) (bool, error)
}

var _ MigrationStarter = (*CLIAdapter)(nil)

const migrationCommitMessageFormat = "sofa(migrate): source=%s..%s target=%s"

// BuildMigrationStart performs a filtered, binary-safe 3-way merge of the previous baseline's net
// change onto the new target base. Any conflict or unmerged index entry aborts automatic migration
// and returns the clean target SHA so the caller never stages conflict markers.
func (a *CLIAdapter) BuildMigrationStart(ctx context.Context, workspaceDir string, req MigrationStartRequest) (MigrationStartResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MigrationStartResult{}, err
	}
	if strings.TrimSpace(workspaceDir) == "" {
		return MigrationStartResult{}, errors.New("migration workspace directory is required")
	}
	if !IsValidCommitSHA(req.TargetSHA) {
		return MigrationStartResult{}, fmt.Errorf("%w: target_sha %q", ErrInvalidBaseSHA, req.TargetSHA)
	}
	if !IsValidCommitSHA(req.SourceBaseSHA) {
		return MigrationStartResult{}, fmt.Errorf("%w: source_base_sha %q", ErrInvalidBaseSHA, req.SourceBaseSHA)
	}
	if !IsValidCommitSHA(req.SourceFinalSHA) {
		return MigrationStartResult{}, fmt.Errorf("%w: source_final_sha %q", ErrInvalidBaseSHA, req.SourceFinalSHA)
	}
	if strings.TrimSpace(req.RepoURL) == "" {
		return MigrationStartResult{}, errors.New("repository url is required")
	}
	cleanURL, err := validateRepoURLForCLI(req.RepoURL)
	if err != nil {
		return MigrationStartResult{}, err
	}
	sourceBranch, err := validateBranchForCLI(req.SourceBranch)
	if err != nil {
		return MigrationStartResult{}, err
	}

	env, secrets, cleanup, err := a.buildAuthEnv(req.Auth)
	if err != nil {
		return MigrationStartResult{}, err
	}
	defer cleanup()

	target := strings.ToLower(req.TargetSHA)
	base := strings.ToLower(req.SourceBaseSHA)
	final := strings.ToLower(req.SourceFinalSHA)

	// The source branch is the only place the previous baseline's final commit is guaranteed to be
	// reachable; the prepared target workspace only carries the new base history.
	refspec := "+" + fullBranchRef(sourceBranch) + ":refs/remotes/sofa/migrate-source"
	if _, _, _, err := a.runRemoteGit(ctx, workspaceDir, env, secrets, "fetch", "--no-tags", cleanURL, refspec); err != nil {
		return MigrationStartResult{}, fmt.Errorf("migration fetch source branch %q: %w", sourceBranch, err)
	}
	if !a.commitObjectExists(ctx, workspaceDir, env, secrets, final) {
		return MigrationStartResult{}, fmt.Errorf("migration source final commit %s is not available", final)
	}
	if base == final {
		return MigrationStartResult{StartSHA: target}, nil
	}
	if _, _, code, err := a.runGit(ctx, workspaceDir, env, secrets, "merge-base", "--is-ancestor", base, final); err != nil {
		if code == 1 {
			return MigrationStartResult{}, fmt.Errorf("migration source base %s is not an ancestor of %s", base, final)
		}
		return MigrationStartResult{}, err
	}

	changed, err := a.sourceChangedPaths(ctx, workspaceDir, env, secrets, base, final)
	if err != nil {
		return MigrationStartResult{}, err
	}
	kept := filterAuthorizedMigrationPaths(changed, req.WritablePaths, req.ForbiddenPrefixes)
	if len(kept) == 0 {
		return MigrationStartResult{StartSHA: target}, nil
	}

	patch, err := a.migrationPatch(ctx, workspaceDir, env, secrets, base, final, kept)
	if err != nil {
		return MigrationStartResult{}, err
	}
	if strings.TrimSpace(patch) == "" {
		return MigrationStartResult{StartSHA: target}, nil
	}

	indexFile, err := os.CreateTemp("", "sofa-migration-index-*")
	if err != nil {
		return MigrationStartResult{}, fmt.Errorf("create migration index: %w", err)
	}
	indexPath := indexFile.Name()
	if closeErr := indexFile.Close(); closeErr != nil {
		_ = os.Remove(indexPath)
		return MigrationStartResult{}, fmt.Errorf("close migration index: %w", closeErr)
	}
	defer func() { _ = os.Remove(indexPath) }()
	indexEnv := append(append([]string(nil), env...), "GIT_INDEX_FILE="+indexPath)

	if _, _, _, err := a.runGit(ctx, workspaceDir, indexEnv, secrets, "read-tree", target); err != nil {
		return MigrationStartResult{}, fmt.Errorf("migration read target tree: %w", err)
	}

	patchFile, err := os.CreateTemp("", "sofa-migration-patch-*")
	if err != nil {
		return MigrationStartResult{}, fmt.Errorf("create migration patch: %w", err)
	}
	patchPath := patchFile.Name()
	if _, err := patchFile.WriteString(patch); err != nil {
		_ = patchFile.Close()
		_ = os.Remove(patchPath)
		return MigrationStartResult{}, fmt.Errorf("write migration patch: %w", err)
	}
	if closeErr := patchFile.Close(); closeErr != nil {
		_ = os.Remove(patchPath)
		return MigrationStartResult{}, fmt.Errorf("close migration patch: %w", closeErr)
	}
	defer func() { _ = os.Remove(patchPath) }()

	_, stderr, applyCode, applyErr := a.runGit(ctx, workspaceDir, indexEnv, secrets, "apply", "--cached", "--3way", "--whitespace=nowarn", patchPath)
	conflicts, conflictErr := a.migrationUnmergedPaths(ctx, workspaceDir, indexEnv, secrets)
	if conflictErr != nil {
		return MigrationStartResult{}, fmt.Errorf("migration inspect unmerged entries: %w", conflictErr)
	}
	if len(conflicts) > 0 {
		details := strings.TrimSpace(stderr)
		if details == "" && applyErr != nil {
			details = applyErr.Error()
		}
		return MigrationStartResult{
			StartSHA:      target,
			Conflicted:    true,
			ConflictFiles: conflicts,
			Details:       details,
		}, nil
	}
	if applyErr != nil || applyCode != 0 {
		if applyErr != nil {
			return MigrationStartResult{}, fmt.Errorf("migration apply filtered patch: %w", applyErr)
		}
		return MigrationStartResult{}, fmt.Errorf("migration apply filtered patch exited with code %d", applyCode)
	}

	treeOut, _, _, err := a.runGit(ctx, workspaceDir, indexEnv, secrets, "write-tree")
	if err != nil {
		return MigrationStartResult{}, fmt.Errorf("migration write tree: %w", err)
	}
	treeSHA := strings.TrimSpace(treeOut)
	if !IsValidCommitSHA(treeSHA) {
		return MigrationStartResult{}, fmt.Errorf("migration produced an invalid tree sha %q", treeSHA)
	}
	targetTreeSHA, err := a.commitTreeSHA(ctx, workspaceDir, env, secrets, target)
	if err != nil {
		return MigrationStartResult{}, err
	}
	if treeSHA == targetTreeSHA {
		// The filtered net change did not alter the target tree; M1 is already the correct start.
		return MigrationStartResult{StartSHA: target}, nil
	}

	commitEnv, err := a.deterministicCommitEnv(ctx, workspaceDir, env, secrets, final)
	if err != nil {
		return MigrationStartResult{}, err
	}
	message := fmt.Sprintf(migrationCommitMessageFormat, base, final, target)
	out, _, _, err := a.runGit(ctx, workspaceDir, commitEnv, secrets, "commit-tree", treeSHA, "-p", target, "-m", message)
	if err != nil {
		return MigrationStartResult{}, fmt.Errorf("migration commit-tree: %w", err)
	}
	startSHA := strings.ToLower(strings.TrimSpace(out))
	if !IsValidCommitSHA(startSHA) {
		return MigrationStartResult{}, fmt.Errorf("migration produced an invalid commit sha %q", startSHA)
	}
	return MigrationStartResult{StartSHA: startSHA, Migrated: true}, nil
}

// CheckoutCommit checks commitSHA out into the prepared workspace's work branch.
func (a *CLIAdapter) CheckoutCommit(ctx context.Context, workspaceDir, commitSHA string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(workspaceDir) == "" {
		return errors.New("workspace directory is required")
	}
	if !IsValidCommitSHA(commitSHA) {
		return fmt.Errorf("%w: %q", ErrInvalidBaseSHA, commitSHA)
	}
	env, secrets, cleanup, err := a.buildAuthEnv(AuthConfig{})
	if err != nil {
		return err
	}
	defer cleanup()
	if _, _, _, err := a.runGit(ctx, workspaceDir, env, secrets, "checkout", "-B", "work", strings.ToLower(commitSHA)); err != nil {
		return fmt.Errorf("migration checkout %s: %w", commitSHA, err)
	}
	return nil
}

// EnsureMigrationCommit reports whether commitSHA is present locally, fetching fetchBranch from
// repoURL when it is not. A missing branch or commit is a (false, nil) signal, not an error, so the
// runner can decide whether the migration can be reconstructed.
func (a *CLIAdapter) EnsureMigrationCommit(ctx context.Context, workspaceDir, repoURL, fetchBranch, commitSHA string, auth AuthConfig) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if strings.TrimSpace(workspaceDir) == "" {
		return false, errors.New("workspace directory is required")
	}
	if !IsValidCommitSHA(commitSHA) {
		return false, fmt.Errorf("%w: %q", ErrInvalidBaseSHA, commitSHA)
	}
	env, secrets, cleanup, err := a.buildAuthEnv(auth)
	if err != nil {
		return false, err
	}
	defer cleanup()

	sha := strings.ToLower(commitSHA)
	if a.commitObjectExists(ctx, workspaceDir, env, secrets, sha) {
		return true, nil
	}
	if strings.TrimSpace(fetchBranch) == "" || strings.TrimSpace(repoURL) == "" {
		return false, nil
	}
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return false, err
	}
	cleanBranch, err := validateBranchForCLI(fetchBranch)
	if err != nil {
		return false, err
	}
	tip, err := a.lsRemoteBranchSHA(ctx, cleanURL, cleanBranch, env, secrets)
	if err != nil {
		return false, err
	}
	if tip == "" {
		return false, nil
	}
	refspec := "+" + fullBranchRef(cleanBranch) + ":refs/remotes/sofa/migrate-bound"
	if _, _, _, err := a.runRemoteGit(ctx, workspaceDir, env, secrets, "fetch", "--no-tags", cleanURL, refspec); err != nil {
		return false, fmt.Errorf("migration fetch bound branch %q: %w", cleanBranch, err)
	}
	return a.commitObjectExists(ctx, workspaceDir, env, secrets, sha), nil
}

func (a *CLIAdapter) commitObjectExists(ctx context.Context, workDir string, env, secrets []string, sha string) bool {
	_, _, code, err := a.runGit(ctx, workDir, env, secrets, "cat-file", "-e", sha+"^{commit}")
	if err != nil {
		return false
	}
	return code == 0
}

// sourceChangedPaths lists the net source-side changes with rename detection, so both endpoints of
// a rename can be authorized atomically.
func (a *CLIAdapter) sourceChangedPaths(ctx context.Context, workDir string, env, secrets []string, base, final string) ([]ChangedPath, error) {
	out, _, _, err := a.runGit(ctx, workDir, env, secrets, "-c", "core.quotepath=false", "diff", "--name-status", "-z", "--find-renames", "--no-ext-diff", base, final)
	if err != nil {
		return nil, fmt.Errorf("migration list source changes: %w", err)
	}
	return parseNameStatusZ(out)
}

// parseNameStatusZ parses `git diff --name-status -z` output. Renames and copies carry an origin
// path so callers can authorize both ends.
func parseNameStatusZ(raw string) ([]ChangedPath, error) {
	tokens := strings.Split(raw, "\x00")
	var out []ChangedPath
	for i := 0; i < len(tokens); i++ {
		status := tokens[i]
		if status == "" {
			continue
		}
		switch status[0] {
		case 'R', 'C':
			if i+2 >= len(tokens) {
				return nil, fmt.Errorf("malformed rename/copy entry %q", status)
			}
			oldPath := filepath.ToSlash(tokens[i+1])
			newPath := filepath.ToSlash(tokens[i+2])
			i += 2
			out = append(out, ChangedPath{Path: newPath, OldPath: oldPath})
		case 'A', 'D', 'M', 'T', 'U', 'X', 'B':
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("malformed change entry %q", status)
			}
			path := filepath.ToSlash(tokens[i+1])
			i++
			out = append(out, ChangedPath{Path: path})
		default:
			return nil, fmt.Errorf("unexpected name-status entry %q", status)
		}
	}
	return out, nil
}

// filterAuthorizedMigrationPaths drops every path (and both rename endpoints) that
// FindUnauthorizedPathsWithForbidden rejects. A rename survives only when both ends are authorized.
func filterAuthorizedMigrationPaths(changed []ChangedPath, writable []string, forbidden []string) []ChangedPath {
	unauthorized := FindUnauthorizedPathsWithForbidden(changed, writable, forbidden)
	if len(unauthorized) == 0 {
		return changed
	}
	denied := make(map[string]struct{}, len(unauthorized))
	for _, p := range unauthorized {
		denied[p] = struct{}{}
	}
	kept := make([]ChangedPath, 0, len(changed))
	for _, cp := range changed {
		if _, bad := denied[cleanRelPOSIXPath(cp.Path)]; bad {
			continue
		}
		if cp.OldPath != "" {
			if _, bad := denied[cleanRelPOSIXPath(cp.OldPath)]; bad {
				continue
			}
		}
		kept = append(kept, cp)
	}
	return kept
}

// migrationPatch renders one binary-safe, no-rename patch section per authorized changed path. A
// rename becomes an explicit delete+add pair so the temporary index applies exactly the filtered
// net effect.
func (a *CLIAdapter) migrationPatch(ctx context.Context, workDir string, env, secrets []string, base, final string, changed []ChangedPath) (string, error) {
	var patch strings.Builder
	for _, cp := range changed {
		paths := []string{cp.Path}
		if cp.OldPath != "" {
			paths = []string{cp.OldPath, cp.Path}
		}
		args := append([]string{
			"-c", "core.quotepath=false",
			"diff", "--binary", "--no-renames", "--full-index", "--no-ext-diff", base, final, "--",
		}, paths...)
		out, _, _, err := a.runGit(ctx, workDir, env, secrets, args...)
		if err != nil {
			return "", fmt.Errorf("migration diff %s: %w", strings.Join(paths, ", "), err)
		}
		if strings.TrimSpace(out) == "" {
			continue
		}
		patch.WriteString(out)
		if !strings.HasSuffix(out, "\n") {
			patch.WriteString("\n")
		}
	}
	return patch.String(), nil
}

// migrationUnmergedPaths lists the paths left unmerged in the temporary index.
func (a *CLIAdapter) migrationUnmergedPaths(ctx context.Context, workDir string, env, secrets []string) ([]string, error) {
	out, _, _, err := a.runGit(ctx, workDir, env, secrets, "-c", "core.quotepath=false", "ls-files", "-u", "-z")
	if err != nil {
		return nil, err
	}
	return parseUnmergedLsFilesZ(out), nil
}

// parseUnmergedLsFilesZ parses `git ls-files -u -z` records (`<mode> <sha> <stage>\t<path>`) into a
// sorted, deduplicated path list.
func parseUnmergedLsFilesZ(raw string) []string {
	if raw == "" {
		return nil
	}
	seen := make(map[string]struct{})
	for _, record := range strings.Split(raw, "\x00") {
		if record == "" {
			continue
		}
		_, pathPart, ok := strings.Cut(record, "\t")
		if !ok || pathPart == "" {
			continue
		}
		seen[filepath.ToSlash(pathPart)] = struct{}{}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
