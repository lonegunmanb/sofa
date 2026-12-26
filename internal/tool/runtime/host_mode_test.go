package runtime_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	ctyvalidator "github.com/lonegunmanb/sofa/internal/tool/ctyvalidator"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// fakeWindowsBuild writes the requested output file instead of invoking a real toolchain so that
// TargetOS naming can be asserted on any host.
func fakeWindowsBuild(t *testing.T) toolruntime.BuildFunc {
	t.Helper()
	return func(_ context.Context, _ string, _ []string, args ...string) error {
		for i := 0; i+1 < len(args); i++ {
			if args[i] != "-o" {
				continue
			}
			if err := os.WriteFile(args[i+1], []byte("stub-binary"), 0o755); err != nil {
				return err
			}
		}
		return nil
	}
}

func TestCompilerWindowsSuffixes(t *testing.T) {
	t.Parallel()

	source := `
import "context"

type Input struct {
	Name string ` + "`json:\"name\"`" + `
}

type Output struct {
	Greeting string ` + "`json:\"greeting\"`" + `
}

func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
	out := Output{Greeting: "hi " + in.Name}
	return ToolResponse[Output]{Accepted: true, Output: &out}, nil
}
`
	spec := buildTestGoToolSpec(t, "tool_go_tool_win_12345678-1234-8234-9234-123456789abc", "win", source, nil, nil)

	for _, tc := range []struct {
		targetOS   string
		wantSuffix string
	}{
		{targetOS: "windows", wantSuffix: ".exe"},
		{targetOS: "linux", wantSuffix: ""},
		{targetOS: "darwin", wantSuffix: ""},
	} {
		t.Run(tc.targetOS, func(t *testing.T) {
			t.Parallel()

			compiler := toolruntime.NewCompiler(toolruntime.CompilerOptions{
				CacheDir:   t.TempDir(),
				TargetOS:   tc.targetOS,
				TargetArch: "amd64",
				BuildFunc:  fakeWindowsBuild(t),
			})
			compiled, err := compiler.Compile(t.Context(), spec.RuntimeDTO())
			require.NoError(t, err)

			assert.Equal(t, "/.sofa/ro/tools/"+spec.ID+tc.wantSuffix, compiled.ContainerPath)
			assert.Equal(t, tc.targetOS, compiled.TargetOS)
			assert.Equal(t, "tool"+tc.wantSuffix, filepath.Base(compiled.BinaryPath))

			stageDir := filepath.Join(t.TempDir(), "tools")
			require.NoError(t, toolruntime.StageToolsDir(t.Context(), stageDir, []toolruntime.CompiledTool{compiled}))
			staged := filepath.Join(stageDir, spec.ID+tc.wantSuffix)
			info, statErr := os.Stat(staged)
			require.NoError(t, statErr)
			assert.True(t, info.Mode().IsRegular())
			assert.NoFileExists(t, filepath.Join(stageDir, spec.ID+strings.TrimPrefix(tc.wantSuffix, ".exe")+"_absent"))
		})
	}
}

