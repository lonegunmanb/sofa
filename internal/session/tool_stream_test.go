package session_test

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/session"
	runtime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

func streamingExternalToolSpec(t *testing.T, name string) plan.ToolSpec {
	t.Helper()
	inType := cty.Object(map[string]cty.Type{"steps": cty.Number})
	outType := cty.Object(map[string]cty.Type{"ok": cty.Bool})
	inTypeBytes, err := ctyjson.MarshalType(inType)
	require.NoError(t, err)
	outTypeBytes, err := ctyjson.MarshalType(outType)
	require.NoError(t, err)
	return plan.ToolSpec{
		ID:          "tool_external_tool_" + name + "_12345678-1234-8234-9234-123456789abc",
		Name:        name,
		Address:     "external_tool." + name,
		Kind:        "external",
		Description: "streaming tool",
		Program:     []string{"/usr/local/bin/" + name},
		InputType:   inTypeBytes,
		OutputType:  outTypeBytes,
	}
}

type streamCapture struct {
	mu     sync.Mutex
	events []runtime.Event
}

func (c *streamCapture) emit(ev runtime.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *streamCapture) toolOutputs() []runtime.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]runtime.Event, 0, len(c.events))
	for _, ev := range c.events {
		if ev.Kind == runtime.EventToolShellOutput {
			out = append(out, ev)
		}
	}
	return out
}

// streamingToolExecutor drives a fake tool that emits progress chunks before publishing its result
// out of band, so the streaming path is exercised exactly as a live container would.
func streamingToolExecutor(t *testing.T, batches []string) (*toolruntime.Executor, *atomicClock) {
	t.Helper()
	clock := &atomicClock{now: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}
	exec := toolruntime.NewExecutor(toolruntime.ExecutorOptions{
		WorkspaceDir:   t.TempDir(),
		HostToolIPCDir: t.TempDir(),
		Exec: func(ctx context.Context, _ string, _ []string, env map[string]string, _ []byte) (string, string, int, error) {
			stdout, _ := sandboxruntime.ExecOutputStreamsFromContext(ctx)
			if stdout == nil {
				return "", "tool exec context is missing stream writers", 3, nil
			}
			for _, batch := range batches {
				clock.advance(time.Second)
				_, _ = stdout.Write([]byte(batch))
			}
			resultPath := env[toolruntime.ToolResultPathEnv]
			if resultPath == "" {
				return "", "missing result path", 3, nil
			}
			if err := os.WriteFile(resultPath, []byte(`{"ok":true}`), 0o644); err != nil {
				return "", "write result failed", 3, nil
			}
			return "", "", 0, nil
		},
	})
	return exec, clock
}

type atomicClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *atomicClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *atomicClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func TestGateControllerEmitToolOutputEmitsAndAdvancesActivity(t *testing.T) {
	t.Parallel()

	clock := &atomicClock{now: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}
	var emitted []runtime.Event
	var emitMu sync.Mutex
	gates := session.NewGateController(session.GateControllerConfig{
		Now: clock.Now,
		OnEvent: func(ev runtime.Event) {
			emitMu.Lock()
			defer emitMu.Unlock()
			emitted = append(emitted, ev)
		},
	})

	initial := gates.LastActivity()
	clock.advance(2 * time.Second)
	gates.EmitToolOutput("tc-1", "build", "compiling\n")

	emitMu.Lock()
	require.Len(t, emitted, 1)
	assert.Equal(t, runtime.EventToolShellOutput, emitted[0].Kind)
	assert.Equal(t, "tc-1", emitted[0].ToolCallID)
	assert.Equal(t, "build", emitted[0].ToolName)
	assert.Equal(t, "compiling\n", emitted[0].Text)
	assert.NotZero(t, emitted[0].TimestampUnixNano)
	emitMu.Unlock()

	assert.True(t, gates.LastActivity().After(initial), "streaming output must advance the stall watchdog")

	// Empty text is a no-op: nothing to stream, nothing to time-stamp.
	clock.advance(time.Second)
	before := gates.LastActivity()
	gates.EmitToolOutput("tc-1", "build", "")
	assert.Equal(t, before, gates.LastActivity())
	emitMu.Lock()
	assert.Len(t, emitted, 1)
	emitMu.Unlock()
}

