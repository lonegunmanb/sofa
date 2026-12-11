//go:build integration

package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(sanitizedGitBaseEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func initBareRepoWithBaseCommit(t *testing.T) (bareDir, seedDir, baseSHA string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	seedDir = filepath.Join(root, "seed")

	runTestGit(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	runTestGit(t, seedDir, "init")
	runTestGit(t, seedDir, "config", "user.name", "seed")
	runTestGit(t, seedDir, "config", "user.email", "seed@sofa.local")
	runTestGit(t, seedDir, "config", "commit.gpgsign", "false")
	runTestGit(t, seedDir, "config", "core.autocrlf", "false")

	writeSeedFile := func(rel, content string) {
		full := filepath.Join(seedDir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}

	writeSeedFile("go.mod", "module example.com/test\n\ngo 1.24\n")
	writeSeedFile("cmd/app.go", "package main\nfunc main() {}\n")
	writeSeedFile("internal/keep.go", "package internal\n")
	writeSeedFile("README.md", "original readme\n")
	writeSeedFile("docs/old.txt", "old doc\n")
	writeSeedFile("shared.txt", "line1-base\nline2-base\n")

	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "initial")
	runTestGit(t, seedDir, "branch", "-M", "main")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	baseSHA = runTestGit(t, seedDir, "rev-parse", "HEAD")
	return bareDir, seedDir, baseSHA
}

func TestCLIAdapterWorkspaceRevertPushContainsAndDeleteIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, baseSHA := initBareRepoWithBaseCommit(t)

	// Create a divergent commit on branch "other" for non-ancestor verification.
	runTestGit(t, seedDir, "checkout", "-b", "other")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "other.txt"), []byte("other\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "other commit")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/other")
	otherSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")
	runTestGit(t, seedDir, "checkout", "main")

	ledger := NewLedger(SourceRef{URL: bareDir, Branch: "main"})
	adapter := NewCLIAdapter(CLIAdapterOptions{Ledger: ledger})

	resolvedSHA, err := adapter.ResolveBranchSHA(ctx, bareDir, "main", AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, baseSHA, resolvedSHA)

	// Prepare isolated workspace from pinned SHA.
	wsDir := filepath.Join(t.TempDir(), "workspace")
	require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, "main", baseSHA, wsDir, AuthConfig{}))

	headSHA0, err := adapter.HeadSHA(ctx, wsDir)
	require.NoError(t, err)
	require.Equal(t, baseSHA, headSHA0)

	// .git/config must contain zero remote URLs or credentials.
	gitConfigBytes, err := os.ReadFile(filepath.Join(wsDir, ".git", "config"))
	require.NoError(t, err)
	gitConfigText := string(gitConfigBytes)
	require.NotContains(t, gitConfigText, "[remote ")
	require.NotContains(t, gitConfigText, "extraHeader")
	require.NotContains(t, gitConfigText, "Authorization")

	// Reject pinSHA that does not belong to fetchBranch.
	badWsDir := filepath.Join(t.TempDir(), "bad-ws")
	err = adapter.PrepareWorkspace(ctx, bareDir, "main", otherSHA, badWsDir, AuthConfig{})
	require.Error(t, err)

	// Create mixed authorized & unauthorized modifications:
	// 1) Authorized tracked edit
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, "cmd", "app.go"), []byte("package main\nfunc main() { println(1) }\n"), 0o644))
	// 2) Unauthorized tracked edit
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("tampered readme\n"), 0o644))
	// 3) Unauthorized staged new file
	require.NoError(t, os.MkdirAll(filepath.Join(wsDir, "secret"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, "secret", "staged_new.txt"), []byte("secret\n"), 0o644))
	runTestGit(t, wsDir, "add", "secret/staged_new.txt")
	// 4) Unauthorized untracked nested file
	require.NoError(t, os.MkdirAll(filepath.Join(wsDir, "forbidden", "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, "forbidden", "sub", "untracked.txt"), []byte("bad\n"), 0o644))
	// 4b) Unauthorized untracked nested git repository (with a committed file so .git/objects exists)
	subRepoDir := filepath.Join(wsDir, "forbidden_subrepo")
	require.NoError(t, os.MkdirAll(subRepoDir, 0o755))
	runTestGit(t, subRepoDir, "init")
	runTestGit(t, subRepoDir, "config", "user.name", "nested")
	runTestGit(t, subRepoDir, "config", "user.email", "nested@sofa.local")
	runTestGit(t, subRepoDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(subRepoDir, "nested.txt"), []byte("nested\n"), 0o644))
	runTestGit(t, subRepoDir, "add", "nested.txt")
	runTestGit(t, subRepoDir, "commit", "-m", "nested init")
	// 5) Rename where destination is unauthorized (forbidden_mv/moved.go)
	require.NoError(t, os.MkdirAll(filepath.Join(wsDir, "forbidden_mv"), 0o755))
	runTestGit(t, wsDir, "mv", "internal/keep.go", "forbidden_mv/moved.go")
	// 6) Rename where source is unauthorized (docs/old.txt -> cmd/from_docs.txt)
	runTestGit(t, wsDir, "mv", "docs/old.txt", "cmd/from_docs.txt")

	changed, err := adapter.StatusPaths(ctx, wsDir)
	require.NoError(t, err)
	unauth := FindUnauthorizedPaths(changed, []string{"cmd/**", "internal/**/*.go"})
	require.Equal(t, []string{
		"README.md",
		"docs/old.txt",
		"forbidden/sub/untracked.txt",
		"forbidden_mv/moved.go",
		"forbidden_subrepo",
		"secret/staged_new.txt",
	}, unauth)

	require.NoError(t, adapter.RevertPaths(ctx, wsDir, unauth))

	// Authorized cmd/app.go modification must remain intact.
	appBytes, err := os.ReadFile(filepath.Join(wsDir, "cmd", "app.go"))
	require.NoError(t, err)
	require.Contains(t, string(appBytes), "println(1)")

	// Unauthorized changes must be reverted/removed and empty dirs pruned.
	readmeBytes, err := os.ReadFile(filepath.Join(wsDir, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "original readme\n", strings.ReplaceAll(string(readmeBytes), "\r\n", "\n"))

	oldDocBytes, err := os.ReadFile(filepath.Join(wsDir, "docs", "old.txt"))
	require.NoError(t, err)
	require.Equal(t, "old doc\n", strings.ReplaceAll(string(oldDocBytes), "\r\n", "\n"))

	_, err = os.Stat(filepath.Join(wsDir, "secret"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(wsDir, "forbidden"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(wsDir, "forbidden_mv"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(wsDir, "forbidden_subrepo"))
	require.ErrorIs(t, err, os.ErrNotExist)

	// Ledger guard blocks pushing unregistered branch.
	ckpt1 := CheckpointBranchName("run1", "worker.impl", 1)
	workBranch := WorkBranchName("run1", "worker.impl")
	_, _, err = adapter.CommitAllAndPush(ctx, wsDir, bareDir, ckpt1, "unregistered", AuthConfig{})
	require.ErrorIs(t, err, ErrUnregisteredBranch)

	// Register and push ckpt1 (has changes -> committed == true).
	require.NoError(t, ledger.Register(bareDir, ckpt1, baseSHA, KindCheckpointBranch, "worker.impl", 1))
	ckptSHA, committed, err := adapter.CommitAllAndPush(ctx, wsDir, bareDir, ckpt1, "epoch 1 ckpt", AuthConfig{})
	require.NoError(t, err)
	require.True(t, committed)
	require.True(t, IsValidCommitSHA(ckptSHA))
	require.NotEqual(t, baseSHA, ckptSHA)

	// Register and push workBranch on clean tree (committed == false, still pushes remote branch).
	require.NoError(t, ledger.Register(bareDir, workBranch, baseSHA, KindWorkBranch, "worker.impl", 1))
	workSHA, committed, err := adapter.CommitAllAndPush(ctx, wsDir, bareDir, workBranch, "publish work", AuthConfig{})
	require.NoError(t, err)
	require.False(t, committed)
	require.Equal(t, ckptSHA, workSHA)

	// BranchContainsSHA: ancestor, equal, non-ancestor, and missing branch.
	headSHA, contains, err := adapter.BranchContainsSHA(ctx, bareDir, workBranch, baseSHA, AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, ckptSHA, headSHA)
	require.True(t, contains)

	headSHA, contains, err = adapter.BranchContainsSHA(ctx, bareDir, workBranch, ckptSHA, AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, ckptSHA, headSHA)
	require.True(t, contains)

	headSHA, contains, err = adapter.BranchContainsSHA(ctx, bareDir, workBranch, otherSHA, AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, ckptSHA, headSHA)
	require.False(t, contains)

	headSHA, contains, err = adapter.BranchContainsSHA(ctx, bareDir, "sofa/work/run1/missing", baseSHA, AuthConfig{})
	require.NoError(t, err)
	require.Empty(t, headSHA)
	require.False(t, contains)

	// DeleteRemoteBranch: ledger guard rejects unregistered and protected source (even with KindMergeBranch),
	// deletes registered non-source branch, and is idempotent.
	err = adapter.DeleteRemoteBranch(ctx, bareDir, "other", AuthConfig{})
	require.ErrorIs(t, err, ErrUnregisteredBranch)

	require.NoError(t, ledger.Register(bareDir, "main", baseSHA, KindMergeBranch, "merge.release", 1))
	err = adapter.DeleteRemoteBranch(ctx, bareDir, "main", AuthConfig{})
	require.ErrorIs(t, err, ErrProtectedSourceBranch)
	err = adapter.DeleteRemoteBranch(ctx, bareDir, "refs/heads/main", AuthConfig{})
	require.ErrorIs(t, err, ErrProtectedSourceBranch)
	mainStillSHA, err := adapter.ResolveBranchSHA(ctx, bareDir, "main", AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, baseSHA, mainStillSHA)

	require.NoError(t, adapter.DeleteRemoteBranch(ctx, bareDir, ckpt1, AuthConfig{}))
	headSHA, contains, err = adapter.BranchContainsSHA(ctx, bareDir, ckpt1, ckptSHA, AuthConfig{})
	require.NoError(t, err)
	require.Empty(t, headSHA)
	require.False(t, contains)

	// Idempotent repeat delete.
	require.NoError(t, adapter.DeleteRemoteBranch(ctx, bareDir, ckpt1, AuthConfig{}))
}

func TestCLIAdapterRebaseCandidateIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, _ := initBareRepoWithBaseCommit(t)

	// Create clean candidate branch modifying clean.txt.
	runTestGit(t, seedDir, "checkout", "-b", "feat_clean")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "clean.txt"), []byte("clean change\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "clean candidate")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/feat_clean")

	// Create conflicting candidate branch modifying line 1 of shared.txt.
	runTestGit(t, seedDir, "checkout", "main")
	runTestGit(t, seedDir, "checkout", "-b", "feat_conflict")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "shared.txt"), []byte("line1-candidate\nline2-base\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "conflicting candidate")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/feat_conflict")

	// Advance main with both a non-conflicting file and a conflicting edit on line 1 of shared.txt.
	runTestGit(t, seedDir, "checkout", "main")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "main_only.txt"), []byte("from main\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "shared.txt"), []byte("line1-main\nline2-base\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "advance main")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	targetSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")

	adapter := NewCLIAdapter(CLIAdapterOptions{})

	// 1) Clean rebase leaves workDir checked out at RebasedSHA.
	cleanWorkDir := filepath.Join(t.TempDir(), "rebase-clean")
	cleanOutcome, err := adapter.RebaseCandidate(ctx, bareDir, "main", "feat_clean", cleanWorkDir, AuthConfig{})
	require.NoError(t, err)
	require.False(t, cleanOutcome.Conflicted)
	require.Equal(t, targetSHA, cleanOutcome.TargetSHA)
	require.True(t, IsValidCommitSHA(cleanOutcome.RebasedSHA))
	require.NotEqual(t, targetSHA, cleanOutcome.RebasedSHA)

	headAtWorkDir := runTestGit(t, cleanWorkDir, "rev-parse", "HEAD")
	require.Equal(t, cleanOutcome.RebasedSHA, headAtWorkDir)
	_, err = os.Stat(filepath.Join(cleanWorkDir, "main_only.txt"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(cleanWorkDir, "clean.txt"))
	require.NoError(t, err)

	// 2) Conflicting rebase reports Conflicted=true, ConflictFiles, TargetSHA, and aborts cleanly.
	conflictWorkDir := filepath.Join(t.TempDir(), "rebase-conflict")
	conflictOutcome, err := adapter.RebaseCandidate(ctx, bareDir, "main", "feat_conflict", conflictWorkDir, AuthConfig{})
	require.NoError(t, err)
	require.True(t, conflictOutcome.Conflicted)
	require.Equal(t, targetSHA, conflictOutcome.TargetSHA)
	require.Empty(t, conflictOutcome.RebasedSHA)
	require.Equal(t, []string{"shared.txt"}, conflictOutcome.ConflictFiles)
	require.NotEmpty(t, conflictOutcome.Details)

	_, rebaseMergeErr := os.Stat(filepath.Join(conflictWorkDir, ".git", "rebase-merge"))
	require.ErrorIs(t, rebaseMergeErr, os.ErrNotExist)
	_, rebaseApplyErr := os.Stat(filepath.Join(conflictWorkDir, ".git", "rebase-apply"))
	require.ErrorIs(t, rebaseApplyErr, os.ErrNotExist)
	// Every strategy must leave no staged, unstaged, or untracked residue after cleanup.
	require.Empty(t, strings.TrimSpace(runTestGit(t, conflictWorkDir, "status", "--porcelain")),
		"rebase conflict cleanup must leave a clean worktree")
}

func TestCLIAdapterPushCommitAndForceWithLeaseIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, baseSHA := initBareRepoWithBaseCommit(t)

	ledger := NewLedger(SourceRef{URL: bareDir, Branch: "main"})
	adapter := NewCLIAdapter(CLIAdapterOptions{Ledger: ledger})

	// Create two candidate commits locally in separate branches.
	runTestGit(t, seedDir, "checkout", "-b", "cand1")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "c1.txt"), []byte("c1\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "c1")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/cand1")

	runTestGit(t, seedDir, "checkout", "main")
	runTestGit(t, seedDir, "checkout", "-b", "cand2")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "c2.txt"), []byte("c2\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "c2")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/cand2")

	mergeBranch := WorkBranchName("run-push", "merge.integrate")
	// Unregistered branch must be rejected by Ledger.
	err := adapter.PushCommit(ctx, seedDir, bareDir, mergeBranch, baseSHA, "", AuthConfig{})
	require.ErrorIs(t, err, ErrUnregisteredBranch)

	require.NoError(t, ledger.Register(bareDir, mergeBranch, baseSHA, KindMergeBranch, "merge.integrate", 1))
	require.NoError(t, adapter.PushCommit(ctx, seedDir, bareDir, mergeBranch, baseSHA, "", AuthConfig{}))

	// Rebase cand1 onto mergeBranch and advance mergeBranch with exact expectedOldRemoteSHA.
	rebaseDir1 := filepath.Join(t.TempDir(), "rebase1")
	out1, err := adapter.RebaseCandidate(ctx, bareDir, mergeBranch, "cand1", rebaseDir1, AuthConfig{})
	require.NoError(t, err)
	require.False(t, out1.Conflicted)
	require.Equal(t, baseSHA, out1.TargetSHA)
	require.NoError(t, adapter.PushCommit(ctx, rebaseDir1, bareDir, mergeBranch, out1.RebasedSHA, out1.TargetSHA, AuthConfig{}))

	// Stale lease (baseSHA instead of out1.RebasedSHA) must fail safely without overwriting.
	rebaseDir2 := filepath.Join(t.TempDir(), "rebase2")
	out2, err := adapter.RebaseCandidate(ctx, bareDir, mergeBranch, "cand2", rebaseDir2, AuthConfig{})
	require.NoError(t, err)
	require.False(t, out2.Conflicted)
	require.Equal(t, out1.RebasedSHA, out2.TargetSHA)

	err = adapter.PushCommit(ctx, rebaseDir2, bareDir, mergeBranch, out2.RebasedSHA, baseSHA, AuthConfig{})
	require.Error(t, err)

	tipAfterStale, err := adapter.ResolveBranchSHA(ctx, bareDir, mergeBranch, AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, out1.RebasedSHA, tipAfterStale)

	// Exact lease succeeds.
	require.NoError(t, adapter.PushCommit(ctx, rebaseDir2, bareDir, mergeBranch, out2.RebasedSHA, out2.TargetSHA, AuthConfig{}))
	tipAfterValid, err := adapter.ResolveBranchSHA(ctx, bareDir, mergeBranch, AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, out2.RebasedSHA, tipAfterValid)
}

