package git

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// hostGitignoreTrustTestMu serializes tests that read or mutate the process-global host
// gitignore trust registry; because every test runs with t.Parallel(), a reset in one test
// would otherwise revoke the digests another test just recorded.
var hostGitignoreTrustTestMu sync.Mutex

func lockHostGitignoreTrust(t *testing.T) {
	t.Helper()
	hostGitignoreTrustTestMu.Lock()
	t.Cleanup(hostGitignoreTrustTestMu.Unlock)
}

func resetHostGitignoreTrustForTests() {
	hostGitignoreTrust.mu.Lock()
	hostGitignoreTrust.digests = make(map[string]struct{})
	hostGitignoreTrust.order = nil
	hostGitignoreTrust.workspaces = make(map[string]string)
	hostGitignoreTrust.workspaceOrder = nil
	hostGitignoreTrust.mu.Unlock()
}

func gitignoreHook(tracked ...string) func(context.Context, string, []string, []string, ...string) (string, string, int, error) {
	return func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		for _, arg := range args {
			if arg == "ls-files" {
				if len(tracked) == 0 {
					return "", "", 0, nil
				}
				return strings.Join(tracked, "\x00") + "\x00", "", 0, nil
			}
		}
		return "", "", 0, nil
	}
}

func TestReadGitignoreReturnsContentAndPatternsWithoutTrust(t *testing.T) {
	t.Parallel()
	lockHostGitignoreTrust(t)
	resetHostGitignoreTrustForTests()
	dir := t.TempDir()
	content := "# keep this comment\nnode_modules/\n\n*.log\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, GitignoreFileName), []byte(content), 0o644))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	res, err := adapter.ReadGitignore(context.Background(), dir)
	require.NoError(t, err)
	require.Equal(t, GitignoreFileName, res.Path)
	require.Equal(t, content, res.Content)
	require.Equal(t, []string{"node_modules/", "*.log"}, res.Patterns)
	require.False(t, res.Trusted, "a file the host never wrote must not be trusted")
}

func TestUpdateGitignoreAddPreservesExistingRulesAndRecordsTrust(t *testing.T) {
	t.Parallel()
	lockHostGitignoreTrust(t)
	resetHostGitignoreTrustForTests()
	dir := t.TempDir()
	original := "# existing rules\nnode_modules/\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, GitignoreFileName), []byte(original), 0o644))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = gitignoreHook()
	res, err := adapter.UpdateGitignore(context.Background(), dir, GitignoreActionAdd, []string{"dist/", "node_modules/", "dist/"})
	require.NoError(t, err)
	require.Equal(t, []string{"dist/"}, res.Added)
	require.Equal(t, []string{"node_modules/"}, res.Skipped)
	require.True(t, res.Trusted)
	require.Equal(t, res.SHA256, gitignoreDigest([]byte("# existing rules\nnode_modules/\ndist/\n")))

	onDisk, readErr := os.ReadFile(filepath.Join(dir, GitignoreFileName))
	require.NoError(t, readErr)
	require.Equal(t, "# existing rules\nnode_modules/\ndist/\n", string(onDisk))
	require.True(t, GitignoreTrusted(dir))
}

func TestUpdateGitignoreRemoveDeletesExactPatternOnly(t *testing.T) {
	t.Parallel()
	lockHostGitignoreTrust(t)
	resetHostGitignoreTrustForTests()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, GitignoreFileName),
		[]byte("# keep\n*.log\ndist/\n"), 0o644))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = gitignoreHook()
	res, err := adapter.UpdateGitignore(context.Background(), dir, GitignoreActionRemove, []string{"dist/"})
	require.NoError(t, err)
	require.Equal(t, []string{"dist/"}, res.Removed)
	require.Equal(t, []string{"*.log"}, res.Patterns)

	onDisk, readErr := os.ReadFile(filepath.Join(dir, GitignoreFileName))
	require.NoError(t, readErr)
	require.Equal(t, "# keep\n*.log\n", string(onDisk))
}

