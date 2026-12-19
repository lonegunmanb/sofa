package git

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git/substrate"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/stretchr/testify/require"
)

func TestBranchNamesDeterministicAndCollisionFree(t *testing.T) {
	wb1 := WorkBranchName("run.1/prod", `worker.a.b`)
	wb2 := WorkBranchName("run.1/prod", `worker.a_b`)
	wb3 := WorkBranchName("run.1/prod", `worker.impl["alpha"]`)
	wb4 := WorkBranchName("run.1/prod", `worker.impl["beta"]`)

	require.NotEqual(t, wb1, wb2)
	require.NotEqual(t, wb3, wb4)
	require.True(t, strings.HasPrefix(wb1, "sofa/work/"))
	require.NoError(t, corespec.ValidateBranchName(wb1))
	require.NoError(t, corespec.ValidateBranchName(wb2))
	require.NoError(t, corespec.ValidateBranchName(wb3))
	require.NoError(t, corespec.ValidateBranchName(wb4))

	// Deterministic across calls.
	require.Equal(t, wb1, WorkBranchName("run.1/prod", `worker.a.b`))

	ck1 := CheckpointBranchName("run-1", `worker.a.b`, 1)
	ck2 := CheckpointBranchName("run-1", `worker.a_b`, 1)
	ck3 := CheckpointBranchName("run-1", `worker.a.b`, 2)
	require.NotEqual(t, ck1, ck2)
	require.NotEqual(t, ck1, ck3)
	require.True(t, strings.HasPrefix(ck1, "sofa/ckpt/run-1/"))
	require.True(t, strings.HasSuffix(ck1, "/e1"))
	require.True(t, strings.HasSuffix(ck3, "/e2"))
	require.NoError(t, corespec.ValidateBranchName(ck1))
	require.NoError(t, corespec.ValidateBranchName(ck2))
	require.NoError(t, corespec.ValidateBranchName(ck3))
}

func TestNormalizeRepoURL(t *testing.T) {
	require.Equal(t,
		NormalizeRepoURL("HTTPS://GitHub.COM/Org/Repo.git/"),
		NormalizeRepoURL("https://github.com/Org/Repo"),
	)
	require.Equal(t,
		NormalizeRepoURL("ssh://Git@GitHub.COM/Org/Repo.git/"),
		NormalizeRepoURL("ssh://Git@github.com/Org/Repo"),
	)
	require.Equal(t,
		NormalizeRepoURL("git@GitHub.com:Org/Repo.git/"),
		NormalizeRepoURL("git@github.com:Org/Repo"),
	)
	require.Equal(t,
		NormalizeRepoURL("file:///tmp/remote.git/"),
		NormalizeRepoURL("file:///tmp/remote"),
	)
	require.Equal(t,
		NormalizeRepoURL("/tmp/remote.git/"),
		NormalizeRepoURL("/tmp/remote"),
	)
}