func TestCLIAdapterPrepareWorkspacePreservesLFUnderGlobalAutoCRLFIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoWithBaseCommit(t)

	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(globalCfg, []byte("[core]\n\tautocrlf = true\n"), 0o644))
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	wsDir := filepath.Join(t.TempDir(), "ws-lf")
	require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, "main", baseSHA, wsDir, AuthConfig{}))

	raw, err := os.ReadFile(filepath.Join(wsDir, "cmd", "app.go"))
	require.NoError(t, err)
	require.NotContains(t, string(raw), "\r\n", "PrepareWorkspace must preserve exact LF bytes even when global git config sets core.autocrlf=true")
	require.Equal(t, "package main\nfunc main() {}\n", string(raw))
}

// TestCLIAdapterHostWorkspaceCloneSyncAndExcludeIntegration covers the host workspace contract end
// to end against a real repository: `/.sofa/` exclusion, `--depth=1 --no-local` shallow clones, and
// worktree change syncing that never leaks `.sofa` or `.git` into the clone.
func TestCLIAdapterHostWorkspaceCloneSyncAndExcludeIntegration(t *testing.T) {
	ctx := context.Background()
	_, seedDir, baseSHA := initBareRepoWithBaseCommit(t)

	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	runTestGit(t, root, "clone", seedDir, workspace)
	adapter := NewCLIAdapter(CLIAdapterOptions{})

	require.NoError(t, adapter.EnsureSofaExclude(ctx, workspace))
	require.NoError(t, adapter.EnsureSofaExclude(ctx, workspace), "EnsureSofaExclude must be idempotent")
	excludeBody, err := os.ReadFile(filepath.Join(workspace, ".git", "info", "exclude"))
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(excludeBody), SofaExcludePattern), "the exclude pattern must be written once")

	cloneDir := filepath.Join(root, "qc-workspace-r1")
	require.NoError(t, adapter.CloneShallowSnapshot(ctx, workspace, cloneDir))
	shallowInfo, err := os.Stat(filepath.Join(cloneDir, ".git", "shallow"))
	require.NoError(t, err, "the clone must be shallow")
	require.False(t, shallowInfo.IsDir())
	require.Equal(t, baseSHA, runTestGit(t, cloneDir, "rev-parse", "HEAD"))

	// A commit created in the source after the clone must not be reachable from the clone.
	runTestGit(t, workspace, "config", "user.name", "sofa")
	runTestGit(t, workspace, "config", "user.email", "sofa@sofa.local")
	runTestGit(t, workspace, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "late.txt"), []byte("late\n"), 0o644))
	runTestGit(t, workspace, "add", "-A")
	runTestGit(t, workspace, "commit", "-m", "late commit")
	lateSHA := runTestGit(t, workspace, "rev-parse", "HEAD")
	require.NotEqual(t, lateSHA, runTestGit(t, cloneDir, "rev-parse", "HEAD"))

	// Dirty worktree changes (add/modify/delete) must be synced into the clone.
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "README.md"), []byte("mutated readme\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "added.txt"), []byte("added\n"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(workspace, "docs", "old.txt")))
	sofaDir := filepath.Join(workspace, ".sofa", "artifacts")
	require.NoError(t, os.MkdirAll(sofaDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sofaDir, "summary.md"), []byte("# summary\n"), 0o600))

	require.NoError(t, adapter.SyncWorktreeChanges(ctx, workspace, cloneDir))

	readmeBody, err := os.ReadFile(filepath.Join(cloneDir, "README.md"))
	require.NoError(t, err)
	require.Equal(t, "mutated readme\n", string(readmeBody))
	addedBody, err := os.ReadFile(filepath.Join(cloneDir, "added.txt"))
	require.NoError(t, err)
	require.Equal(t, "added\n", string(addedBody))
	_, statErr := os.Stat(filepath.Join(cloneDir, "docs", "old.txt"))
	require.True(t, os.IsNotExist(statErr), "deleted files must be removed from the clone")
	_, statErr = os.Stat(filepath.Join(cloneDir, ".sofa"))
	require.True(t, os.IsNotExist(statErr), ".sofa must never be synced into the clone")
}