func TestRunWorkPhaseStreamsCustomToolOutputLive(t *testing.T) {
	t.Parallel()

	exec, _ := streamingToolExecutor(t, []string{"step one\n", "step two\n"})
	capture := &streamCapture{}
	sess := newScriptedSession("ws-1", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		if _, err := callHostTool(ctx, s.cfg, "tc-build", "build", map[string]any{"steps": 2}); err != nil {
			return runtime.TurnSummary{}, err
		}
		if _, err := callHostTool(ctx, s.cfg, "tc-done", session.ToolSofaCompleteWork, map[string]any{"summary": "built"}); err != nil {
			return runtime.TurnSummary{}, err
		}
		return runtime.TurnSummary{TurnID: "t1", FinalContent: "done"}, nil
	})

	_, err := session.RunWorkPhase(t.Context(), session.WorkSessionConfig{
		Opener: &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
			sess.cfg = cfg
			return sess, nil
		}},
		BaseSession:  runtime.SessionConfig{},
		Prompt:       "do work",
		ToolExecutor: exec,
		ToolBindings: []toolruntime.ToolBinding{{Spec: streamingExternalToolSpec(t, "build").RuntimeDTO(), ExposedName: "build"}},
		OnEvent:      capture.emit,
		SessionRole:  "worker",
		Round:        1,
		Model:        "test-model",
	})
	require.NoError(t, err)

	outputs := capture.toolOutputs()
	require.NotEmpty(t, outputs, "work phase must stream custom tool output")
	joined := ""
	for _, ev := range outputs {
		assert.Equal(t, "tc-build", ev.ToolCallID)
		assert.NotEmpty(t, ev.ToolName)
		assert.Equal(t, "worker", ev.SessionRole)
		assert.Equal(t, 1, ev.Round)
		assert.Equal(t, "test-model", ev.Model)
		joined += ev.Text
	}
	assert.Contains(t, joined, "step one")
	assert.Contains(t, joined, "step two")
}

func TestRunQCPhaseStreamsCustomToolOutputLive(t *testing.T) {
	t.Parallel()

	exec, _ := streamingToolExecutor(t, []string{"auditing\n", "still auditing\n"})
	capture := &streamCapture{}
	sess := newScriptedSession("qc-1", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		if _, err := callHostTool(ctx, s.cfg, "tc-audit", "audit", map[string]any{"steps": 2}); err != nil {
			return runtime.TurnSummary{}, err
		}
		if _, err := callHostTool(ctx, s.cfg, "q-pass", "sofa_qc_submit_verdict", map[string]any{"decision": "pass", "summary": "clean"}); err != nil {
			return runtime.TurnSummary{}, err
		}
		return runtime.TurnSummary{TurnID: "t1", FinalContent: "done"}, nil
	})

	_, err := session.RunQCPhase(t.Context(), session.QCSessionConfig{
		Opener: &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
			sess.cfg = cfg
			return sess, nil
		}},
		BaseSession:  runtime.SessionConfig{},
		Prompt:       "audit",
		Criteria:     map[string]string{"tests": "must have tests"},
		ToolExecutor: exec,
		ToolBindings: []toolruntime.ToolBinding{{Spec: streamingExternalToolSpec(t, "audit").RuntimeDTO(), ExposedName: "audit"}},
		OnEvent:      capture.emit,
		SessionRole:  "qc",
		Round:        2,
		Model:        "test-model",
	})
	require.NoError(t, err)

	outputs := capture.toolOutputs()
	require.NotEmpty(t, outputs, "QC phase must stream custom tool output exactly like the work phase")
	joined := ""
	for _, ev := range outputs {
		assert.Equal(t, "tc-audit", ev.ToolCallID)
		assert.Equal(t, "qc", ev.SessionRole)
		assert.Equal(t, 2, ev.Round)
		joined += ev.Text
	}
	assert.Contains(t, joined, "auditing")
	assert.Contains(t, joined, "still auditing")
}
