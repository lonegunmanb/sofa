package git

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func newFakeWorkspace(t *testing.T) (workspaceDir, excludePath string) {
	t.Helper()
	workspaceDir = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspaceDir, ".git", "info"), 0o755))
	return workspaceDir, filepath.Join(workspaceDir, ".git", "info", "exclude")
}

func excludeLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n"), "\n")
}

func TestEnsureSofaExcludeIsIdempotent(t *testing.T) {
	ctx := context.Background()
	workspaceDir, excludePath := newFakeWorkspace(t)

	// Seed an existing exclude file with unrelated lines and CRLF endings.
	require.NoError(t, os.WriteFile(excludePath, []byte("# keep me\r\n*.tmp\r\n"), 0o644))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	require.NoError(t, adapter.EnsureSofaExclude(ctx, workspaceDir))

	after, err := os.ReadFile(excludePath)
	require.NoError(t, err)
	require.NotContains(t, string(after), "\r\n", "exclude file must be normalised to LF")
	require.True(t, strings.HasSuffix(string(after), SofaExcludePattern+"\n"),
		"exclude file must end with the standalone pattern line, got %q", string(after))

	lines := excludeLines(t, excludePath)
	require.Equal(t, []string{"# keep me", "*.tmp", SofaExcludePattern}, lines)
	require.Equal(t, "/.sofa/", SofaExcludePattern)

	// Second call must not duplicate the pattern and must preserve everything else.
	require.NoError(t, adapter.EnsureSofaExclude(ctx, workspaceDir))
	linesAgain := excludeLines(t, excludePath)
	require.Equal(t, lines, linesAgain)

	// .gitignore must never be created or touched.
	_, statErr := os.Stat(filepath.Join(workspaceDir, ".gitignore"))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestEnsureSofaExcludeCreatesMissingInfoDir(t *testing.T) {
	ctx := context.Background()
	workspaceDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspaceDir, ".git"), 0o755))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	require.NoError(t, adapter.EnsureSofaExclude(ctx, workspaceDir))

	excludePath := filepath.Join(workspaceDir, ".git", "info", "exclude")
	info, err := os.Stat(excludePath)
	require.NoError(t, err)
	if os.PathSeparator == '/' {
		require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	}
	require.Equal(t, []string{SofaExcludePattern}, excludeLines(t, excludePath))
}

func TestEnsureSofaExcludeRejectsSymlinks(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("symlink creation requires privileges on Windows")
	}
	ctx := context.Background()
	workspaceDir := t.TempDir()
	realDir := t.TempDir()
	require.NoError(t, os.Symlink(realDir, filepath.Join(workspaceDir, ".git")))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	err := adapter.EnsureSofaExclude(ctx, workspaceDir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "must not be a symlink")
	require.Contains(t, err.Error(), strconv.Quote(filepath.Join(workspaceDir, ".git")))
}

func TestFindUnauthorizedPathsWithForbiddenSofaGate(t *testing.T) {
	changed := []ChangedPath{
		{Path: ".sofa/artifacts/x.md"},
		{Path: "allowed/a.go"},
		{Path: "artifact-under-sofa", OldPath: ".sofa/imports/old.json"},
	}

	// Without a forbidden prefix, "**" allows everything.
	require.Empty(t, FindUnauthorizedPaths(changed, []string{"**"}))

	got := FindUnauthorizedPathsWithForbidden(changed, []string{"**"}, []string{".sofa/"})
	require.Equal(t, []string{".sofa/artifacts/x.md", ".sofa/imports/old.json"}, got)

	// The forbidden prefix also wins when the glob list is nil (allow all).
	got = FindUnauthorizedPathsWithForbidden(changed, nil, []string{".sofa/"})
	require.Equal(t, []string{".sofa/artifacts/x.md", ".sofa/imports/old.json"}, got)

	// FindUnauthorizedPaths must stay a thin wrapper with identical semantics.
	require.Equal(t, FindUnauthorizedPaths(changed, []string{"allowed/**"}),
		FindUnauthorizedPathsWithForbidden(changed, []string{"allowed/**"}, nil))
}

func TestFileURLForPathEscapesURLSensitiveCharacters(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "percent sequence stays literal",
			in:   filepath.FromSlash("/tmp/lit%41dir/workspace"),
			want: "file:///tmp/lit%2541dir/workspace",
		},
		{
			name: "space and hash are escaped",
			in:   filepath.FromSlash("/tmp/a b#c/ws"),
			want: "file:///tmp/a%20b%23c/ws",
		},
		{
			name: "question mark is escaped while plus stays legal",
			in:   filepath.FromSlash("/tmp/a?b+c/ws"),
			want: "file:///tmp/a%3Fb+c/ws",
		},
	}
	if os.PathSeparator == '\\' {
		cases = append(cases, struct {
			name string
			in   string
			want string
		}{
			name: "windows drive form",
			in:   `C:\work\lit%41dir`,
			want: "file:///C:/work/lit%2541dir",
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, fileURLForPath(tc.in))
		})
	}
}

func TestFindUnauthorizedPathsWithForbiddenExactSegment(t *testing.T) {
	// ".sofa" as a path segment deeper in the tree is not the top-level .sofa directory.
	changed := []ChangedPath{
		{Path: "pkg/.sofa/x"},
		{Path: ".sofa"},
		{Path: ".sofa/x"},
	}
	got := FindUnauthorizedPathsWithForbidden(changed, []string{"**"}, []string{".sofa/"})
	require.Equal(t, []string{".sofa", ".sofa/x"}, got)
}
