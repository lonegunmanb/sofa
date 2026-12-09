package session_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type execModeCall struct {
	workspaceDir string
	paths        []string
	executable   bool
}

type fakeExecutableModeSetter struct {
	calls []execModeCall
	err   error
}

func (f *fakeExecutableModeSetter) SetExecutableMode(_ context.Context, workspaceDir string, paths []string, executable bool) error {
	f.calls = append(f.calls, execModeCall{workspaceDir: workspaceDir, paths: append([]string(nil), paths...), executable: executable})
	return f.err
}

type chmodWorkspace struct {
	root string
}

func newChmodWorkspace(t *testing.T) chmodWorkspace {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "scripts", "run.sh"), []byte("#!/bin/sh\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "pkg", ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "pkg", ".git", "config"), []byte("[core]\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dir"), 0o755))
	return chmodWorkspace{root: root}
}

func windowsOptions(ws chmodWorkspace, setter session.GitExecutableModeSetter) session.WorkProtocolOptions {
	return session.WorkProtocolOptions{
		HostWorkspaceDir:  ws.root,
		SessionRole:       "worker",
		HostOS:            func() string { return "windows" },
		GitExecutableMode: setter,
	}
}

func mountGitChmod(t *testing.T, opts session.WorkProtocolOptions) (runtime.ToolHandler, bool) {
	t.Helper()
	gates := session.NewGateController(session.GateControllerConfig{})
	specs, handlers := session.WorkProtocolTools(gates, opts)
	mounted := false
	for _, spec := range specs {
		if spec.Name == session.ToolSofaGitChmod {
			mounted = true
		}
	}
	return handlers[session.ToolSofaGitChmod], mounted
}

func callGitChmod(t *testing.T, handler runtime.ToolHandler, args any) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	out, err := handler(context.Background(), runtime.ToolInvocation{
		ToolCallID:    "tc-chmod",
		ToolName:      session.ToolSofaGitChmod,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	return out
}

func TestGitChmodOnlyMountsForWindowsWorkSessions(t *testing.T) {
	t.Parallel()
	ws := newChmodWorkspace(t)

	cases := []struct {
		name   string
		mutate func(*session.WorkProtocolOptions)
		want   bool
	}{
		{name: "windows worker", mutate: func(*session.WorkProtocolOptions) {}, want: true},
		{name: "linux worker", mutate: func(o *session.WorkProtocolOptions) { o.HostOS = func() string { return "linux" } }},
		{name: "qc role", mutate: func(o *session.WorkProtocolOptions) { o.SessionRole = "qc" }},
		{name: "empty host workspace", mutate: func(o *session.WorkProtocolOptions) { o.HostWorkspaceDir = "" }},
		{name: "nil setter", mutate: func(o *session.WorkProtocolOptions) { o.GitExecutableMode = nil }},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := windowsOptions(ws, &fakeExecutableModeSetter{})
			tc.mutate(&opts)
			handler, mounted := mountGitChmod(t, opts)
			assert.Equal(t, tc.want, mounted)
			if tc.want {
				assert.NotNil(t, handler)
			} else {
				assert.Nil(t, handler)
			}
		})
	}
}

func TestGitChmodRecordsExecutableModeByDefault(t *testing.T) {
	t.Parallel()
	ws := newChmodWorkspace(t)
	setter := &fakeExecutableModeSetter{}
	handler, mounted := mountGitChmod(t, windowsOptions(ws, setter))
	require.True(t, mounted)

	out := callGitChmod(t, handler, map[string]any{"paths": []string{"scripts/run.sh", "scripts/run.sh"}})
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, out.TextResultForLLM, `"mode":"100755"`)

	require.Len(t, setter.calls, 1)
	assert.Equal(t, ws.root, setter.calls[0].workspaceDir)
	assert.Equal(t, []string{"scripts/run.sh"}, setter.calls[0].paths)
	assert.True(t, setter.calls[0].executable)
}

func TestGitChmodHonorsExplicitNonExecutable(t *testing.T) {
	t.Parallel()
	ws := newChmodWorkspace(t)
	setter := &fakeExecutableModeSetter{}
	handler, mounted := mountGitChmod(t, windowsOptions(ws, setter))
	require.True(t, mounted)

	out := callGitChmod(t, handler, map[string]any{"paths": []string{"scripts/run.sh"}, "executable": false})
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	assert.Contains(t, out.TextResultForLLM, `"mode":"100644"`)
	require.Len(t, setter.calls, 1)
	assert.False(t, setter.calls[0].executable)
}

