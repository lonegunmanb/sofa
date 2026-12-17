package git

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeMirrorTestFile(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
}

type mirrorGitCall struct {
	workDir string
	args    []string
}

func mirrorGitHook(tracked []string, calls *[]mirrorGitCall) func(context.Context, string, []string, []string, ...string) (string, string, int, error) {
	return func(_ context.Context, workDir string, _, _ []string, args ...string) (string, string, int, error) {
		if calls != nil {
			*calls = append(*calls, mirrorGitCall{workDir: workDir, args: append([]string(nil), args...)})
		}
		for _, arg := range args {
			switch arg {
			case "ls-files":
				if len(tracked) == 0 {
					return "", "", 0, nil
				}
				return strings.Join(tracked, "\x00") + "\x00", "", 0, nil
			case "status":
				return "", "", 0, nil
			}
		}
		return "", "", 0, nil
	}
}

func TestMirrorIgnorePatternMatching(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		pattern string
		path    string
		isDir   bool
		want    bool
	}{
		{name: "wildcard basename at any depth", pattern: "*.log", path: "a/b/c.log", want: true},
		{name: "wildcard rejects other suffix", pattern: "*.log", path: "a/b/c.txt", want: false},
		{name: "question mark matches one char", pattern: "?.log", path: "a.log", want: true},
		{name: "question mark rejects two chars", pattern: "?.log", path: "ab.log", want: false},
		{name: "character class range", pattern: "[a-c].txt", path: "b.txt", want: true},
		{name: "character class negated with bang", pattern: "[!a].txt", path: "b.txt", want: true},
		{name: "character class negated with bang rejects match", pattern: "[!a].txt", path: "a.txt", want: false},
		{name: "leading slash anchors at root", pattern: "/root.txt", path: "root.txt", want: true},
		{name: "leading slash rejects nested path", pattern: "/root.txt", path: "sub/root.txt", want: false},
		{name: "unanchored matches nested basename", pattern: "root.txt", path: "sub/root.txt", want: true},
		{name: "trailing slash matches directory", pattern: "build/", path: "web/build", isDir: true, want: true},
		{name: "trailing slash rejects regular file", pattern: "build/", path: "web/build", isDir: false, want: false},
		{name: "globstar suffix matches direct child", pattern: "abc/**", path: "abc/x", want: true},
		{name: "globstar suffix matches deep child", pattern: "abc/**", path: "abc/sub/y", want: true},
		{name: "globstar suffix does not match parent directory", pattern: "abc/**", path: "abc", isDir: true, want: false},
		{name: "leading globstar matches root name", pattern: "**/foo", path: "foo", want: true},
		{name: "leading globstar matches nested name", pattern: "**/foo", path: "x/y/foo", want: true},
		{name: "middle globstar matches zero directories", pattern: "a/**/b", path: "a/b", want: true},
		{name: "middle globstar matches many directories", pattern: "a/**/b", path: "a/x/y/b", want: true},
		{name: "pattern with slash anchors", pattern: "foo/bar", path: "foo/bar", want: true},
		{name: "pattern with slash rejects shifted path", pattern: "foo/bar", path: "x/foo/bar", want: false},
		{name: "escaped hash is literal", pattern: `\#notes.txt`, path: "#notes.txt", want: true},
		{name: "escaped bang is literal", pattern: `\!important.txt`, path: "!important.txt", want: true},
		{name: "literal trailing hyphen in class", pattern: "cache-[a-z0-9_-]", path: "cache-x", want: true},
		{name: "literal trailing hyphen matches underscore", pattern: "cache-[a-z0-9_-]", path: "cache-_", want: true},
		{name: "literal trailing hyphen matches hyphen", pattern: "cache-[a-z0-9_-]", path: "cache--", want: true},
		{name: "literal trailing hyphen rejects outside class", pattern: "cache-[a-z0-9_-]", path: "cache-!", want: false},
		{name: "literal leading hyphen in class", pattern: "[-a-z]", path: "-", want: true},
		{name: "literal leading hyphen keeps range", pattern: "[-a-z]", path: "b", want: true},
		{name: "literal hyphen before closing bracket", pattern: "[a-]", path: "-", want: true},
		{name: "literal closing bracket first in class", pattern: "[]a]", path: "]", want: true},
		{name: "negated class with hyphen range", pattern: "[!a-z]", path: "-", want: true},
		{name: "negated class rejects range member", pattern: "[!a-z]", path: "m", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rules := parseMirrorIgnoreRules([]byte(tc.pattern+"\n"), "")
			require.Len(t, rules, 1, "pattern %q should parse to one rule", tc.pattern)
			require.Equal(t, tc.want, rules[0].matches(tc.path, tc.isDir),
				"pattern %q path %q isDir=%v", tc.pattern, tc.path, tc.isDir)
		})
	}
}

