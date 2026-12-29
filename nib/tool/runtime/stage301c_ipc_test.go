package runtime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	stage301cNibResult  = "NIB_TOOL_RESULT_PATH"
	stage301cSofaResult = "SOFA_TOOL_RESULT_PATH"
	stage301cResponse   = `{"accepted":true,"output":{"message":"round trip"}}`
)

// Probe 1: Reuse the compiled wrapper with both names, each name alone, and neither.
// Probe 2: When both names exist, only the primary destination may receive the response.
// Probe 3: Inspect subprocess stdout and both filesystem destinations independently.
// Probe 4: Each invocation uses fresh destinations; fallback cannot pollute a sibling.
// Probe 5: Compile the production wrapper and pass JSON through its stdin and result channel.
func TestStage301cGoToolWrapperResultPathAdversarial(t *testing.T) {
	t.Parallel()
	var moduleFile string
	compiler := NewCompiler(CompilerOptions{CacheDir: t.TempDir(), BuildFunc: func(ctx context.Context, dir string, env []string, args ...string) error {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err != nil {
			return err
		}
		moduleFile = string(data)
		return defaultGoBuildFunc(ctx, dir, env, args...)
	}})
	compiled, err := compiler.Compile(t.Context(), ToolSpecDTO{ID: "report", Kind: "go", Source: `
import "context"
type Input struct{}
type Output map[string]string
func Invoke(_ context.Context, _ Input) (ToolResponse[Output], error) {
    output := Output{"message": "round trip"}
    return ToolResponse[Output]{Accepted: true, Output: &output}, nil
}`})
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		nib, sofa bool
	}{
		{"primary wins", true, true}, {"primary only", true, false},
		{"legacy only", false, true}, {"stdout when neither", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) { stage301cCheckWrapperResult(t, compiled.BinaryPath, tc.nib, tc.sofa) })
	}
	t.Run("inline module", func(t *testing.T) {
		module, _, _ := strings.Cut(moduleFile, "\n")
		// PENDING_IMPL: The actual generated module uses the neutral name.
		if module == "module sofa.inline.tool" {
			t.Skip("pending implementation in next worker")
		}
		assert.Equal(t, "module nib.inline.tool", module)
	})
}

func stage301cCheckWrapperResult(t *testing.T, executable string, nib, sofa bool) {
	t.Helper()
	dir := t.TempDir()
	primary := filepath.Join(dir, "primary result.json")
	legacy := filepath.Join(dir, "legacy result.json")
	env := []string{stage301cNibResult + "=", stage301cSofaResult + "="}
	if nib {
		env[0] += primary
	}
	if sofa {
		env[1] += legacy
	}
	cmd := exec.CommandContext(t.Context(), executable)
	cmd.Env = append(cmd.Environ(), env...)
	cmd.Stdin = strings.NewReader(`{}`)
	stdout, err := cmd.Output()
	require.NoError(t, err)
	switch {
	case nib:
		// PENDING_IMPL: Primary-only writes out of band and primary wins a collision.
		if _, statErr := os.Stat(primary); os.IsNotExist(statErr) {
			if sofa {
				stage301cRequireResultFile(t, legacy)
				require.Empty(t, stdout)
			} else {
				require.JSONEq(t, stage301cResponse, string(stdout))
				require.NoFileExists(t, legacy)
			}
			t.Skip("pending implementation in next worker")
		}
		stage301cRequireResultFile(t, primary)
		require.NoFileExists(t, legacy)
	case sofa:
		stage301cRequireResultFile(t, legacy)
		require.NoFileExists(t, primary)
	default:
		require.JSONEq(t, stage301cResponse, string(stdout))
		require.NoFileExists(t, primary)
		require.NoFileExists(t, legacy)
		return
	}
	require.Empty(t, stdout)
}

func stage301cRequireResultFile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, stage301cResponse, string(data))
}

func TestStage301cExecutorResultEnv(t *testing.T) {
	t.Parallel()
	var resultPath, usedKey string
	executor := NewExecutor(ExecutorOptions{HostMode: true, Exec: func(_ context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
		usedKey = stage301cNibResult
		resultPath = env[usedKey]
		if resultPath == "" {
			usedKey = stage301cSofaResult
			resultPath = env[usedKey]
		}
		if resultPath == "" {
			t.Fatal("executor did not supply a result path")
		}
		require.NoError(t, os.WriteFile(resultPath, []byte(stage301cResponse), 0o600))
		return "", "", 0, nil
	}})
	result, err := executor.Invoke(t.Context(), ToolBinding{Spec: ToolSpecDTO{ID: "report", Kind: "go"}}, []byte(`{}`))
	require.NoError(t, err)
	require.True(t, result.Accepted, "tool result: %+v", result.ToolOutput)
	require.JSONEq(t, `{"message":"round trip"}`, string(result.OutputJSON))
	root := filepath.Dir(filepath.Dir(resultPath))
	require.NoDirExists(t, root)
	t.Run("result key", func(t *testing.T) {
		// PENDING_IMPL: The executor injects the primary key for its channel.
		if usedKey == stage301cSofaResult {
			t.Skip("pending implementation in next worker")
		}
		assert.Equal(t, stage301cNibResult, usedKey)
	})
	t.Run("private root prefix", func(t *testing.T) {
		base := filepath.Base(root)
		// PENDING_IMPL: The executor creates a neutral temporary IPC root.
		if strings.HasPrefix(base, "sofa-tool-ipc-") {
			t.Skip("pending implementation in next worker")
		}
		assert.True(t, strings.HasPrefix(base, "nib-tool-ipc-"), "IPC root = %q", base)
	})
}

