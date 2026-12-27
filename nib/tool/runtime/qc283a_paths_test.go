package runtime

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qc283aToolMount struct {
	source   string
	target   string
	readOnly bool
}

func qc283aParseToolMounts(t *testing.T, args []string) []qc283aToolMount {
	t.Helper()
	var mounts []qc283aToolMount
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-v" || args[i] == "--volume" {
			parts := strings.Split(args[i+1], ":")
			require.Len(t, parts, 3, "unexpected volume flag %q", args[i+1])
			mounts = append(mounts, qc283aToolMount{source: parts[0], target: parts[1], readOnly: parts[2] == "ro"})
			i++
		}
	}
	return mounts
}

func qc283aToolHostPath(t *testing.T, mounts []qc283aToolMount, containerPath string) string {
	t.Helper()
	for _, mount := range mounts {
		if containerPath == mount.target {
			return mount.source
		}
		if suffix, ok := strings.CutPrefix(containerPath, mount.target+"/"); ok {
			return filepath.Join(mount.source, filepath.FromSlash(suffix))
		}
	}
	t.Fatalf("container path %q has no matching bind in %+v", containerPath, mounts)
	return ""
}

func qc283aStageTool(t *testing.T, toolsDir string) {
	t.Helper()
	source := `
import (
	"context"
)

type Input struct {
	Pattern string ` + "`json:\"pattern\"`" + `
}

type Output struct {
	Count int ` + "`json:\"count\"`" + `
}

func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
	out := Output{Count: 1}
	return ToolResponse[Output]{Accepted: true, Output: &out}, nil
}
`
	compiler := NewCompiler(CompilerOptions{
		CacheDir:   t.TempDir(),
		TargetOS:   "linux",
		TargetArch: "amd64",
		BuildFunc: func(ctx context.Context, dir string, env []string, args ...string) error {
			cmd := exec.CommandContext(ctx, "go", args...)
			cmd.Dir = dir
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				return errors.New(string(out))
			}
			return nil
		},
	})
	compiled, err := compiler.Compile(context.Background(), ToolSpecDTO{
		ID:     "list_files",
		Kind:   "go",
		Source: source,
	})
	require.NoError(t, err)
	require.Equal(t, "/.nib/tools/list_files", compiled.ContainerPath)
	require.NoError(t, StageToolsDir(context.Background(), toolsDir, []CompiledTool{compiled}))
}

func TestQC283AOneShotToolPathsMatchRunBinds(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, toolsDir, ipcRoot := filepath.Join(root, "ws"), filepath.Join(root, "tools"), filepath.Join(root, "ipc")
	for _, dir := range []string{ws, toolsDir, ipcRoot} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	qc283aStageTool(t, toolsDir)
	args, err := sandboxruntime.BuildRunArgs(sandboxruntime.SessionMountLayout{
		Sandbox:          sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3.20", Network: "bridge"},
		HostOS:           "linux",
		HostWorkspaceDir: ws,
		ToolsDir:         toolsDir,
		ToolIPCDir:       ipcRoot,
		Entrypoint:       "true",
	})
	require.NoError(t, err)
	mounts := qc283aParseToolMounts(t, args)

	var gotCommand []string
	var gotResultPath string
	exec := NewExecutor(ExecutorOptions{
		WorkspaceDir:        ws,
		HostToolIPCDir:      ipcRoot,
		ContainerToolIPCDir: ContainerToolIPCDir,
		Exec: func(_ context.Context, _ string, command []string, env map[string]string, _ []byte) (string, string, int, error) {
			gotCommand = slices.Clone(command)
			gotResultPath = env[ToolResultPathEnv]
			hostResult := qc283aToolHostPath(t, mounts, gotResultPath)
			require.NoError(t, os.WriteFile(hostResult, []byte(`{"accepted":true,"output":{"count":1}}`), 0o644))
			return "", "", 0, nil
		},
	})
	res, err := exec.Invoke(context.Background(), ToolBinding{Spec: ToolSpecDTO{ID: "list_files", Kind: "go"}}, []byte(`{}`))
	require.NoError(t, err)
	assert.True(t, res.Accepted, res.ToolOutput.HandlerError)
	require.Equal(t, []string{"/.nib/tools/list_files"}, gotCommand)
	assert.True(t, strings.HasPrefix(gotResultPath, ContainerToolIPCDir+"/"), gotResultPath)
	hostCommand := qc283aToolHostPath(t, mounts, gotCommand[0])
	assert.FileExists(t, hostCommand, "compiled executable must be inside the recorded tools bind")
}