// TestCLIAdapterCloneShallowSnapshotEscapesURLSensitivePathsIntegration covers QC-007: a workspace
// whose real directory name contains a literal percent sequence must still clone shallowly. Git
// decodes percent escapes in file:// URLs, so an unescaped "%41" would resolve to "A".
func TestCLIAdapterCloneShallowSnapshotEscapesURLSensitivePathsIntegration(t *testing.T) {
	ctx := context.Background()
	_, seedDir, baseSHA := initBareRepoWithBaseCommit(t)

	root := t.TempDir()
	parent := filepath.Join(root, "lit%41dir with space")
	require.NoError(t, os.MkdirAll(parent, 0o755))
	workspace := filepath.Join(parent, "workspace")
	runTestGit(t, root, "clone", seedDir, workspace)

	cloneDir := filepath.Join(root, "qc-workspace-r1")
	require.NoError(t, NewCLIAdapter(CLIAdapterOptions{}).CloneShallowSnapshot(ctx, workspace, cloneDir))

	_, err := os.Stat(filepath.Join(cloneDir, ".git", "shallow"))
	require.NoError(t, err, "a percent/space-containing source path must still produce a shallow clone")
	require.Equal(t, baseSHA, runTestGit(t, cloneDir, "rev-parse", "HEAD"))
}