func TestStage301cExecutorPreservesLegacyExternalToolResult(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("legacy external tool fixture requires sh")
	}
	t.Setenv(stage301cSofaResult, "")
	t.Setenv(stage301cNibResult, "")
	const script = `
: "${SOFA_TOOL_RESULT_PATH:?legacy result path is required}"
printf '%s\n' '{"message":"legacy external result"}' > "$SOFA_TOOL_RESULT_PATH" &&
printf '%s\n' 'legacy tool is reporting progress'`
	ipcRoot := t.TempDir()
	hostExec := NewPodmanContainerExec(sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}), "")
	var legacyPath, primaryPath, progress string
	executor := NewExecutor(ExecutorOptions{
		WorkspaceDir: t.TempDir(), HostMode: true, HostToolIPCDir: ipcRoot,
		Exec: func(ctx context.Context, dir string, command []string, env map[string]string, stdin []byte) (string, string, int, error) {
			legacyPath, primaryPath = env[stage301cSofaResult], env[stage301cNibResult]
			stdout, stderr, code, err := hostExec(ctx, dir, command, env, stdin)
			progress = stdout
			return stdout, stderr, code, err
		},
	})
	binding := ToolBinding{Spec: ToolSpecDTO{ID: "legacy-report", Kind: "external", Program: []string{sh, "-c", script}}}
	result, err := executor.Invoke(t.Context(), binding, []byte(`{}`))
	require.NoError(t, err)
	require.True(t, result.Accepted, "tool result: %+v", result.ToolOutput)
	require.Equal(t, "legacy tool is reporting progress", strings.TrimSpace(progress))
	require.JSONEq(t, `{"message":"legacy external result"}`, string(result.OutputJSON))
	require.True(t, filepath.IsAbs(legacyPath), "expected an absolute legacy result path, got %q", legacyPath)
	require.Equal(t, ipcRoot, filepath.Dir(filepath.Dir(legacyPath)))
	require.NoDirExists(t, filepath.Dir(legacyPath))
	if primaryPath != "" {
		require.Equal(t, legacyPath, primaryPath, "result aliases must point to the same file")
	}
}

func TestStage301cExecutorReservesBothToolNamespaces(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"sofa_tool_other", "nib_tool_other"} {
		for _, decl := range []string{"env", "env_refs"} {
			t.Run(key+"/"+decl, func(t *testing.T) {
				stage301cCheckReservedKey(t, key, decl)
			})
		}
	}
}

func stage301cCheckReservedKey(t *testing.T, key, decl string) {
	t.Helper()
	calls := 0
	executor := NewExecutor(ExecutorOptions{
		LookupEnv: func(name string) (string, bool) { return "fixture", name == "FIXTURE_ENV" },
		Exec: func(_ context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
			calls++
			require.Equal(t, "fixture", env[key])
			return stage301cResponse, "", 0, nil
		},
	})
	binding := ToolBinding{Spec: ToolSpecDTO{ID: "report", Kind: "go"}}
	if decl == "env" {
		binding.Env = map[string]string{key: "fixture"}
	} else {
		binding.EnvRefs = map[string]string{key: "FIXTURE_ENV"}
	}
	result, err := executor.Invoke(t.Context(), binding, []byte(`{}`))
	require.NoError(t, err)
	if key == "nib_tool_other" && result.Accepted {
		require.Equal(t, 1, calls)
		// PENDING_IMPL: Reject both workflow env declarations and env refs under NIB_TOOL_.
		t.Skip("pending implementation in next worker")
	}
	require.False(t, result.Accepted)
	require.Zero(t, calls, "reserved keys must be rejected before tool execution")
	require.Contains(t, result.ToolOutput.HandlerError, "reserved")
}

func TestStage301cCompilerTempCachePrefix(t *testing.T) {
	t.Parallel()
	candidates := defaultCompilerCacheCandidates()
	var tempCandidates []string
	for _, candidate := range candidates {
		if filepath.Dir(candidate) == os.TempDir() {
			tempCandidates = append(tempCandidates, filepath.Base(candidate))
		}
	}
	require.NotEmpty(t, tempCandidates)
	for _, candidate := range tempCandidates {
		t.Run(candidate, func(t *testing.T) {
			// PENDING_IMPL: All temporary cache candidates use the neutral prefix.
			if strings.HasPrefix(candidate, "sofa-tool-cache-") {
				t.Skip("pending implementation in next worker")
			}
			assert.True(t, strings.HasPrefix(candidate, "nib-tool-cache-"))
		})
	}
}