func TestQC283AExplicitSharedToolPathsWin(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, ipcRoot := filepath.Join(root, "ws"), filepath.Join(root, "ipc")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	require.NoError(t, os.MkdirAll(ipcRoot, 0o755))
	var gotCommand []string
	var gotResultPath string
	exec := NewExecutor(ExecutorOptions{
		WorkspaceDir:         ws,
		HostToolIPCDir:       ipcRoot,
		ContainerToolIPCDir:  sandboxruntime.ContainerToolIPCDir + "/work",
		ContainerToolsDir:    sandboxruntime.ContainerROToolsDir + "/work",
		ContainerBundleRoot:  sandboxruntime.ContainerROBundleDir,
		ContainerImportsRoot: sandboxruntime.ContainerROImportsDir,
		Exec: func(_ context.Context, _ string, command []string, env map[string]string, _ []byte) (string, string, int, error) {
			gotCommand = slices.Clone(command)
			gotResultPath = env[ToolResultPathEnv]
			return `{"accepted":true,"output":{"ok":true}}`, "", 0, nil
		},
	})
	res, err := exec.Invoke(context.Background(), ToolBinding{Spec: ToolSpecDTO{ID: "list_files", Kind: "go"}}, []byte(`{}`))
	require.NoError(t, err)
	assert.True(t, res.Accepted, res.ToolOutput.HandlerError)
	require.Equal(t, []string{sandboxruntime.ContainerROToolsDir + "/work/list_files"}, gotCommand)
	assert.True(t, strings.HasPrefix(gotResultPath, sandboxruntime.ContainerToolIPCDir+"/work/"), gotResultPath)
}

func TestQC283AHostModeToolPathsRemainHostAbsolute(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, toolsDir, ipcRoot := filepath.Join(root, "ws"), filepath.Join(root, "tools"), filepath.Join(root, "ipc")
	for _, dir := range []string{ws, toolsDir, ipcRoot} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	qc283aStageTool(t, toolsDir)
	var gotCommand []string
	var gotResultPath string
	exec := NewExecutor(ExecutorOptions{
		WorkspaceDir:   ws,
		HostMode:       true,
		HostToolsDir:   toolsDir,
		HostToolIPCDir: ipcRoot,
		Exec: func(_ context.Context, _ string, command []string, env map[string]string, _ []byte) (string, string, int, error) {
			gotCommand = slices.Clone(command)
			gotResultPath = env[ToolResultPathEnv]
			return `{"accepted":true,"output":{"ok":true}}`, "", 0, nil
		},
	})
	res, err := exec.Invoke(context.Background(), ToolBinding{Spec: ToolSpecDTO{ID: "list_files", Kind: "go"}}, []byte(`{}`))
	require.NoError(t, err)
	assert.True(t, res.Accepted, res.ToolOutput.HandlerError)
	assert.Equal(t, []string{filepath.Join(toolsDir, "list_files")}, gotCommand)
	assert.True(t, filepath.IsAbs(gotResultPath))
	assert.True(t, strings.HasPrefix(gotResultPath, ipcRoot+string(filepath.Separator)), gotResultPath)
}

func qc283aRunExternal(t *testing.T, opts ExecutorOptions, program []string) []string {
	t.Helper()
	var gotCommand []string
	opts.Exec = func(_ context.Context, _ string, command []string, _ map[string]string, _ []byte) (string, string, int, error) {
		gotCommand = slices.Clone(command)
		return `{"ok":true}`, "", 0, nil
	}
	exec := NewExecutor(opts)
	res, err := exec.Invoke(context.Background(), ToolBinding{Spec: ToolSpecDTO{ID: "read", Kind: "external", Program: program}}, []byte(`{}`))
	require.NoError(t, err)
	require.True(t, res.Accepted, res.ToolOutput.HandlerError)
	return gotCommand
}

func TestQC283AExternalToolImportRelocation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, imports, ipc := filepath.Join(root, "ws"), filepath.Join(root, "imports"), filepath.Join(root, "ipc")
	for _, dir := range []string{ws, imports, filepath.Join(imports, "sub"), ipc} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	for _, file := range []string{"read.sh", "sub/read.sh"} {
		require.NoError(t, os.WriteFile(filepath.Join(imports, file), []byte("exit 0\n"), 0o644))
	}
	program := []string{"sh", "/.sofa/imports/read.sh", "/.sofa/imports/sub/read.sh", "/.sofa/ro/imports/sub/read.sh", "/.sofa/imports/missing.sh"}

	oneShot := qc283aRunExternal(t, ExecutorOptions{
		WorkspaceDir:   ws,
		ImportsDir:     imports,
		HostToolIPCDir: ipc,
	}, program)
	assert.Equal(t, []string{"sh", "/.nib/imports/read.sh", "/.nib/imports/sub/read.sh", "/.nib/imports/sub/read.sh", "/.sofa/imports/missing.sh"}, oneShot)

	shared := qc283aRunExternal(t, ExecutorOptions{
		WorkspaceDir:         ws,
		ImportsDir:           imports,
		HostToolIPCDir:       ipc,
		ContainerBundleRoot:  sandboxruntime.ContainerROBundleDir,
		ContainerImportsRoot: sandboxruntime.ContainerROImportsDir,
	}, program)
	assert.Equal(t, []string{"sh", "/.sofa/ro/imports/read.sh", "/.sofa/ro/imports/sub/read.sh", "/.sofa/ro/imports/sub/read.sh", "/.sofa/imports/missing.sh"}, shared)

	host := qc283aRunExternal(t, ExecutorOptions{
		WorkspaceDir:   ws,
		ImportsDir:     imports,
		HostMode:       true,
		HostToolIPCDir: ipc,
	}, program)
	assert.Equal(t, []string{
		"sh",
		filepath.Join(imports, "read.sh"),
		filepath.Join(imports, "sub", "read.sh"),
		filepath.Join(imports, "sub", "read.sh"),
		"/.sofa/imports/missing.sh",
	}, host)
}

var _ io.Reader