func TestLedgerRegisterEnsureCleanupAndSnapshot(t *testing.T) {
	const (
		sha1 = "0123456789abcdef0123456789abcdef01234567"
		sha2 = "fedcba9876543210fedcba9876543210fedcba98"
	)

	ledger := NewLedger(SourceRef{
		URL:    "https://github.com/acme/repo.git/",
		Branch: "main",
	})

	// Unregistered branch must fail EnsureRegistered.
	err := ledger.EnsureRegistered("https://github.com/acme/repo", "sofa/work/run1/w1")
	require.ErrorIs(t, err, ErrUnregisteredBranch)

	// Invalid baseSHA must be rejected.
	err = ledger.Register("https://github.com/acme/repo", "sofa/work/run1/w1", "not-a-sha", KindWorkBranch, "worker.w1", 1)
	require.ErrorIs(t, err, ErrInvalidBaseSHA)
	err = ledger.Register("https://github.com/acme/repo", "sofa/work/run1/w1", strings.ToUpper(sha1), KindWorkBranch, "worker.w1", 1)
	require.ErrorIs(t, err, ErrInvalidBaseSHA)

	// Protected source branch cannot be registered as work or checkpoint branch (even with normalized URL variant).
	err = ledger.Register("https://GitHub.com/acme/repo", "main", sha1, KindWorkBranch, "worker.w1", 1)
	require.ErrorIs(t, err, ErrProtectedSourceBranch)
	err = ledger.Register("https://github.com/acme/repo.git", "main", sha1, KindCheckpointBranch, "worker.w1", 1)
	require.ErrorIs(t, err, ErrProtectedSourceBranch)

	// KindMergeBranch is explicitly permitted to target a source branch name.
	require.NoError(t, ledger.Register("https://github.com/acme/repo.git", "main", sha1, KindMergeBranch, "merge.release", 1))

	// Register checkpoint e1, e2 and two work branches.
	ckpt1 := CheckpointBranchName("run1", "worker.impl", 1)
	ckpt2 := CheckpointBranchName("run1", "worker.impl", 2)
	work1 := WorkBranchName("run1", "worker.impl")
	work2 := WorkBranchName("run1", "worker.preserved")

	require.NoError(t, ledger.Register("https://github.com/acme/repo.git", ckpt1, sha1, KindCheckpointBranch, "worker.impl", 1))
	// Idempotent re-registration by same owner/kind/epoch/sha succeeds.
	require.NoError(t, ledger.Register("https://github.com/acme/repo", ckpt1, sha1, KindCheckpointBranch, "worker.impl", 1))

	// Conflicting owner or kind fails.
	err = ledger.Register("https://github.com/acme/repo", ckpt1, sha1, KindCheckpointBranch, "worker.other", 1)
	require.ErrorIs(t, err, ErrBranchOwnershipConflict)
	err = ledger.Register("https://github.com/acme/repo", ck1OrWork(ckpt1), sha1, KindWorkBranch, "worker.impl", 1)
	require.ErrorIs(t, err, ErrBranchOwnershipConflict)

	require.NoError(t, ledger.Register("https://github.com/acme/repo", ckpt2, sha2, KindCheckpointBranch, "worker.impl", 2))
	require.NoError(t, ledger.Register("https://github.com/acme/repo", work1, sha1, KindWorkBranch, "worker.impl", 1))
	require.NoError(t, ledger.Register("https://github.com/acme/repo", work2, sha1, KindWorkBranch, "worker.preserved", 1))

	// Advancing epoch on same owner/kind updates entry; stale epoch fails.
	require.NoError(t, ledger.Register("https://github.com/acme/repo", work1, sha2, KindWorkBranch, "worker.impl", 2))
	require.Error(t, ledger.Register("https://github.com/acme/repo", work1, sha1, KindWorkBranch, "worker.impl", 1))

	// EnsureRegistered matches normalized URL.
	require.NoError(t, ledger.EnsureRegistered("https://GitHub.com/acme/repo.git/", work1))

	// Snapshot + JSON round-trip + Restore.
	rawSnap, err := json.Marshal(ledger.Snapshot())
	require.NoError(t, err)
	var decoded LedgerSnapshot
	require.NoError(t, json.Unmarshal(rawSnap, &decoded))

	restored := NewLedger()
	require.NoError(t, restored.Restore(decoded))
	require.NoError(t, restored.EnsureRegistered("https://github.com/acme/repo", work1))

	// PlanCleanup excludes sources (main) and preserves (work2) with .git URL normalization,
	// and never returns unregistered branches.
	cleanup := restored.PlanCleanup(
		[]SourceRef{{URL: "https://github.com/acme/repo", Branch: "main"}},
		[]PreserveRef{{URL: "https://github.com/acme/repo.git/", Branch: work2}},
	)
	gotBranches := make([]string, len(cleanup))
	for i, target := range cleanup {
		gotBranches[i] = target.Branch
	}
	require.ElementsMatch(t, []string{ckpt1, ckpt2, work1}, gotBranches)
	require.NotContains(t, gotBranches, "main")
	require.NotContains(t, gotBranches, work2)
}

func ck1OrWork(s string) string { return s }

func TestLedgerConcurrency(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	ledger := NewLedger()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			node := "worker.n" + string(rune('a'+idx))
			branch := WorkBranchName("run1", node)
			require.NoError(t, ledger.Register("https://github.com/acme/repo", branch, sha, KindWorkBranch, node, 1))
			require.NoError(t, ledger.EnsureRegistered("https://github.com/acme/repo.git", branch))
			_ = ledger.Entries()
		}(i)
	}
	wg.Wait()
	require.Len(t, ledger.Entries(), 16)
}

func TestFindUnauthorizedPaths(t *testing.T) {
	changed := []ChangedPath{
		{Path: "cmd/sofa/main.go"},
		{Path: "internal/app.go"},
		{Path: "internal/git/ledger.go"},
		{Path: "internal/git/README.md"},
		{Path: "go.mod"},
		{Path: "README.md", Untracked: true},
	}

	// nil allows everything.
	require.Empty(t, FindUnauthorizedPaths(changed, nil))

	// Non-nil empty slice forbids ALL modifications.
	forbidAll := FindUnauthorizedPaths(changed, []string{})
	require.Equal(t, []string{
		"README.md",
		"cmd/sofa/main.go",
		"go.mod",
		"internal/app.go",
		"internal/git/README.md",
		"internal/git/ledger.go",
	}, forbidAll)

	// Glob matching including ** (0+ segments), *, and ?.
	globs := []string{"cmd/**", "internal/**/*.go", "go.mod", "docs/v?.md"}
	unauth := FindUnauthorizedPaths(append(changed,
		ChangedPath{Path: "docs/v1.md"},
		ChangedPath{Path: "docs/v10.md"},
		ChangedPath{Path: "cmd_extra/x.go"},
	), globs)
	require.Equal(t, []string{
		"README.md",
		"cmd_extra/x.go",
		"docs/v10.md",
		"internal/git/README.md",
	}, unauth)

	// Rename checks BOTH OldPath and Path.
	renameTests := []ChangedPath{
		{Path: "cmd/moved.go", OldPath: "secret/orig.go"},
		{Path: "secret/moved.go", OldPath: "cmd/orig.go"},
		{Path: "cmd/ok_dst.go", OldPath: "cmd/ok_src.go"},
	}
	require.Equal(t, []string{"secret/moved.go", "secret/orig.go"}, FindUnauthorizedPaths(renameTests, []string{"cmd/**"}))

	// "." allows workspace paths.
	require.Empty(t, FindUnauthorizedPaths(changed, []string{"."}))
}

