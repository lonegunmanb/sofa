package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

type probeTestHandle struct{}

func (probeTestHandle) Opener() harnessruntime.Opener { return nil }
func (probeTestHandle) ContainerID() string           { return "" }
func (probeTestHandle) Close() error                  { return nil }

func requireGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmdArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(context.Background(), "git", cmdArgs...)
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Probe Test",
		"GIT_AUTHOR_EMAIL=probe@example.com",
		"GIT_COMMITTER_NAME=Probe Test",
		"GIT_COMMITTER_EMAIL=probe@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %v failed: %s", args, string(out))
	return string(out)
}

func initProbeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	requireGit(t, dir, "init", "-q")
	requireGit(t, dir, "config", "user.email", "probe@example.com")
	requireGit(t, dir, "config", "user.name", "Probe Test")
	requireGit(t, dir, "config", "commit.gpgsign", "false")
	requireGit(t, dir, "config", "core.autocrlf", "false")
	return dir
}

func commitProbeFiles(t *testing.T, dir, message string, files map[string]string) string {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}
	requireGit(t, dir, "add", "--all")
	requireGit(t, dir, "commit", "-q", "-m", message)
	return strings.TrimSpace(requireGit(t, dir, "rev-parse", "HEAD"))
}

func TestGitWorkspaceProbe_UntrackedSubdirSecondEditChangesDigest(t *testing.T) {
	repo := initProbeRepo(t)
	commitProbeFiles(t, repo, "initial", map[string]string{"README.md": "base\n"})
	probe := NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:       repo,
		ArtifactsDir:  t.TempDir(),
		WritablePaths: []string{"specs/**"},
	})

	specPath := filepath.Join(repo, "specs", "213a", "spec.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(specPath), 0o755))
	require.NoError(t, os.WriteFile(specPath, []byte("v1"), 0o644))

	first, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, first.Digest)

	require.NoError(t, os.WriteFile(specPath, []byte("v1-extended-content"), 0o644))
	second, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.NotEqual(t, first.Digest, second.Digest)
	require.Contains(t, second.ChangedFiles, "specs/213a/spec.md")
}

func TestGitWorkspaceProbe_GitignoredCacheAndUnauthorizedPathDoNotChangeDigest(t *testing.T) {
	repo := initProbeRepo(t)
	commitProbeFiles(t, repo, "initial", map[string]string{
		"README.md":  "base\n",
		".gitignore": ".pytest_cache/\n",
	})
	probe := NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:       repo,
		ArtifactsDir:  t.TempDir(),
		WritablePaths: []string{"internal/**"},
	})

	first, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, first.Digest)

	cachePath := filepath.Join(repo, ".pytest_cache", "cache.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o755))
	require.NoError(t, os.WriteFile(cachePath, []byte("cached"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("unauthorized change\n"), 0o644))

	second, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.Equal(t, first.Digest, second.Digest)
	require.Empty(t, second.ChangedFiles)
}

func TestGitWorkspaceProbe_ArtifactsDirWriteChangesDigestWithCleanWorktree(t *testing.T) {
	repo := initProbeRepo(t)
	commitProbeFiles(t, repo, "initial", map[string]string{"internal/main.go": "package internal\n"})
	artifactsDir := t.TempDir()
	probe := NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:       repo,
		ArtifactsDir:  artifactsDir,
		WritablePaths: []string{"internal/**"},
	})

	first, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.Empty(t, first.ChangedFiles)

	require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, "summary.md"), []byte("# Summary\n"), 0o644))
	second, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.NotEqual(t, first.Digest, second.Digest)
	require.Contains(t, second.ChangedFiles, "artifact:summary.md")
}

func TestGitWorkspaceProbe_DirectoryReplacedByFileStillFingerprintsArtifacts(t *testing.T) {
	repo := initProbeRepo(t)
	commitProbeFiles(t, repo, "initial", map[string]string{
		".github/workflows/formal-actor-specs.yml": "name: formal\n",
		".github/workflows/ci.yml":                 "name: ci\n",
	})
	artifactsDir := t.TempDir()
	probe := NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:       repo,
		ArtifactsDir:  artifactsDir,
		WritablePaths: []string{".github/**"},
	})

	workflowsDir := filepath.Join(repo, ".github", "workflows")
	require.NoError(t, os.RemoveAll(workflowsDir))
	require.NoError(t, os.WriteFile(workflowsDir, []byte("replacement\n"), 0o644))

	replaced, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, replaced.Digest)
	require.Contains(t, replaced.ChangedFiles, ".github/workflows/formal-actor-specs.yml")
	require.Contains(t, replaced.ChangedFiles, ".github/workflows/ci.yml")

	require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, "result.txt"), []byte("done\n"), 0o644))
	withArtifact, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, withArtifact.Digest)
	require.NotEqual(t, replaced.Digest, withArtifact.Digest)
	require.Contains(t, withArtifact.ChangedFiles, "artifact:result.txt")
	require.Contains(t, withArtifact.ChangedFiles, ".github/workflows/formal-actor-specs.yml")
}