// TestCloneLocalIsolatedPreservesFullHistoryAndNoHardlinks proves the trusted-repo work copy is a
// genuine independent repository: full current-branch history (no shallow marker, no alternates) and
// object files that share no inode with the source, so mutating the clone cannot corrupt the source.
func TestCloneLocalIsolatedPreservesFullHistoryAndNoHardlinks(t *testing.T) {
	_, seedDir, baseSHA := initBareRepoWithBaseCommit(t)

	// Two extra commits so a shallow clone would be observably different from a full one.
	for i := range 2 {
		name := "history-" + string(rune('a'+i)) + ".txt"
		require.NoError(t, os.WriteFile(filepath.Join(seedDir, name), []byte(name+"\n"), 0o644))
		runTestGit(t, seedDir, "add", "-A")
		runTestGit(t, seedDir, "commit", "-m", "history commit "+name)
	}
	headSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")
	require.NotEqual(t, baseSHA, headSHA)

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	dst := filepath.Join(t.TempDir(), "isolated")
	require.NoError(t, adapter.CloneLocalIsolated(context.Background(), seedDir, dst))

	// Full history must be present: baseSHA..HEAD.
	logOut := runTestGit(t, dst, "log", "--oneline", baseSHA+"..HEAD")
	require.Len(t, strings.Split(strings.TrimSpace(logOut), "\n"), 2, "full baseSHA..HEAD history must survive the clone")
	require.Equal(t, headSHA, runTestGit(t, dst, "rev-parse", "HEAD"))
	require.False(t, runTestGit(t, dst, "rev-parse", "--is-shallow-repository") == "true", "the clone must not be shallow")

	// No alternates, and no hardlinked pack/object files.
	alternatesPath := filepath.Join(dst, ".git", "objects", "info", "alternates")
	_, altErr := os.Stat(alternatesPath)
	require.True(t, os.IsNotExist(altErr), "the clone must not borrow objects via alternates")

	srcObjects := filepath.Join(seedDir, ".git", "objects")
	dstObjects := filepath.Join(dst, ".git", "objects")
	srcInfos := make([]os.FileInfo, 0, len(objectFiles(t, srcObjects)))
	for _, srcInfo := range objectFiles(t, srcObjects) {
		srcInfos = append(srcInfos, srcInfo)
	}
	dstInfos := objectFiles(t, dstObjects)
	require.NotEmpty(t, dstInfos, "the clone must contain its own object files")
	for dstPath, dstInfo := range dstInfos {
		for _, srcInfo := range srcInfos {
			require.False(t, os.SameFile(srcInfo, dstInfo),
				"clone object %s must not hardlink any source object", dstPath)
		}
	}

	// Mutating a pack in the clone must leave the source repository untouched.
	packs := objectFilesUnder(t, filepath.Join(dstObjects, "pack"))
	require.NotEmpty(t, packs, "the clone must have a pack to mutate")
	for _, pack := range packs {
		require.NoError(t, os.WriteFile(pack, []byte("corrupted-by-test"), 0o644))
	}
	require.Equal(t, headSHA, runTestGit(t, seedDir, "rev-parse", "HEAD"), "the source repo must be unaffected")
	require.Equal(t, "2", runTestGit(t, seedDir, "rev-list", "--count", baseSHA+"..HEAD"), "source history must be intact")
	require.Empty(t, runTestGit(t, seedDir, "status", "--porcelain"), "the source worktree must stay clean")
}

// objectFiles indexes every regular file under dir by path.
func objectFiles(t *testing.T, dir string) map[string]os.FileInfo {
	t.Helper()
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	out := make(map[string]os.FileInfo)
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		fi, statErr := d.Info()
		if statErr != nil {
			return statErr
		}
		out[path] = fi
		return nil
	}))
	return out
}

// objectFilesUnder returns every file under dir, or nil when dir does not exist.
func objectFilesUnder(t *testing.T, dir string) []string {
	t.Helper()
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil
	}
	files := objectFiles(t, dir)
	out := make([]string, 0, len(files))
	for path := range files {
		out = append(out, path)
	}
	return out
}

// TestCLIAdapter_SquashCommitsSinceBaseIntegration proves the deterministic plumbing squash used
// to publish work_branch: three checkpoint commits collapse to exactly one commit whose tree is
// byte-for-byte identical to the source head, without touching the worktree, index, or HEAD.
func TestCLIAdapter_SquashCommitsSinceBaseIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, _, baseSHA := initBareRepoWithBaseCommit(t)

	ledger := NewLedger(SourceRef{URL: bareDir, Branch: "main"})
	adapter := NewCLIAdapter(CLIAdapterOptions{Ledger: ledger})

	ws := filepath.Join(t.TempDir(), "ws")
	require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, "main", baseSHA, ws, AuthConfig{}))
	runTestGit(t, ws, "config", "user.name", "sofa-worker")
	runTestGit(t, ws, "config", "user.email", "sofa-worker@sofa.local")
	runTestGit(t, ws, "config", "commit.gpgsign", "false")

	// Commit 1: add a file.
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "allowed"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "allowed", "feature.txt"), []byte("v1\n"), 0o644))
	runTestGit(t, ws, "add", "-A")
	runTestGit(t, ws, "commit", "-m", "ckpt-1")

	// Commit 2: modify it and add a doc.
	require.NoError(t, os.WriteFile(filepath.Join(ws, "allowed", "feature.txt"), []byte("v2\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "docs", "new.txt"), []byte("new\n"), 0o644))
	runTestGit(t, ws, "add", "-A")
	runTestGit(t, ws, "commit", "-m", "ckpt-2")

	// Commit 3: delete a file and modify the readme.
	require.NoError(t, os.Remove(filepath.Join(ws, "docs", "old.txt")))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "README.md"), []byte("final readme\n"), 0o644))
	runTestGit(t, ws, "add", "-A")
	runTestGit(t, ws, "commit", "-m", "ckpt-3")

	headSHA := runTestGit(t, ws, "rev-parse", "HEAD")
	require.Equal(t, "3", runTestGit(t, ws, "rev-list", "--count", baseSHA+".."+headSHA))

	headBefore := runTestGit(t, ws, "rev-parse", "HEAD")
	statusBefore := runTestGit(t, ws, "status", "--porcelain")
	msg := "sofa: worker.impl\n\nRun-ID: run-squash\nNode: worker.impl\nEpoch: 1\nBase-SHA: " + baseSHA + "\nSource-Head-SHA: " + headSHA + "\n"

	squashedSHA, squashed, err := adapter.SquashCommitsSinceBase(ctx, ws, baseSHA, headSHA, msg)
	require.NoError(t, err)
	require.True(t, squashed)
	require.True(t, IsValidCommitSHA(squashedSHA))

	// Exactly one commit on top of base, with the source head's exact tree.
	require.Equal(t, "1", runTestGit(t, ws, "rev-list", "--count", baseSHA+".."+squashedSHA))
	require.Equal(t, runTestGit(t, ws, "rev-parse", headSHA+"^{tree}"), runTestGit(t, ws, "rev-parse", squashedSHA+"^{tree}"))
	require.Equal(t, baseSHA, runTestGit(t, ws, "rev-parse", squashedSHA+"^1"), "the squashed commit must sit directly on base_sha")
	require.Len(t, strings.Fields(runTestGit(t, ws, "rev-list", "--parents", "-n", "1", squashedSHA)), 2,
		"the squashed commit must be a single-parent (non-merge) commit")

	// The worktree, index, and checked-out HEAD are untouched by commit-tree.
	require.Equal(t, headBefore, runTestGit(t, ws, "rev-parse", "HEAD"))
	require.Equal(t, statusBefore, runTestGit(t, ws, "status", "--porcelain"))

	// Deterministic replay produces byte-identical history.
	againSHA, againSquashed, err := adapter.SquashCommitsSinceBase(ctx, ws, baseSHA, headSHA, msg)
	require.NoError(t, err)
	require.True(t, againSquashed)
	require.Equal(t, squashedSHA, againSHA)

	// The squashed commit is pushable to a fresh work branch.
	workBranch := WorkBranchName("run-squash", "worker.impl")
	require.NoError(t, ledger.Register(bareDir, workBranch, baseSHA, KindWorkBranch, "worker.impl", 1))
	require.NoError(t, adapter.PushCommit(ctx, ws, bareDir, workBranch, squashedSHA, "", AuthConfig{}))
	tip, contains, err := adapter.BranchContainsSHA(ctx, bareDir, workBranch, squashedSHA, AuthConfig{})
	require.NoError(t, err)
	require.True(t, contains)
	require.Equal(t, squashedSHA, tip)

	// A net-zero chain (add then delete the same file) returns the base SHA without a commit.
	wsZero := filepath.Join(t.TempDir(), "ws-zero")
	require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, "main", baseSHA, wsZero, AuthConfig{}))
	runTestGit(t, wsZero, "config", "user.name", "sofa-worker")
	runTestGit(t, wsZero, "config", "user.email", "sofa-worker@sofa.local")
	require.NoError(t, os.WriteFile(filepath.Join(wsZero, "scratch.txt"), []byte("scratch\n"), 0o644))
	runTestGit(t, wsZero, "add", "-A")
	runTestGit(t, wsZero, "commit", "-m", "add scratch")
	require.NoError(t, os.Remove(filepath.Join(wsZero, "scratch.txt")))
	runTestGit(t, wsZero, "add", "-A")
	runTestGit(t, wsZero, "commit", "-m", "remove scratch")
	zeroHead := runTestGit(t, wsZero, "rev-parse", "HEAD")
	zeroSHA, zeroSquashed, err := adapter.SquashCommitsSinceBase(ctx, wsZero, baseSHA, zeroHead, msg)
	require.NoError(t, err)
	require.False(t, zeroSquashed)
	require.Equal(t, baseSHA, zeroSHA)

	// A non-ancestor base fails closed.
	_, _, err = adapter.SquashCommitsSinceBase(ctx, ws, headSHA, baseSHA, msg)
	require.Error(t, err)

	// Invalid SHAs fail closed.
	_, _, err = adapter.SquashCommitsSinceBase(ctx, ws, "not-a-sha", headSHA, msg)
	require.Error(t, err)
}