func TestBuildAuthEnvAndSecretRedaction(t *testing.T) {
	tokenRef := "SOFA_TEST_GIT_TOKEN"
	sshRef := "SOFA_TEST_GIT_SSH_KEY"
	secretToken := "ghp_super_secret_token_12345"
	expectedBasic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + secretToken))

	adapter := NewCLIAdapter(CLIAdapterOptions{
		LookupEnv: func(k string) (string, bool) {
			switch k {
			case tokenRef:
				return secretToken, true
			default:
				return "", false
			}
		},
	})

	// Mutual exclusion.
	_, _, _, err := adapter.buildAuthEnv(AuthConfig{TokenRef: &tokenRef, SSHKeyRef: &sshRef})
	require.Error(t, err)

	// Missing env var fails clearly.
	missingRef := "MISSING_VAR"
	_, _, _, err = adapter.buildAuthEnv(AuthConfig{TokenRef: &missingRef})
	require.Error(t, err)
	require.Contains(t, err.Error(), missingRef)

	// TokenRef injects GIT_TERMINAL_PROMPT=0 and GIT_CONFIG_* without leaking raw token in env var name.
	env, secrets, cleanup, err := adapter.buildAuthEnv(AuthConfig{TokenRef: &tokenRef})
	require.NoError(t, err)
	defer cleanup()

	envMap := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	require.Equal(t, "0", envMap["GIT_TERMINAL_PROMPT"])
	require.Equal(t, "1", envMap["GIT_CONFIG_COUNT"])
	require.Equal(t, "http.extraHeader", envMap["GIT_CONFIG_KEY_0"])
	require.Equal(t, "Authorization: Basic "+expectedBasic, envMap["GIT_CONFIG_VALUE_0"])

	// Redact both raw token and encoded header value.
	rawErr := "fatal: header 'Authorization: Basic " + expectedBasic + "' failed for token " + secretToken
	redacted := redactSecrets(rawErr, secrets)
	require.NotContains(t, redacted, secretToken)
	require.NotContains(t, redacted, expectedBasic)
	require.Contains(t, redacted, "<redacted>")

	// Inline SSH key writes temp file with strict permissions and deletes on cleanup.
	inlineKey := "-----BEGIN OPENSSH PRIVATE KEY-----\nTESTKEYMATERIAL\n-----END OPENSSH PRIVATE KEY-----"
	sshAdapter := NewCLIAdapter(CLIAdapterOptions{
		LookupEnv: func(k string) (string, bool) {
			if k == sshRef {
				return inlineKey, true
			}
			return "", false
		},
	})
	sshEnv, sshSecrets, sshCleanup, err := sshAdapter.buildAuthEnv(AuthConfig{SSHKeyRef: &sshRef})
	require.NoError(t, err)

	var sshCmd string
	for _, kv := range sshEnv {
		if strings.HasPrefix(kv, "GIT_SSH_COMMAND=") {
			sshCmd = strings.TrimPrefix(kv, "GIT_SSH_COMMAND=")
		}
	}
	require.NotEmpty(t, sshCmd)
	require.Contains(t, sshCmd, "-o IdentitiesOnly=yes")
	require.Contains(t, sshCmd, "-o BatchMode=yes")
	require.Contains(t, sshCmd, "-o StrictHostKeyChecking=accept-new")

	// Extract quoted key path from ssh -i "<path>" ...
	start := strings.Index(sshCmd, `ssh -i "`)
	require.GreaterOrEqual(t, start, 0)
	rest := sshCmd[start+len(`ssh -i "`):]
	end := strings.Index(rest, `"`)
	require.Greater(t, end, 0)
	keyPath := filepath.FromSlash(rest[:end])

	info, statErr := os.Stat(keyPath)
	require.NoError(t, statErr)
	require.False(t, info.IsDir())

	require.Contains(t, redactSecrets("err "+inlineKey, sshSecrets), "<redacted>")
	sshCleanup()
	_, statErr = os.Stat(keyPath)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestParseStatusPorcelainZ(t *testing.T) {
	raw := []byte(
		" M internal/git/cli.go\x00" +
			"?? untracked dir/with spaces.txt\x00" +
			"D  removed.txt\x00" +
			"R  new name.go\x00old name.go\x00" +
			"A  staged.go\x00",
	)
	got, err := parseStatusPorcelainZ(raw)
	require.NoError(t, err)
	require.Equal(t, []ChangedPath{
		{Path: "internal/git/cli.go"},
		{Path: "untracked dir/with spaces.txt", Untracked: true},
		{Path: "removed.txt"},
		{Path: "new name.go", OldPath: "old name.go"},
		{Path: "staged.go"},
	}, got)
}

