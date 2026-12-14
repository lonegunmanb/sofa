package runtime_test

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	ctyvalidator "github.com/lonegunmanb/sofa/internal/tool/ctyvalidator"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

type hostQuoteFixture struct {
	exec       *toolruntime.Executor
	binding    toolruntime.ToolBinding
	canned     *string
	workspace  string
	bundleDir  string
	importsDir string
	skillDir   string
}

// newHostQuoteFixture builds an Executor in HostMode with a workspace, imports dir, bundle dir, and
// one staged skill dir, plus a quote-capable tool spec whose single output field is a quote object.
func newHostQuoteFixture(t *testing.T) *hostQuoteFixture {
	t.Helper()

	ws := t.TempDir()
	bundleDir := t.TempDir()
	importsDir := filepath.Join(ws, ".sofa", "imports")
	skillDir := t.TempDir()

	require.NoError(t, os.MkdirAll(filepath.Join(ws, "src"), 0o755))
	require.NoError(t, os.MkdirAll(importsDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".sofa", "artifacts"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git"), 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(ws, "src", "main.go"), []byte("package app\n// text\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".sofa", "artifacts", "report.md"), []byte("artifact text\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(importsDir, "spec.md"), []byte("import text\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, "policy.txt"), []byte("bundle text\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("skill text\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))

	inType := cty.Object(map[string]cty.Type{"mode": cty.String})
	quoteObjType := cty.Object(map[string]cty.Type{"path": cty.String, "exact_quote": cty.String})
	outType := cty.Object(map[string]cty.Type{"primary": quoteObjType})
	inTypeBytes, _ := ctyjson.MarshalType(inType)
	outTypeBytes, _ := ctyjson.MarshalType(outType)

	spec := plan.ToolSpec{
		ID:          "tool_go_tool_hostq_12345678-1234-8234-9234-123456789abc",
		Name:        "hostq",
		Address:     "go_tool.hostq",
		Kind:        "go",
		Description: "host quote tool",
		InputType:   inTypeBytes,
		OutputType:  outTypeBytes,
		QuotePaths:  [][]string{{"primary"}},
	}

	canned := new(string)
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: ws,
		ImportsDir:   importsDir,
		BundleDir:    bundleDir,
		HostMode:     true,
		SkillDirs:    []string{skillDir},
		Exec: func(context.Context, string, []string, map[string]string, []byte) (string, string, int, error) {
			return *canned, "", 0, nil
		},
	})
	return &hostQuoteFixture{
		exec:       exec,
		binding:    toolruntime.ToolBinding{Spec: spec.RuntimeDTO()},
		canned:     canned,
		workspace:  ws,
		bundleDir:  bundleDir,
		importsDir: importsDir,
		skillDir:   skillDir,
	}
}

func (f *hostQuoteFixture) invoke(t *testing.T, quotePath string) toolruntime.InvocationResult {
	t.Helper()
	*f.canned = `{"accepted":true,"output":{"primary":{"path":` + strconv.Quote(quotePath) + `,"exact_quote":"text"}}}`
	res, err := f.exec.Invoke(t.Context(), f.binding, []byte(`{"mode":"ok"}`))
	require.NoError(t, err)
	return res
}

func TestExecutorHostModeQuotePathsAcceptsHostRoots(t *testing.T) {
	f := newHostQuoteFixture(t)

	for _, tc := range []struct{ name, path string }{
		{name: "workspace relative", path: "src/main.go"},
		{name: "dot sofa imports", path: ".sofa/imports/spec.md"},
		{name: "dot sofa artifacts", path: ".sofa/artifacts/report.md"},
		{name: "absolute bundle path", path: filepath.ToSlash(filepath.Join(f.bundleDir, "policy.txt"))},
		{name: "absolute skill dir path", path: filepath.ToSlash(filepath.Join(f.skillDir, "SKILL.md"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := f.invoke(t, tc.path)
			assert.True(t, res.Accepted, "expected %q to be accepted; issues=%v", tc.path, res.Issues)
		})
	}
}

func TestExecutorHostModeQuotePathsRejectsOutsideAndContainerPaths(t *testing.T) {
	f := newHostQuoteFixture(t)

	for _, tc := range []struct{ name, path, wantMessage string }{
		{
			name:        "absolute outside roots",
			path:        "/etc/passwd",
			wantMessage: "not inside the host bundle or a host skill directory",
		},
		{
			name:        "container workspace prefix",
			path:        "/workspace/src/main.go",
			wantMessage: "uses a container path, which is invalid in host mode",
		},
		{
			name:        "container imports prefix",
			path:        "/.sofa/imports/spec.md",
			wantMessage: "uses a container path, which is invalid in host mode",
		},
		{
			name:        "container bundle prefix",
			path:        "/.sofa/bundle/policy.txt",
			wantMessage: "uses a container path, which is invalid in host mode",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := f.invoke(t, tc.path)
			assert.False(t, res.Accepted, "expected %q to be rejected", tc.path)
			require.NotEmpty(t, res.Issues)
			assert.Equal(t, "quote_verification_failed", res.Issues[0].Code)
			assert.Contains(t, res.Issues[0].Message, tc.wantMessage)
		})
	}
}

