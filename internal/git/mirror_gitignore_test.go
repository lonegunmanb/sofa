package git

import (
	"context"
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