func TestNormalizeBranchNameAndPrefixBypassPrevention(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"

	got, err := NormalizeBranchName("main")
	require.NoError(t, err)
	require.Equal(t, "main", got)

	got, err = NormalizeBranchName("  refs/heads/main  ")
	require.NoError(t, err)
	require.Equal(t, "main", got)

	got, err = NormalizeBranchName("refs/heads/feature/sub-1")
	require.NoError(t, err)
	require.Equal(t, "feature/sub-1", got)

	for _, invalid := range []string{"", "   ", "HEAD", "refs/heads/", "refs/tags/v1.0", "refs/remotes/origin/main", "-bad", "a..b"} {
		_, err := NormalizeBranchName(invalid)
		require.Error(t, err, "expected invalid branch name %q to fail", invalid)
	}

	repo := "https://github.com/acme/repo.git"
	ledger := NewLedger(SourceRef{URL: repo, Branch: "refs/heads/main"})

	// refs/heads/main must NOT bypass protected source check.
	err = ledger.Register(repo, "refs/heads/main", sha, KindWorkBranch, "worker.x", 1)
	require.ErrorIs(t, err, ErrProtectedSourceBranch)
	err = ledger.Register(repo, "main", sha, KindCheckpointBranch, "worker.x", 1)
	require.ErrorIs(t, err, ErrProtectedSourceBranch)

	// Invalid/non-head refs must be rejected by Register.
	require.Error(t, ledger.Register(repo, "HEAD", sha, KindWorkBranch, "worker.x", 1))
	require.Error(t, ledger.Register(repo, "refs/tags/v1", sha, KindWorkBranch, "worker.x", 1))

	// Registering with refs/heads/ prefix canonicalizes so EnsureRegistered matches bare branch and vice versa.
	work1 := WorkBranchName("run1", "worker.a")
	work2 := WorkBranchName("run1", "worker.b")
	require.NoError(t, ledger.Register(repo, "refs/heads/"+work1, sha, KindWorkBranch, "worker.a", 1))
	require.NoError(t, ledger.EnsureRegistered(repo, work1))
	require.NoError(t, ledger.EnsureRegistered(repo, "refs/heads/"+work1))
	require.NoError(t, ledger.EnsureDeletable(repo, work1))
	require.NoError(t, ledger.EnsureDeletable(repo, "refs/heads/"+work1))

	require.NoError(t, ledger.Register(repo, work2, sha, KindWorkBranch, "worker.b", 1))

	// KindMergeBranch can target main, but EnsureDeletable and DeleteRemoteBranch MUST refuse to delete main.
	require.NoError(t, ledger.Register(repo, "refs/heads/main", sha, KindMergeBranch, "merge.rel", 1))
	require.NoError(t, ledger.EnsureRegistered(repo, "main"))
	err = ledger.EnsureDeletable(repo, "main")
	require.ErrorIs(t, err, ErrProtectedSourceBranch)
	err = ledger.EnsureDeletable(repo, "refs/heads/main")
	require.ErrorIs(t, err, ErrProtectedSourceBranch)
	err = ledger.EnsureDeletable(repo, "sofa/work/run1/missing")
	require.ErrorIs(t, err, ErrUnregisteredBranch)

	adapter := NewCLIAdapter(CLIAdapterOptions{Ledger: ledger})
	err = adapter.DeleteRemoteBranch(context.Background(), repo, "main", AuthConfig{})
	require.ErrorIs(t, err, ErrProtectedSourceBranch)
	err = adapter.DeleteRemoteBranch(context.Background(), repo, "refs/heads/main", AuthConfig{})
	require.ErrorIs(t, err, ErrProtectedSourceBranch)
	_, _, err = adapter.CommitAllAndPush(context.Background(), t.TempDir(), repo, "HEAD", "msg", AuthConfig{})
	require.Error(t, err)
	_, _, err = adapter.CommitAllAndPush(context.Background(), t.TempDir(), repo, "refs/tags/v1", "msg", AuthConfig{})
	require.Error(t, err)

	// PlanCleanup preserves refs/heads/main and refs/heads/<work2>.
	cleanup := ledger.PlanCleanup(
		[]SourceRef{{URL: repo, Branch: "refs/heads/main"}},
		[]PreserveRef{{URL: repo, Branch: "refs/heads/" + work2}},
	)
	require.Equal(t, []BranchTarget{{RepoURL: repo, Branch: work1}}, cleanup)
}