func TestExecutorHostModeGoTool(t *testing.T) {
	requireHostToolchain(t)

	const secretVal = "host-mode-secret-token-4571"
	t.Setenv("HOST_TOOL_TOKEN", secretVal)
	t.Setenv("APP_API_TOKEN", "must-not-leak")

	ws := t.TempDir()
	stageDir := filepath.Join(t.TempDir(), "tools")

	source := `
import (
	"context"
	"os"
)

type Input struct {
	Name string ` + "`json:\"name\"`" + `
}

type Output struct {
	Token   string ` + "`json:\"token\"`" + `
	HasPath bool   ` + "`json:\"has_path\"`" + `
	Cwd     string ` + "`json:\"cwd\"`" + `
	Leaked  string ` + "`json:\"leaked\"`" + `
}

func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
	cwd, _ := os.Getwd()
	out := Output{
		Token:   os.Getenv("TOOL_TOKEN"),
		HasPath: os.Getenv("PATH") != "",
		Cwd:     cwd,
		Leaked:  os.Getenv("APP_API_TOKEN"),
	}
	return ToolResponse[Output]{Accepted: true, Output: &out}, nil
}
`
	spec := buildTestGoToolSpec(t, "tool_go_tool_host_12345678-1234-8234-9234-123456789abc", "host", source, nil, nil)

	compiler := toolruntime.NewCompiler(toolruntime.CompilerOptions{
		CacheDir:   t.TempDir(),
		TargetOS:   goruntime.GOOS,
		TargetArch: goruntime.GOARCH,
	})
	compiled, err := compiler.Compile(t.Context(), spec.RuntimeDTO())
	require.NoError(t, err)
	require.NoError(t, toolruntime.StageToolsDir(t.Context(), stageDir, []toolruntime.CompiledTool{compiled}))

	hostEngine := sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{})
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: ws,
		HostMode:     true,
		HostToolsDir: stageDir,
		LookupEnv: func(key string) (string, bool) {
			if key == "HOST_TOOL_TOKEN" {
				return secretVal, true
			}
			return "", false
		},
		Exec: toolruntime.NewPodmanContainerExec(hostEngine, ""),
	})

	binding := toolruntime.ToolBinding{
		Spec:      spec.RuntimeDTO(),
		Terminate: true,
		EnvRefs:   map[string]string{"TOOL_TOKEN": "HOST_TOOL_TOKEN"},
	}
	res, err := exec.Invoke(t.Context(), binding, []byte(`{"name":"sofa"}`))
	require.NoError(t, err)
	require.True(t, res.Accepted, "issues: %+v err: %s", res.Issues, res.ToolOutput.TextResultForLLM)

	assert.Equal(t, secretVal, decodeJSONValue(t, res.ValidatedOutput).GetAttr("token").AsString())
	assert.True(t, decodeJSONValue(t, res.ValidatedOutput).GetAttr("has_path").True(), "host base env PATH must reach the tool")
	assert.Equal(t, "", decodeJSONValue(t, res.ValidatedOutput).GetAttr("leaked").AsString(), "APP_API_TOKEN must be stripped")
	gotCwd, cwdErr := filepath.EvalSymlinks(decodeJSONValue(t, res.ValidatedOutput).GetAttr("cwd").AsString())
	require.NoError(t, cwdErr)
	wantCwd, cwdErr := filepath.EvalSymlinks(ws)
	require.NoError(t, cwdErr)
	assert.Equal(t, wantCwd, gotCwd, "host go_tool runs in the host workspace")
}

func TestExecutorHostModeGoToolRedactsSecretOnFailure(t *testing.T) {
	requireHostToolchain(t)

	const secretVal = "host-mode-secret-token-8899"
	t.Setenv("HOST_TOOL_TOKEN", secretVal)

	stageDir := filepath.Join(t.TempDir(), "tools")
	source := `
import (
	"context"
	"errors"
	"os"
)

type Input struct {
	Name string ` + "`json:\"name\"`" + `
}

type Output struct {
	Value string ` + "`json:\"value\"`" + `
}

func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
	return ToolResponse[Output]{}, errors.New("token rejected: " + os.Getenv("TOOL_TOKEN"))
}
`
	spec := buildTestGoToolSpec(t, "tool_go_tool_hostfail_12345678-1234-8234-9234-123456789abc", "hostfail", source, nil, nil)
	compiler := toolruntime.NewCompiler(toolruntime.CompilerOptions{
		CacheDir:   t.TempDir(),
		TargetOS:   goruntime.GOOS,
		TargetArch: goruntime.GOARCH,
	})
	compiled, err := compiler.Compile(t.Context(), spec.RuntimeDTO())
	require.NoError(t, err)
	require.NoError(t, toolruntime.StageToolsDir(t.Context(), stageDir, []toolruntime.CompiledTool{compiled}))

	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: t.TempDir(),
		HostMode:     true,
		HostToolsDir: stageDir,
		LookupEnv: func(key string) (string, bool) {
			if key == "HOST_TOOL_TOKEN" {
				return secretVal, true
			}
			return "", false
		},
		Exec: toolruntime.NewPodmanContainerExec(sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}), ""),
	})

	res, err := exec.Invoke(t.Context(), toolruntime.ToolBinding{
		Spec:    spec.RuntimeDTO(),
		EnvRefs: map[string]string{"TOOL_TOKEN": "HOST_TOOL_TOKEN"},
	}, []byte(`{"name":"sofa"}`))
	require.NoError(t, err)
	assert.False(t, res.Accepted)
	assert.NotContains(t, res.ToolOutput.HandlerError, secretVal)
	assert.Contains(t, res.ToolOutput.HandlerError, "[REDACTED]")
}

