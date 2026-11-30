//go:build integration

package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireLocalGit skips a test when the host git CLI is unavailable. These tests exercise the real
// clone/rewrite plumbing against a throwaway repository in t.TempDir(); they never touch the
// network and never require credentials. They are integration-tagged because AGENTS.md §4 keeps
// Tier 1 free of external processes.
func requireLocalGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found in PATH: CloneLocalIsolated needs the local git CLI and is skipped")
	}
}

func runLocalGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(sanitizedGitBaseEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %q failed: %s", args, dir, string(out))
	return strings.TrimSpace(string(out))
}

// seedLocalRepo creates a repository with `commits` commits on the default branch and returns its
// directory together with the ordered commit SHAs (oldest first).
func seedLocalRepo(t *testing.T, commits int) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	runLocalGit(t, dir, "init", "-b", "main")
	runLocalGit(t, dir, "config", "user.name", "sofa-test")
	runLocalGit(t, dir, "config", "user.email", "sofa-test@sofa.local")
	runLocalGit(t, dir, "config", "commit.gpgsign", "false")
	shas := make([]string, 0, commits)
	for i := 0; i < commits; i++ {
		name := filepath.Join(dir, "file-"+string(rune('a'+i))+".txt")
		require.NoError(t, os.WriteFile(name, []byte("content-"+string(rune('a'+i))+"\n"), 0o644))
		runLocalGit(t, dir, "add", ".")
		runLocalGit(t, dir, "commit", "-m", "commit-"+string(rune('a'+i)))
		shas = append(shas, runLocalGit(t, dir, "rev-parse", "HEAD"))
	}
	return dir, shas
}

// treeDigest fingerprints every regular file below root (relative path, mode and content) so a
// test can prove that a directory was never mutated.
func treeDigest(t *testing.T, root string) map[string]string {
	t.Helper()
	digest := make(map[string]string)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		if d.IsDir() {
			digest[rel] = "dir"
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		body, readErr := os.ReadFile(p)
		if readErr != nil {
			return readErr
		}
		sum := sha256.Sum256(body)
		digest[rel] = info.Mode().String() + ":" + hex.EncodeToString(sum[:])
		return nil
	})
	require.NoError(t, err)
	return digest
}

func TestCloneLocalIsolatedProducesIndependentObjects(t *testing.T) {
	requireLocalGit(t)
	ctx := context.Background()
	src, shas := seedLocalRepo(t, 3)

	dst := filepath.Join(t.TempDir(), "clone")
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	require.NoError(t, adapter.CloneLocalIsolated(ctx, src, dst))

	require.NoDirExists(t, filepath.Join(dst, ".git", "shallow"), "CloneLocalIsolated must never produce a shallow clone")

	log := runLocalGit(t, dst, "log", "--oneline", shas[0]+"..HEAD")
	require.Contains(t, log, "commit-c", "the clone must carry the full BaseSHA..HEAD history")
	require.Contains(t, log, "commit-b")

	srcObjects := filepath.Join(src, ".git", "objects")
	dstObjects := filepath.Join(dst, ".git", "objects")
	before := treeDigest(t, srcObjects)

	// Rewrite every pack/index file in the clone: with --no-local --no-hardlinks the source must
	// stay byte-identical.
	mutated := 0
	require.NoError(t, filepath.WalkDir(dstObjects, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		require.NoError(t, os.Chmod(p, 0o644))
		require.NoError(t, os.WriteFile(p, []byte("corrupted-by-the-container"), 0o644))
		mutated++
		return nil
	}))
	require.NotZero(t, mutated, "the clone must own object files that can be mutated")

	require.Equal(t, before, treeDigest(t, srcObjects), "mutating the clone must never touch the source repository objects")

	// No object file may be the same inode as its source counterpart.
	dstInfos := make([]os.FileInfo, 0, mutated)
	require.NoError(t, filepath.WalkDir(dstObjects, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		dstInfos = append(dstInfos, info)
		return nil
	}))
	require.NoError(t, filepath.WalkDir(srcObjects, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		srcInfo, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		for _, dstInfo := range dstInfos {
			require.False(t, os.SameFile(srcInfo, dstInfo), "%q shares an inode with the source repository", p)
		}
		return nil
	}))
}