// TestCLIAdapter_PrepareWorkspaceMergeConflictRetryRefAlignmentIntegration verifies against a real
// bare Git remote that when incremental merge advances merge.integrate to mergeSHA (absent from
// worker.plan_slices), PrepareWorkspace rejects the torn pair (worker_plan_slices, mergeSHA) and
// succeeds with the aligned pair (merge_integrate, mergeSHA).
func TestCLIAdapter_PrepareWorkspaceMergeConflictRetryRefAlignmentIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, baseSHA := initBareRepoWithBaseCommit(t)

	const runID = "run-rework-it"
	workerPlanBranch := WorkBranchName(runID, "worker.plan_slices")
	mergeIntegrateBranch := WorkBranchName(runID, "merge.integrate")

	runTestGit(t, seedDir, "push", bareDir, baseSHA+":refs/heads/"+workerPlanBranch)

	runTestGit(t, seedDir, "checkout", "-b", "merge-advance", baseSHA)
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "merged.txt"), []byte("integrated\n"), 0o644))
	runTestGit(t, seedDir, "add", "merged.txt")
	runTestGit(t, seedDir, "commit", "-m", "incremental merge commit")
	mergeSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/"+mergeIntegrateBranch)

	ledger := NewLedger(SourceRef{URL: bareDir, Branch: "main"})
	adapter := NewCLIAdapter(CLIAdapterOptions{Ledger: ledger})

	tornWs := filepath.Join(t.TempDir(), "torn-ws")
	err := adapter.PrepareWorkspace(ctx, bareDir, workerPlanBranch, mergeSHA, tornWs, AuthConfig{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "is not a valid commit in fetched branch")

	alignedWs := filepath.Join(t.TempDir(), "aligned-ws")
	require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, mergeIntegrateBranch, mergeSHA, alignedWs, AuthConfig{}))

	headSHA, err := adapter.HeadSHA(ctx, alignedWs)
	require.NoError(t, err)
	require.Equal(t, mergeSHA, headSHA)
	require.FileExists(t, filepath.Join(alignedWs, "merged.txt"))
}