func TestExecutorHostModeExternalToolRelocatesBundleAndRedacts(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("host POSIX shell unavailable: /bin/sh not found")
	}
	const secretVal = "host-external-secret-3377"
	t.Setenv("HOST_EXTERNAL_TOKEN", secretVal)

	ws := t.TempDir()
	bundleDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(bundleDir, "config"), 0o755))
	scriptPath := filepath.Join(bundleDir, "config", "host_tool.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\nprintf '{\"token\":\"%s\"}\\n' \"$EXTERNAL_TOKEN\"\n"), 0o755))

	inType := cty.Object(map[string]cty.Type{"q": cty.String})
	outType := cty.Object(map[string]cty.Type{"token": cty.String})
	inTypeBytes, _ := ctyjson.MarshalType(inType)
	outTypeBytes, _ := ctyjson.MarshalType(outType)

	var gotWorkDir string
	var gotCmd []string
	var gotEnv map[string]string
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: ws,
		BundleDir:    bundleDir,
		HostMode:     true,
		LookupEnv: func(key string) (string, bool) {
			if key == "HOST_EXTERNAL_TOKEN" {
				return secretVal, true
			}
			return "", false
		},
		Exec: func(_ context.Context, workDir string, command []string, env map[string]string, stdin []byte) (string, string, int, error) {
			gotWorkDir = workDir
			gotCmd = append([]string(nil), command...)
			gotEnv = env
			var in struct {
				Q string `json:"q"`
			}
			require.NoError(t, json.Unmarshal(stdin, &in))
			if _, statErr := os.Stat(command[1]); statErr != nil {
				return "", "", -1, statErr
			}
			return `{"token":"` + env["EXTERNAL_TOKEN"] + `"}`, "", 0, nil
		},
	})

	spec := planExternalToolSpec(t, "host-reloc", []string{"sh", "config/host_tool.sh"}, "scripts", inTypeBytes, outTypeBytes)

	res, err := exec.Invoke(t.Context(), toolruntime.ToolBinding{
		Spec:    spec.RuntimeDTO(),
		EnvRefs: map[string]string{"EXTERNAL_TOKEN": "HOST_EXTERNAL_TOKEN"},
	}, []byte(`{"q":"hi"}`))
	require.NoError(t, err)
	require.True(t, res.Accepted, "%s", res.ToolOutput.TextResultForLLM)

	assert.Equal(t, filepath.Join(ws, "scripts"), filepath.Clean(gotWorkDir))
	assert.Equal(t, []string{"sh", scriptPath}, gotCmd, "bundle args must relocate to host bundle paths")
	assert.Equal(t, secretVal, gotEnv["EXTERNAL_TOKEN"])
	assert.Equal(t, secretVal, decodeJSONValue(t, res.ValidatedOutput).GetAttr("token").AsString())

	// Container mode keeps the /.sofa/ro/bundle rewrite and must not be affected by host fields.
	var containerCmd []string
	containerExec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: ws,
		BundleDir:    bundleDir,
		HostMode:     false,
		HostToolsDir: "/ignored",
		LookupEnv: func(key string) (string, bool) {
			if key == "HOST_EXTERNAL_TOKEN" {
				return secretVal, true
			}
			return "", false
		},
		Exec: func(_ context.Context, _ string, command []string, _ map[string]string, _ []byte) (string, string, int, error) {
			containerCmd = append([]string(nil), command...)
			return `{"token":"ok"}`, "", 0, nil
		},
	})
	cres, err := containerExec.Invoke(t.Context(), toolruntime.ToolBinding{
		Spec:    spec.RuntimeDTO(),
		EnvRefs: map[string]string{"EXTERNAL_TOKEN": "HOST_EXTERNAL_TOKEN"},
	}, []byte(`{"q":"hi"}`))
	require.NoError(t, err)
	require.True(t, cres.Accepted)
	assert.Equal(t, []string{"sh", "/.sofa/ro/bundle/config/host_tool.sh"}, containerCmd)
}