func TestFastForwardWorktreeAndResetHardClean(t *testing.T) {
	requireLocalGit(t)
	ctx := context.Background()
	src, _ := seedLocalRepo(t, 1)

	dst := filepath.Join(t.TempDir(), "clone")
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	require.NoError(t, adapter.CloneLocalIsolated(ctx, src, dst))

	// Advance the source with one more commit.
	require.NoError(t, os.WriteFile(filepath.Join(src, "fresh.txt"), []byte("fresh\n"), 0o644))
	runLocalGit(t, src, "add", ".")
	runLocalGit(t, src, "commit", "-m", "commit-fresh")

	require.NoError(t, adapter.FastForwardWorktree(ctx, dst, src))
	changed, err := adapter.StatusPaths(ctx, dst)
	require.NoError(t, err)
	require.Empty(t, changed, "a fast-forwarded worktree must report a clean status")
	freshBody, err := os.ReadFile(filepath.Join(dst, "fresh.txt"))
	require.NoError(t, err)
	require.Equal(t, "fresh\n", string(freshBody))

	// Trim the worktree to the trusted HEAD after a divergent local commit: FastForwardWorktree is
	// how the runner re-aligns a work copy whose HEAD was rewritten by a privileged container.
	require.NoError(t, os.WriteFile(filepath.Join(dst, "rogue.txt"), []byte("rogue\n"), 0o644))
	runLocalGit(t, dst, "add", ".")
	runLocalGit(t, dst, "commit", "-m", "rogue-commit")
	require.NoError(t, adapter.FastForwardWorktree(ctx, dst, src))
	rewrittenHead := runLocalGit(t, dst, "rev-parse", "HEAD")
	require.Equal(t, runLocalGit(t, src, "rev-parse", "HEAD"), rewrittenHead,
		"FastForwardWorktree must discard a divergent work-copy HEAD")
	require.NoFileExists(t, filepath.Join(dst, "rogue.txt"))

	// An untracked file must be dropped by ResetHardClean.
	require.NoError(t, os.WriteFile(filepath.Join(dst, "scratch.txt"), []byte("scratch\n"), 0o644))
	require.NoError(t, adapter.ResetHardClean(ctx, dst))
	changed, err = adapter.StatusPaths(ctx, dst)
	require.NoError(t, err)
	require.Empty(t, changed)
	require.NoFileExists(t, filepath.Join(dst, "scratch.txt"))
}

// TestSyncWorktreeFilesPreservesTrustedGitThroughTrackedAlias proves that a tracked symlink which
// aliases `.git` in the destination cannot be used to write through into the destination's own
// repository metadata. The mirror must replace the alias with a real directory.
func TestSyncWorktreeFilesPreservesTrustedGitThroughTrackedAlias(t *testing.T) {
	requireLocalGit(t)
	if err := os.Symlink(".", filepath.Join(t.TempDir(), "probe")); err != nil {
		t.Skipf("cannot create symlinks in this environment: %v", err)
	}
	ctx := context.Background()
	adapter := NewCLIAdapter(CLIAdapterOptions{})

	src, _ := seedLocalRepo(t, 1)
	dst := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, adapter.CloneLocalIsolated(ctx, src, dst))

	trustedHeadBefore, err := os.ReadFile(filepath.Join(dst, ".git", "HEAD"))
	require.NoError(t, err)

	// The work copy replaces the tracked file with an alias to `.git` and then declares it a
	// directory holding a HEAD file.
	require.NoError(t, os.Remove(filepath.Join(src, "file-a.txt")))
	require.NoError(t, os.Symlink(".git", filepath.Join(src, "file-a.txt")))
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	// Second round: the alias becomes a real directory containing HEAD, which the mirror must
	// materialize inside the destination worktree, never inside destination .git.
	require.NoError(t, os.Remove(filepath.Join(src, "file-a.txt")))
	require.NoError(t, os.MkdirAll(filepath.Join(src, "file-a.txt"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "file-a.txt", "HEAD"), []byte("hijacked\n"), 0o644))
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	trustedHeadAfter, err := os.ReadFile(filepath.Join(dst, ".git", "HEAD"))
	require.NoError(t, err)
	require.Equal(t, string(trustedHeadBefore), string(trustedHeadAfter),
		"mirroring must never overwrite the trusted repository's .git/HEAD")

	hijack, err := os.ReadFile(filepath.Join(dst, "file-a.txt", "HEAD"))
	require.NoError(t, err)
	require.Equal(t, "hijacked\n", string(hijack),
		"the mirrored directory must be a real directory inside the worktree")
}