func TestExecutorHostModeQuotePathsRejectsTraversalGitSymlinkAndDirectory(t *testing.T) {
	f := newHostQuoteFixture(t)

	if goruntime.GOOS != "windows" {
		require.NoError(t, os.Symlink(filepath.Join(f.workspace, "src", "main.go"), filepath.Join(f.workspace, "link.md")))
	}

	cases := []struct{ name, path string }{
		{name: "path traversal", path: "../outside.txt"},
		{name: "dot git", path: ".git/HEAD"},
		{name: "directory", path: "src"},
	}
	if goruntime.GOOS != "windows" {
		cases = append(cases, struct{ name, path string }{name: "symlink", path: "link.md"})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.invoke(t, tc.path)
			assert.False(t, res.Accepted, "expected %q to be rejected", tc.path)
			require.NotEmpty(t, res.Issues)
		})
	}
}

// TestExecutorContainerModeQuotePathsUnchanged is the container-mode regression companion: the
// host-only acceptance of absolute non-container paths must not leak into container mode.
func TestExecutorContainerModeQuotePathsUnchanged(t *testing.T) {
	ws := t.TempDir()
	bundleDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "src", "main.go"), []byte("package app\n"), 0o644))

	inType := cty.Object(map[string]cty.Type{"mode": cty.String})
	quoteObjType := cty.Object(map[string]cty.Type{"path": cty.String, "exact_quote": cty.String})
	outType := cty.Object(map[string]cty.Type{"primary": quoteObjType})
	inTypeBytes, _ := ctyjson.MarshalType(inType)
	outTypeBytes, _ := ctyjson.MarshalType(outType)

	spec := plan.ToolSpec{
		ID: "tool_go_tool_ctrq_12345678-1234-8234-9234-123456789abc", Name: "ctrq",
		Address: "go_tool.ctrq", Kind: "go", Description: "container quote tool",
		InputType: inTypeBytes, OutputType: outTypeBytes, QuotePaths: [][]string{{"primary"}},
	}

	var canned string
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: ws,
		BundleDir:    bundleDir,
		SkillDirs:    []string{bundleDir},
		Exec: func(context.Context, string, []string, map[string]string, []byte) (string, string, int, error) {
			return canned, "", 0, nil
		},
	})
	binding := toolruntime.ToolBinding{Spec: spec.RuntimeDTO()}

	// /workspace/ still resolves in container mode.
	canned = `{"accepted":true,"output":{"primary":{"path":"/workspace/src/main.go","exact_quote":"package app"}}}`
	res, err := exec.Invoke(t.Context(), binding, []byte(`{"mode":"ok"}`))
	require.NoError(t, err)
	assert.True(t, res.Accepted, "issues=%v", res.Issues)

	// An absolute container path outside /workspace, /.sofa/imports, and /.sofa/bundle is still rejected in container mode.
	canned = `{"accepted":true,"output":{"primary":{"path":"/tmp/outside/x.txt","exact_quote":"x"}}}`
	res, err = exec.Invoke(t.Context(), binding, []byte(`{"mode":"ok"}`))
	require.NoError(t, err)
	assert.False(t, res.Accepted)
	require.NotEmpty(t, res.Issues)
	assert.Contains(t, res.Issues[0].Message, "is outside /workspace, /.sofa/imports, and /.sofa/bundle")
}
