package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runMigrationGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(sanitizedGitBaseEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

type migrationRepo struct {
	bareDir        string
	seedDir        string
	sourceBaseSHA  string
	sourceFinalSHA string
	targetSHA      string
}

func newMigrationRepo(t *testing.T, sourceChange func(string), targetChange func(string)) migrationRepo {
	t.Helper()
	root := t.TempDir()
	repo := migrationRepo{bareDir: filepath.Join(root, "remote.git"), seedDir: filepath.Join(root, "seed")}
	runMigrationGit(t, root, "init", "--bare", repo.bareDir)
	require.NoError(t, os.MkdirAll(repo.seedDir, 0o755))
	runMigrationGit(t, repo.seedDir, "init")
	runMigrationGit(t, repo.seedDir, "config", "user.name", "seed")
	runMigrationGit(t, repo.seedDir, "config", "user.email", "seed@sofa.local")
	runMigrationGit(t, repo.seedDir, "config", "commit.gpgsign", "false")

	write := func(rel, content string) {
		full := filepath.Join(repo.seedDir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}
	write("allowed/base.txt", "base\n")
	write("allowed/old_rename.txt", "rename me\n")
	write("allowed/renamed_old.txt", "authorized rename\n")
	write("shared.txt", "line1-base\nline2-base\n")
	runMigrationGit(t, repo.seedDir, "add", "-A")
	runMigrationGit(t, repo.seedDir, "commit", "-m", "source base")
	runMigrationGit(t, repo.seedDir, "branch", "-M", "main")
	repo.sourceBaseSHA = runMigrationGit(t, repo.seedDir, "rev-parse", "HEAD")
	runMigrationGit(t, repo.seedDir, "push", repo.bareDir, "HEAD:refs/heads/main")

	runMigrationGit(t, repo.seedDir, "checkout", "-b", "source", repo.sourceBaseSHA)
	if sourceChange != nil {
		sourceChange(repo.seedDir)
	}
	runMigrationGit(t, repo.seedDir, "add", "-A")
	runMigrationGit(t, repo.seedDir, "commit", "-m", "source final")
	repo.sourceFinalSHA = runMigrationGit(t, repo.seedDir, "rev-parse", "HEAD")
	runMigrationGit(t, repo.seedDir, "push", repo.bareDir, "HEAD:refs/heads/source")

	runMigrationGit(t, repo.seedDir, "checkout", "main")
	if targetChange != nil {
		targetChange(repo.seedDir)
	}
	runMigrationGit(t, repo.seedDir, "add", "-A")
	if status := runMigrationGit(t, repo.seedDir, "status", "--porcelain"); status != "" {
		runMigrationGit(t, repo.seedDir, "commit", "-m", "target M1")
	}
	repo.targetSHA = runMigrationGit(t, repo.seedDir, "rev-parse", "HEAD")
	runMigrationGit(t, repo.seedDir, "push", repo.bareDir, "HEAD:refs/heads/main")
	return repo
}

func prepareMigrationWorkspace(t *testing.T, repo migrationRepo) (*CLIAdapter, string) {
	t.Helper()
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	ws := filepath.Join(t.TempDir(), "workspace")
	require.NoError(t, adapter.PrepareWorkspace(context.Background(), repo.bareDir, "main", repo.targetSHA, ws, AuthConfig{}))
	return adapter, ws
}

func migrationRequest(repo migrationRepo) MigrationStartRequest {
	return migrationRequestWithWritable(repo, []string{"allowed/**"})
}

func migrationRequestWithWritable(repo migrationRepo, writable []string) MigrationStartRequest {
	return MigrationStartRequest{
		RunID:             "run-migration",
		NodeAddr:          "worker.impl",
		Epoch:             2,
		RepoURL:           repo.bareDir,
		SourceBranch:      "source",
		SourceBaseSHA:     repo.sourceBaseSHA,
		SourceFinalSHA:    repo.sourceFinalSHA,
		TargetSHA:         repo.targetSHA,
		WritablePaths:     writable,
		ForbiddenPrefixes: []string{".sofa/"},
	}
}

func TestBuildMigrationStartDeterministicSingleCommit(t *testing.T) {
	t.Parallel()
	repo := newMigrationRepo(t,
		func(seed string) {
			require.NoError(t, os.WriteFile(filepath.Join(seed, "allowed", "feature.txt"), []byte("feature\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(seed, "allowed", "base.txt"), []byte("source\n"), 0o644))
		},
		func(seed string) {
			require.NoError(t, os.WriteFile(filepath.Join(seed, "allowed", "target.txt"), []byte("target\n"), 0o644))
		},
	)

	ctx := context.Background()
	firstAdapter, firstWS := prepareMigrationWorkspace(t, repo)
	first, err := firstAdapter.BuildMigrationStart(ctx, firstWS, migrationRequest(repo))
	require.NoError(t, err)
	require.False(t, first.Conflicted, first.Details)
	require.True(t, first.Migrated)
	require.True(t, IsValidCommitSHA(first.StartSHA))
	require.NotEqual(t, repo.targetSHA, first.StartSHA)

	secondAdapter, secondWS := prepareMigrationWorkspace(t, repo)
	second, err := secondAdapter.BuildMigrationStart(ctx, secondWS, migrationRequest(repo))
	require.NoError(t, err)
	assert.Equal(t, first.StartSHA, second.StartSHA, "identical migration inputs must produce the same R1")

	require.NoError(t, firstAdapter.CheckoutCommit(ctx, firstWS, first.StartSHA))
	require.Equal(t, first.StartSHA, runMigrationGit(t, firstWS, "rev-parse", "HEAD"))
	require.Equal(t, repo.targetSHA, runMigrationGit(t, firstWS, "rev-parse", first.StartSHA+"^"))
	require.Equal(t, "1", runMigrationGit(t, firstWS, "rev-list", "--count", repo.targetSHA+".."+first.StartSHA))
	message := runMigrationGit(t, firstWS, "log", "-1", "--format=%B", first.StartSHA)
	assert.Contains(t, message, "sofa(migrate):")
	assert.Contains(t, message, "source="+repo.sourceBaseSHA+".."+repo.sourceFinalSHA)
	assert.Contains(t, message, "target="+repo.targetSHA)
	assert.FileExists(t, filepath.Join(firstWS, "allowed", "feature.txt"))
	assert.FileExists(t, filepath.Join(firstWS, "allowed", "target.txt"))
}

func TestBuildMigrationStartConflictLeavesCleanTarget(t *testing.T) {
	t.Parallel()
	repo := newMigrationRepo(t,
		func(seed string) {
			require.NoError(t, os.WriteFile(filepath.Join(seed, "shared.txt"), []byte("line1-source\nline2-base\n"), 0o644))
		},
		func(seed string) {
			require.NoError(t, os.WriteFile(filepath.Join(seed, "shared.txt"), []byte("line1-target\nline2-base\n"), 0o644))
		},
	)
	ctx := context.Background()
	adapter, ws := prepareMigrationWorkspace(t, repo)
	res, err := adapter.BuildMigrationStart(ctx, ws, migrationRequestWithWritable(repo, []string{"**"}))
	require.NoError(t, err)
	require.True(t, res.Conflicted)
	require.False(t, res.Migrated)
	require.Equal(t, repo.targetSHA, res.StartSHA)
	require.Contains(t, res.ConflictFiles, "shared.txt")
	head, err := adapter.HeadSHA(ctx, ws)
	require.NoError(t, err)
	require.Equal(t, repo.targetSHA, head, "a conflicted migration must leave the clean target checked out")
	content, err := os.ReadFile(filepath.Join(ws, "shared.txt"))
	require.NoError(t, err)
	assert.NotContains(t, string(content), "<<<<<<<")
	assert.Equal(t, "line1-target\nline2-base\n", string(content))
}

func TestBuildMigrationStartEmptyFilteredDiffUsesTarget(t *testing.T) {
	t.Parallel()
	repo := newMigrationRepo(t,
		func(seed string) {
			require.NoError(t, os.MkdirAll(filepath.Join(seed, "blocked"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(seed, "blocked", "leak.txt"), []byte("leak\n"), 0o644))
		},
		nil,
	)
	ctx := context.Background()
	adapter, ws := prepareMigrationWorkspace(t, repo)
	res, err := adapter.BuildMigrationStart(ctx, ws, migrationRequest(repo))
	require.NoError(t, err)
	require.False(t, res.Conflicted)
	require.False(t, res.Migrated)
	require.Equal(t, repo.targetSHA, res.StartSHA)
	require.Equal(t, repo.targetSHA, runMigrationGit(t, ws, "rev-parse", "HEAD"))
	require.NoFileExists(t, filepath.Join(ws, "blocked", "leak.txt"))
}

func TestBuildMigrationStartFiltersBothRenameEndsAndForbiddenPrefixes(t *testing.T) {
	t.Parallel()
	repo := newMigrationRepo(t,
		func(seed string) {
			require.NoError(t, os.WriteFile(filepath.Join(seed, "allowed", "base.txt"), []byte("source\n"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(seed, "blocked"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(seed, "blocked", "leak.txt"), []byte("leak\n"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(seed, ".sofa"), 0o755))
			runMigrationGit(t, seed, "mv", "allowed/old_rename.txt", ".sofa/new_rename.txt")
			runMigrationGit(t, seed, "mv", "allowed/renamed_old.txt", "allowed/renamed_new.txt")
		},
		nil,
	)
	ctx := context.Background()
	adapter, ws := prepareMigrationWorkspace(t, repo)
	res, err := adapter.BuildMigrationStart(ctx, ws, migrationRequest(repo))
	require.NoError(t, err)
	require.True(t, res.Migrated, res.Details)
	require.NoError(t, adapter.CheckoutCommit(ctx, ws, res.StartSHA))

	base, err := os.ReadFile(filepath.Join(ws, "allowed", "base.txt"))
	require.NoError(t, err)
	assert.Equal(t, "source\n", string(base))
	assert.FileExists(t, filepath.Join(ws, "allowed", "renamed_new.txt"))
	require.NoFileExists(t, filepath.Join(ws, "allowed", "renamed_old.txt"))
	require.FileExists(t, filepath.Join(ws, "allowed", "old_rename.txt"), "an unauthorized rename must keep the target-side old path")
	require.NoFileExists(t, filepath.Join(ws, ".sofa", "new_rename.txt"))
	require.NoFileExists(t, filepath.Join(ws, "blocked", "leak.txt"))
}
