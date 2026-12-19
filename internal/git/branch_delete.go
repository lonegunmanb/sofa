package git

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	// RemoteBranchDeleteChunkSize limits how many ref deletions one git push carries.
	RemoteBranchDeleteChunkSize = 50
	// DefaultRemoteBranchDeleteTimeout bounds each remote discovery/push batch.
	DefaultRemoteBranchDeleteTimeout = 60 * time.Second
)

// DeleteRemoteBranches idempotently deletes branches from one repository. It pre-filters against
// a single ls-remote --heads call, deletes remaining refs in bounded chunks, and returns every
// branch confirmed absent or deleted before any error so callers can prune ledger entries.
func (a *CLIAdapter) DeleteRemoteBranches(
	ctx context.Context, repoURL string, branches []string, auth AuthConfig,
) ([]string, error) {
	cleanURL, err := validateRepoURLForCLI(repoURL)
	if err != nil {
		return nil, err
	}
	targets, err := normalizeBranchDeleteTargets(branches)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, nil
	}
	if err := a.authorizeBranchDeletes(cleanURL, targets); err != nil {
		return nil, err
	}
	env, secrets, cleanup, err := a.buildAuthEnvCtx(ctx, cleanURL, auth)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	existing, objectFormat, err := a.lsRemoteHeadRefs(ctx, cleanURL, env, secrets)
	if err != nil {
		return nil, err
	}
	return a.deleteRemoteBranchChunks(ctx, cleanURL, targets, existing, objectFormat, env, secrets)
}

func normalizeBranchDeleteTargets(branches []string) ([]string, error) {
	out := make([]string, 0, len(branches))
	seen := make(map[string]struct{}, len(branches))
	for _, raw := range branches {
		clean, err := validateBranchForCLI(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out, nil
}

func (a *CLIAdapter) authorizeBranchDeletes(repoURL string, branches []string) error {
	if a.Ledger == nil {
		return nil
	}
	for _, branch := range branches {
		if err := a.Ledger.EnsureDeletable(repoURL, branch); err != nil {
			return err
		}
	}
	return nil
}

func (a *CLIAdapter) remoteBranchDeleteTimeout() time.Duration {
	if a != nil && a.branchDeleteTimeout > 0 {
		return a.branchDeleteTimeout
	}
	return DefaultRemoteBranchDeleteTimeout
}

func (a *CLIAdapter) withRemoteBranchDeleteTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, a.remoteBranchDeleteTimeout())
}

func (a *CLIAdapter) lsRemoteHeadRefs(
	ctx context.Context, repoURL string, env, secrets []string,
) (map[string]struct{}, string, error) {
	callCtx, cancel := a.withRemoteBranchDeleteTimeout(ctx)
	defer cancel()
	stdout, _, _, err := a.runRemoteGit(callCtx, "", env, secrets, "ls-remote", "--heads", repoURL)
	if err != nil {
		return nil, "", err
	}
	refs, objectFormat := parseRemoteHeadRefs(stdout)
	return refs, objectFormat, nil
}

func parseRemoteHeadRefs(stdout string) (map[string]struct{}, string) {
	refs := make(map[string]struct{})
	objectFormat := ""
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[1], "refs/heads/") {
			refs[fields[1]] = struct{}{}
			if objectFormat == "" {
				objectFormat = objectFormatForSHA(fields[0])
			}
		}
	}
	return refs, objectFormat
}