func TestIsolatedRepoInitCommandsDisableAutoCRLF(t *testing.T) {
	t.Parallel()
	cmds := isolatedRepoInitCommands("")
	require.Contains(t, cmds, []string{"init"})
	require.Contains(t, cmds, []string{"config", "core.autocrlf", "false"})

	sha256Cmds := isolatedRepoInitCommands("sha256")
	require.Contains(t, sha256Cmds, []string{"init", "--object-format=sha256"})
	require.Contains(t, sha256Cmds, []string{"config", "core.autocrlf", "false"})
}

func TestLedgerBaseBranchKindAndName(t *testing.T) {
	t.Parallel()
	require.True(t, gitx.IsValidBranchKind(KindBaseBranch), "base_branch must be a managed branch kind")

	const runID = "run.1/prod"
	const node = `worker.impl["alpha"]`
	name := BaseBranchName(runID, node)
	require.Equal(t, "sofa/base/run-1-prod/"+gitx.NodeKey(node), name)
	require.True(t, strings.HasPrefix(name, "sofa/base/"), "anchor must live under the managed prefix")
	require.Equal(t, name, BaseBranchName(runID, node), "branch naming must be deterministic")
	require.NotEqual(t, name, BaseBranchName(runID, `worker.impl["beta"]`), "distinct nodes must not collide")
	require.NotEqual(t, name, BaseBranchName("run-2", node), "distinct runs must not collide")
	require.Equal(t, "sofa/base/run/"+gitx.NodeKey(node), BaseBranchName("", node))
}

func TestLedgerRegisterBaseBranchIdempotentAndImmutable(t *testing.T) {
	t.Parallel()
	const repo = "https://github.com/example/sofa.git"
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	branch := BaseBranchName("run-1", "worker.a")
	ledger := NewLedger()

	require.NoError(t, ledger.Register(repo, branch, sha1, KindBaseBranch, "worker.a", 1))
	require.NoError(t, ledger.Register(repo, branch, sha1, KindBaseBranch, "worker.a", 1), "re-registering the same anchor must be idempotent")
	require.NoError(t, ledger.Register(repo, branch, sha1, KindBaseBranch, "worker.a", 7), "an identical anchor is a no-op regardless of epoch")

	entries := ledger.Entries()
	require.Len(t, entries, 1)
	require.Equal(t, sha1, entries[0].BaseSHA)
	require.Equal(t, uint64(1), entries[0].Epoch, "idempotent re-registration must not rewrite the entry")

	err := ledger.Register(repo, branch, sha2, KindBaseBranch, "worker.a", 1)
	require.Error(t, err, "an anchor is immutable without an epoch advance")
	require.Contains(t, strings.ToLower(err.Error()), "immutable")
	require.Error(t, ledger.Register(repo, branch, sha2, KindBaseBranch, "worker.a", 0))

	require.NoError(t, ledger.Register(repo, branch, sha2, KindBaseBranch, "worker.a", 2), "an explicit epoch advance is a merge-conflict rework anchor move")
	entries = ledger.Entries()
	require.Len(t, entries, 1)
	require.Equal(t, sha2, entries[0].BaseSHA)
	require.Equal(t, uint64(2), entries[0].Epoch)

	err = ledger.Register(repo, branch, sha1, KindBaseBranch, "worker.b", 3)
	require.ErrorIs(t, err, ErrBranchOwnershipConflict)
}

func TestLedgerPlanCleanupIncludesBaseBranches(t *testing.T) {
	t.Parallel()
	const repo = "https://github.com/example/sofa.git"
	sha1 := strings.Repeat("a", 40)
	base := BaseBranchName("run-1", "worker.a")
	work := WorkBranchName("run-1", "worker.a")
	ckpt := CheckpointBranchName("run-1", "worker.a", 1)

	ledger := NewLedger()
	require.NoError(t, ledger.Register(repo, base, sha1, KindBaseBranch, "worker.a", 1))
	require.NoError(t, ledger.Register(repo, work, sha1, KindWorkBranch, "worker.a", 1))
	require.NoError(t, ledger.Register(repo, ckpt, sha1, KindCheckpointBranch, "worker.a", 1))

	cleanup := ledger.PlanCleanup(nil, nil)
	require.Equal(t, []BranchTarget{
		{RepoURL: repo, Branch: base},
		{RepoURL: repo, Branch: ckpt},
		{RepoURL: repo, Branch: work},
	}, cleanup, "base anchors must be cleaned alongside work and checkpoint branches")

	preserved := ledger.PlanCleanup(nil, []PreserveRef{{URL: repo, Branch: base}})
	require.Equal(t, []BranchTarget{
		{RepoURL: repo, Branch: ckpt},
		{RepoURL: repo, Branch: work},
	}, preserved, "an evaluated preserve must keep the anchor")
}