func TestCLIAdapterIntegrateCandidateIntegration(t *testing.T) {
	ctx := context.Background()
	bareDir, seedDir, _ := initBareRepoWithBaseCommit(t)

	writeAndCommit := func(rel, content, message string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(seedDir, filepath.FromSlash(rel)), []byte(content), 0o644))
		runTestGit(t, seedDir, "add", "-A")
		runTestGit(t, seedDir, "commit", "-m", message)
	}

	// feat_clean: one non-conflicting commit.
	runTestGit(t, seedDir, "checkout", "-b", "feat_clean")
	writeAndCommit("clean.txt", "clean change\n", "clean candidate")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/feat_clean")
	cleanCandidateSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")

	// feat_multi: three commits that must collapse into one squash commit.
	runTestGit(t, seedDir, "checkout", "main")
	runTestGit(t, seedDir, "checkout", "-b", "feat_multi")
	writeAndCommit("squash1.txt", "squash one\n", "squash commit 1")
	writeAndCommit("squash2.txt", "squash two\n", "squash commit 2")
	writeAndCommit("squash3.txt", "squash three\n", "squash commit 3")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/feat_multi")

	// feat_conflict: conflicts with the advanced target on shared.txt.
	runTestGit(t, seedDir, "checkout", "main")
	runTestGit(t, seedDir, "checkout", "-b", "feat_conflict")
	writeAndCommit("shared.txt", "line1-candidate\nline2-base\n", "conflicting candidate")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/feat_conflict")

	// Advance main with a non-conflicting file and the conflicting line-1 edit.
	runTestGit(t, seedDir, "checkout", "main")
	writeAndCommit("main_only.txt", "from main\n", "advance main part 1")
	writeAndCommit("shared.txt", "line1-main\nline2-base\n", "advance main part 2")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	targetSHA := runTestGit(t, seedDir, "rev-parse", "HEAD")

	// feat_contained points at an ancestor of main, so it has no net diff against the target: the
	// only way to exercise the merge/squash no-op paths with distinct target and candidate SHAs.
	containedSHA := runTestGit(t, seedDir, "rev-parse", "HEAD~1")
	runTestGit(t, seedDir, "push", bareDir, containedSHA+":refs/heads/feat_contained")

	adapter := NewCLIAdapter(CLIAdapterOptions{})

	t.Run("rebase keeps linear single-parent history", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-rebase")
		out, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_clean", "", StrategyRebase, workDir, AuthConfig{})
		require.NoError(t, err)
		require.False(t, out.Conflicted)
		require.Equal(t, targetSHA, out.TargetSHA)
		require.True(t, IsValidCommitSHA(out.RebasedSHA))
		require.NotEqual(t, targetSHA, out.RebasedSHA)

		parents := strings.Fields(runTestGit(t, workDir, "rev-list", "--parents", "-n", "1", "HEAD"))
		require.Len(t, parents, 2, "rebase must produce a single-parent commit")
		require.Equal(t, out.RebasedSHA, parents[0])
		require.Equal(t, targetSHA, parents[1])
	})

	t.Run("approved candidate sha mismatch is rejected before integration", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-mismatch")
		wrong := strings.Repeat("f", 40)
		_, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_clean", wrong, StrategyRebase, workDir, AuthConfig{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "candidate commit mismatch")
	})

	t.Run("approved candidate sha integrates the verified commit", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-approved")
		out, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_clean", cleanCandidateSHA, StrategyMerge, workDir, AuthConfig{})
		require.NoError(t, err)
		require.False(t, out.Conflicted)
		parents := strings.Fields(runTestGit(t, workDir, "rev-list", "--parents", "-n", "1", "HEAD"))
		require.Len(t, parents, 3)
		require.Equal(t, cleanCandidateSHA, parents[2],
			"the integration must use the fetched, verified candidate commit")
	})

	t.Run("merge produces a two-parent merge commit", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-merge")
		out, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_clean", "", StrategyMerge, workDir, AuthConfig{})
		require.NoError(t, err)
		require.False(t, out.Conflicted)
		require.Equal(t, targetSHA, out.TargetSHA)

		parents := strings.Fields(runTestGit(t, workDir, "rev-list", "--parents", "-n", "1", "HEAD"))
		require.Len(t, parents, 3, "merge --no-ff must produce a two-parent merge commit")
		require.Equal(t, out.RebasedSHA, parents[0])
		require.Equal(t, targetSHA, parents[1])
		require.Equal(t, cleanCandidateSHA, parents[2])

		_, statErr := os.Stat(filepath.Join(workDir, "clean.txt"))
		require.NoError(t, statErr)
	})

	t.Run("merge of an already-contained candidate is an explicit no-op", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-merge-noop")
		out, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_contained", "", StrategyMerge, workDir, AuthConfig{})
		require.NoError(t, err)
		require.False(t, out.Conflicted)
		require.Equal(t, targetSHA, out.TargetSHA)
		require.Equal(t, targetSHA, out.RebasedSHA,
			"git cannot create a --no-ff commit with no changes, so the contained case must report the unchanged target")
		headSHA := strings.TrimSpace(runTestGit(t, workDir, "rev-parse", "HEAD"))
		require.Equal(t, targetSHA, headSHA, "no new commit may be created")
		parents := strings.Fields(runTestGit(t, workDir, "rev-list", "--parents", "-n", "1", "HEAD"))
		require.Len(t, parents, 2, "the no-op leaves the target's single-parent history untouched")
		require.Empty(t, strings.TrimSpace(runTestGit(t, workDir, "status", "--porcelain")))
	})

	t.Run("merge conflict reports files and leaves a clean worktree", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-merge-conflict")
		out, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_conflict", "", StrategyMerge, workDir, AuthConfig{})
		require.NoError(t, err)
		require.True(t, out.Conflicted)
		require.Equal(t, targetSHA, out.TargetSHA)
		require.Empty(t, out.RebasedSHA)
		require.Equal(t, []string{"shared.txt"}, out.ConflictFiles)
		require.NotEmpty(t, out.Details)
		require.Empty(t, strings.TrimSpace(runTestGit(t, workDir, "status", "--porcelain")))
		_, mergeHeadErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
		require.ErrorIs(t, mergeHeadErr, os.ErrNotExist)
	})

	t.Run("squash collapses candidate commits into one single-parent commit", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-squash")
		out, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_multi", "", StrategySquash, workDir, AuthConfig{})
		require.NoError(t, err)
		require.False(t, out.Conflicted)
		require.Equal(t, targetSHA, out.TargetSHA)
		require.True(t, IsValidCommitSHA(out.RebasedSHA))
		require.NotEqual(t, targetSHA, out.RebasedSHA)

		parents := strings.Fields(runTestGit(t, workDir, "rev-list", "--parents", "-n", "1", "HEAD"))
		require.Len(t, parents, 2, "squash must produce one single-parent commit")
		require.Equal(t, targetSHA, parents[1])
		require.Equal(t, "1", runTestGit(t, workDir, "rev-list", "--count", targetSHA+"..HEAD"))

		for rel, want := range map[string]string{
			"squash1.txt": "squash one\n",
			"squash2.txt": "squash two\n",
			"squash3.txt": "squash three\n",
		} {
			got, readErr := os.ReadFile(filepath.Join(workDir, rel))
			require.NoError(t, readErr)
			require.Equal(t, want, string(got))
		}
		_, mainOnlyErr := os.Stat(filepath.Join(workDir, "main_only.txt"))
		require.NoError(t, mainOnlyErr)
		require.Contains(t, runTestGit(t, workDir, "log", "-1", "--format=%s"), "feat_multi")

		// Deterministic metadata: the pinned identity and the candidate-derived dates must be
		// reproducible, so a second fresh integration of the same inputs yields the same commit SHA.
		assert.Equal(t, "sofa-worker", runTestGit(t, workDir, "log", "-1", "--format=%an"))
		assert.Equal(t, "sofa-worker@sofa.local", runTestGit(t, workDir, "log", "-1", "--format=%ae"))
		assert.Equal(t, "sofa-worker", runTestGit(t, workDir, "log", "-1", "--format=%cn"))
		assert.Equal(t, "sofa-worker@sofa.local", runTestGit(t, workDir, "log", "-1", "--format=%ce"))
		assert.Equal(t, runTestGit(t, seedDir, "log", "-1", "--format=%at", "feat_multi"),
			runTestGit(t, workDir, "log", "-1", "--format=%at"),
			"author date must be pinned to the candidate commit date")
		assert.Equal(t, runTestGit(t, seedDir, "log", "-1", "--format=%ct", "feat_multi"),
			runTestGit(t, workDir, "log", "-1", "--format=%ct"))

		repeatDir := filepath.Join(t.TempDir(), "integrate-squash-repeat")
		repeatOut, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_multi", "", StrategySquash, repeatDir, AuthConfig{})
		require.NoError(t, err)
		require.False(t, repeatOut.Conflicted)
		require.Equal(t, out.RebasedSHA, repeatOut.RebasedSHA,
			"replaying the same squash integration must produce the same commit SHA")
	})

	t.Run("squash of an already-contained candidate is a no-op", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-squash-noop")
		out, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_contained", "", StrategySquash, workDir, AuthConfig{})
		require.NoError(t, err)
		require.False(t, out.Conflicted)
		require.Equal(t, targetSHA, out.TargetSHA)
		require.Equal(t, targetSHA, out.RebasedSHA, "a no-net-diff squash must never create an empty commit")
		require.Equal(t, targetSHA, strings.TrimSpace(runTestGit(t, workDir, "rev-parse", "HEAD")))
		parents := strings.Fields(runTestGit(t, workDir, "rev-list", "--parents", "-n", "1", "HEAD"))
		require.Len(t, parents, 2, "no commit may be appended to the target")
		require.Empty(t, strings.TrimSpace(runTestGit(t, workDir, "status", "--porcelain")))
	})

	t.Run("squash conflict reports files and leaves a clean worktree", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-squash-conflict")
		out, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_conflict", "", StrategySquash, workDir, AuthConfig{})
		require.NoError(t, err)
		require.True(t, out.Conflicted)
		require.Equal(t, targetSHA, out.TargetSHA)
		require.Empty(t, out.RebasedSHA)
		require.Equal(t, []string{"shared.txt"}, out.ConflictFiles)
		require.NotEmpty(t, out.Details)
		require.Empty(t, strings.TrimSpace(runTestGit(t, workDir, "status", "--porcelain")))
	})

	t.Run("clean merge that fails to commit reports an error instead of a conflict", func(t *testing.T) {
		home := t.TempDir()
		hooksDir := filepath.Join(home, "hooks")
		require.NoError(t, os.MkdirAll(hooksDir, 0o755))
		// A failing pre-merge-commit hook leaves MERGE_HEAD behind with a clean index, which is the
		// exact shape that must never be misreported as source rework.
		require.NoError(t, os.WriteFile(filepath.Join(hooksDir, "pre-merge-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"),
			[]byte("[core]\n\thooksPath = "+hooksDir+"\n"), 0o600))
		t.Setenv("HOME", home)

		workDir := filepath.Join(t.TempDir(), "integrate-merge-commit-failure")
		out, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_clean", "", StrategyMerge, workDir, AuthConfig{})
		require.Error(t, err, "a failed merge commit finalization must propagate the Git error")
		require.Contains(t, err.Error(), "git merge")
		require.False(t, out.Conflicted)
		require.Empty(t, out.ConflictFiles)
		_, mergeHeadErr := os.Stat(filepath.Join(workDir, ".git", "MERGE_HEAD"))
		require.ErrorIs(t, mergeHeadErr, os.ErrNotExist, "in-progress merge metadata must be cleaned up")
		require.Empty(t, strings.TrimSpace(runTestGit(t, workDir, "status", "--porcelain")),
			"cleanup must leave a clean worktree")
	})

	t.Run("unknown strategy is rejected", func(t *testing.T) {
		workDir := filepath.Join(t.TempDir(), "integrate-unknown")
		_, err := adapter.IntegrateCandidate(ctx, bareDir, "main", "feat_clean", "", MergeStrategy("fast-forward"), workDir, AuthConfig{})
		require.ErrorContains(t, err, "unsupported merge strategy")
	})
}

