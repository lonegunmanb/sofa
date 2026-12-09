package session_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeGitignoreHost struct {
	readResult   git.GitignoreReadResult
	readErr      error
	updateResult git.GitignoreUpdateResult
	updateErr    error
	readDir      string
	updateDir    string
	updateAction string
	updatePats   []string
}

func (f *fakeGitignoreHost) ReadGitignore(_ context.Context, workspaceDir string) (git.GitignoreReadResult, error) {
	f.readDir = workspaceDir
	return f.readResult, f.readErr
}

func (f *fakeGitignoreHost) UpdateGitignore(_ context.Context, workspaceDir, action string, patterns []string) (git.GitignoreUpdateResult, error) {
	f.updateDir = workspaceDir
	f.updateAction = action
	f.updatePats = append([]string(nil), patterns...)
	return f.updateResult, f.updateErr
}

func newGitignoreWorkTools(host session.GitignoreHost, workspaceDir, role string) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	gates := session.NewGateController(session.GateControllerConfig{})
	return session.WorkProtocolTools(gates, session.WorkProtocolOptions{
		WritablePaths:         []string{"internal/**"},
		SessionRole:           role,
		GitignoreHost:         host,
		GitignoreWorkspaceDir: workspaceDir,
	})
}

func TestSofaGitignoreToolIsMountedForWorkSessionsOnly(t *testing.T) {
	t.Parallel()
	host := &fakeGitignoreHost{}

	specs, handlers := newGitignoreWorkTools(host, "/workspace", "worker")
	assert.True(t, hasHostTool(specs, session.ToolSofaGitignore))
	assert.Contains(t, handlers, session.ToolSofaGitignore)

	specs, _ = newGitignoreWorkTools(host, "/workspace", "qc")
	assert.False(t, hasHostTool(specs, session.ToolSofaGitignore), "read-only QC must not edit ignore rules")

	specs, _ = newGitignoreWorkTools(nil, "/workspace", "worker")
	assert.False(t, hasHostTool(specs, session.ToolSofaGitignore))

	specs, _ = newGitignoreWorkTools(host, "  ", "worker")
	assert.False(t, hasHostTool(specs, session.ToolSofaGitignore))
}

func TestSofaGitignoreHandlerRead(t *testing.T) {
	t.Parallel()
	host := &fakeGitignoreHost{readResult: git.GitignoreReadResult{
		Path:     git.GitignoreFileName,
		Content:  "# keep\ndist/\n",
		Patterns: []string{"dist/"},
		Trusted:  true,
	}}
	_, handlers := newGitignoreWorkTools(host, "/workspace", "worker")

	out, err := callHostTool(context.Background(), runtime.SessionConfig{ToolHandlers: handlers},
		"gi-read", session.ToolSofaGitignore, map[string]any{"action": "read"})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, out.TextResultForLLM, "dist/")
	assert.Equal(t, "/workspace", host.readDir)
}

func TestSofaGitignoreHandlerAddAndRemove(t *testing.T) {
	t.Parallel()
	host := &fakeGitignoreHost{updateResult: git.GitignoreUpdateResult{
		Path:     git.GitignoreFileName,
		Action:   git.GitignoreActionAdd,
		Added:    []string{"dist/"},
		Patterns: []string{"dist/"},
		SHA256:   "abc123",
		Trusted:  true,
		Warnings: []string{"gitignore pattern(s) [dist/] also match 1 tracked file(s)"},
	}}
	_, handlers := newGitignoreWorkTools(host, "/workspace", "worker")

	out, err := callHostTool(context.Background(), runtime.SessionConfig{ToolHandlers: handlers},
		"gi-add", session.ToolSofaGitignore, map[string]any{"action": "add", "patterns": []string{"dist/"}})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, out.TextResultForLLM, "abc123")
	assert.Contains(t, out.TextResultForLLM, "also match 1 tracked file")
	assert.Equal(t, git.GitignoreActionAdd, host.updateAction)
	assert.Equal(t, []string{"dist/"}, host.updatePats)
	assert.Equal(t, "/workspace", host.updateDir)

	_, err = callHostTool(context.Background(), runtime.SessionConfig{ToolHandlers: handlers},
		"gi-remove", session.ToolSofaGitignore, map[string]any{"action": "remove", "patterns": []string{"dist/"}})
	require.NoError(t, err)
	assert.Equal(t, git.GitignoreActionRemove, host.updateAction)
}

func TestSofaGitignoreHandlerRejectsInvalidActionAndRequiresPatterns(t *testing.T) {
	t.Parallel()
	host := &fakeGitignoreHost{}
	_, handlers := newGitignoreWorkTools(host, "/workspace", "worker")

	out, err := callHostTool(context.Background(), runtime.SessionConfig{ToolHandlers: handlers},
		"gi-bad", session.ToolSofaGitignore, map[string]any{"action": "replace", "patterns": []string{"dist/"}})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, `"accepted":false`)

	out, err = callHostTool(context.Background(), runtime.SessionConfig{ToolHandlers: handlers},
		"gi-unknown-field", session.ToolSofaGitignore, map[string]any{"action": "read", "path": "../../etc/passwd"})
	require.NoError(t, err)
	assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
	assert.Contains(t, out.TextResultForLLM, "invalid")
}

func TestSofaGitignoreHandlerSurfacesHostErrors(t *testing.T) {
	t.Parallel()
	host := &fakeGitignoreHost{updateErr: errors.New("gitignore: .gitignore must not be a symlink")}
	_, handlers := newGitignoreWorkTools(host, "/workspace", "worker")

	out, err := callHostTool(context.Background(), runtime.SessionConfig{ToolHandlers: handlers},
		"gi-err", session.ToolSofaGitignore, map[string]any{"action": "add", "patterns": []string{"dist/"}})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultFailure, out.ResultType)
	assert.Contains(t, out.HandlerError, "symlink")
}