func TestAnchorBranchesAtCommitsSingleFetchSinglePush(t *testing.T) {
	t.Parallel()
	const repo = "https://github.com/example/sofa.git"
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)

	type gitCall struct {
		args  [][]string
		count int
	}
	rec := &gitCall{}
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		rec.count++
		rec.args = append(rec.args, append([]string(nil), args...))
		return "", "", 0, nil
	}

	specs := make([]BranchAnchorSpec, 0, 15)
	for i := 0; i < 15; i++ {
		sha := sha1
		switch i % 3 {
		case 1:
			sha = sha2
		case 2:
			sha = sha3
		}
		specs = append(specs, BranchAnchorSpec{
			CommitSHA:    sha,
			TargetBranch: BaseBranchName("run-1", "worker."+strconv.Itoa(i)),
		})
	}
	specs = append(specs, BranchAnchorSpec{CommitSHA: sha1, TargetBranch: BaseBranchName("run-1", "worker.0")})

	require.NoError(t, adapter.AnchorBranchesAtCommits(context.Background(), repo, specs, AuthConfig{}))

	var fetches, pushes, probes [][]string
	var sawBareInit bool
	initIndex, probeIndex := -1, -1
	for idx, call := range rec.args {
		if len(call) == 0 {
			continue
		}
		switch call[0] {
		case "init":
			require.Equal(t, []string{"init", "--bare"}, call,
				"the batch anchor repository must be a minimal bare repository")
			sawBareInit = true
			initIndex = idx
		case "ls-remote":
			probes = append(probes, call)
			probeIndex = idx
		case "fetch":
			fetches = append(fetches, call)
		case "push":
			pushes = append(pushes, call)
		}
	}
	require.True(t, sawBareInit, "the anchor path must initialize a bare repository")
	require.Len(t, probes, 1, "a batch of 15 anchors must cost exactly one ls-remote probe")
	require.Less(t, probeIndex, initIndex, "every target tip must be probed before any repository mutation")
	require.Len(t, fetches, 1, "a batch of 15 anchors must cost exactly one fetch")
	require.Len(t, pushes, 1, "a batch of 15 anchors must cost exactly one push")

	fetch := fetches[0]
	require.Equal(t, []string{"fetch", "--depth=1", repo}, fetch[:3], "fetch must run from the temporary repo")
	require.ElementsMatch(t, []string{sha1, sha2, sha3}, fetch[3:], "fetch must dedupe commit SHAs")
	require.Len(t, fetch[3:], 3, "fetch must carry each unique SHA exactly once")

	push := pushes[0]
	require.Equal(t, "push", push[0])
	var leases, refspecs []string
	for _, arg := range push[1:] {
		if strings.HasPrefix(arg, "--force-with-lease=") {
			leases = append(leases, arg)
			continue
		}
		if arg == repo {
			continue
		}
		refspecs = append(refspecs, arg)
	}
	require.Len(t, refspecs, 15, "duplicate (sha, branch) pairs must be deduped")
	require.Contains(t, refspecs, sha1+":refs/heads/"+BaseBranchName("run-1", "worker.0"))
	// Every target is absent on the probe, so every refspec is created only: an empty lease tip is
	// git's documented "this ref must not exist", which a plain push would not enforce.
	require.Len(t, leases, 15, "every create-only refspec must carry an empty lease")
	for _, lease := range leases {
		require.True(t, strings.HasSuffix(lease, ":"), "a first publication must lease against an absent ref, got %q", lease)
	}

	require.Error(t, adapter.AnchorBranchAtCommit(context.Background(), repo, sha1, "main", "", AuthConfig{}),
		"an anchor must never target a source branch")
	require.Error(t, adapter.AnchorBranchAtCommit(context.Background(), repo, sha1, "refs/tags/v1", "", AuthConfig{}))
	require.Error(t, adapter.AnchorBranchAtCommit(context.Background(), repo, "not-a-sha", BaseBranchName("run-1", "worker.a"), "", AuthConfig{}))
	require.NoError(t, adapter.AnchorBranchesAtCommits(context.Background(), repo, nil, AuthConfig{}), "an empty batch is a no-op")
}