// TestCLIAdapter_AnchorBranchesKeepsRewrittenCommitReachable proves the anti-GC contract end to
// end: an anchor created while the commit is still reachable from main survives a force-rewrite that
// makes it unreachable from every user branch, and a diverged Run can still open a workspace from
// the anchor and derive its own branch from the pinned commit.
func TestCLIAdapter_AnchorBranchesKeepsRewrittenCommitReachable(t *testing.T) {
	bareDir, seedDir, _ := initBareRepoWithBaseCommit(t)
	ctx := context.Background()
	adapter := NewCLIAdapter(CLIAdapterOptions{GitBin: "git"})

	// C1 is a real non-root commit on top of the seeded base, so the anchor has to preserve a
	// parent-bearing commit whose ancestry only exists on the remote.
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "anchored.txt"), []byte("anchored\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "C1")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	c1 := runTestGit(t, seedDir, "rev-parse", "HEAD")
	require.NotEqual(t, runTestGit(t, seedDir, "rev-parse", "HEAD~1"), c1, "C1 must not be a root commit")

	// Anchor C1 while main still serves it: this is the first-pin ordering a RunActor follows.
	anchorBranch := BaseBranchName("run-1", "worker_a")
	require.NoError(t, adapter.AnchorBranchAtCommit(ctx, bareDir, c1, anchorBranch, "", AuthConfig{}))

	// Force-rewrite main to a completely unrelated history so C1 is unreachable from main.
	runTestGit(t, seedDir, "checkout", "--orphan", "rewritten")
	runTestGit(t, seedDir, "rm", "-rf", "--cached", ".")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "unrelated.txt"), []byte("unrelated\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "unrelated rewrite")
	runTestGit(t, seedDir, "push", "--force", bareDir, "HEAD:refs/heads/main")

	// The source no longer serves the pinned commit at all.
	_, served, err := adapter.BranchContainsSHA(ctx, bareDir, "main", c1, AuthConfig{})
	require.NoError(t, err)
	require.False(t, served, "main must no longer serve the rewritten commit")

	// The anchor still does: reopen a workspace from it and derive a diverged Run branch.
	workspaceDir := filepath.Join(t.TempDir(), "run-2-workspace")
	require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, anchorBranch, c1, workspaceDir, AuthConfig{}))
	require.Equal(t, c1, runTestGit(t, workspaceDir, "rev-parse", "HEAD"),
		"a workspace opened from the anchor must check out the pinned commit")
	require.FileExists(t, filepath.Join(workspaceDir, "anchored.txt"),
		"the pinned commit's tree must be fully materialized from the anchor")

	workBranch := WorkBranchName("run-2", "worker_a")
	require.NoError(t, adapter.AnchorBranchAtCommit(ctx, bareDir, c1, workBranch, "", AuthConfig{}))
	require.Equal(t, c1, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+workBranch),
		"a diverged Run must still be able to branch from the anchored commit")
	require.Equal(t, "unrelated", runTestGit(t, bareDir, "show", "refs/heads/main:unrelated.txt"))

	// Closing the loop on the GC premise: the anchored commit is still a first-class object even
	// though main was rewritten, so a retry can rebuild the workspace from it again.
	secondWorkspace := filepath.Join(t.TempDir(), "run-2-retry")
	require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, workBranch, c1, secondWorkspace, AuthConfig{}))
	require.Equal(t, c1, runTestGit(t, secondWorkspace, "rev-parse", "HEAD"),
		"a retry must be able to re-open the pinned workspace from the run's own anchor branch")
}

// TestCLIAdapter_AnchorBranchBatchUsesOneFetchAndOnePush asserts the batched command shape against
// a real bare repository through a recording git wrapper.
func TestCLIAdapter_AnchorBranchBatchUsesOneFetchAndOnePush(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the recording git wrapper is a POSIX shell script")
	}
	bareDir, _, baseSHA := initBareRepoWithBaseCommit(t)

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	recordDir := t.TempDir()
	logPath := filepath.Join(recordDir, "git.log")
	wrapper := filepath.Join(recordDir, "git")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + logPath + "\nexec " + realGit + " \"$@\"\n"
	require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o755))

	adapter := NewCLIAdapter(CLIAdapterOptions{GitBin: wrapper})
	specs := make([]BranchAnchorSpec, 0, 15)
	for i := 0; i < 15; i++ {
		specs = append(specs, BranchAnchorSpec{
			CommitSHA:    baseSHA,
			TargetBranch: BaseBranchName("run-1", "worker."+strconv.Itoa(i)),
		})
	}
	require.NoError(t, adapter.AnchorBranchesAtCommits(context.Background(), bareDir, specs, AuthConfig{}))

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	var fetchCount, pushCount int
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "fetch ") {
			fetchCount++
		}
		if strings.HasPrefix(line, "push ") {
			pushCount++
		}
	}
	require.Equal(t, 1, fetchCount, "a 15-branch batch must issue exactly one fetch")
	require.Equal(t, 1, pushCount, "a 15-branch batch must issue exactly one push")
	for i := 0; i < 15; i++ {
		branch := BaseBranchName("run-1", "worker."+strconv.Itoa(i))
		require.Equal(t, baseSHA, strings.TrimSpace(runTestGit(t, bareDir, "rev-parse", "refs/heads/"+branch)))
	}
}