func TestParseMirrorIgnoreRulesSkipsCommentsAndBlanks(t *testing.T) {
	t.Parallel()
	rules := parseMirrorIgnoreRules([]byte("# comment\n\n  \n*.log\n!keep.log\n"), "")
	require.Len(t, rules, 2)
	require.False(t, rules[0].negated)
	require.True(t, rules[1].negated)
}

func TestParseMirrorIgnoreRulesHandlesCRLFAndTrailingSpaces(t *testing.T) {
	t.Parallel()
	rules := parseMirrorIgnoreRules([]byte("*.log  \r\nkeep\\ \r\n"), "")
	require.Len(t, rules, 2)
	require.True(t, rules[0].matches("x.log", false))
	require.True(t, rules[1].matches("keep ", false), "escaped trailing space is literal")
}

func TestParseMirrorIgnoreRulesStripsUTF8BOM(t *testing.T) {
	t.Parallel()
	rules := parseMirrorIgnoreRules([]byte("\xEF\xBB\xBFnode_modules/\n"), "")
	require.Len(t, rules, 1)
	require.True(t, rules[0].matches("web/node_modules", true), "the BOM must not become part of the first pattern")
}

func TestSyncWorktreeFilesHonorsNestedGitignoreAndNegation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, src, ".gitignore", strings.Join([]string{
		"*.log",
		"build/*",
		"!build/keep.txt",
		"logs/*",
		"!logs/keep/",
		"!logs/keep/file.txt",
		"logs/keep/*.tmp",
		"ignored/",
		"!ignored/resurrected.txt",
		"",
	}, "\n"))
	writeMirrorTestFile(t, src, "root.log", "ignored\n")
	writeMirrorTestFile(t, src, "keep.txt", "keep\n")
	writeMirrorTestFile(t, src, "build/drop.bin", "ignored\n")
	writeMirrorTestFile(t, src, "build/keep.txt", "keep\n")
	writeMirrorTestFile(t, src, "logs/keep/file.txt", "keep\n")
	writeMirrorTestFile(t, src, "logs/keep/skip.tmp", "ignored\n")
	writeMirrorTestFile(t, src, "logs/other.txt", "ignored\n")
	writeMirrorTestFile(t, src, "ignored/resurrected.txt", "ignored\n")
	writeMirrorTestFile(t, src, "sub/.gitignore", "!important.log\n/local.txt\n")
	writeMirrorTestFile(t, src, "sub/important.log", "keep\n")
	writeMirrorTestFile(t, src, "sub/other.log", "ignored\n")
	writeMirrorTestFile(t, src, "sub/local.txt", "ignored\n")
	writeMirrorTestFile(t, src, "sub/deep/local.txt", "keep\n")

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(nil, nil)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	for _, rel := range []string{
		"keep.txt",
		"build/keep.txt",
		"logs/keep/file.txt",
		"sub/important.log",
		"sub/deep/local.txt",
	} {
		require.FileExists(t, filepath.Join(dst, filepath.FromSlash(rel)), "%s must be mirrored", rel)
	}
	for _, rel := range []string{
		"root.log",
		"build/drop.bin",
		"logs/keep/skip.tmp",
		"logs/other.txt",
		"ignored/resurrected.txt",
		"sub/other.log",
		"sub/local.txt",
	} {
		require.NoFileExists(t, filepath.Join(dst, filepath.FromSlash(rel)), "%s must be skipped", rel)
	}
	require.NoDirExists(t, filepath.Join(dst, "ignored"), "an excluded parent directory cannot be re-included")
}