func TestAnchorBranchesAtCommitsRequiresLedgerAuthorization(t *testing.T) {
	t.Parallel()
	const repo = "https://github.com/example/sofa.git"
	const protectedRef = "sofa/work/run-1/example"
	sha := strings.Repeat("a", 40)

	mutated := 0
	adapter := NewCLIAdapter(CLIAdapterOptions{
		Ledger: NewLedger(SourceRef{URL: repo, Branch: protectedRef}),
	})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		if len(args) > 0 && (args[0] == "fetch" || args[0] == "push") {
			mutated++
		}
		return "", "", 0, nil
	}

	// A managed-looking target that the ledger does not know is not authorized.
	err := adapter.AnchorBranchAtCommit(context.Background(), repo, sha, BaseBranchName("run-1", "worker.a"), "", AuthConfig{})
	require.ErrorIs(t, err, ErrUnregisteredBranch)
	require.Zero(t, mutated, "an unauthorized target must never reach the remote")

	// A registered target that collides with a protected source ref is rejected even though the
	// name looks equally managed.
	ledger := NewLedger(SourceRef{URL: repo, Branch: protectedRef})
	// KindMergeBranch is the one kind Register lets through for a protected ref, so authorization
	// (not registration) must be the gate that stops the mutation.
	require.NoError(t, ledger.Register(repo, protectedRef, sha, KindMergeBranch, "worker.example", 1))
	adapter.Ledger = ledger
	err = adapter.AnchorBranchAtCommit(context.Background(), repo, sha, protectedRef, "", AuthConfig{})
	require.ErrorIs(t, err, ErrProtectedSourceBranch)
	require.Zero(t, mutated, "a protected source target must never reach the remote")

	// A registered, unprotected target is authorized and reaches the batch.
	adapter.Ledger = NewLedger(SourceRef{URL: repo, Branch: "main"})
	authorized := BaseBranchName("run-1", "worker.a")
	require.NoError(t, adapter.Ledger.Register(repo, authorized, sha, KindBaseBranch, "worker.a", 1))
	require.NoError(t, adapter.AnchorBranchAtCommit(context.Background(), repo, sha, authorized, "", AuthConfig{}))
	require.Equal(t, 2, mutated, "exactly one fetch and one push for the authorized anchor")
}

// TestAnchorBranchesAtCommitsFirstPublicationIsCreateOnly covers QC-017: an empty expected tip must
// enforce "the target ref does not exist yet", not fall through to a plain push. A plain
// `git push <sha>:refs/heads/<branch>` fast-forwards an existing ref, so an anchor created for an
// already-present tip would move a ref that no ledger entry authorised.
func TestAnchorBranchesAtCommitsFirstPublicationIsCreateOnly(t *testing.T) {
	t.Parallel()
	const repo = "https://github.com/example/sofa.git"
	oldTip := strings.Repeat("1", 40)
	newTip := strings.Repeat("2", 40)
	branch := BaseBranchName("run-1", "worker.a")
	replay := BaseBranchName("run-1", "worker.replay")
	absent := BaseBranchName("run-1", "worker.absent")

	remoteTips := map[string]string{
		branch: oldTip,
		replay: newTip,
	}
	var calls [][]string
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) > 0 && args[0] == "ls-remote" {
			var out strings.Builder
			for name, tip := range remoteTips {
				fmt.Fprintf(&out, "%s\trefs/heads/%s\n", tip, name)
			}
			return out.String(), "", 0, nil
		}
		return "", "", 0, nil
	}

	// An existing tip that is not the requested commit and carries no lease is refused before any
	// repository is created: nothing may mutate the remote.
	err := adapter.AnchorBranchesAtCommits(context.Background(), repo, []BranchAnchorSpec{
		{CommitSHA: newTip, TargetBranch: branch},
		{CommitSHA: newTip, TargetBranch: absent},
	}, AuthConfig{})
	require.Error(t, err, "an existing anchor tip must not be advanced without an authorised lease")
	for _, call := range calls {
		require.NotContains(t, []string{"init", "fetch", "push"}, call[0],
			"the batch must be refused before any repository mutation, got %v", call)
	}

	// A target whose tip already equals the requested commit is an idempotent replay: the whole
	// batch becomes a no-op, which the crash-recovery paths depend on.
	calls = nil
	require.NoError(t, adapter.AnchorBranchesAtCommits(context.Background(), repo, []BranchAnchorSpec{
		{CommitSHA: newTip, TargetBranch: replay},
	}, AuthConfig{}))
	require.Len(t, calls, 1, "an identical-tip replay must only probe the remote")
	require.Equal(t, "ls-remote", calls[0][0])

	// A lease that matches the observed tip is the authorised re-pin and carries the lease into the
	// single push.
	calls = nil
	require.NoError(t, adapter.AnchorBranchesAtCommits(context.Background(), repo, []BranchAnchorSpec{
		{CommitSHA: newTip, TargetBranch: branch, ExpectedOldSHA: oldTip},
	}, AuthConfig{}))
	var push []string
	for _, call := range calls {
		if len(call) > 0 && call[0] == "push" {
			push = call
		}
	}
	require.NotNil(t, push, "an authorised re-pin must reach the remote")
	require.Contains(t, push, "--force-with-lease=refs/heads/"+branch+":"+oldTip)

	// A stale lease still loses.
	require.Error(t, adapter.AnchorBranchesAtCommits(context.Background(), repo, []BranchAnchorSpec{
		{CommitSHA: absent, TargetBranch: branch, ExpectedOldSHA: strings.Repeat("9", 40)},
	}, AuthConfig{}), "a lease that does not match the observed tip must be refused")

	// A brand-new target is published create-only: the lease tip is empty, which git rejects if the
	// ref turns out to exist after the probe.
	calls = nil
	require.NoError(t, adapter.AnchorBranchesAtCommits(context.Background(), repo, []BranchAnchorSpec{
		{CommitSHA: newTip, TargetBranch: absent},
	}, AuthConfig{}))
	push = nil
	for _, call := range calls {
		if len(call) > 0 && call[0] == "push" {
			push = call
		}
	}
	require.NotNil(t, push)
	require.Contains(t, push, "--force-with-lease=refs/heads/"+absent+":")
}