type chmodRejectCase struct {
	args          map[string]any
	writablePaths []string
}

func TestGitChmodRejectsFencedPaths(t *testing.T) {
	t.Parallel()
	ws := newChmodWorkspace(t)
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.sh"), []byte("x"), 0o644))

	if goruntime.GOOS != "windows" {
		require.NoError(t, os.Symlink(filepath.Join(ws.root, "scripts", "run.sh"), filepath.Join(ws.root, "link.sh")))
		require.NoError(t, os.Symlink(filepath.Join(outside, "secret.sh"), filepath.Join(ws.root, "escape.sh")))
	}

	cases := map[string]chmodRejectCase{
		"parent traversal":  {args: map[string]any{"paths": []string{"../secret.sh"}}},
		"absolute":          {args: map[string]any{"paths": []string{"/etc/passwd"}}},
		"drive prefix":      {args: map[string]any{"paths": []string{"C:/Windows/system32/calc.exe"}}},
		"git metadata":      {args: map[string]any{"paths": []string{".git/config"}}},
		"nested git":        {args: map[string]any{"paths": []string{"pkg/.git/config"}}},
		"backslash":         {args: map[string]any{"paths": []string{`scripts\run.sh`}}},
		"dotdot segment":    {args: map[string]any{"paths": []string{"scripts/../run.sh"}}},
		"empty paths":       {args: map[string]any{"paths": []string{}}},
		"missing file":      {args: map[string]any{"paths": []string{"scripts/missing.sh"}}},
		"directory":         {args: map[string]any{"paths": []string{"dir"}}},
		"outside writable":  {args: map[string]any{"paths": []string{"scripts/run.sh"}}, writablePaths: []string{"pkg/**"}},
		"explicit deny all": {args: map[string]any{"paths": []string{"scripts/run.sh"}}, writablePaths: []string{}},
	}
	if goruntime.GOOS != "windows" {
		cases["symlinked file"] = chmodRejectCase{args: map[string]any{"paths": []string{"link.sh"}}}
		cases["symlink escape"] = chmodRejectCase{args: map[string]any{"paths": []string{"escape.sh"}}}
	}

	for name, tc := range cases {
		tc := tc
		t.Run(name, func(t *testing.T) {
			setter := &fakeExecutableModeSetter{}
			opts := windowsOptions(ws, setter)
			opts.WritablePaths = tc.writablePaths
			handler, mounted := mountGitChmod(t, opts)
			require.True(t, mounted)
			out := callGitChmod(t, handler, tc.args)
			assert.Contains(t, out.TextResultForLLM, `"accepted":false`, out.TextResultForLLM)
			assert.Empty(t, setter.calls, "rejected paths must never reach Git")
		})
	}

	t.Run("unknown argument rejected", func(t *testing.T) {
		setter := &fakeExecutableModeSetter{}
		handler, _ := mountGitChmod(t, windowsOptions(ws, setter))
		out := callGitChmod(t, handler, map[string]any{"paths": []string{"scripts/run.sh"}, "mode": "0755"})
		assert.Contains(t, out.TextResultForLLM, `"accepted":false`)
		assert.Empty(t, setter.calls)
	})
}

func TestGitChmodAllowsMatchingWritablePaths(t *testing.T) {
	t.Parallel()
	ws := newChmodWorkspace(t)
	setter := &fakeExecutableModeSetter{}
	opts := windowsOptions(ws, setter)
	opts.WritablePaths = []string{"scripts/**"}
	handler, mounted := mountGitChmod(t, opts)
	require.True(t, mounted)

	out := callGitChmod(t, handler, map[string]any{"paths": []string{"scripts/run.sh"}})
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	require.Len(t, setter.calls, 1)
}

func TestGitChmodSurfacesHostGitFailure(t *testing.T) {
	t.Parallel()
	ws := newChmodWorkspace(t)
	setter := &fakeExecutableModeSetter{err: assert.AnError}
	handler, mounted := mountGitChmod(t, windowsOptions(ws, setter))
	require.True(t, mounted)

	out := callGitChmod(t, handler, map[string]any{"paths": []string{"scripts/run.sh"}})
	assert.Equal(t, runtime.HostToolResultFailure, out.ResultType)
	assert.NotEmpty(t, out.HandlerError)
	assert.Contains(t, out.TextResultForLLM, "failed")
}