// TestCloneLocalIsolatedRemovesRejectedClone proves an unprovable clone leaves no directory behind.
// A `git worktree` checkout stores `.git` as a pointer file, so the clone succeeds while the
// independence check cannot locate the source objects and must reject the result.
func TestCloneLocalIsolatedRemovesRejectedClone(t *testing.T) {
	requireLocalGit(t)
	ctx := context.Background()
	src, _ := seedLocalRepo(t, 1)
	worktree := filepath.Join(t.TempDir(), "linked-worktree")
	runLocalGit(t, src, "worktree", "add", worktree)
	info, err := os.Stat(filepath.Join(worktree, ".git"))
	require.NoError(t, err)
	require.False(t, info.IsDir(), "the linked worktree must point at its repository through a .git file")

	dst := filepath.Join(t.TempDir(), "rejected-clone")
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	err = adapter.CloneLocalIsolated(ctx, worktree, dst)
	require.Error(t, err)
	require.NoDirExists(t, dst, "a rejected isolated clone must not be left behind")
}

// TestCloneLocalIsolatedLeavesCallerDirectoryOnRejection proves cleanup never deletes a
// caller-owned destination that existed before the call.
func TestCloneLocalIsolatedLeavesCallerDirectoryOnRejection(t *testing.T) {
	requireLocalGit(t)
	ctx := context.Background()
	src, _ := seedLocalRepo(t, 1)
	worktree := filepath.Join(t.TempDir(), "linked-worktree")
	runLocalGit(t, src, "worktree", "add", worktree)

	dst := filepath.Join(t.TempDir(), "caller-owned")
	require.NoError(t, os.MkdirAll(dst, 0o755))
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	err := adapter.CloneLocalIsolated(ctx, worktree, dst)
	require.Error(t, err)
	require.DirExists(t, dst, "a pre-existing caller-owned destination must survive a rejected clone")
}

// TestSyncWorktreeFilesMirrorsEntryTypeTransitions covers the transition matrix between regular
// files, directories and contained symlinks in both directions.
func TestSyncWorktreeFilesMirrorsEntryTypeTransitions(t *testing.T) {
	requireLocalGit(t)
	if err := os.Symlink(".", filepath.Join(t.TempDir(), "probe")); err != nil {
		t.Skipf("cannot create symlinks in this environment: %v", err)
	}
	ctx := context.Background()
	adapter := NewCLIAdapter(CLIAdapterOptions{})

	src, _ := seedLocalRepo(t, 1)
	dst := filepath.Join(t.TempDir(), "clone")
	require.NoError(t, adapter.CloneLocalIsolated(ctx, src, dst))

	// source: file -> directory
	require.NoError(t, os.Remove(filepath.Join(src, "file-a.txt")))
	require.NoError(t, os.MkdirAll(filepath.Join(src, "file-a.txt", "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "file-a.txt", "nested", "x.txt"), []byte("x\n"), 0o644))
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))
	body, err := os.ReadFile(filepath.Join(dst, "file-a.txt", "nested", "x.txt"))
	require.NoError(t, err)
	require.Equal(t, "x\n", string(body))

	// directory -> file
	require.NoError(t, os.RemoveAll(filepath.Join(src, "file-a.txt")))
	require.NoError(t, os.WriteFile(filepath.Join(src, "file-a.txt"), []byte("flat\n"), 0o644))
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))
	body, err = os.ReadFile(filepath.Join(dst, "file-a.txt"))
	require.NoError(t, err)
	require.Equal(t, "flat\n", string(body))

	// file -> contained symlink
	require.NoError(t, os.Remove(filepath.Join(src, "file-a.txt")))
	require.NoError(t, os.Symlink("README-anchor.txt", filepath.Join(src, "file-a.txt")))
	require.NoError(t, os.WriteFile(filepath.Join(src, "README-anchor.txt"), []byte("anchor\n"), 0o644))
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))
	target, err := os.Readlink(filepath.Join(dst, "file-a.txt"))
	require.NoError(t, err)
	require.Equal(t, "README-anchor.txt", target)

	// contained symlink -> directory
	require.NoError(t, os.Remove(filepath.Join(src, "file-a.txt")))
	require.NoError(t, os.MkdirAll(filepath.Join(src, "file-a.txt"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "file-a.txt", "y.txt"), []byte("y\n"), 0o644))
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))
	info, err := os.Lstat(filepath.Join(dst, "file-a.txt"))
	require.NoError(t, err)
	require.True(t, info.IsDir(), "a directory must replace a symlink without following it")
}