func TestSyncWorktreeFilesProtectsTrackedPathsFromModifiedGitignore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, dst, "tracked.txt", "old\n")
	writeMirrorTestFile(t, dst, "dir/tracked2.txt", "old2\n")
	writeMirrorTestFile(t, dst, "dir/deleted.txt", "old3\n")

	writeMirrorTestFile(t, src, ".gitignore", "*.txt\ndir/\n")
	writeMirrorTestFile(t, src, "tracked.txt", "new\n")
	writeMirrorTestFile(t, src, "dir/tracked2.txt", "new2\n")
	writeMirrorTestFile(t, src, "untracked.txt", "ignored\n")
	writeMirrorTestFile(t, src, "dir/untracked.bin", "ignored\n")

	var calls []mirrorGitCall
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook([]string{"tracked.txt", "dir/tracked2.txt", "dir/deleted.txt"}, &calls)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	trackedBody, err := os.ReadFile(filepath.Join(dst, "tracked.txt"))
	require.NoError(t, err)
	require.Equal(t, "new\n", string(trackedBody), "modified .gitignore must not hide a tracked edit")

	tracked2Body, err := os.ReadFile(filepath.Join(dst, "dir", "tracked2.txt"))
	require.NoError(t, err)
	require.Equal(t, "new2\n", string(tracked2Body), "ignored ancestor directory must not hide a tracked edit")

	require.NoFileExists(t, filepath.Join(dst, "dir", "deleted.txt"),
		"modified .gitignore must not hide a tracked deletion")
	require.NoFileExists(t, filepath.Join(dst, "untracked.txt"))
	require.NoFileExists(t, filepath.Join(dst, "dir", "untracked.bin"))

	for _, call := range calls {
		if containsArg(call.args, "ls-files") {
			require.Equal(t, dst, call.workDir, "tracked paths must be read only from the trusted destination")
		}
	}
}

func TestSyncWorktreeFilesPrunesRespectingGitignoreAndTrackedPaths(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, src, ".gitignore", "node_modules/\nignored-tracked.txt\n")
	writeMirrorTestFile(t, src, "keep.txt", "keep\n")
	writeMirrorTestFile(t, dst, "keep.txt", "old\n")
	writeMirrorTestFile(t, dst, "stale.txt", "stale\n")
	writeMirrorTestFile(t, dst, "stale-dir/deep/file.txt", "stale\n")
	writeMirrorTestFile(t, dst, "ignored-tracked.txt", "tracked-old\n")
	writeMirrorTestFile(t, dst, "node_modules/pkg/stale.js", "preserved\n")

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook([]string{"ignored-tracked.txt", "keep.txt"}, nil)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	keepBody, err := os.ReadFile(filepath.Join(dst, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "keep\n", string(keepBody))
	require.NoFileExists(t, filepath.Join(dst, "stale.txt"))
	require.NoDirExists(t, filepath.Join(dst, "stale-dir"))
	require.NoFileExists(t, filepath.Join(dst, "ignored-tracked.txt"),
		"a deleted tracked path must still be pruned when .gitignore matches it")
	require.FileExists(t, filepath.Join(dst, "node_modules", "pkg", "stale.js"),
		"an ignored untracked directory must be skipped by pruning")
}

func TestSyncWorktreeFilesSkipsIgnoredDirectoryWithEscapingSymlink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, src, ".gitignore", "node_modules/\n")
	writeMirrorTestFile(t, src, "node_modules/.bin/css-beautify", "placeholder\n")
	outside := filepath.Join(root, "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("secret\n"), 0o644))
	linkPath := filepath.Join(src, "node_modules", ".bin", "css-beautify")
	require.NoError(t, os.Remove(linkPath))
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Skipf("cannot create symlinks in this environment: %v", err)
	}

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(nil, nil)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))
	require.NoDirExists(t, filepath.Join(dst, "node_modules"))
}