func TestGitWorkspaceProbe_NeverCreatesIndexLock(t *testing.T) {
	repo := initProbeRepo(t)
	commitProbeFiles(t, repo, "initial", map[string]string{"internal/main.go": "package internal\n"})
	tracked := filepath.Join(repo, "internal", "main.go")
	later := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(tracked, later, later))

	probe := NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:       repo,
		ArtifactsDir:  t.TempDir(),
		WritablePaths: []string{"internal/**"},
	})
	lockPath := filepath.Join(repo, ".git", "index.lock")

	for i := 0; i < 20; i++ {
		snap, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
		require.NoError(t, err)
		require.NotEmpty(t, snap.Digest)
		_, statErr := os.Stat(lockPath)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	}

	require.NoError(t, os.WriteFile(lockPath, []byte("locked by another git process"), 0o444)) //nolint:tmgocheck // test asserts POSIX read-only lock detection and restores 0o644 before cleanup
	t.Cleanup(func() {
		_ = os.Chmod(lockPath, 0o644)
		_ = os.Remove(lockPath)
	})

	snap, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, snap.Digest)
	data, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	require.Equal(t, "locked by another git process", string(data))
}

func TestGitWorkspaceProbe_HandoffDetailsIncludesDiffStatAndRecentCommits(t *testing.T) {
	repo := initProbeRepo(t)
	baseSHA := commitProbeFiles(t, repo, "base commit", map[string]string{"README.md": "base\n"})
	commitProbeFiles(t, repo, "first commit", map[string]string{"internal/a.go": "package internal\n"})
	commitProbeFiles(t, repo, "second commit", map[string]string{"internal/b.go": "package internal\n"})
	require.NoError(t, os.WriteFile(filepath.Join(repo, "internal", "wip.go"), []byte("package internal\n"), 0o644))

	artifactsDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(artifactsDir, "report.md"), []byte("report\n"), 0o644))

	probe := NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:       repo,
		ArtifactsDir:  artifactsDir,
		BaseSHA:       baseSHA,
		WritablePaths: []string{"internal/**"},
	})
	snap, err := probe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{IncludeHandoffDetails: true})
	require.NoError(t, err)
	require.NotEmpty(t, snap.DiffStat)
	require.Contains(t, snap.DiffStat, "internal/a.go")
	require.Contains(t, snap.DiffStat, "internal/b.go")
	require.NotEmpty(t, snap.RecentCommits)
	require.Contains(t, snap.RecentCommits, "first commit")
	require.Contains(t, snap.RecentCommits, "second commit")
	require.NotEmpty(t, snap.StatusShort)
	require.Contains(t, snap.StatusShort, "?? internal/wip.go")
	require.Contains(t, snap.StatusShort, "artifact:report.md")
	require.Contains(t, snap.ChangedFiles, "internal/wip.go")
	require.Contains(t, snap.ChangedFiles, "artifact:report.md")
}

func TestWorkerSessionConfigWiresGitWorkspaceProbeAndWindowSettings(t *testing.T) {
	repo := initProbeRepo(t)
	commitProbeFiles(t, repo, "initial", map[string]string{"internal/main.go": "package internal\n"})
	artifactsDir := t.TempDir()
	worker := workerspec.Config{
		ContextWindow:         128000,
		AutoCompactTokenLimit: 115200,
		ReadOnlyCallCap:       40,
		WritablePaths:         []string{"internal/**"},
	}
	st := &runState{
		req:              NodeExecutionRequest{Worker: worker},
		workWorkspaceDir: repo,
		roots:            runRoots{artifactsDir: artifactsDir},
	}
	base := st.workBaseSession("system prompt", preparedSessionSkills{})
	require.Equal(t, int64(128000), base.ContextWindowTokens)
	require.Equal(t, int64(115200), base.AutoCompactTokenLimit)

	params := workAttemptParams{
		Req:               NodeExecutionRequest{Worker: worker},
		BaseSession:       base,
		WorkspaceDir:      repo,
		ArtifactsDir:      artifactsDir,
		ForbiddenPrefixes: []string{".sofa"},
	}
	cfg := workAttemptPhaseConfig(&WorkerRunner{}, params, repo, "", probeTestHandle{}, nil, nil)
	require.NotNil(t, cfg.WorkspaceProbe)
	require.Equal(t, 40, cfg.ReadOnlyCallCap)
	require.Equal(t, int64(128000), cfg.BaseSession.ContextWindowTokens)
	require.Equal(t, int64(115200), cfg.BaseSession.AutoCompactTokenLimit)

	snap, err := cfg.WorkspaceProbe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
	require.NoError(t, err)
	require.NotEmpty(t, snap.Digest)
}