func TestBuildAuthEnvCtxUsesRuntimePreparedHelper(t *testing.T) {
	tokenRef := "SOFA_RUNTIME_GIT_TOKEN"
	sshRef := "SOFA_RUNTIME_GIT_SSH_KEY"
	repoURL := "https://github.com/acme/repo.git"

	var (
		calledRepo  string
		calledToken string
		calledSSH   string
	)
	adapter := NewCLIAdapter(CLIAdapterOptions{
		LookupEnv: func(string) (string, bool) { return "", false },
		PrepareAuth: func(_ context.Context, repoURL string, auth AuthConfig) ([]string, error) {
			calledRepo = repoURL
			if auth.TokenRef != nil {
				calledToken = *auth.TokenRef
			}
			if auth.SSHKeyRef != nil {
				calledSSH = *auth.SSHKeyRef
			}
			return []string{
				"GIT_TERMINAL_PROMPT=0",
				"GIT_CONFIG_COUNT=2",
				"GIT_CONFIG_KEY_0=credential.helper",
				"GIT_CONFIG_VALUE_0=",
				"GIT_CONFIG_KEY_1=credential.helper",
				"GIT_CONFIG_VALUE_1=cache --socket=/host/cred.sock",
			}, nil
		},
	})

	// Mutual exclusion is rejected before consulting the host helper.
	_, _, _, err := adapter.buildAuthEnvCtx(context.Background(), repoURL, AuthConfig{TokenRef: &tokenRef, SSHKeyRef: &sshRef})
	require.Error(t, err)
	require.Empty(t, calledRepo)

	env, secrets, cleanup, err := adapter.buildAuthEnvCtx(context.Background(), repoURL, AuthConfig{TokenRef: &tokenRef})
	require.NoError(t, err)
	defer cleanup()
	require.Equal(t, repoURL, calledRepo)
	require.Equal(t, tokenRef, calledToken)
	require.Empty(t, calledSSH)
	require.Empty(t, secrets, "host-mediated auth must not resolve raw secret values into the plugin")
	require.Contains(t, env, "GIT_TERMINAL_PROMPT=0")
	require.Contains(t, env, "GIT_CONFIG_VALUE_1=cache --socket=/host/cred.sock")

	// The prepared env must reach the actual Git invocation.
	var observedEnv []string
	adapter.runGitHook = func(_ context.Context, _ string, workDirEnv, _ []string, args ...string) (string, string, int, error) {
		observedEnv = append([]string(nil), workDirEnv...)
		return "0123456789abcdef0123456789abcdef01234567\trefs/heads/main\n", "", 0, nil
	}
	var authEnv []string
	adapter.PrepareAuth = func(_ context.Context, _ string, _ AuthConfig) ([]string, error) {
		authEnv = []string{"GIT_CONFIG_VALUE_1=cache --socket=/host/cred.sock"}
		return authEnv, nil
	}
	sha, err := adapter.ResolveBranchSHA(context.Background(), repoURL, "main", AuthConfig{SSHKeyRef: &sshRef})
	require.NoError(t, err)
	require.Equal(t, "0123456789abcdef0123456789abcdef01234567", sha)
	require.Contains(t, observedEnv, "GIT_CONFIG_VALUE_1=cache --socket=/host/cred.sock")

	// A host refusal fails closed.
	adapter.PrepareAuth = func(context.Context, string, AuthConfig) ([]string, error) {
		return nil, fmt.Errorf("git credential mediaton refused")
	}
	_, err = adapter.ResolveBranchSHA(context.Background(), repoURL, "main", AuthConfig{TokenRef: &tokenRef})
	require.Error(t, err)
	require.Contains(t, err.Error(), "refused")

	// A host helper that returns no configuration for a referenced credential also fails closed.
	adapter.PrepareAuth = func(context.Context, string, AuthConfig) ([]string, error) { return nil, nil }
	_, _, _, err = adapter.buildAuthEnvCtx(context.Background(), repoURL, AuthConfig{TokenRef: &tokenRef})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no helper configuration")
}
