package planner_test

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"github.com/lonegunmanb/sofa/internal/plan"
	ctyvalidator "github.com/lonegunmanb/sofa/internal/tool/ctyvalidator"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// selfHostSlicePlan is the decoded shape the serialized_worker consumes from the tool.
type selfHostSlicePlan struct {
	Slices []struct {
		Name   string `json:"name"`
		Prompt string `json:"prompt"`
	} `json:"slices"`
}

// requireSelfHostHostToolchain skips when the host cannot compile the shipped go_tool, matching
// the guard used by internal/tool/runtime host-mode tests.
func requireSelfHostHostToolchain(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("host Go toolchain unavailable (%v): cannot compile the shipped go_tool", err)
	}
}

// selfHostSliceToolSpec returns the *planned* spec of the `go_tool "submit_slice_plan"` block the
// example ships, so this test can never drift from a hand-maintained copy of the program.
func selfHostSliceToolSpec(t *testing.T) plan.ToolSpec {
	t.Helper()

	planned := planSelfHostExample(t, nil)
	for _, spec := range planned.Tools() {
		if spec.Address == "go_tool.submit_slice_plan" {
			require.NotEmpty(t, spec.Source, "the planned submit_slice_plan tool must carry its Go source")
			return spec
		}
	}
	t.Fatalf("the self-host example must plan go_tool.submit_slice_plan")
	return plan.ToolSpec{}
}

// TestSelfHostExampleSliceToolBehavior drives the real shipped `submit_slice_plan` program on the
// host toolchain and pins its trimming, order-preservation and rejection behavior. The example's
// own tests only inject a pre-formed plan, so without this the first thing to execute the real
// program would be a live run.
func TestSelfHostExampleSliceToolBehavior(t *testing.T) {
	requireSelfHostHostToolchain(t)

	spec := selfHostSliceToolSpec(t)

	compiler := toolruntime.NewCompiler(toolruntime.CompilerOptions{
		CacheDir:   t.TempDir(),
		TargetOS:   goruntime.GOOS,
		TargetArch: goruntime.GOARCH,
	})
	compiled, err := compiler.Compile(context.Background(), spec.RuntimeDTO())
	require.NoError(t, err)

	stageDir := filepath.Join(t.TempDir(), "tools")
	require.NoError(t, toolruntime.StageToolsDir(context.Background(), stageDir, []toolruntime.CompiledTool{compiled}))

	executor := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: t.TempDir(),
		HostMode:     true,
		HostToolsDir: stageDir,
		Exec:         toolruntime.NewPodmanContainerExec(sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}), ""),
	})
	binding := toolruntime.ToolBinding{Spec: spec.RuntimeDTO(), Terminate: true}

	invoke := func(t *testing.T, args string) toolruntime.InvocationResult {
		t.Helper()
		result, err := executor.Invoke(context.Background(), binding, []byte(args))
		require.NoError(t, err)
		require.True(t, result.Terminate, "submit_slice_plan is a terminate tool")
		return result
	}

	requireAccepted := func(t *testing.T, args string, want []string) {
		t.Helper()
		result := invoke(t, args)
		require.True(t, result.Accepted, "expected acceptance, issues: %+v", result.Issues)
		require.Empty(t, result.Issues)

		var decoded selfHostSlicePlan
		require.NoError(t, json.Unmarshal(result.OutputJSON, &decoded))
		got := make([]string, 0, len(decoded.Slices))
		for _, slice := range decoded.Slices {
			got = append(got, slice.Name+"|"+slice.Prompt)
		}
		assert.Equal(t, want, got, "accepted slices must be emitted verbatim as name|prompt in order")
	}

	requireRejected := func(t *testing.T, args, wantCode string) {
		t.Helper()
		result := invoke(t, args)
		require.False(t, result.Accepted, "expected rejection with %s, got %+v", wantCode, string(result.ValidatedOutput))
		require.Len(t, result.Issues, 1)
		assert.Equal(t, wantCode, result.Issues[0].Code)
		assert.Empty(t, result.OutputJSON, "a rejected plan must not publish output")
	}

	t.Run("preserves submission order instead of sorting", func(t *testing.T) {
		requireAccepted(
			t,
			`{"slices":[{"name":"zeta","prompt":"p-zeta"},{"name":"mike","prompt":"p-mike"},{"name":"alpha","prompt":"p-alpha"}]}`,
			[]string{"zeta|p-zeta", "mike|p-mike", "alpha|p-alpha"},
		)
	})

	t.Run("trims names and prompts", func(t *testing.T) {
		requireAccepted(
			t,
			"{\"slices\":[{\"name\":\"  alpha  \",\"prompt\":\"\\n\\t do alpha \\t\\n\"}]}",
			[]string{"alpha|do alpha"},
		)
	})

	t.Run("rejects an empty slice list", func(t *testing.T) {
		requireRejected(t, `{"slices":[]}`, "EMPTY_SLICES")
	})

	t.Run("rejects a blank name", func(t *testing.T) {
		requireRejected(t, `{"slices":[{"name":"   ","prompt":"p"}]}`, "EMPTY_SLICE_ENTRY")
	})

	t.Run("rejects a blank prompt", func(t *testing.T) {
		requireRejected(t, `{"slices":[{"name":"alpha","prompt":" \t "}]}`, "EMPTY_SLICE_ENTRY")
	})

	t.Run("rejects duplicate names", func(t *testing.T) {
		requireRejected(t, `{"slices":[{"name":"alpha","prompt":"p"},{"name":"alpha","prompt":"q"}]}`, "DUPLICATE_SLICE_NAME")
	})

	t.Run("rejects duplicates created only by trimming", func(t *testing.T) {
		requireRejected(t, `{"slices":[{"name":"alpha","prompt":"p"},{"name":"  alpha ","prompt":"q"}]}`, "DUPLICATE_SLICE_NAME")
	})
}