func TestSyncWorktreeFilesHonorsBOMAndEdgeHyphenIgnorePatterns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, src, ".gitignore", "\xEF\xBB\xBFnode_modules/\ncache-[a-z0-9_-]/\n")
	writeMirrorTestFile(t, src, "web/node_modules/a.txt", "ignored\n")
	writeMirrorTestFile(t, src, "cache-x/mod.txt", "ignored\n")
	writeMirrorTestFile(t, src, "cache-_/mod.txt", "ignored\n")
	writeMirrorTestFile(t, src, "keep.txt", "keep\n")

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(nil, nil)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	for _, rel := range []string{"web/node_modules", "cache-x", "cache-_"} {
		require.NoDirExists(t, filepath.Join(dst, filepath.FromSlash(rel)), "%s must be skipped", rel)
	}
	require.FileExists(t, filepath.Join(dst, "keep.txt"))
}

func TestSyncWorktreeFilesDoesNotFollowSymlinkGitignore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, src, "rules", "important.txt\n")
	writeMirrorTestFile(t, src, "important.txt", "keep\n")
	if err := os.Symlink("rules", filepath.Join(src, ".gitignore")); err != nil {
		t.Skipf("cannot create symlinks in this environment: %v", err)
	}

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(nil, nil)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))
	require.FileExists(t, filepath.Join(dst, "important.txt"),
		"a symlinked .gitignore must not be followed for ignore rules")
}

func TestSyncWorktreeFilesPrunesStaleParentWhilePreservingIgnoredSubtree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, src, ".gitignore", "node_modules/\n")
	writeMirrorTestFile(t, dst, "web/obsolete.txt", "stale\n")
	writeMirrorTestFile(t, dst, "web/deleted-tracked.txt", "tracked-stale\n")
	writeMirrorTestFile(t, dst, "web/node_modules/pkg/main.js", "preserved\n")
	writeMirrorTestFile(t, dst, "other-stale/obsolete.txt", "stale\n")

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook([]string{"web/deleted-tracked.txt"}, nil)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	require.FileExists(t, filepath.Join(dst, "web", "node_modules", "pkg", "main.js"),
		"ignored descendants of a stale parent must be preserved")
	require.NoDirExists(t, filepath.Join(dst, "other-stale"),
		"a stale directory with no preserved content must still be pruned")
	require.NoFileExists(t, filepath.Join(dst, "web", "obsolete.txt"))
	require.NoFileExists(t, filepath.Join(dst, "web", "deleted-tracked.txt"),
		"a deleted tracked sibling must still be pruned")
}

func TestSyncWorktreeFilesNeverRunsGitInUntrustedSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, src, ".gitignore", "node_modules/\n")
	writeMirrorTestFile(t, src, "keep.txt", "keep\n")
	writeMirrorTestFile(t, src, "node_modules/pkg/index.js", "ignored\n")
	writeMirrorTestFile(t, dst, "tracked.txt", "old\n")

	var calls []mirrorGitCall
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook([]string{"tracked.txt"}, &calls)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	require.NotEmpty(t, calls, "the mirror must still inspect tracked paths in the trusted destination")
	for _, call := range calls {
		require.NotEqual(t, src, call.workDir, "mirror must not run git in the untrusted source: %v", call.args)
		require.Equal(t, dst, call.workDir, "mirror git calls are confined to the trusted destination")
		require.False(t, containsArg(call.args, "status"), "the preflight must not rely on source git status")
		for _, arg := range call.args {
			require.NotContains(t, arg, src, "git arguments must not reference the untrusted source")
		}
	}
}