func (a *CLIAdapter) initBranchDeleteRepo(
	ctx context.Context, objectFormat string, env, secrets []string,
) (string, func(), error) {
	if a != nil && a.runGitHook != nil {
		return "", func() {}, nil
	}
	tmpDir, err := os.MkdirTemp("", "sofa-branch-delete-*")
	if err != nil {
		return "", nil, fmt.Errorf("create branch delete workdir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	initArgs := []string{"init", "--bare"}
	if objectFormat == "sha256" {
		initArgs = append(initArgs, "--object-format=sha256")
	}
	initCtx, cancel := a.withRemoteBranchDeleteTimeout(ctx)
	defer cancel()
	if _, _, _, err := a.runGit(initCtx, tmpDir, env, secrets, initArgs...); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("init branch delete repo: %w", err)
	}
	return tmpDir, cleanup, nil
}

func (a *CLIAdapter) deleteRemoteBranchChunks(
	ctx context.Context,
	repoURL string,
	branches []string,
	existing map[string]struct{},
	objectFormat string,
	env, secrets []string,
) ([]string, error) {
	confirmed := make(map[string]struct{}, len(branches))
	toDelete := make([]string, 0, len(branches))
	for _, branch := range branches {
		if _, ok := existing[fullBranchRef(branch)]; ok {
			toDelete = append(toDelete, branch)
			continue
		}
		confirmed[branch] = struct{}{}
	}
	if len(toDelete) == 0 {
		return orderedConfirmedBranches(branches, confirmed), nil
	}
	pushWorkDir, cleanupRepo, err := a.initBranchDeleteRepo(ctx, objectFormat, env, secrets)
	if err != nil {
		return orderedConfirmedBranches(branches, confirmed), err
	}
	defer cleanupRepo()
	for start := 0; start < len(toDelete); start += RemoteBranchDeleteChunkSize {
		end := min(start+RemoteBranchDeleteChunkSize, len(toDelete))
		chunk := toDelete[start:end]
		chunkConfirmed, err := a.deleteRemoteBranchChunk(ctx, pushWorkDir, repoURL, chunk, env, secrets)
		for _, branch := range chunkConfirmed {
			confirmed[branch] = struct{}{}
		}
		if err != nil {
			return orderedConfirmedBranches(branches, confirmed), err
		}
	}
	return orderedConfirmedBranches(branches, confirmed), nil
}

func (a *CLIAdapter) deleteRemoteBranchChunk(
	ctx context.Context, pushWorkDir, repoURL string, chunk, env, secrets []string,
) ([]string, error) {
	callCtx, cancel := a.withRemoteBranchDeleteTimeout(ctx)
	defer cancel()
	stdout, stderr, pushErr := a.pushBranchDeleteChunk(callCtx, pushWorkDir, repoURL, chunk, env, secrets)
	if pushErr == nil {
		return chunk, nil
	}
	statusConfirmed := deletedBranchesFromPushOutput(chunk, stdout, stderr)
	if callCtx.Err() != nil {
		return statusConfirmed, pushErr
	}
	probeConfirmed, probeErr := a.confirmRemoteBranchesAbsent(callCtx, repoURL, chunk, env, secrets)
	if probeErr == nil {
		return probeConfirmed, pushErr
	}
	return statusConfirmed, pushErr
}

func (a *CLIAdapter) pushBranchDeleteChunk(
	ctx context.Context, pushWorkDir, repoURL string, chunk, env, secrets []string,
) (string, string, error) {
	args := make([]string, 0, 3+len(chunk))
	args = append(args, "push", "--porcelain", repoURL)
	for _, branch := range chunk {
		args = append(args, ":"+fullBranchRef(branch))
	}
	stdout, stderr, _, err := a.runRemoteGit(ctx, pushWorkDir, env, secrets, args...)
	if err != nil {
		return stdout, stderr, fmt.Errorf("delete remote branches in %s: %w", repoURL, err)
	}
	return stdout, stderr, nil
}

// confirmRemoteBranchesAbsent asks the remote for the chunk's exact refs after a failed push so
// refs that Git already deleted in a non-atomic partial push are reported for ledger pruning.
func (a *CLIAdapter) confirmRemoteBranchesAbsent(
	ctx context.Context, repoURL string, chunk, env, secrets []string,
) ([]string, error) {
	args := make([]string, 0, 3+len(chunk))
	args = append(args, "ls-remote", "--heads", repoURL)
	for _, branch := range chunk {
		args = append(args, fullBranchRef(branch))
	}
	stdout, _, _, err := a.runRemoteGit(ctx, "", env, secrets, args...)
	if err != nil {
		return nil, err
	}
	exists, _ := parseRemoteHeadRefs(stdout)
	confirmed := make(map[string]struct{}, len(chunk))
	for _, branch := range chunk {
		if _, ok := exists[fullBranchRef(branch)]; !ok {
			confirmed[branch] = struct{}{}
		}
	}
	return orderedConfirmedBranches(chunk, confirmed), nil
}

func deletedBranchesFromPushOutput(chunk []string, stdout, stderr string) []string {
	wanted := make(map[string]struct{}, len(chunk))
	for _, branch := range chunk {
		wanted[branch] = struct{}{}
	}
	confirmed := make(map[string]struct{})
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		branch, ok := deletedBranchFromPorcelainLine(line)
		if !ok {
			branch, ok = deletedBranchFromDefaultStatusLine(line)
		}
		if _, exists := wanted[branch]; ok && exists {
			confirmed[branch] = struct{}{}
		}
	}
	for _, rawLine := range strings.Split(stderr, "\n") {
		branch, ok := deletedBranchFromDefaultStatusLine(strings.TrimSuffix(rawLine, "\r"))
		if _, exists := wanted[branch]; ok && exists {
			confirmed[branch] = struct{}{}
		}
	}
	return orderedConfirmedBranches(chunk, confirmed)
}

// deletedBranchFromPorcelainLine accepts only Git's structured porcelain deletion record:
// "-\t:refs/heads/<branch>\t[deleted]". Diagnostics and rejection records never match.
func deletedBranchFromPorcelainLine(line string) (string, bool) {
	fields := strings.Split(line, "\t")
	if len(fields) != 3 || fields[0] != "-" || fields[2] != "[deleted]" {
		return "", false
	}
	ref, ok := strings.CutPrefix(fields[1], ":refs/heads/")
	if !ok || ref == "" {
		return "", false
	}
	return ref, true
}

// deletedBranchFromDefaultStatusLine accepts only Git's exact default deletion record:
// "- [deleted] <branch>". Hook diagnostics and rejection lines have different fields.
func deletedBranchFromDefaultStatusLine(line string) (string, bool) {
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != "-" || fields[1] != "[deleted]" {
		return "", false
	}
	return fields[2], true
}

func orderedConfirmedBranches(branches []string, confirmed map[string]struct{}) []string {
	out := make([]string, 0, len(confirmed))
	for _, branch := range branches {
		if _, ok := confirmed[branch]; ok {
			out = append(out, branch)
		}
	}
	return out
}