func TestWorkerQCSessionConfigWiresGitWorkspaceProbeAndEffectiveWindowSettings(t *testing.T) {
	repo := initProbeRepo(t)
	commitProbeFiles(t, repo, "initial", map[string]string{"internal/main.go": "package internal\n"})
	artifactsDir := t.TempDir()

	cases := []struct {
		name           string
		qc             *workerspec.QCConfig
		wantWindow     int64
		wantCompaction int64
	}{
		{
			name: "heterogeneous model does not inherit worker window",
			qc: &workerspec.QCConfig{
				Model:       "gpt-6.3-astra",
				MaxQCRounds: 1,
			},
			wantWindow:     0,
			wantCompaction: 0,
		},
		{
			name: "explicit QC window and compaction limit are wired",
			qc: &workerspec.QCConfig{
				MaxQCRounds:              1,
				ContextWindow:            400000,
				ContextWindowSet:         true,
				AutoCompactTokenLimit:    360000,
				AutoCompactTokenLimitSet: true,
			},
			wantWindow:     400000,
			wantCompaction: 360000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			worker := workerspec.Config{
				Model:                 "deepseek-v4.1-flash-1214",
				ContextWindow:         128000,
				AutoCompactTokenLimit: 115200,
				WritablePaths:         []string{"internal/**"},
				QC:                    tc.qc,
			}
			req := NodeExecutionRequest{Worker: worker}
			p := qcRoundParams{WorkspaceDir: repo, ArtifactsDir: artifactsDir}
			settings, err := resolveQCRoundSettings(req, p)
			require.NoError(t, err)
			base := qcRoundBaseSession(req, p, tc.qc, settings, qcMaterializedSettings{}, preparedSessionSkills{})
			require.Equal(t, tc.wantWindow, base.ContextWindowTokens)
			require.Equal(t, tc.wantCompaction, base.AutoCompactTokenLimit)

			cfg := qcRoundPhaseConfig(&WorkerRunner{}, req, p, tc.qc, settings, probeTestHandle{}, nil, nil, base, "prompt", nil)
			require.NotNil(t, cfg.WorkspaceProbe)
			snap, err := cfg.WorkspaceProbe.Snapshot(context.Background(), nibsession.WorkspaceProbeRequest{})
			require.NoError(t, err)
			require.NotEmpty(t, snap.Digest)
		})
	}
}

func TestTruncateProbeTextSanitizesAndPreservesRuneBoundary(t *testing.T) {
	t.Parallel()

	t.Run("invalid byte is sanitized without truncation", func(t *testing.T) {
		t.Parallel()
		got := truncateProbeText("bad \xff", 100)
		assert.Equal(t, "bad \uFFFD", got)
		assert.True(t, utf8.ValidString(got))
	})

	t.Run("multi-byte rune cut at limit backs up to rune start", func(t *testing.T) {
		t.Parallel()
		got := truncateProbeText("你好世界", 4)
		assert.Equal(t, "你", got)
		assert.True(t, utf8.ValidString(got))
	})

	t.Run("early invalid byte expands before truncation", func(t *testing.T) {
		t.Parallel()
		got := truncateProbeText("\xffabc", 4)
		assert.Equal(t, "\uFFFD"+"a", got)
		assert.Len(t, got, 4)
		assert.True(t, utf8.ValidString(got))
	})
}

func TestCollectHandoffDiffSanitizesInvalidUTF8(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Windows filesystems reject invalid UTF-8 file names")
	}
	dir := initProbeRepo(t)
	requireGit(t, dir, "config", "core.quotepath", "false")
	commitProbeFiles(t, dir, "base", map[string]string{"base.txt": "base\n"})
	base := strings.TrimSpace(requireGit(t, dir, "rev-parse", "HEAD"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty\xff.txt"), []byte("changed\n"), 0o644))
	requireGit(t, dir, "add", "--all")
	requireGit(t, dir, "commit", "-q", "-m", "dirty")

	cfg := GitWorkspaceProbeConfig{WorkDir: dir, BaseSHA: base}
	diff := collectHandoffDiff(context.Background(), cfg)
	commits := collectHandoffCommits(context.Background(), cfg)

	assert.True(t, utf8.ValidString(diff))
	assert.Contains(t, diff, "dirty\uFFFD.txt")
	assert.True(t, utf8.ValidString(commits))
	assert.Contains(t, commits, "dirty\uFFFD.txt")
}