func TestUpdateGitignoreWarnsWhenNewPatternMatchesTrackedFiles(t *testing.T) {
	t.Parallel()
	lockHostGitignoreTrust(t)
	resetHostGitignoreTrustForTests()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, GitignoreFileName), []byte("*.log\n"), 0o644))

	calls := 0
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	inner := gitignoreHook("keep.txt")
	adapter.runGitHook = func(ctx context.Context, wd string, env, secrets []string, args ...string) (string, string, int, error) {
		for _, arg := range args {
			if arg == "ls-files" {
				calls++
				// Only the post-write call reports the newly ignored tracked file.
				if calls == 1 {
					return "", "", 0, nil
				}
				return inner(ctx, wd, env, secrets, args...)
			}
		}
		return "", "", 0, nil
	}

	res, err := adapter.UpdateGitignore(context.Background(), dir, GitignoreActionAdd, []string{"keep.txt"})
	require.NoError(t, err)
	require.Len(t, res.Warnings, 1)
	require.Contains(t, res.Warnings[0], "keep.txt")
	require.Contains(t, res.Warnings[0], "tracked")
}

func TestGitignoreTrustIsRevokedByDirectTampering(t *testing.T) {
	t.Parallel()
	lockHostGitignoreTrust(t)
	resetHostGitignoreTrustForTests()
	dir := t.TempDir()

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = gitignoreHook()
	_, err := adapter.UpdateGitignore(context.Background(), dir, GitignoreActionAdd, []string{"dist/"})
	require.NoError(t, err)

	unauth := []string{GitignoreFileName, "internal/a.go"}
	require.Equal(t, []string{"internal/a.go"}, FilterTrustedGitignore(unauth, dir))

	// A direct bash/edit write changes the bytes, so the host digest no longer matches.
	require.NoError(t, os.WriteFile(filepath.Join(dir, GitignoreFileName), []byte("dist/\n!.env\n"), 0o644))
	require.False(t, GitignoreTrusted(dir))
	require.Equal(t, unauth, FilterTrustedGitignore(unauth, dir))
}

func TestFilterTrustedGitignoreKeepsUnrelatedUnauthorizedPaths(t *testing.T) {
	t.Parallel()
	lockHostGitignoreTrust(t)
	resetHostGitignoreTrustForTests()
	dir := t.TempDir()
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = gitignoreHook()
	_, err := adapter.UpdateGitignore(context.Background(), dir, GitignoreActionAdd, []string{"dist/"})
	require.NoError(t, err)

	require.Nil(t, FilterTrustedGitignore(nil, dir))
	require.Equal(t, []string{"internal/a.go"}, FilterTrustedGitignore([]string{"internal/a.go"}, dir))
	require.Empty(t, FilterTrustedGitignore([]string{GitignoreFileName}, dir))
}

func TestUpdateGitignoreRejectsSymlinkAndBadPatterns(t *testing.T) {
	t.Parallel()
	lockHostGitignoreTrust(t)
	resetHostGitignoreTrustForTests()
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "outside.gitignore")
	require.NoError(t, os.WriteFile(target, []byte("secret\n"), 0o644))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, GitignoreFileName)))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = gitignoreHook()

	_, err := adapter.UpdateGitignore(context.Background(), dir, GitignoreActionAdd, []string{"dist/"})
	require.ErrorContains(t, err, "symlink")

	plain := t.TempDir()
	_, err = adapter.UpdateGitignore(context.Background(), plain, GitignoreActionAdd, nil)
	require.ErrorContains(t, err, "required")

	_, err = adapter.UpdateGitignore(context.Background(), plain, GitignoreActionAdd, []string{"  "})
	require.ErrorContains(t, err, "blank")

	_, err = adapter.UpdateGitignore(context.Background(), plain, GitignoreActionAdd, []string{"#comment"})
	require.ErrorContains(t, err, "comment")

	_, err = adapter.UpdateGitignore(context.Background(), plain, GitignoreActionAdd, []string{"a\nb"})
	require.ErrorContains(t, err, "newlines")

	_, err = adapter.UpdateGitignore(context.Background(), plain, GitignoreActionAdd, []string{strings.Repeat("a", maxGitignorePatternLen+1)})
	require.ErrorContains(t, err, "exceeds")

	tooMany := make([]string, maxGitignorePatterns+1)
	for i := range tooMany {
		tooMany[i] = "p" + itoa(i)
	}
	_, err = adapter.UpdateGitignore(context.Background(), plain, GitignoreActionAdd, tooMany)
	require.ErrorContains(t, err, "at most")

	_, err = adapter.UpdateGitignore(context.Background(), plain, "replace", []string{"dist/"})
	require.ErrorContains(t, err, "unsupported")
}

func TestReadGitignoreMissingFileReportsNotFound(t *testing.T) {
	t.Parallel()
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	_, err := adapter.ReadGitignore(context.Background(), t.TempDir())
	require.ErrorIs(t, err, os.ErrNotExist)
}
