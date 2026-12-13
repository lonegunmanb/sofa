package runtime_test

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/plan"
	ctyvalidator "github.com/lonegunmanb/sofa/internal/tool/ctyvalidator"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

func externalToolSpecForIPC(t *testing.T) plan.ToolSpec {
	t.Helper()
	inType := cty.Object(map[string]cty.Type{"query": cty.String})
	outType := cty.Object(map[string]cty.Type{"rows": cty.Number})
	inTypeBytes, err := ctyjson.MarshalType(inType)
	require.NoError(t, err)
	outTypeBytes, err := ctyjson.MarshalType(outType)
	require.NoError(t, err)
	return plan.ToolSpec{
		ID:          "tool_external_tool_ipc_12345678-1234-8234-9234-123456789abc",
		Name:        "ipc",
		Address:     "external_tool.ipc",
		Kind:        "external",
		Description: "ipc tool",
		Program:     []string{"/usr/local/bin/ipc-query", "--json"},
		InputType:   inTypeBytes,
		OutputType:  outTypeBytes,
	}
}

func TestExecutorRejectsReservedToolEnvKeys(t *testing.T) {
	t.Parallel()

	spec := externalToolSpecForIPC(t)
	var calls int
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:    ctyvalidator.New(),
		WorkspaceDir: t.TempDir(),
		LookupEnv:    func(string) (string, bool) { return "leaked-value", true },
		Exec: func(context.Context, string, []string, map[string]string, []byte) (string, string, int, error) {
			calls++
			return `{"rows": 1}`, "", 0, nil
		},
	})

	cases := []struct {
		name    string
		binding toolruntime.ToolBinding
	}{
		{
			name: "static env exact",
			binding: toolruntime.ToolBinding{
				Spec: spec.RuntimeDTO(),
				Env:  map[string]string{toolruntime.ToolResultPathEnv: "/tmp/hijack.json"},
			},
		},
		{
			name: "static env case insensitive",
			binding: toolruntime.ToolBinding{
				Spec: spec.RuntimeDTO(),
				Env:  map[string]string{"sofa_tool_result_path": "/tmp/hijack.json"},
			},
		},
		{
			name: "env ref destination",
			binding: toolruntime.ToolBinding{
				Spec:    spec.RuntimeDTO(),
				EnvRefs: map[string]string{"Sofa_Tool_Debug": "HOST_TOKEN"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := exec.Invoke(t.Context(), tc.binding, []byte(`{"query":"select 1"}`))
			require.NoError(t, err)
			assert.False(t, res.Accepted, "reserved %s* key must be refused", toolruntime.ReservedToolEnvPrefix)
			assert.Contains(t, res.ToolOutput.HandlerError, "reserved")
			assert.NotContains(t, res.ToolOutput.HandlerError, "leaked-value")
		})
	}
	assert.Zero(t, calls, "reserved env keys must be rejected before the tool is executed")
}

func TestExecutorOutOfBandResultWinsOverStdout(t *testing.T) {
	t.Parallel()

	spec := externalToolSpecForIPC(t)
	ipcRoot := t.TempDir()
	var gotResultPath string
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:      ctyvalidator.New(),
		WorkspaceDir:   t.TempDir(),
		HostToolIPCDir: ipcRoot,
		Exec: func(_ context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
			gotResultPath = env[toolruntime.ToolResultPathEnv]
			require.NotEmpty(t, gotResultPath)
			require.NoError(t, os.WriteFile(gotResultPath, []byte(`{"rows": 7}`), 0o644))
			// Without the out-of-band channel this stdout would be a protocol violation.
			return "compiler warning: noisy build output\n", "", 0, nil
		},
	})

	res, err := exec.Invoke(t.Context(), toolruntime.ToolBinding{Spec: spec.RuntimeDTO()}, []byte(`{"query":"select 1"}`))
	require.NoError(t, err)
	assert.True(t, res.Accepted, res.ToolOutput.HandlerError)
	assert.Contains(t, res.ToolOutput.TextResultForLLM, "7")
	assert.True(t, strings.HasPrefix(gotResultPath, ipcRoot), "result path must live under the tool ipc root")

	// The per-call directory is disposable: a successful call must clean it up.
	entries, readErr := os.ReadDir(ipcRoot)
	require.NoError(t, readErr)
	assert.Empty(t, entries)
}