func TestExecutorHostModeExternalToolRedactsFailure(t *testing.T) {
	const secretVal = "host-external-secret-6612"
	t.Setenv("HOST_EXTERNAL_TOKEN", secretVal)

	inType := cty.Object(map[string]cty.Type{"q": cty.String})
	outType := cty.Object(map[string]cty.Type{"token": cty.String})
	inTypeBytes, _ := ctyjson.MarshalType(inType)
	outTypeBytes, _ := ctyjson.MarshalType(outType)

	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: t.TempDir(),
		HostMode:     true,
		LookupEnv: func(key string) (string, bool) {
			if key == "HOST_EXTERNAL_TOKEN" {
				return secretVal, true
			}
			return "", false
		},
		Exec: func(_ context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
			return "", "auth failed with " + env["EXTERNAL_TOKEN"], 3, nil
		},
	})
	spec := planExternalToolSpec(t, "host-redact", []string{"/usr/local/bin/host-db"}, "", inTypeBytes, outTypeBytes)
	res, err := exec.Invoke(t.Context(), toolruntime.ToolBinding{
		Spec:    spec.RuntimeDTO(),
		EnvRefs: map[string]string{"EXTERNAL_TOKEN": "HOST_EXTERNAL_TOKEN"},
	}, []byte(`{"q":"hi"}`))
	require.NoError(t, err)
	assert.False(t, res.Accepted)
	assert.NotContains(t, res.ToolOutput.HandlerError, secretVal)
	assert.Contains(t, res.ToolOutput.HandlerError, "[REDACTED]")
}

func TestExecutorHostModeUsesSanitizedBaseEnvironment(t *testing.T) {
	t.Setenv("APP_API_TOKEN", "leaked-app-token")
	var gotEnv map[string]string
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: t.TempDir(),
		HostMode:     true,
		Exec: func(_ context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
			gotEnv = env
			return `{"token":"ok"}`, "", 0, nil
		},
	})
	inType := cty.Object(map[string]cty.Type{"q": cty.String})
	outType := cty.Object(map[string]cty.Type{"token": cty.String})
	inTypeBytes, _ := ctyjson.MarshalType(inType)
	outTypeBytes, _ := ctyjson.MarshalType(outType)
	spec := planExternalToolSpec(t, "host-base-env", []string{"/usr/local/bin/host-db"}, "", inTypeBytes, outTypeBytes)

	res, err := exec.Invoke(t.Context(), toolruntime.ToolBinding{
		Spec: spec.RuntimeDTO(),
		Env:  map[string]string{"STATIC_MODE": "readonly"},
	}, []byte(`{"q":"hi"}`))
	require.NoError(t, err)
	require.True(t, res.Accepted)
	require.NotNil(t, gotEnv)
	assert.NotContains(t, gotEnv, "APP_API_TOKEN", "host base env must be sanitized")
	assert.Equal(t, "readonly", gotEnv["STATIC_MODE"])
	if goruntime.GOOS != "windows" {
		assert.Equal(t, os.Getenv("PATH"), gotEnv["PATH"])
	}
}

func requireHostToolchain(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("host Go toolchain unavailable (%v): cannot compile go_tool for host mode", err)
	}
}

func planExternalToolSpec(t *testing.T, name string, program []string, workingDir string, inTypeBytes, outTypeBytes []byte) plan.ToolSpec {
	t.Helper()
	return plan.ToolSpec{
		ID:          "tool_external_tool_" + name + "_12345678-1234-8234-9234-123456789abc",
		Name:        name,
		Address:     "external_tool." + name,
		Kind:        "external",
		Description: "host mode external tool",
		Program:     program,
		WorkingDir:  workingDir,
		InputType:   inTypeBytes,
		OutputType:  outTypeBytes,
	}
}