func TestSyncWorktreeFilesPreflightSkipsIgnoredOversizedFileWithoutSourceGit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, src, ".gitignore", "node_modules/\n")
	writeMirrorTestFile(t, src, "keep.txt", "keep\n")
	huge := filepath.Join(src, "node_modules", "huge.bin")
	require.NoError(t, os.MkdirAll(filepath.Dir(huge), 0o755))
	require.NoError(t, os.WriteFile(huge, nil, 0o644))
	require.NoError(t, os.Truncate(huge, MaxStagedFileBytes+1))

	var calls []mirrorGitCall
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(nil, &calls)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))
	require.FileExists(t, filepath.Join(dst, "keep.txt"))
	require.NoDirExists(t, filepath.Join(dst, "node_modules"))
	for _, call := range calls {
		require.NotEqual(t, src, call.workDir)
		require.False(t, containsArg(call.args, "status"))
	}
}

func TestSyncWorktreeFilesPreflightRejectsExcessiveNonIgnoredFileCount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "gen"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	for i := 0; i < MaxStagedFiles+1; i++ {
		name := filepath.Join(src, "gen", "f"+itoa(i))
		require.NoError(t, os.WriteFile(name, []byte("x"), 0o644))
	}

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(nil, nil)
	err := adapter.SyncWorktreeFiles(ctx, src, dst)
	require.Error(t, err)
	var limitErr *WorkspaceLimitError
	require.True(t, errors.As(err, &limitErr), "expected a typed WorkspaceLimitError, got %T", err)
	require.Equal(t, MaxStagedFiles+1, limitErr.ChangedFiles)
	require.Equal(t, []string{".git"}, readDirNames(t, dst),
		"rejection must happen before mirroring writes files")
}

func writeSparseMirrorTestFile(t *testing.T, root, rel string, size int64) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, nil, 0o644))
	require.NoError(t, os.Truncate(full, size))
}

func TestSyncWorktreeFilesPreflightExcludesUnchangedTrackedFilesFromCount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(src, "unchanged"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dst, "unchanged"), 0o755))

	tracked := make([]string, 0, MaxStagedFiles+1)
	for i := 0; i < MaxStagedFiles; i++ {
		rel := "unchanged/f" + itoa(i) + ".txt"
		tracked = append(tracked, rel)
		body := []byte("same-" + itoa(i))
		require.NoError(t, os.WriteFile(filepath.Join(src, filepath.FromSlash(rel)), body, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dst, filepath.FromSlash(rel)), body, 0o644))
	}
	tracked = append(tracked, "edit.txt")
	writeMirrorTestFile(t, dst, "edit.txt", "old\n")
	writeMirrorTestFile(t, src, "edit.txt", "new\n")

	var calls []mirrorGitCall
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(tracked, &calls)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	body, err := os.ReadFile(filepath.Join(dst, "edit.txt"))
	require.NoError(t, err)
	require.Equal(t, "new\n", string(body), "the small edit must reach the destination")
	for _, call := range calls {
		require.NotEqual(t, src, call.workDir, "preflight must not run git in the untrusted source")
		require.False(t, containsArg(call.args, "status"), "preflight must not run git status")
	}
}

func TestSyncWorktreeFilesPreflightExcludesUnchangedOversizedTrackedFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeSparseMirrorTestFile(t, src, "unchanged-0", MaxStagedFileBytes+1)
	writeSparseMirrorTestFile(t, dst, "unchanged-0", MaxStagedFileBytes+1)
	writeMirrorTestFile(t, dst, "edit.txt", "old\n")
	writeMirrorTestFile(t, src, "edit.txt", "new\n")

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook([]string{"unchanged-0", "edit.txt"}, nil)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	body, err := os.ReadFile(filepath.Join(dst, "edit.txt"))
	require.NoError(t, err)
	require.Equal(t, "new\n", string(body), "the small edit must reach the destination")
	info, err := os.Stat(filepath.Join(dst, "unchanged-0"))
	require.NoError(t, err)
	require.Equal(t, MaxStagedFileBytes+1, info.Size())
}