func TestExecutorRejectsTruncatedStdoutWithoutOutOfBandResult(t *testing.T) {
	t.Parallel()

	spec := externalToolSpecForIPC(t)
	huge := `{"rows": 1}` + strings.Repeat(" ", int(sandboxruntime.DefaultMaxCapturedStdioBytes)+1)
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:      ctyvalidator.New(),
		WorkspaceDir:   t.TempDir(),
		HostToolIPCDir: t.TempDir(),
		Exec: func(context.Context, string, []string, map[string]string, []byte) (string, string, int, error) {
			return huge, "", 0, nil
		},
	})

	res, err := exec.Invoke(t.Context(), toolruntime.ToolBinding{Spec: spec.RuntimeDTO()}, []byte(`{"query":"select 1"}`))
	require.NoError(t, err)
	assert.False(t, res.Accepted)
	assert.Contains(t, res.ToolOutput.HandlerError, "stdout exceeds maximum captured size")
}

func TestExecutorStreamsToolOutputWithSplitSecretRedaction(t *testing.T) {
	t.Parallel()

	spec := externalToolSpecForIPC(t)
	const secret = "sk-live-streaming-secret-abcdefghijklmnop"
	ipcRoot := t.TempDir()

	var mu sync.Mutex
	var chunks []toolruntime.ToolOutputChunk
	collect := func(chunk toolruntime.ToolOutputChunk) {
		mu.Lock()
		defer mu.Unlock()
		chunks = append(chunks, chunk)
	}

	toolOutput := "starting\nleaked " + secret + " here\ndone\n"
	splitAt := len("starting\nleaked ") + 9
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:      ctyvalidator.New(),
		WorkspaceDir:   t.TempDir(),
		HostToolIPCDir: ipcRoot,
		Redactor:       redact.New([]string{secret}),
		Exec: func(ctx context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
			stdout, _ := sandboxruntime.ExecOutputStreamsFromContext(ctx)
			require.NotNil(t, stdout, "streaming writers must be attached to the exec context")
			// Two writes split the secret across the chunk boundary on purpose.
			_, _ = stdout.Write([]byte(toolOutput[:splitAt]))
			_, _ = stdout.Write([]byte(toolOutput[splitAt:]))
			// The result itself travels out of band so stdout stays pure noise.
			resultPath := env[toolruntime.ToolResultPathEnv]
			require.NotEmpty(t, resultPath)
			require.NoError(t, os.WriteFile(resultPath, []byte(`{"rows": 5}`), 0o644))
			return toolOutput, "", 0, nil
		},
	})

	ctx := toolruntime.WithToolOutputObserver(t.Context(), "call-1", collect)
	res, err := exec.Invoke(ctx, toolruntime.ToolBinding{Spec: spec.RuntimeDTO()}, []byte(`{"query":"select 1"}`))
	require.NoError(t, err)
	assert.True(t, res.Accepted, res.ToolOutput.HandlerError)

	mu.Lock()
	joined := ""
	for _, chunk := range chunks {
		assert.Equal(t, "call-1", chunk.CallID)
		assert.NotEmpty(t, chunk.ToolName)
		joined += chunk.Text
	}
	mu.Unlock()

	assert.Contains(t, joined, "starting")
	assert.Contains(t, joined, "done")
	assert.Contains(t, joined, redact.Placeholder)
	assert.NotContains(t, joined, secret, "live stream must never expose the split secret")
	assert.Empty(t, res.ToolOutput.HandlerError)
}

func TestExecutorWithoutObserverKeepsBufferedExec(t *testing.T) {
	t.Parallel()

	spec := externalToolSpecForIPC(t)
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:      ctyvalidator.New(),
		WorkspaceDir:   t.TempDir(),
		HostToolIPCDir: t.TempDir(),
		Exec: func(ctx context.Context, _ string, _ []string, _ map[string]string, _ []byte) (string, string, int, error) {
			stdout, stderr := sandboxruntime.ExecOutputStreamsFromContext(ctx)
			assert.Nil(t, stdout)
			assert.Nil(t, stderr)
			return `{"rows": 3}`, "", 0, nil
		},
	})

	res, err := exec.Invoke(t.Context(), toolruntime.ToolBinding{Spec: spec.RuntimeDTO()}, []byte(`{"query":"select 1"}`))
	require.NoError(t, err)
	assert.True(t, res.Accepted, res.ToolOutput.HandlerError)
	assert.Equal(t, harnessruntime.HostToolResultSuccess, res.ToolOutput.ResultType)
}