// TestCLIAdapter_AnchorBranchRepinMovesDivergentTip covers a ledger-authorised re-pin: an anchor is
// created once per (run, node), and when a merge-conflict rework advances the epoch the RunActor
// re-anchors the same branch at a commit that is NOT a descendant of the current anchor tip. A
// plain push rejects that as non-fast-forward, so the anchor path must publish re-pins with a
// compare-and-swap on the tip it was authorised to move.
func TestCLIAdapter_AnchorBranchRepinMovesDivergentTip(t *testing.T) {
	bareDir, seedDir, baseSHA := initBareRepoWithBaseCommit(t)
	ctx := context.Background()
	adapter := NewCLIAdapter(CLIAdapterOptions{GitBin: "git"})

	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "c1.txt"), []byte("c1\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "C1")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	c1 := runTestGit(t, seedDir, "rev-parse", "HEAD")

	anchorBranch := BaseBranchName("run-1", "worker_a")
	require.NoError(t, adapter.AnchorBranchAtCommit(ctx, bareDir, c1, anchorBranch, "", AuthConfig{}))
	require.Equal(t, c1, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch))

	// C2 is an unrelated root commit, so it can never be a fast-forward of C1.
	runTestGit(t, seedDir, "checkout", "--orphan", "rework")
	runTestGit(t, seedDir, "rm", "-rf", "--cached", ".")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "rework.txt"), []byte("rework\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "C2 rework")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/rework")
	c2 := runTestGit(t, seedDir, "rev-parse", "HEAD")
	require.NotEqual(t, c1, c2)

	// Without a lease the move is a non-fast-forward push and must be rejected: this is the exact
	// failure the repair removes.
	err := adapter.AnchorBranchAtCommit(ctx, bareDir, c2, anchorBranch, "", AuthConfig{})
	require.Error(t, err, "an unleased divergent re-pin must be rejected by the remote")
	require.Equal(t, c1, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch),
		"a rejected re-pin must leave the authorised anchor tip untouched")

	// Leasing against the tip the ledger holds lets the authorised re-pin move the ref.
	require.NoError(t, adapter.AnchorBranchAtCommit(ctx, bareDir, c2, anchorBranch, c1, AuthConfig{}))
	require.Equal(t, c2, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch),
		"an epoch-authorised re-pin must move the anchor to the new pinned commit")

	// The moved anchor is the durable fetch ref the next dispatch opens its workspace from.
	workspaceDir := filepath.Join(t.TempDir(), "repin-workspace")
	require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, anchorBranch, c2, workspaceDir, AuthConfig{}))
	require.Equal(t, c2, runTestGit(t, workspaceDir, "rev-parse", "HEAD"),
		"a workspace must open at the re-pinned commit through the anchor ref")
	require.FileExists(t, filepath.Join(workspaceDir, "rework.txt"))

	// A stale lease must still lose: another caller already moved the ref to C2, so a caller that
	// only knows about c1 cannot move it again.
	err = adapter.AnchorBranchAtCommit(ctx, bareDir, c1, anchorBranch, baseSHA, AuthConfig{})
	require.Error(t, err, "a stale lease must protect the ref from an out-of-date move")
	require.Equal(t, c2, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch),
		"a stale lease rejection must not change the anchor tip")
}

// TestCLIAdapter_AnchorBranchFirstPublicationRejectsFastForwardTip covers QC-017 against real Git.
// An empty expected tip must mean "this ref does not exist yet", not "whatever push the remote
// accepts": a plain `git push` fast-forwards an existing ref, so a batch that happens to fetch the
// current tip for another target could silently advance an anchor no ledger entry authorised moving.
// The refusal must also happen before any mutation, so a rejected batch cannot half-publish.
func TestCLIAdapter_AnchorBranchFirstPublicationRejectsFastForwardTip(t *testing.T) {
	bareDir, seedDir, baseSHA := initBareRepoWithBaseCommit(t)
	ctx := context.Background()
	adapter := NewCLIAdapter(CLIAdapterOptions{GitBin: "git"})

	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "c1.txt"), []byte("c1\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "C1")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	c1 := runTestGit(t, seedDir, "rev-parse", "HEAD")

	anchorBranch := BaseBranchName("run-1", "worker_ff")
	siblingBranch := BaseBranchName("run-1", "worker_sibling")
	require.NoError(t, adapter.AnchorBranchAtCommit(ctx, bareDir, c1, anchorBranch, "", AuthConfig{}))
	require.Equal(t, c1, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch))

	// C2 is a direct descendant of C1, so the remote would happily fast-forward the anchor to it.
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "c2.txt"), []byte("c2\n"), 0o644))
	runTestGit(t, seedDir, "add", "-A")
	runTestGit(t, seedDir, "commit", "-m", "C2")
	runTestGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	c2 := runTestGit(t, seedDir, "rev-parse", "HEAD")
	require.NotEqual(t, c1, c2)

	// The sibling asks the batch to fetch the root base commit, which is C1's parent - fetching it
	// is exactly what can put an existing anchor tip in the scratch repository, so a plain push of
	// C2 would fast-forward the anchor instead of failing.
	err := adapter.AnchorBranchesAtCommits(ctx, bareDir, []BranchAnchorSpec{
		{CommitSHA: c2, TargetBranch: anchorBranch},
		{CommitSHA: baseSHA, TargetBranch: siblingBranch},
	}, AuthConfig{})
	require.Error(t, err, "an existing anchor tip must not be fast-forwarded without an authorised lease")
	require.Contains(t, err.Error(), "authorised re-pin lease")
	require.Equal(t, c1, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch),
		"a refused create-only publication must leave the anchor tip untouched")
	siblingSHA, siblingErr := adapter.ResolveBranchSHA(ctx, bareDir, siblingBranch, AuthConfig{})
	require.Error(t, siblingErr, "the refused batch must not publish any of its other targets")
	require.Empty(t, siblingSHA)

	// A single unleased publication against an existing tip is refused for the same reason.
	err = adapter.AnchorBranchAtCommit(ctx, bareDir, c2, anchorBranch, "", AuthConfig{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "authorised re-pin lease")
	require.Equal(t, c1, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch))

	// The same move carrying the tip the ledger recorded is authorised: it fast-forwards the anchor
	// because that is exactly what the lease permits.
	require.NoError(t, adapter.AnchorBranchAtCommit(ctx, bareDir, c2, anchorBranch, c1, AuthConfig{}))
	require.Equal(t, c2, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch))
	require.NoError(t, adapter.AnchorBranchAtCommit(ctx, bareDir, baseSHA, siblingBranch, "", AuthConfig{}))
	require.Equal(t, baseSHA, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+siblingBranch))

	// Replaying a confirmed publication is an idempotent no-op: the crash-recovery paths re-run a
	// push that may already have landed, with or without the lease it consumed.
	require.NoError(t, adapter.AnchorBranchAtCommit(ctx, bareDir, c2, anchorBranch, "", AuthConfig{}),
		"an identical-tip replay must be idempotent even without a lease")
	require.NoError(t, adapter.AnchorBranchAtCommit(ctx, bareDir, c2, anchorBranch, c1, AuthConfig{}),
		"a replay that still carries its consumed lease must also be idempotent")
	require.Equal(t, c2, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch))

	// A stale lease still loses: the ref already moved past the tip this caller knows about.
	err = adapter.AnchorBranchAtCommit(ctx, bareDir, c1, anchorBranch, c1, AuthConfig{})
	require.Error(t, err, "a stale lease must not move a ref that already moved")
	require.Equal(t, c2, runTestGit(t, bareDir, "rev-parse", "refs/heads/"+anchorBranch))
}