func TestSyncWorktreeFilesPreflightRejectsModifiedOversizedTrackedFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeSparseMirrorTestFile(t, src, "unchanged-0", MaxStagedFileBytes+1)
	writeSparseMirrorTestFile(t, dst, "unchanged-0", MaxStagedFileBytes+1)
	f, err := os.OpenFile(filepath.Join(src, "unchanged-0"), os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte("changed"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	writeMirrorTestFile(t, src, "keep.txt", "must not be copied\n")

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook([]string{"unchanged-0"}, nil)
	err = adapter.SyncWorktreeFiles(ctx, src, dst)
	require.Error(t, err)
	var limitErr *WorkspaceLimitError
	require.True(t, errors.As(err, &limitErr), "expected a typed WorkspaceLimitError, got %T", err)
	require.Equal(t, 2, limitErr.ChangedFiles)
	require.Equal(t, 1, limitErr.OversizedCount)
	require.Len(t, limitErr.OversizedFiles, 1)
	require.Equal(t, "unchanged-0", limitErr.OversizedFiles[0].Path)
	require.Equal(t, []string{".git", "unchanged-0"}, readDirNames(t, dst),
		"rejection must happen before mirroring writes any file")
	head := make([]byte, 8)
	dstFile, err := os.Open(filepath.Join(dst, "unchanged-0"))
	require.NoError(t, err)
	_, err = io.ReadFull(dstFile, head)
	require.NoError(t, err)
	require.NoError(t, dstFile.Close())
	require.Equal(t, make([]byte, 8), head, "the destination tracked baseline must stay untouched")
}

func TestSyncWorktreeFilesPreflightRejectsExcessiveTrackedChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(src, "tracked"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dst, "tracked"), 0o755))

	tracked := make([]string, 0, MaxStagedFiles+1)
	for i := 0; i <= MaxStagedFiles; i++ {
		rel := "tracked/f" + itoa(i) + ".txt"
		tracked = append(tracked, rel)
		require.NoError(t, os.WriteFile(filepath.Join(src, filepath.FromSlash(rel)), []byte("new"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dst, filepath.FromSlash(rel)), []byte("old"), 0o644))
	}

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(tracked, nil)
	err := adapter.SyncWorktreeFiles(ctx, src, dst)
	require.Error(t, err)
	var limitErr *WorkspaceLimitError
	require.True(t, errors.As(err, &limitErr), "expected a typed WorkspaceLimitError, got %T", err)
	require.Equal(t, MaxStagedFiles+1, limitErr.ChangedFiles)
	require.Equal(t, []string{".git", "tracked"}, readDirNames(t, dst),
		"rejection must happen before mirroring writes files")
	body, readErr := os.ReadFile(filepath.Join(dst, "tracked", "f0.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "old", string(body), "destination must stay untouched after preflight rejection")
}

func TestSyncWorktreeFilesPreflightErrorSamplesExcludeUnchangedTracked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(src, "unchanged"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dst, "unchanged"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(src, "gen"), 0o755))

	tracked := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		rel := "unchanged/f" + itoa(i) + ".txt"
		tracked = append(tracked, rel)
		require.NoError(t, os.WriteFile(filepath.Join(src, filepath.FromSlash(rel)), []byte("same"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dst, filepath.FromSlash(rel)), []byte("same"), 0o644))
	}
	for i := 0; i <= MaxStagedFiles; i++ {
		name := filepath.Join(src, "gen", "f"+itoa(i))
		require.NoError(t, os.WriteFile(name, []byte("x"), 0o644))
	}

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(tracked, nil)
	err := adapter.SyncWorktreeFiles(ctx, src, dst)
	require.Error(t, err)
	var limitErr *WorkspaceLimitError
	require.True(t, errors.As(err, &limitErr), "expected a typed WorkspaceLimitError, got %T", err)
	require.Equal(t, MaxStagedFiles+1, limitErr.ChangedFiles)
	require.Equal(t, []WorkspaceDirCount{{Dir: "gen", Files: MaxStagedFiles + 1}}, limitErr.TopDirectories)
	for _, sample := range limitErr.SamplePaths {
		require.NotContains(t, sample, "unchanged/", "unchanged tracked paths must not appear in error samples")
	}
}

func readDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