func TestExecutorOutOfBandResultRejectsSymlinkPayload(t *testing.T) {
	t.Parallel()

	spec := externalToolSpecForIPC(t)
	ipcRoot := t.TempDir()
	target := t.TempDir()
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:      ctyvalidator.New(),
		WorkspaceDir:   t.TempDir(),
		HostToolIPCDir: ipcRoot,
		Exec: func(_ context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
			resultPath := env[toolruntime.ToolResultPathEnv]
			require.NotEmpty(t, resultPath)
			realPayload := target + string(os.PathSeparator) + "payload.json"
			require.NoError(t, os.WriteFile(realPayload, []byte(`{"rows": 9}`), 0o644))
			require.NoError(t, os.Symlink(realPayload, resultPath))
			return "", "", 0, nil
		},
	})

	res, err := exec.Invoke(t.Context(), toolruntime.ToolBinding{Spec: spec.RuntimeDTO()}, []byte(`{"query":"select 1"}`))
	require.NoError(t, err)
	assert.False(t, res.Accepted, "a symlinked payload must be refused")
	assert.Contains(t, res.ToolOutput.HandlerError, "invalid out-of-band result: ")
	assert.NotContains(t, res.ToolOutput.HandlerError, "rows")
	assert.NotContains(t, res.ToolOutput.HandlerError, target)
}

func TestExecutorOutOfBandResultRejectsOversizedPayload(t *testing.T) {
	t.Parallel()

	spec := externalToolSpecForIPC(t)
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:          ctyvalidator.New(),
		WorkspaceDir:       t.TempDir(),
		HostToolIPCDir:     t.TempDir(),
		MaxToolResultBytes: 64,
		Exec: func(_ context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
			resultPath := env[toolruntime.ToolResultPathEnv]
			require.NotEmpty(t, resultPath)
			require.NoError(t, os.WriteFile(resultPath, []byte(`{"rows": `+strings.Repeat("1", 256)+`}`), 0o644))
			return "", "", 0, nil
		},
	})

	res, err := exec.Invoke(t.Context(), toolruntime.ToolBinding{Spec: spec.RuntimeDTO()}, []byte(`{"query":"select 1"}`))
	require.NoError(t, err)
	assert.False(t, res.Accepted)
	assert.Contains(t, res.ToolOutput.HandlerError, "invalid out-of-band result: ")
	assert.NotContains(t, res.ToolOutput.HandlerError, strings.Repeat("1", 256))
}

func TestExecutorStreamTimeoutStillFlushesPartialLine(t *testing.T) {
	t.Parallel()

	spec := externalToolSpecForIPC(t)
	var mu sync.Mutex
	var joined string
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		Validator:      ctyvalidator.New(),
		WorkspaceDir:   t.TempDir(),
		HostToolIPCDir: t.TempDir(),
		Exec: func(ctx context.Context, _ string, _ []string, _ map[string]string, _ []byte) (string, string, int, error) {
			stdout, _ := sandboxruntime.ExecOutputStreamsFromContext(ctx)
			require.NotNil(t, stdout)
			_, _ = stdout.Write([]byte("half a line without newline"))
			return "", "", 0, nil
		},
	})

	ctx := toolruntime.WithToolOutputObserver(t.Context(), "call-2", func(chunk toolruntime.ToolOutputChunk) {
		mu.Lock()
		defer mu.Unlock()
		joined += chunk.Text
	})
	_, err := exec.Invoke(ctx, toolruntime.ToolBinding{Spec: spec.RuntimeDTO(), Timeout: time.Second}, []byte(`{"query":"select 1"}`))
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, joined, "half a line without newline", "an unterminated trailing line must still be emitted")
}
