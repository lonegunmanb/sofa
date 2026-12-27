package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/plan"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// fakePollHandler is an in-memory PollHandler recording every routed request.
type fakePollHandler struct {
	trapType string
	outcome  PollOutcome
	err      error

	mu       sync.Mutex
	calls    int
	requests []PollRequest
	contexts []context.Context
}

func (f *fakePollHandler) TrapType() string { return f.trapType }

func (f *fakePollHandler) Poll(ctx context.Context, req PollRequest) (PollOutcome, error) {
	f.mu.Lock()
	f.calls++
	f.requests = append(f.requests, req)
	f.contexts = append(f.contexts, ctx)
	f.mu.Unlock()
	return f.outcome, f.err
}

func (f *fakePollHandler) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakePollHandler) lastRequest() PollRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

func (f *fakePollHandler) lastContext() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.contexts[len(f.contexts)-1]
}

// probeRunnerFunc adapts a function into a ProbeRunner.
type probeRunnerFunc func(context.Context, ProbeInvocation) (cty.Value, error)

func (f probeRunnerFunc) Invoke(ctx context.Context, inv ProbeInvocation) (cty.Value, error) {
	return f(ctx, inv)
}

// recordingActionHandler is an actionruntime.Handler test double that records the request
// it receives and whether the per-call work dir existed while executing.
type recordingActionHandler struct {
	typ    string
	output cty.Value
	err    error

	mu             sync.Mutex
	calls          int
	req            actionruntime.Request
	workDirExisted bool
}

func (h *recordingActionHandler) Type() string { return h.typ }

func (h *recordingActionHandler) Execute(
	ctx context.Context,
	req actionruntime.Request,
) (actionruntime.Result, error) {
	h.mu.Lock()
	h.calls++
	h.req = req
	if info, statErr := os.Stat(req.WorkDir); statErr == nil && info.IsDir() {
		h.workDirExisted = true
	}
	h.mu.Unlock()
	if h.err != nil {
		return actionruntime.Result{}, h.err
	}
	return actionruntime.Result{Output: h.output}, nil
}

// probeTestCompiler is an in-memory actionruntime.ToolCompiler: it never runs `go build`.
type probeTestCompiler struct {
	targetOS   string
	targetArch string
	binDir     string
	calls      []plan.ToolSpec
}

func (c *probeTestCompiler) TargetOS() string   { return c.targetOS }
func (c *probeTestCompiler) TargetArch() string { return c.targetArch }

func (c *probeTestCompiler) Compile(
	ctx context.Context,
	spec plan.ToolSpec,
) (toolruntime.CompiledTool, error) {
	c.calls = append(c.calls, spec)
	binaryPath := filepath.Join(c.binDir, "compiled-"+spec.ID)
	if err := os.WriteFile(binaryPath, []byte("tool-binary"), 0o755); err != nil {
		return toolruntime.CompiledTool{}, err
	}
	return toolruntime.CompiledTool{
		ToolID:        spec.ID,
		CacheKey:      "probeTest",
		BinaryPath:    binaryPath,
		ContainerPath: "/.nib/tools/" + spec.ID,
		TargetOS:      c.targetOS,
		TargetArch:    c.targetArch,
	}, nil
}

type probeTestHostCall struct {
	workDir string
	command []string
	env     map[string]string
	stdin   []byte
}

// probeTestHostEngine records host dispatches without spawning processes.
type probeTestHostEngine struct {
	mu    sync.Mutex
	calls []probeTestHostCall
}

func (e *probeTestHostEngine) DetectPlatform(
	ctx context.Context,
) (sandboxruntime.Platform, error) {
	return sandboxruntime.Platform{OS: goruntime.GOOS, Arch: goruntime.GOARCH}, nil
}

func (e *probeTestHostEngine) Exec(
	ctx context.Context,
	containerName, workDir string,
	command []string,
	env map[string]string,
	stdin io.Reader,
) (sandboxruntime.ExecResult, error) {
	var payload []byte
	if stdin != nil {
		payload, _ = io.ReadAll(stdin)
	}
	e.mu.Lock()
	e.calls = append(e.calls, probeTestHostCall{
		workDir: workDir,
		command: append([]string{}, command...),
		env:     env,
		stdin:   payload,
	})
	e.mu.Unlock()
	return sandboxruntime.ExecResult{Stdout: `{"accepted":true,"output":{"count":1}}`}, nil
}

func (e *probeTestHostEngine) RunGatekeepers(
	ctx context.Context,
	spec sandboxruntime.GatekeeperRunSpec,
	gatekeepers []workerspec.GatekeeperConfig,
) (*sandboxruntime.GatekeeperFailure, error) {
	return nil, nil
}

func (e *probeTestHostEngine) StartManagedContainer(context.Context, sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	return sandboxruntime.ManagedContainerHandle{}, errors.New("managed containers are not supported by the fake host engine")
}

func (e *probeTestHostEngine) ReapProcesses(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}

func (e *probeTestHostEngine) StopManagedContainer(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}

func (e *probeTestHostEngine) snapshot() []probeTestHostCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]probeTestHostCall{}, e.calls...)
}

type probeTestContainerRunner struct {
	runs []actionruntime.ContainerRunRequest
	fn   func(actionruntime.ContainerRunRequest) (actionruntime.ContainerRunResult, error)
}

func (r *probeTestContainerRunner) RunOnce(
	_ context.Context,
	req actionruntime.ContainerRunRequest,
) (actionruntime.ContainerRunResult, error) {
	r.runs = append(r.runs, req)
	if r.fn != nil {
		return r.fn(req)
	}
	return actionruntime.ContainerRunResult{}, nil
}

var (
	probeTestInputType  = cty.Object(map[string]cty.Type{"pattern": cty.String})
	probeTestOutputType = cty.Object(map[string]cty.Type{"count": cty.Number})
)

// probeTestGoSpec mirrors a planner-exported go_tool spec.
func probeTestGoSpec(t *testing.T, id string) plan.ToolSpec {
	t.Helper()
	inputType, err := ctyjson.MarshalType(probeTestInputType)
	require.NoError(t, err)
	outputType, err := ctyjson.MarshalType(probeTestOutputType)
	require.NoError(t, err)
	return plan.ToolSpec{
		ID:          id,
		Name:        id,
		Address:     "go_tool." + id,
		Kind:        "go",
		Description: "probe test go tool",
		Source:      "package toolfns",
		InputType:   inputType,
		OutputType:  outputType,
	}
}

// probeTestExternalSpec mirrors a planner-exported external_tool spec.
func probeTestExternalSpec(t *testing.T, id string) plan.ToolSpec {
	t.Helper()
	inputType, err := ctyjson.MarshalType(probeTestInputType)
	require.NoError(t, err)
	outputType, err := ctyjson.MarshalType(probeTestOutputType)
	require.NoError(t, err)
	return plan.ToolSpec{
		ID:          id,
		Name:        id,
		Address:     "external_tool." + id,
		Kind:        "external",
		Description: "probe test external tool",
		Program:     []string{"config/run.sh"},
		InputType:   inputType,
		OutputType:  outputType,
	}
}

func testProbeSandboxValue(address string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address": cty.StringVal(address),
		"kind":    cty.StringVal("sandbox"),
		"type":    cty.StringVal("podman"),
		"name":    cty.StringVal("work"),
	})
}

func testProbeConfig(mutate func(*trapspec.TrapConfig)) trapspec.TrapConfig {
	cfg := trapspec.TrapConfig{
		Address: "trap.probe.ready_check",
		Type:    trapspec.TypeProbe,
		Name:    "ready_check",
		Tool:    "check_tool",
		Sandbox: testProbeSandboxValue("sandbox.work"),
		Input:   cty.NullVal(cty.EmptyObject),
		PassOn:  []string{"ready"},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return cfg
}

func testProbeOutput(status, summary string, payload cty.Value) cty.Value {
	values := map[string]cty.Value{
		"status":  cty.StringVal(status),
		"summary": cty.StringVal(summary),
	}
	if payload != cty.NilVal {
		values["payload"] = payload
	}
	return cty.ObjectVal(values)
}

func requireNilProbeOutput(t *testing.T, value cty.Value) {
	t.Helper()
	require.Equal(t, cty.NilVal, value)
}

func TestDefaultTrapPollIntervalIsOneMinute(t *testing.T) {
	require.Equal(t, time.Minute, DefaultTrapPollInterval)
	require.Equal(t, trapspec.DefaultPollInterval, DefaultTrapPollInterval)

	require.Equal(t, time.Minute, PollInterval(trapspec.TrapConfig{}))

	zero := time.Duration(0)
	require.Equal(t, time.Minute, PollInterval(trapspec.TrapConfig{PollInterval: &zero}))

	negative := -30 * time.Second
	require.Equal(t, time.Minute, PollInterval(trapspec.TrapConfig{PollInterval: &negative}))

	explicit := 30 * time.Second
	require.Equal(t, 30*time.Second, PollInterval(trapspec.TrapConfig{PollInterval: &explicit}))
}

func TestPollTimeoutHelpers(t *testing.T) {
	armedAt := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	timeout := 5 * time.Minute

	deadline, ok := PollDeadline(armedAt, nil)
	require.False(t, ok)
	require.True(t, deadline.IsZero())

	deadline, ok = PollDeadline(armedAt, &timeout)
	require.True(t, ok)
	require.True(t, deadline.Equal(armedAt.Add(timeout)))

	require.False(t, PollExpired(armedAt, armedAt.Add(24*time.Hour), nil))
	require.False(t, PollExpired(armedAt, armedAt.Add(timeout-time.Nanosecond), &timeout))
	require.True(t, PollExpired(armedAt, armedAt.Add(timeout), &timeout))
	require.True(t, PollExpired(armedAt, armedAt.Add(timeout+time.Second), &timeout))

	err := PollTimeoutError("trap.probe.ready_check", timeout, "pending")
	require.ErrorIs(t, err, ErrPollTimeout)
	require.Contains(t, err.Error(), "trap.probe.ready_check")
	require.Contains(t, err.Error(), timeout.String())
	require.Contains(t, err.Error(), "pending")
}

func TestPollerDispatchesByTrapType(t *testing.T) {
	probe := &fakePollHandler{trapType: trapspec.TypeProbe, outcome: PollOutcome{State: PollPass}}
	pr := &fakePollHandler{trapType: trapspec.TypeGitHubPR, outcome: PollOutcome{State: PollWaiting}}

	dispatcher, err := NewDispatcher(probe, pr)
	require.NoError(t, err)
	require.Equal(t, []string{trapspec.TypeProbe, trapspec.TypeGitHubPR}, dispatcher.Types())

	types := dispatcher.Types()
	types[0] = "mutated"
	require.Equal(t, []string{trapspec.TypeProbe, trapspec.TypeGitHubPR}, dispatcher.Types())

	cfg := testProbeConfig(nil)
	outcome, err := dispatcher.Poll(context.Background(), PollRequest{
		TrapType: trapspec.TypeGitHubPR,
		Config:   cfg,
	})
	require.NoError(t, err)
	require.Equal(t, PollWaiting, outcome.State)
	require.Equal(t, 1, pr.callCount())
	require.Equal(t, 0, probe.callCount())

	require.NotNil(t, pr.lastContext())
	require.False(t, pr.lastRequest().Now.IsZero())

	// Blank TrapType falls back to Config.Type and a blank Address falls back to
	// Config.Address.
	_, err = dispatcher.Poll(context.Background(), PollRequest{
		TrapType: "",
		Address:  "",
		Config:   cfg,
	})
	require.NoError(t, err)
	require.Equal(t, 1, probe.callCount())
	require.Equal(t, trapspec.TypeProbe, probe.lastRequest().TrapType)
	require.Equal(t, cfg.Address, probe.lastRequest().Address)

	// Explicit values win over the config fallbacks.
	_, err = dispatcher.Poll(context.Background(), PollRequest{
		TrapType: trapspec.TypeProbe,
		Address:  "trap.probe.custom",
		Config:   cfg,
	})
	require.NoError(t, err)
	require.Equal(t, "trap.probe.custom", probe.lastRequest().Address)

	// Unknown types wrap the sentinel and list the registered types.
	_, err = dispatcher.Poll(context.Background(), PollRequest{TrapType: "nope"})
	require.ErrorIs(t, err, ErrUnknownTrapType)
	require.Contains(t, err.Error(), trapspec.TypeProbe)
	require.Contains(t, err.Error(), trapspec.TypeGitHubPR)
}

func TestPollerRegistrationErrors(t *testing.T) {
	_, err := NewDispatcher(nil)
	require.Error(t, err)

	_, err = NewDispatcher(&fakePollHandler{trapType: "   "})
	require.Error(t, err)

	dispatcher, err := NewDispatcher(&fakePollHandler{trapType: trapspec.TypeProbe})
	require.NoError(t, err)

	require.Error(t, dispatcher.Register(nil))
	require.Error(t, dispatcher.Register(&fakePollHandler{trapType: ""}))
	require.Error(t, dispatcher.Register(&fakePollHandler{trapType: trapspec.TypeProbe}))
	require.Equal(t, []string{trapspec.TypeProbe}, dispatcher.Types())

	failing, err := NewDispatcher(&fakePollHandler{trapType: trapspec.TypeProbe})
	require.NoError(t, err)

	_, err = failing.Poll(context.Background(), PollRequest{TrapType: trapspec.TypeProbe})
	require.NoError(t, err)
	require.Equal(t, []string{trapspec.TypeProbe}, failing.Types())
}

func TestPollerWrapsHandlerErrorWithAddress(t *testing.T) {
	boom := errors.New("kaboom")
	dispatcher, err := NewDispatcher(&fakePollHandler{
		trapType: trapspec.TypeProbe,
		err:      boom,
	})
	require.NoError(t, err)

	outcome, err := dispatcher.Poll(context.Background(), PollRequest{
		TrapType: trapspec.TypeProbe,
		Address:  "trap.probe.ready_check",
	})
	require.ErrorIs(t, err, boom)
	require.Contains(t, err.Error(), "trap.probe.ready_check")
	require.NotEqual(t, PollWaiting, outcome.State)
}

func TestDispatcherIsRaceSafe(t *testing.T) {
	dispatcher, err := NewDispatcher(&fakePollHandler{
		trapType: trapspec.TypeProbe,
		outcome:  PollOutcome{State: PollWaiting},
	})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iteration := 0; iteration < 50; iteration++ {
				_, _ = dispatcher.Poll(context.Background(), PollRequest{TrapType: trapspec.TypeProbe})
				_ = dispatcher.Types()
			}
		}()
	}

	// Writes must interleave with reads: Register is the only mutator and must stay safe
	// against concurrent Poll and Types.
	errs := make(chan error, 4*50)
	for writer := 0; writer < 4; writer++ {
		wg.Add(1)
		go func(writer int) {
			defer wg.Done()
			for iteration := 0; iteration < 50; iteration++ {
				trapType := fmt.Sprintf("concurrent_%d_%d", writer, iteration)
				if err := dispatcher.Register(&fakePollHandler{
					trapType: trapType,
					outcome:  PollOutcome{State: PollWaiting},
				}); err != nil {
					errs <- err
					continue
				}
				if _, err := dispatcher.Poll(context.Background(), PollRequest{TrapType: trapType}); err != nil {
					errs <- err
				}
			}
		}(writer)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	require.Len(t, dispatcher.Types(), 1+4*50)
}

func TestProbeHandlerPassExposesOutcomeSummaryPayload(t *testing.T) {
	payload := cty.ObjectVal(map[string]cty.Value{"build": cty.StringVal("42")})
	var invocation ProbeInvocation
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(_ context.Context, inv ProbeInvocation) (cty.Value, error) {
			invocation = inv
			return testProbeOutput("ready", "all systems go", payload), nil
		}),
	})
	require.NoError(t, err)
	require.Equal(t, trapspec.TypeProbe, handler.TrapType())

	cfg := testProbeConfig(nil)
	outcome, err := handler.Poll(context.Background(), PollRequest{
		Address: cfg.Address,
		Config:  cfg,
	})
	require.NoError(t, err)
	require.Equal(t, PollPass, outcome.State)
	require.Equal(t, "ready", outcome.LastObserved)
	require.Equal(t, "check_tool", invocation.ToolID)
	require.Equal(t, "sandbox.work", invocation.SandboxAddress)

	attributes := outcome.Output.Type().AttributeTypes()
	require.Len(t, attributes, 3)
	require.Contains(t, attributes, "outcome")
	require.Contains(t, attributes, "summary")
	require.Contains(t, attributes, "payload")
	require.Equal(t, "ready", outcome.Output.GetAttr("outcome").AsString())
	require.Equal(t, "all systems go", outcome.Output.GetAttr("summary").AsString())
	require.True(t, outcome.Output.GetAttr("payload").RawEquals(payload))
}

func TestProbeHandlerPassOutputDefaults(t *testing.T) {
	tests := []struct {
		name        string
		output      cty.Value
		wantPayload cty.Value
	}{
		{
			name:        "summary absent defaults to empty and payload to the dynamic null",
			output:      cty.ObjectVal(map[string]cty.Value{"status": cty.StringVal("ready")}),
			wantPayload: cty.NullVal(cty.DynamicPseudoType),
		},
		{
			name: "summary null defaults to empty and payload to the dynamic null",
			output: cty.ObjectVal(map[string]cty.Value{
				"status":  cty.StringVal("ready"),
				"summary": cty.NullVal(cty.String),
			}),
			wantPayload: cty.NullVal(cty.DynamicPseudoType),
		},
		{
			name: "summary empty string is preserved and payload defaults to the dynamic null",
			output: cty.ObjectVal(map[string]cty.Value{
				"status":  cty.StringVal("ready"),
				"summary": cty.StringVal(""),
			}),
			wantPayload: cty.NullVal(cty.DynamicPseudoType),
		},
		{
			name: "present typed-null payload is preserved exactly",
			output: cty.ObjectVal(map[string]cty.Value{
				"status":  cty.StringVal("ready"),
				"payload": cty.NullVal(cty.String),
			}),
			wantPayload: cty.NullVal(cty.String),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler, err := NewProbeHandler(ProbeHandlerOptions{
				Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
					return tc.output, nil
				}),
			})
			require.NoError(t, err)

			outcome, err := handler.Poll(context.Background(), PollRequest{Config: testProbeConfig(nil)})
			require.NoError(t, err)
			require.Equal(t, PollPass, outcome.State)
			require.Equal(t, "ready", outcome.LastObserved)

			attributes := make([]string, 0, 3)
			for name := range outcome.Output.Type().AttributeTypes() {
				attributes = append(attributes, name)
			}
			require.ElementsMatch(t, []string{"outcome", "summary", "payload"}, attributes)
			require.Equal(t, "ready", outcome.Output.GetAttr("outcome").AsString())
			require.Equal(t, "", outcome.Output.GetAttr("summary").AsString())
			// RawEquals distinguishes the specified dynamic null from a string-typed null.
			require.True(t, outcome.Output.GetAttr("payload").RawEquals(tc.wantPayload),
				"payload = %#v, want %#v", outcome.Output.GetAttr("payload"), tc.wantPayload)
		})
	}
}

func TestProbeHandlerReworkCarriesSummaryAndReworkName(t *testing.T) {
	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.Reworks = []trapspec.ReworkConfig{
			{Name: "fix_tests", On: []string{"failing"}},
		}
	})

	tests := []struct {
		name            string
		summary         string
		expectedSummary string
	}{
		{name: "uses tool summary", summary: "unit tests failed", expectedSummary: "unit tests failed"},
		{name: "falls back to status", summary: "", expectedSummary: "failing"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler, err := NewProbeHandler(ProbeHandlerOptions{
				Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
					return testProbeOutput("failing", tc.summary, cty.NilVal), nil
				}),
			})
			require.NoError(t, err)

			outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
			require.NoError(t, err)
			require.Equal(t, PollRework, outcome.State)
			require.Equal(t, "fix_tests", outcome.ReworkName)
			require.Equal(t, "failing", outcome.ReworkOn)
			require.Equal(t, tc.expectedSummary, outcome.Summary)
			require.Equal(t, "failing", outcome.LastObserved)
			requireNilProbeOutput(t, outcome.Output)
		})
	}
}

func TestProbeHandlerReworkUsesFirstMatchingBlockInSourceOrder(t *testing.T) {
	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.Reworks = []trapspec.ReworkConfig{
			{Name: "first", On: []string{"bad"}},
			{Name: "second", On: []string{"bad", "worse"}},
		}
	})
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return testProbeOutput("bad", "", cty.NilVal), nil
		}),
	})
	require.NoError(t, err)

	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.NoError(t, err)
	require.Equal(t, PollRework, outcome.State)
	require.Equal(t, "first", outcome.ReworkName)
}

func TestProbeHandlerOtherStatusesWait(t *testing.T) {
	for _, status := range []string{"pending", "waiting", "queued", "unknown-state"} {
		t.Run(status, func(t *testing.T) {
			handler, err := NewProbeHandler(ProbeHandlerOptions{
				Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
					return testProbeOutput(status, "", cty.NilVal), nil
				}),
			})
			require.NoError(t, err)

			outcome, err := handler.Poll(context.Background(), PollRequest{Config: testProbeConfig(nil)})
			require.NoError(t, err)
			require.Equal(t, PollWaiting, outcome.State)
			require.Equal(t, status, outcome.LastObserved)
			require.NotEqual(t, PollPRClosed, outcome.State)
			requireNilProbeOutput(t, outcome.Output)
		})
	}
}

func TestProbeHandlerPassWinsOverOverlappingRework(t *testing.T) {
	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.PassOn = []string{"ready"}
		cfg.Reworks = []trapspec.ReworkConfig{{Name: "overlap", On: []string{"ready"}}}
	})
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return testProbeOutput("ready", "", cty.NilVal), nil
		}),
	})
	require.NoError(t, err)

	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.NoError(t, err)
	require.Equal(t, PollPass, outcome.State)
}

func TestProbeHandlerEnvRefsIsolation(t *testing.T) {
	t.Run("only declared refs are resolved", func(t *testing.T) {
		var lookedUp []string
		var received ProbeInvocation
		handler, err := NewProbeHandler(ProbeHandlerOptions{
			Runner: probeRunnerFunc(func(_ context.Context, inv ProbeInvocation) (cty.Value, error) {
				received = inv
				return testProbeOutput("ready", "", cty.NilVal), nil
			}),
			LookupEnv: func(key string) (string, bool) {
				lookedUp = append(lookedUp, key)
				if key == "HOST_TOKEN" {
					return "secret-token", true
				}
				return "", false
			},
		})
		require.NoError(t, err)

		cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
			cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
		})
		_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
		require.NoError(t, err)
		require.Equal(t, []string{"HOST_TOKEN"}, lookedUp)
		require.Equal(t, map[string]string{"TOKEN": "secret-token"}, received.Env)
	})

	t.Run("request resolver overrides the handler resolver", func(t *testing.T) {
		handlerLookupCalled := false
		handler, err := NewProbeHandler(ProbeHandlerOptions{
			Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
				return testProbeOutput("ready", "", cty.NilVal), nil
			}),
			LookupEnv: func(string) (string, bool) {
				handlerLookupCalled = true
				return "handler-value", true
			},
		})
		require.NoError(t, err)

		cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
			cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
		})
		_, err = handler.Poll(context.Background(), PollRequest{
			Config: cfg,
			LookupEnv: func(key string) (string, bool) {
				require.Equal(t, "HOST_TOKEN", key)
				return "request-value", true
			},
		})
		require.NoError(t, err)
		require.False(t, handlerLookupCalled)
	})

	t.Run("undeclared host variable is never forwarded", func(t *testing.T) {
		t.Setenv("HOST_DECLARED", "declared-value")
		t.Setenv("UNDECLARED_SECRET", "should-not-leak")

		var received map[string]string
		handler, err := NewProbeHandler(ProbeHandlerOptions{
			Runner: probeRunnerFunc(func(_ context.Context, inv ProbeInvocation) (cty.Value, error) {
				received = inv.Env
				return testProbeOutput("ready", "", cty.NilVal), nil
			}),
		})
		require.NoError(t, err)

		cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
			cfg.EnvRefs = map[string]string{"DECLARED": "HOST_DECLARED"}
		})
		_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
		require.NoError(t, err)
		require.Equal(t, map[string]string{"DECLARED": "declared-value"}, received)
		require.NotContains(t, received, "UNDECLARED_SECRET")
		require.NotContains(t, received, "SOFA_UNDECLARED")
	})

	t.Run("missing declared ref fails before invoking the runner", func(t *testing.T) {
		calls := 0
		handler, err := NewProbeHandler(ProbeHandlerOptions{
			Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
				calls++
				return testProbeOutput("ready", "", cty.NilVal), nil
			}),
			LookupEnv: func(string) (string, bool) { return "", false },
		})
		require.NoError(t, err)

		cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
			cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
		})
		_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
		require.Error(t, err)
		require.Contains(t, err.Error(), "TOKEN")
		require.Contains(t, err.Error(), "HOST_TOKEN")
		require.Zero(t, calls)
	})

	t.Run("blank declared ref value fails before invoking the runner", func(t *testing.T) {
		calls := 0
		handler, err := NewProbeHandler(ProbeHandlerOptions{
			Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
				calls++
				return testProbeOutput("ready", "", cty.NilVal), nil
			}),
			LookupEnv: func(string) (string, bool) { return "   ", true },
		})
		require.NoError(t, err)

		cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
			cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
		})
		_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
		require.Error(t, err)
		require.Zero(t, calls)
	})

	t.Run("reserved destination keys are rejected", func(t *testing.T) {
		keys := []string{
			"SOFA_TOKEN", "DAPR_TOKEN", "PLUGIN_TOKEN",
			"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_TERMINAL_PROMPT",
			"sofa_token", "dapr_token", "plugin_token",
		}
		for _, key := range keys {
			t.Run(key, func(t *testing.T) {
				handler, err := NewProbeHandler(ProbeHandlerOptions{
					Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
						t.Fatal("runner must not be called for a reserved destination key")
						return cty.NilVal, nil
					}),
					LookupEnv: func(string) (string, bool) { return "value", true },
				})
				require.NoError(t, err)

				cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
					cfg.EnvRefs = map[string]string{key: "HOST_TOKEN"}
				})
				_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
				require.Error(t, err)
				require.Contains(t, err.Error(), key)
			})
		}
	})

	t.Run("invalid destination key", func(t *testing.T) {
		handler, err := NewProbeHandler(ProbeHandlerOptions{
			Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
				return testProbeOutput("ready", "", cty.NilVal), nil
			}),
		})
		require.NoError(t, err)

		for _, key := range []string{"", "1BAD", "BAD KEY", " BAD"} {
			cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
				cfg.EnvRefs = map[string]string{key: "HOST_TOKEN"}
			})
			_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
			require.Error(t, err)
		}
	})

	t.Run("error text never contains the secret value", func(t *testing.T) {
		secret := "sk-live-super-secret-value"
		handler, err := NewProbeHandler(ProbeHandlerOptions{
			Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
				return testProbeOutput("ready", "", cty.NilVal), nil
			}),
			LookupEnv: func(string) (string, bool) { return secret, true },
		})
		require.NoError(t, err)

		for _, refs := range []map[string]string{
			{"SOFA_TOKEN": "HOST_TOKEN"},
			{"1BAD": "HOST_TOKEN"},
			{"TOKEN": "   "},
		} {
			cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
				cfg.EnvRefs = refs
			})
			_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
			require.Error(t, err)
			require.NotContains(t, err.Error(), secret)
		}
	})
}

func TestProbeHandlerRejectsInvalidOutput(t *testing.T) {
	tests := []struct {
		name   string
		output cty.Value
	}{
		{name: "nil", output: cty.NilVal},
		{name: "null object", output: cty.NullVal(cty.EmptyObject)},
		{name: "non object", output: cty.StringVal("ready")},
		{name: "missing status", output: cty.ObjectVal(map[string]cty.Value{
			"summary": cty.StringVal("no status"),
		})},
		{name: "null status", output: cty.ObjectVal(map[string]cty.Value{
			"status": cty.NullVal(cty.String),
		})},
		{name: "blank status", output: cty.ObjectVal(map[string]cty.Value{
			"status": cty.StringVal("   "),
		})},
		{name: "non string status", output: cty.ObjectVal(map[string]cty.Value{
			"status": cty.NumberIntVal(1),
		})},
		{name: "non string summary", output: cty.ObjectVal(map[string]cty.Value{
			"status":  cty.StringVal("ready"),
			"summary": cty.NumberIntVal(1),
		})},
		{name: "unknown payload", output: cty.ObjectVal(map[string]cty.Value{
			"status":  cty.StringVal("ready"),
			"payload": cty.UnknownVal(cty.String),
		})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			handler, err := NewProbeHandler(ProbeHandlerOptions{
				Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
					calls++
					return tc.output, nil
				}),
			})
			require.NoError(t, err)

			outcome, err := handler.Poll(context.Background(), PollRequest{Config: testProbeConfig(nil)})
			require.Error(t, err)
			require.ErrorIs(t, err, ErrProbeOutput)
			require.Equal(t, 1, calls)
			require.NotEqual(t, PollWaiting, outcome.State)
		})
	}
}

func TestProbeHandlerIgnoresExtraOutputAttributes(t *testing.T) {
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return cty.ObjectVal(map[string]cty.Value{
				"status":  cty.StringVal("ready"),
				"summary": cty.StringVal("ok"),
				"extra":   cty.StringVal("ignored"),
			}), nil
		}),
	})
	require.NoError(t, err)

	outcome, err := handler.Poll(context.Background(), PollRequest{Config: testProbeConfig(nil)})
	require.NoError(t, err)
	require.Equal(t, PollPass, outcome.State)
	attributes := outcome.Output.Type().AttributeTypes()
	require.Len(t, attributes, 3)
	require.NotContains(t, attributes, "extra")
}

func TestProbeHandlerPropagatesRunnerError(t *testing.T) {
	boom := errors.New("tool crashed")
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return cty.NilVal, boom
		}),
	})
	require.NoError(t, err)

	cfg := testProbeConfig(nil)
	outcome, err := handler.Poll(context.Background(), PollRequest{Address: cfg.Address, Config: cfg})
	require.ErrorIs(t, err, boom)
	require.Contains(t, err.Error(), cfg.Address)
	require.NotEqual(t, PollWaiting, outcome.State)
	requireNilProbeOutput(t, outcome.Output)
}

func TestProbeHandlerRequiresResolvedSandbox(t *testing.T) {
	tests := []struct {
		name    string
		sandbox cty.Value
	}{
		{name: "nil", sandbox: cty.NilVal},
		{name: "null", sandbox: cty.NullVal(cty.EmptyObject)},
		{name: "missing kind", sandbox: cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("sandbox.work"),
		})},
		{name: "wrong kind", sandbox: cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("worker.build"),
			"kind":    cty.StringVal("worker"),
		})},
		{name: "blank address", sandbox: cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("   "),
			"kind":    cty.StringVal("sandbox"),
		})},
		{name: "non object", sandbox: cty.StringVal("sandbox.work")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler, err := NewProbeHandler(ProbeHandlerOptions{
				Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
					t.Fatal("runner must not be called without a resolved sandbox")
					return cty.NilVal, nil
				}),
			})
			require.NoError(t, err)

			cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
				cfg.Sandbox = tc.sandbox
			})
			_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
			require.Error(t, err)
			require.Contains(t, strings.ToLower(err.Error()), "sandbox")
		})
	}
}

func TestProbeHandlerRequiresTool(t *testing.T) {
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			t.Fatal("runner must not be called without a tool id")
			return cty.NilVal, nil
		}),
	})
	require.NoError(t, err)

	for _, tool := range []string{"", "   "} {
		cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
			cfg.Tool = tool
		})
		_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
		require.Error(t, err)
		require.Contains(t, err.Error(), "tool")
	}
}

func TestProbeHandlerRejectsWrongTrapType(t *testing.T) {
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return testProbeOutput("ready", "", cty.NilVal), nil
		}),
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.Type = trapspec.TypeGitHubPR
	})
	_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.Error(t, err)
}

func TestNewProbeHandlerRequiresRunner(t *testing.T) {
	_, err := NewProbeHandler(ProbeHandlerOptions{})
	require.Error(t, err)
}

func TestActionToolProbeRunnerInvokesToolHandlerAndCleansTempDir(t *testing.T) {
	input := cty.ObjectVal(map[string]cty.Value{"target": cty.StringVal("main")})
	output := cty.ObjectVal(map[string]cty.Value{"status": cty.StringVal("ready")})
	env := map[string]string{"TOKEN": "secret"}

	var binding actionruntime.ToolActionBinding
	tempDirCalls := 0
	handler := &recordingActionHandler{typ: actionspec.TypeTool, output: output}
	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		TempDir: func() (string, error) {
			tempDirCalls++
			return os.MkdirTemp("", "sofa-probe-test-*")
		},
		NewHandler: func(got actionruntime.ToolActionBinding) actionruntime.Handler {
			binding = got
			return handler
		},
	})
	require.NoError(t, err)
	require.NotNil(t, runner)

	result, err := runner.Invoke(context.Background(), ProbeInvocation{
		Address:        "trap.probe.ready_check",
		ToolID:         "check_tool",
		SandboxAddress: "sandbox.work",
		Input:          input,
		Env:            env,
	})
	require.NoError(t, err)
	require.True(t, result.RawEquals(output))
	require.Equal(t, 1, tempDirCalls)
	require.Equal(t, 1, handler.calls)
	require.Equal(t, "check_tool", binding.ToolID)
	require.Equal(t, "sandbox.work", binding.SandboxAddress)
	require.Equal(t, actionruntime.ActionAddress{Type: actionspec.TypeTool, Name: "ready_check"}, handler.req.Address)
	require.Equal(t, actionspec.TypeTool, handler.req.Type)
	require.True(t, handler.req.Config.RawEquals(input))
	require.Equal(t, env, handler.req.EnvVars)
	require.NotEmpty(t, handler.req.WorkDir)
	require.True(t, handler.workDirExisted)

	_, statErr := os.Stat(handler.req.WorkDir)
	require.True(t, os.IsNotExist(statErr), "temp work dir must be removed after Invoke")
}

func TestQC283AOneShotProbeToolPathsMatchContainerBinds(t *testing.T) {
	tool := probeTestGoSpec(t, "list_files")
	sandbox := sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"}
	compiler := &probeTestCompiler{targetOS: "linux", targetArch: "amd64", binDir: t.TempDir()}
	container := &probeTestContainerRunner{}
	container.fn = func(run actionruntime.ContainerRunRequest) (actionruntime.ContainerRunResult, error) {
		require.Equal(t, "/.nib/tools/list_files", run.Command[0])
		require.NotEmpty(t, run.ToolsDir)
		require.NotEmpty(t, run.ToolIPCDir)
		resultPath := run.Env[toolruntime.ToolResultPathEnv]
		require.True(t, strings.HasPrefix(resultPath, toolruntime.ContainerToolIPCDir+"/"), resultPath)
		args, err := sandboxruntime.BuildRunArgs(sandboxruntime.SessionMountLayout{
			Sandbox:          run.Sandbox,
			HostOS:           "linux",
			HostWorkspaceDir: run.HostWorkspaceDir,
			BundleDir:        run.BundleDir,
			ImportsDir:       run.ImportsDir,
			ToolsDir:         run.ToolsDir,
			ToolIPCDir:       run.ToolIPCDir,
			Entrypoint:       run.Command[0],
			Args:             run.Command[1:],
		})
		require.NoError(t, err)
		mounts := probeTestMountSources(t, args)
		require.Equal(t, run.ToolsDir, mounts["/.nib/tools"])
		require.Equal(t, run.ToolIPCDir, mounts["/.nib/tool-ipc"])
		hostResult := filepath.Join(run.ToolIPCDir, filepath.FromSlash(
			strings.TrimPrefix(resultPath, toolruntime.ContainerToolIPCDir+"/"),
		))
		require.NoError(t, os.WriteFile(hostResult, []byte(`{"accepted":true,"output":{"count":9}}`), 0o600))
		return actionruntime.ContainerRunResult{}, nil
	}
	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		Tools: func(id string) (plan.ToolSpec, bool) {
			if id != tool.ID {
				return plan.ToolSpec{}, false
			}
			return tool, true
		},
		Sandboxes: func(address string) (sandboxspec.SandboxConfig, bool) {
			if address != "sandbox.probe" {
				return sandboxspec.SandboxConfig{}, false
			}
			return sandbox, true
		},
		Compiler:     compiler,
		Container:    container,
		BundleDir:    t.TempDir(),
		ImportsDir:   t.TempDir(),
		WorkspaceDir: t.TempDir(),
		LookupEnv:    func(string) (string, bool) { return "", false },
	})
	require.NoError(t, err)

	result, err := runner.Invoke(context.Background(), ProbeInvocation{
		Address:        "trap.probe.check",
		TrapName:       "check",
		ToolID:         tool.ID,
		SandboxAddress: "sandbox.probe",
		Input:          cty.ObjectVal(map[string]cty.Value{"pattern": cty.StringVal(".go")}),
	})
	require.NoError(t, err)
	require.True(t, result.GetAttr("count").RawEquals(cty.NumberIntVal(9)))
}

func probeTestMountSources(t *testing.T, args []string) map[string]string {
	t.Helper()
	mounts := make(map[string]string)
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-v" {
			continue
		}
		parts := strings.Split(args[i+1], ":")
		require.Len(t, parts, 3, "unexpected volume flag %q", args[i+1])
		mounts[parts[1]] = parts[0]
	}
	return mounts
}

func TestActionToolProbeRunnerCleansTempDirOnError(t *testing.T) {
	boom := errors.New("tool failed")
	tempDirCalls := 0
	handler := &recordingActionHandler{typ: actionspec.TypeTool, err: boom}
	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		TempDir: func() (string, error) {
			tempDirCalls++
			return os.MkdirTemp("", "sofa-probe-test-*")
		},
		NewHandler: func(actionruntime.ToolActionBinding) actionruntime.Handler { return handler },
	})
	require.NoError(t, err)

	_, err = runner.Invoke(context.Background(), ProbeInvocation{
		Address:        "trap.probe.ready_check",
		ToolID:         "check_tool",
		SandboxAddress: "sandbox.work",
		Input:          cty.EmptyObjectVal,
	})
	require.ErrorIs(t, err, boom)
	require.Equal(t, 1, tempDirCalls)
	require.Equal(t, 1, handler.calls)
	require.NotEmpty(t, handler.req.WorkDir)
	_, statErr := os.Stat(handler.req.WorkDir)
	require.True(t, os.IsNotExist(statErr), "temp work dir must be removed on error")
}

func TestActionToolProbeRunnerRejectsBadHandlerType(t *testing.T) {
	handler := &recordingActionHandler{typ: actionspec.TypeGitPush}
	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		NewHandler: func(actionruntime.ToolActionBinding) actionruntime.Handler { return handler },
	})
	require.NoError(t, err)

	_, err = runner.Invoke(context.Background(), ProbeInvocation{
		ToolID: "check_tool",
		Input:  cty.EmptyObjectVal,
	})
	require.Error(t, err)
	require.Zero(t, handler.calls)
}

func TestActionToolProbeRunnerRequiresToolID(t *testing.T) {
	handlerCalled := false
	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		NewHandler: func(actionruntime.ToolActionBinding) actionruntime.Handler {
			handlerCalled = true
			return &recordingActionHandler{typ: actionspec.TypeTool}
		},
	})
	require.NoError(t, err)

	_, err = runner.Invoke(context.Background(), ProbeInvocation{
		Address: "trap.probe.ready_check",
		ToolID:  "   ",
		Input:   cty.EmptyObjectVal,
	})
	require.Error(t, err)
	require.False(t, handlerCalled)
}

func TestActionToolProbeRunnerTempDirFailure(t *testing.T) {
	boom := errors.New("no temp dir")
	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		TempDir: func() (string, error) { return "", boom },
		NewHandler: func(actionruntime.ToolActionBinding) actionruntime.Handler {
			return &recordingActionHandler{typ: actionspec.TypeTool}
		},
	})
	require.NoError(t, err)

	_, err = runner.Invoke(context.Background(), ProbeInvocation{
		ToolID: "check_tool",
		Input:  cty.EmptyObjectVal,
	})
	require.ErrorIs(t, err, boom)
}

// ---------------------------------------------------------------------------
// QC-001 — probe diagnostics never leak materialized env values
// ---------------------------------------------------------------------------

func TestProbeHandlerRedactsEnvValuesFromRunnerError(t *testing.T) {
	const secret = "sk-live-super-secret-value"
	boom := fmt.Errorf("tool failed while authenticating with %s", secret)

	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return cty.NilVal, boom
		}),
		LookupEnv: func(string) (string, bool) { return secret, true },
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
	})
	outcome, err := handler.Poll(context.Background(), PollRequest{Address: cfg.Address, Config: cfg})
	require.Error(t, err)
	require.NotContains(t, err.Error(), secret)
	require.Contains(t, err.Error(), probeRedactedValue)
	require.Contains(t, err.Error(), cfg.Address)
	// Scrubbing the text must not break error matching for the caller.
	require.ErrorIs(t, err, boom)
	require.NotEqual(t, PollWaiting, outcome.State)
}

func TestProbeHandlerRedactsShortEnvValuesFromRunnerError(t *testing.T) {
	// The reused tool handler skips values shorter than three bytes; the probe boundary
	// must not inherit that gap.
	const shortSecret = "ab"
	boom := fmt.Errorf("credential %s rejected", shortSecret)

	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return cty.NilVal, boom
		}),
		LookupEnv: func(string) (string, bool) { return shortSecret, true },
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
	})
	_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "credential "+shortSecret)
	require.ErrorIs(t, err, boom)
}

func TestProbeHandlerRedactsLastObservedForTimeoutDiagnostics(t *testing.T) {
	const secretStatus = "status-secret-7f3a"

	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return testProbeOutput(secretStatus, "token "+secretStatus+" seen", cty.NilVal), nil
		}),
		LookupEnv: func(string) (string, bool) { return secretStatus, true },
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
		cfg.PassOn = []string{secretStatus}
	})
	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.NoError(t, err)

	// Matching and the plan value keep the raw status; only diagnostics are scrubbed.
	require.Equal(t, PollPass, outcome.State)
	require.Equal(t, secretStatus, outcome.Output.GetAttr("outcome").AsString())
	require.Equal(t, probeRedactedValue, outcome.LastObserved)

	timeoutErr := PollTimeoutError(cfg.Address, time.Minute, outcome.LastObserved)
	require.ErrorIs(t, timeoutErr, ErrPollTimeout)
	require.NotContains(t, timeoutErr.Error(), secretStatus)
}

func TestProbeHandlerRedactsReworkDiagnostics(t *testing.T) {
	const secretStatus = "rework-secret-91bd"

	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return testProbeOutput(secretStatus, "failed: "+secretStatus, cty.NilVal), nil
		}),
		LookupEnv: func(string) (string, bool) { return secretStatus, true },
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
		cfg.Reworks = []trapspec.ReworkConfig{{Name: "fix", On: []string{secretStatus}}}
	})
	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.NoError(t, err)

	// Routing still uses the raw status even though every diagnostic field is scrubbed.
	require.Equal(t, PollRework, outcome.State)
	require.Equal(t, "fix", outcome.ReworkName)
	require.Equal(t, probeRedactedValue, outcome.ReworkOn)
	require.Equal(t, probeRedactedValue, outcome.LastObserved)
	require.NotContains(t, outcome.Summary, secretStatus)
	require.Contains(t, outcome.Summary, probeRedactedValue)
}

// ---------------------------------------------------------------------------
// QC-002 — keyed traps keep their authoritative label
// ---------------------------------------------------------------------------

func TestProbeHandlerPropagatesAuthoritativeTrapName(t *testing.T) {
	tests := []struct {
		name        string
		requestTrap string
		configName  string
		want        string
	}{
		{name: "request name wins", requestTrap: "from_request", configName: "from_config", want: "from_request"},
		{name: "config name fallback", requestTrap: "   ", configName: "from_config", want: "from_config"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var received ProbeInvocation
			handler, err := NewProbeHandler(ProbeHandlerOptions{
				Runner: probeRunnerFunc(func(_ context.Context, inv ProbeInvocation) (cty.Value, error) {
					received = inv
					return testProbeOutput("ready", "", cty.NilVal), nil
				}),
			})
			require.NoError(t, err)

			cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
				cfg.Name = tc.configName
			})
			_, err = handler.Poll(context.Background(), PollRequest{
				Address:  "trap.probe.ready_check[blue]",
				TrapName: tc.requestTrap,
				Config:   cfg,
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, received.TrapName)
		})
	}
}

func TestActionToolProbeRunnerUsesAuthoritativeTrapName(t *testing.T) {
	tests := []struct {
		name       string
		invocation ProbeInvocation
		want       string
	}{
		{
			name:       "authoritative label wins over a keyed address",
			invocation: ProbeInvocation{Address: "trap.probe.ready_check[blue]", TrapName: "ready_check"},
			want:       "ready_check",
		},
		{
			name:       "keyed address with a dotted key falls back to the label",
			invocation: ProbeInvocation{Address: "trap.probe.ready_check[blue.v2]"},
			want:       "ready_check",
		},
		{
			name:       "unkeyed address fallback",
			invocation: ProbeInvocation{Address: "trap.probe.ready_check"},
			want:       "ready_check",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := &recordingActionHandler{typ: actionspec.TypeTool}
			runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
				NewHandler: func(actionruntime.ToolActionBinding) actionruntime.Handler { return handler },
			})
			require.NoError(t, err)

			invocation := tc.invocation
			invocation.ToolID = "check_tool"
			invocation.Input = cty.EmptyObjectVal
			_, err = runner.Invoke(context.Background(), invocation)
			require.NoError(t, err)
			require.Equal(t, actionspec.TypeTool, handler.req.Address.Type)
			require.Equal(t, tc.want, handler.req.Address.Name)
		})
	}
}

// ---------------------------------------------------------------------------
// QC-003 — FR-004 input contract through Poll
// ---------------------------------------------------------------------------

func TestProbeHandlerInputContract(t *testing.T) {
	objectInput := cty.ObjectVal(map[string]cty.Value{"target": cty.StringVal("main")})
	mapInput := cty.MapVal(map[string]cty.Value{"target": cty.StringVal("main")})

	tests := []struct {
		name    string
		input   cty.Value
		want    cty.Value
		wantErr bool
	}{
		{name: "nil input normalizes to empty object", input: cty.NilVal, want: cty.EmptyObjectVal},
		{name: "null object normalizes to empty object", input: cty.NullVal(cty.EmptyObject), want: cty.EmptyObjectVal},
		{name: "null dynamic normalizes to empty object", input: cty.NullVal(cty.DynamicPseudoType), want: cty.EmptyObjectVal},
		{name: "object passes through unchanged", input: objectInput, want: objectInput},
		{name: "map converts to the equivalent object", input: mapInput, want: objectInput},
		{name: "string rejected", input: cty.StringVal("nope"), wantErr: true},
		{name: "number rejected", input: cty.NumberIntVal(1), wantErr: true},
		{name: "list rejected", input: cty.ListVal([]cty.Value{cty.StringVal("x")}), wantErr: true},
		{name: "partially unknown object rejected", input: cty.ObjectVal(map[string]cty.Value{
			"target": cty.UnknownVal(cty.String),
		}), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var received ProbeInvocation
			handler, err := NewProbeHandler(ProbeHandlerOptions{
				Runner: probeRunnerFunc(func(_ context.Context, inv ProbeInvocation) (cty.Value, error) {
					calls++
					received = inv
					return testProbeOutput("ready", "", cty.NilVal), nil
				}),
			})
			require.NoError(t, err)

			cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
				cfg.Input = tc.input
			})
			before := cfg

			outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
			if tc.wantErr {
				require.Error(t, err)
				require.Zero(t, calls, "invalid input must be rejected before invoking the runner")
				require.NotEqual(t, PollWaiting, outcome.State)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, calls)
				require.True(t, received.Input.Type().IsObjectType())
				require.True(t, received.Input.RawEquals(tc.want),
					"normalized input = %#v, want %#v", received.Input, tc.want)
			}
			require.Equal(t, before, cfg, "Poll must never mutate the caller config")
		})
	}
}

// ---------------------------------------------------------------------------
// QC-004 — the real `action "tool"` adapter path
// ---------------------------------------------------------------------------

func TestActionToolProbeRunnerUsesDefaultToolHandler(t *testing.T) {
	tool := probeTestGoSpec(t, "check_tool")
	compiler := &probeTestCompiler{
		targetOS:   goruntime.GOOS,
		targetArch: goruntime.GOARCH,
		binDir:     t.TempDir(),
	}
	engine := &probeTestHostEngine{}

	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		Tools: func(toolID string) (plan.ToolSpec, bool) {
			if toolID != tool.ID {
				return plan.ToolSpec{}, false
			}
			return tool, true
		},
		Sandboxes: func(address string) (sandboxspec.SandboxConfig, bool) {
			if address != "sandbox.work" {
				return sandboxspec.SandboxConfig{}, false
			}
			return sandboxspec.SandboxConfig{Runtime: "host", Network: "host"}, true
		},
		Compiler:   compiler,
		HostEngine: engine,
		BundleDir:  t.TempDir(),
		ImportsDir: t.TempDir(),
		LookupEnv:  func(string) (string, bool) { return "", false },
		AllowHost:  true,
	})
	require.NoError(t, err)

	input := cty.ObjectVal(map[string]cty.Value{"pattern": cty.StringVal(".go")})
	env := map[string]string{"TOKEN": "materialized-secret"}
	output, err := runner.Invoke(context.Background(), ProbeInvocation{
		Address:        "trap.probe.ready_check[blue]",
		TrapName:       "ready_check",
		ToolID:         tool.ID,
		SandboxAddress: "sandbox.work",
		Input:          input,
		Env:            env,
	})
	require.NoError(t, err)
	require.True(t, output.RawEquals(cty.ObjectVal(map[string]cty.Value{
		"count": cty.NumberIntVal(1),
	})))

	require.Len(t, compiler.calls, 1)
	require.Equal(t, tool.ID, compiler.calls[0].ID)

	calls := engine.snapshot()
	require.Len(t, calls, 1)
	require.NotEmpty(t, calls[0].workDir)
	require.Equal(t, env, probeTestStripResultPath(t, calls[0].env),
		"the probe env must be forwarded verbatim apart from the reserved out-of-band result path")
	_, statErr := os.Stat(calls[0].workDir)
	require.True(t, os.IsNotExist(statErr), "temp work dir must be removed after Invoke")
}

func TestActionToolProbeRunnerToolHandlerOptionsForwarding(t *testing.T) {
	compiler := &probeTestCompiler{
		targetOS:   goruntime.GOOS,
		targetArch: goruntime.GOARCH,
		binDir:     t.TempDir(),
	}
	engine := &probeTestHostEngine{}
	tools := func(string) (plan.ToolSpec, bool) { return plan.ToolSpec{}, false }
	sandboxes := func(string) (sandboxspec.SandboxConfig, bool) {
		return sandboxspec.SandboxConfig{}, false
	}
	lookupEnv := func(string) (string, bool) { return "", false }

	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		Tools:        tools,
		Sandboxes:    sandboxes,
		Compiler:     compiler,
		HostEngine:   engine,
		BundleDir:    "bundle",
		ImportsDir:   "imports",
		WorkspaceDir: "workspace",
		SkillDirs:    []string{"skill-a", "skill-b"},
		LookupEnv:    lookupEnv,
		AllowHost:    true,
	})
	require.NoError(t, err)

	addr := actionruntime.ActionAddress{Type: actionspec.TypeTool, Name: "ready_check"}
	binding := actionruntime.ToolActionBinding{
		ToolID:         "check_tool",
		SandboxAddress: "sandbox.work",
	}
	opts := runner.toolHandlerOptions(addr, binding)

	require.NotNil(t, opts.Binding)
	got, ok := opts.Binding(addr)
	require.True(t, ok, "the binding closure must accept the planned action address")
	require.Equal(t, binding, got)
	_, ok = opts.Binding(actionruntime.ActionAddress{Type: actionspec.TypeTool, Name: "other"})
	require.False(t, ok, "the binding closure must reject other action addresses")

	require.Same(t, compiler, opts.Compiler)
	require.Same(t, engine, opts.HostEngine)
	require.Nil(t, opts.Container)
	require.Equal(t, "bundle", opts.BundleDir)
	require.Equal(t, "imports", opts.ImportsDir)
	require.Equal(t, "workspace", opts.WorkspaceDir)
	require.Equal(t, []string{"skill-a", "skill-b"}, opts.SkillDirs)
	require.True(t, opts.AllowHost)

	require.NotNil(t, opts.Tools)
	_, ok = opts.Tools("missing")
	require.False(t, ok)
	require.NotNil(t, opts.Sandboxes)
	_, ok = opts.Sandboxes("missing")
	require.False(t, ok)
	require.NotNil(t, opts.LookupEnv)
	_, ok = opts.LookupEnv("PATH")
	require.False(t, ok)
}

func TestActionToolProbeRunnerDefaultHandlerErrorWrapsAddress(t *testing.T) {
	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		Tools: func(string) (plan.ToolSpec, bool) { return plan.ToolSpec{}, false },
	})
	require.NoError(t, err)

	_, err = runner.Invoke(context.Background(), ProbeInvocation{
		Address:  "trap.probe.ready_check",
		TrapName: "ready_check",
		ToolID:   "check_tool",
		Input:    cty.EmptyObjectVal,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "trap.probe.ready_check")
	require.Contains(t, err.Error(), "check_tool")
}

// ---------------------------------------------------------------------------
// QC-006 — diagnostics stay clean when the runner echoes a padded env value
// ---------------------------------------------------------------------------

func TestProbeHandlerRedactsPaddedEnvValueEchoedAsStatus(t *testing.T) {
	const body = "padded-credential-4ab1"
	padded := "  " + body + "  "

	var received ProbeInvocation
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(_ context.Context, inv ProbeInvocation) (cty.Value, error) {
			received = inv
			return testProbeOutput(padded, "", cty.NilVal), nil
		}),
		LookupEnv: func(string) (string, bool) { return padded, true },
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
	})
	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.NoError(t, err)

	// resolveProbeEnv forwards the declared value verbatim, padding included.
	require.Equal(t, padded, received.Env["TOKEN"])
	// The echo is trimmed to the credential body, so only the trimmed spelling can match.
	require.Equal(t, PollWaiting, outcome.State)
	require.NotContains(t, outcome.LastObserved, body)
	require.NotEmpty(t, outcome.LastObserved)

	timeoutErr := PollTimeoutError(cfg.Address, time.Minute, outcome.LastObserved)
	require.ErrorIs(t, timeoutErr, ErrPollTimeout)
	require.NotContains(t, timeoutErr.Error(), body)
}

func TestProbeHandlerRedactsPaddedEnvValueEchoedAsReworkSummary(t *testing.T) {
	const body = "padded-summary-9ce2"
	padded := "\t" + body + " \n"

	tests := []struct {
		name    string
		summary string
	}{
		{name: "verbatim padding", summary: padded},
		{name: "padded inside a message", summary: "rejected " + padded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler, err := NewProbeHandler(ProbeHandlerOptions{
				Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
					return testProbeOutput("failing", tc.summary, cty.NilVal), nil
				}),
				LookupEnv: func(string) (string, bool) { return padded, true },
			})
			require.NoError(t, err)

			cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
				cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
				cfg.Reworks = []trapspec.ReworkConfig{{Name: "fix", On: []string{"failing"}}}
			})
			outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
			require.NoError(t, err)

			require.Equal(t, PollRework, outcome.State)
			require.Equal(t, "fix", outcome.ReworkName)
			require.Equal(t, "failing", outcome.ReworkOn)
			require.NotContains(t, outcome.Summary, body)
			require.Contains(t, outcome.Summary, probeRedactedValue)
		})
	}
}

// ---------------------------------------------------------------------------
// QC-007 — diagnostics stay clean when the typed tool output path normalises
// Unicoded env values to NFC before the probe sees them
// ---------------------------------------------------------------------------

// probeDecomposedSecret is a synthetic credential in decomposed Unicode form. The typed
// tool output path decodes with ctyjson.Unmarshal, and cty.StringVal only ever produces the
// NFC-composed spelling, so a redactor keyed on the raw bytes alone cannot match an echo.
const (
	probeDecomposedSecret = "cafe\u0301-token-7d21"
	probeComposedSecret   = "caf\u00e9-token-7d21"
)

func requireProbeSecretAbsent(t *testing.T, text string) {
	t.Helper()
	require.NotContains(t, text, probeComposedSecret, "NFC spelling of the credential leaked")
	require.NotContains(t, text, probeDecomposedSecret, "raw spelling of the credential leaked")
}

func TestProbeNormalizationFixtureIsMeaningful(t *testing.T) {
	require.NotEqual(t, probeDecomposedSecret, probeComposedSecret)
	require.Equal(t, probeComposedSecret, cty.NormalizeString(probeDecomposedSecret))
	require.Equal(t, probeComposedSecret, cty.StringVal(probeDecomposedSecret).AsString())
}

func TestProbeHandlerRedactsNormalizedEnvValueEchoedAsStatus(t *testing.T) {
	var received ProbeInvocation
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(_ context.Context, inv ProbeInvocation) (cty.Value, error) {
			received = inv
			// A real tool round-trips through ctyjson.Unmarshal, which composes to NFC.
			return testProbeOutput(probeDecomposedSecret, "", cty.NilVal), nil
		}),
		LookupEnv: func(string) (string, bool) { return probeDecomposedSecret, true },
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
	})
	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.NoError(t, err)

	// The original bytes are forwarded to the tool untouched.
	require.Equal(t, probeDecomposedSecret, received.Env["TOKEN"])
	require.Equal(t, PollWaiting, outcome.State)
	require.NotEmpty(t, outcome.LastObserved)
	requireProbeSecretAbsent(t, outcome.LastObserved)

	timeoutErr := PollTimeoutError(cfg.Address, time.Minute, outcome.LastObserved)
	require.ErrorIs(t, timeoutErr, ErrPollTimeout)
	requireProbeSecretAbsent(t, timeoutErr.Error())
}

func TestProbeHandlerRedactsNormalizedEnvValueEchoedAsReworkSummary(t *testing.T) {
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return testProbeOutput("failing", "rejected "+probeDecomposedSecret, cty.NilVal), nil
		}),
		LookupEnv: func(string) (string, bool) { return probeDecomposedSecret, true },
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
		cfg.Reworks = []trapspec.ReworkConfig{{Name: "fix", On: []string{"failing"}}}
	})
	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.NoError(t, err)

	require.Equal(t, PollRework, outcome.State)
	require.Equal(t, "fix", outcome.ReworkName)
	require.Equal(t, "failing", outcome.ReworkOn)
	require.Contains(t, outcome.Summary, probeRedactedValue)
	requireProbeSecretAbsent(t, outcome.Summary)
	requireProbeSecretAbsent(t, outcome.LastObserved)
}

func TestProbeHandlerRedactsNormalizedEnvValueInRunnerError(t *testing.T) {
	cause := errors.New("probe tool exploded")
	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner: probeRunnerFunc(func(context.Context, ProbeInvocation) (cty.Value, error) {
			return cty.NilVal, fmt.Errorf("echo %s: %w", probeComposedSecret, cause)
		}),
		LookupEnv: func(string) (string, bool) { return probeDecomposedSecret, true },
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
	})
	_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.Error(t, err)
	require.ErrorIs(t, err, cause)
	require.Contains(t, err.Error(), cfg.Address)
	requireProbeSecretAbsent(t, err.Error())
}

// ---------------------------------------------------------------------------
// QC-008 — typed tool-output rejection is classified and sanitised at the
// probe boundary instead of surfacing the decoder's payload-derived message
// ---------------------------------------------------------------------------

// probeMalformedOutputEngine answers every host dispatch with a fixed stdout so the reused
// typed tool handler performs its real `ctyjson.Unmarshal` decode.
type probeMalformedOutputEngine struct{ stdout string }

func (e *probeMalformedOutputEngine) DetectPlatform(context.Context) (sandboxruntime.Platform, error) {
	return sandboxruntime.Platform{OS: goruntime.GOOS, Arch: goruntime.GOARCH}, nil
}

func (e *probeMalformedOutputEngine) Exec(
	context.Context, string, string, []string, map[string]string, io.Reader,
) (sandboxruntime.ExecResult, error) {
	return sandboxruntime.ExecResult{Stdout: e.stdout}, nil
}

func (e *probeMalformedOutputEngine) RunGatekeepers(
	context.Context, sandboxruntime.GatekeeperRunSpec, []workerspec.GatekeeperConfig,
) (*sandboxruntime.GatekeeperFailure, error) {
	return nil, nil
}

func (e *probeMalformedOutputEngine) StartManagedContainer(context.Context, sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	return sandboxruntime.ManagedContainerHandle{}, errors.New("managed containers are not supported by the fake host engine")
}

func (e *probeMalformedOutputEngine) ReapProcesses(context.Context, string) error { return nil }

func (e *probeMalformedOutputEngine) StopManagedContainer(context.Context, string) error { return nil }

// newProbeRealToolRunner wires ActionToolProbeRunner to the real `action "tool"` handler
// for tool `check_tool` / sandbox `sandbox.work`.
func newProbeRealToolRunner(t *testing.T, engine sandboxruntime.Engine) *ActionToolProbeRunner {
	t.Helper()
	return newProbeRealToolRunnerForTool(t, probeTestGoSpec(t, "check_tool"), engine)
}

// newProbeRealToolRunnerForTool wires ActionToolProbeRunner to the real `action "tool"`
// handler for an arbitrary tool spec served from sandbox `sandbox.work`.
func newProbeRealToolRunnerForTool(
	t *testing.T,
	tool plan.ToolSpec,
	engine sandboxruntime.Engine,
) *ActionToolProbeRunner {
	t.Helper()
	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		Tools: func(toolID string) (plan.ToolSpec, bool) {
			if toolID != tool.ID {
				return plan.ToolSpec{}, false
			}
			return tool, true
		},
		Sandboxes: func(address string) (sandboxspec.SandboxConfig, bool) {
			if address != "sandbox.work" {
				return sandboxspec.SandboxConfig{}, false
			}
			return sandboxspec.SandboxConfig{Runtime: "host", Network: "host"}, true
		},
		Compiler: &probeTestCompiler{
			targetOS:   goruntime.GOOS,
			targetArch: goruntime.GOARCH,
			binDir:     t.TempDir(),
		},
		HostEngine: engine,
		BundleDir:  t.TempDir(),
		ImportsDir: t.TempDir(),
		LookupEnv:  func(string) (string, bool) { return "", false },
		AllowHost:  true,
	})
	require.NoError(t, err)
	return runner
}

func TestProbeHandlerRejectsMalformedTypedToolOutput(t *testing.T) {
	const (
		payloadKey   = "unexpected_payload_key"
		payloadValue = "do-not-leak-8f2c"
	)
	engine := &probeMalformedOutputEngine{stdout: fmt.Sprintf(
		`{"accepted":true,"output":{"count":1,%q:%q}}`, payloadKey, payloadValue,
	)}

	handler, err := NewProbeHandler(ProbeHandlerOptions{Runner: newProbeRealToolRunner(t, engine)})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.Input = cty.ObjectVal(map[string]cty.Value{"pattern": cty.StringVal(".go")})
	})
	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})

	require.Error(t, err)
	require.ErrorIs(t, err, ErrProbeOutput,
		"a typed tool-output rejection is an output-contract violation")
	require.NotEqual(t, PollWaiting, outcome.State, "an output violation must never become WAITING")

	require.Contains(t, err.Error(), cfg.Address)
	require.Contains(t, err.Error(), "check_tool")
	require.NotContains(t, err.Error(), payloadKey, "decoder attribute names must not leak")
	require.NotContains(t, err.Error(), payloadValue, "payload values must not leak")
	require.NotContains(t, err.Error(), "output type mismatch", "decoder text must not be rendered")
}

func TestProbeHandlerSanitizesToolInvocationFailureText(t *testing.T) {
	const payloadText = "payload-only-text-3a71"
	sentinel := errors.New("container transport failed")

	runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
		NewHandler: func(actionruntime.ToolActionBinding) actionruntime.Handler {
			return &recordingActionHandler{
				typ: actionspec.TypeTool,
				err: fmt.Errorf("%s: %w", payloadText, sentinel),
			}
		},
	})
	require.NoError(t, err)
	handler, err := NewProbeHandler(ProbeHandlerOptions{Runner: runner})
	require.NoError(t, err)

	cfg := testProbeConfig(nil)
	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})

	require.Error(t, err)
	require.ErrorIs(t, err, sentinel, "the underlying cause must stay reachable")
	require.NotErrorIs(t, err, ErrProbeOutput,
		"a non-output failure must not be reclassified as an output violation")
	require.NotEqual(t, PollWaiting, outcome.State)
	require.Contains(t, err.Error(), cfg.Address)
	require.Contains(t, err.Error(), "check_tool")
	require.NotContains(t, err.Error(), payloadText,
		"handler-supplied text may carry payload content and must not be rendered")
}

func TestProbeToolFailureClassification(t *testing.T) {
	const payload = "payload-attribute-name-b31f"

	// Every cause mirrors the exact composition the frozen layers produce: the handler's
	// `action <addr> tool "<id>" failed: <executor message>` wrapper in front of the
	// executor's own prefix. Tool-authored stderr can only ever follow an
	// `exited with code <n>: ` / `execution error: ` prefix, which is exactly what the
	// collision cases below imitate.
	const handlerPrefix = `action action.tool.ready_check tool "check_tool" failed: `
	mismatch := "output type mismatch: unsupported attribute " + strconv.Quote(payload)

	tests := []struct {
		name    string
		cause   error
		output  bool
		details string
	}{
		{
			name:    "go typed decode mismatch is an output violation",
			cause:   errors.New(handlerPrefix + "go_tool check_tool " + mismatch),
			output:  true,
			details: "returned malformed output",
		},
		{
			name:    "external typed decode mismatch is an output violation",
			cause:   errors.New(handlerPrefix + "external_tool check_tool " + mismatch),
			output:  true,
			details: "returned malformed output",
		},
		{
			name:    "handler output-type check is an output violation",
			cause:   errors.New(`action action.tool.ready_check: tool "check_tool" returned invalid output type`),
			output:  true,
			details: "returned malformed output",
		},
		{
			name: "nonzero exit whose stderr imitates the marker is not an output violation",
			cause: errors.New(
				handlerPrefix + "go_tool check_tool exited with code 2: go_tool check_tool " + mismatch,
			),
			details: "invocation failed",
		},
		{
			name: "execution error whose message imitates the marker is not an output violation",
			cause: errors.New(
				handlerPrefix + "external_tool check_tool execution error: boom (go_tool check_tool " + mismatch + ")",
			),
			details: "invocation failed",
		},
		{
			name: "stderr imitating the whole wrapper cannot shift the classification",
			cause: errors.New(
				handlerPrefix + "go_tool check_tool exited with code 2: " + handlerPrefix + "go_tool check_tool " + mismatch,
			),
			details: "invocation failed",
		},
		{
			name:    "plain transport failure is not an output violation",
			cause:   errors.New(handlerPrefix + "go_tool check_tool execution error: " + payload),
			details: "invocation failed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner, err := NewActionToolProbeRunner(ActionToolProbeRunnerOptions{
				NewHandler: func(actionruntime.ToolActionBinding) actionruntime.Handler {
					return &recordingActionHandler{typ: actionspec.TypeTool, err: tc.cause}
				},
			})
			require.NoError(t, err)

			_, err = runner.Invoke(context.Background(), ProbeInvocation{
				Address:  "trap.probe.ready_check",
				TrapName: "ready_check",
				ToolID:   "check_tool",
				Input:    cty.EmptyObjectVal,
			})
			require.Error(t, err)
			require.Equal(t, tc.output, errors.Is(err, ErrProbeOutput))
			require.Contains(t, err.Error(), "trap.probe.ready_check")
			require.Contains(t, err.Error(), "check_tool")
			require.Contains(t, err.Error(), tc.details)
			require.NotContains(t, err.Error(), payload)
			require.ErrorIs(t, err, tc.cause, "the original cause must stay reachable")
		})
	}
}

// ---------------------------------------------------------------------------
// QC-009 — a nonzero exit / execution failure whose diagnostics imitate the
// typed-output marker must stay an ordinary invocation error
// ---------------------------------------------------------------------------

// probeScriptedEngine answers every host dispatch with a fixed result or error.
type probeScriptedEngine struct {
	result sandboxruntime.ExecResult
	err    error
}

func (e *probeScriptedEngine) DetectPlatform(context.Context) (sandboxruntime.Platform, error) {
	return sandboxruntime.Platform{OS: goruntime.GOOS, Arch: goruntime.GOARCH}, nil
}

func (e *probeScriptedEngine) Exec(
	context.Context, string, string, []string, map[string]string, io.Reader,
) (sandboxruntime.ExecResult, error) {
	return e.result, e.err
}

func (e *probeScriptedEngine) RunGatekeepers(
	context.Context, sandboxruntime.GatekeeperRunSpec, []workerspec.GatekeeperConfig,
) (*sandboxruntime.GatekeeperFailure, error) {
	return nil, nil
}

func (e *probeScriptedEngine) StartManagedContainer(context.Context, sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	return sandboxruntime.ManagedContainerHandle{}, errors.New("managed containers are not supported by the fake host engine")
}

func (e *probeScriptedEngine) ReapProcesses(context.Context, string) error { return nil }

func (e *probeScriptedEngine) StopManagedContainer(context.Context, string) error { return nil }

func TestProbeHandlerDoesNotClassifySpoofedOutputMarkerAsOutputViolation(t *testing.T) {
	const (
		payloadKey   = "unexpected_payload_key"
		payloadValue = "do-not-leak-5b93"
	)
	spoofs := []struct {
		label string
		spoof string
	}{
		{
			label: "typed decode marker",
			spoof: fmt.Sprintf(
				`go_tool check_tool output type mismatch: unsupported attribute %q`, payloadKey,
			),
		},
		{
			label: "go response parse marker",
			spoof: fmt.Sprintf(
				`go_tool check_tool invalid response: unsupported attribute %q`, payloadKey,
			),
		},
		{
			label: "external response parse marker",
			spoof: fmt.Sprintf(
				`external_tool check_tool invalid JSON stdout: unsupported attribute %q`, payloadKey,
			),
		},
	}

	tests := []struct {
		name   string
		engine func(spoof string) *probeScriptedEngine
	}{
		{
			name: "nonzero exit whose stderr imitates the marker",
			engine: func(spoof string) *probeScriptedEngine {
				return &probeScriptedEngine{
					result: sandboxruntime.ExecResult{ExitCode: 2, Stderr: spoof},
				}
			},
		},
		{
			name: "execution failure whose message imitates the marker",
			engine: func(spoof string) *probeScriptedEngine {
				return &probeScriptedEngine{
					err: errors.New("container runtime unavailable: " + spoof),
				}
			},
		},
		{
			name: "nonzero exit whose stderr imitates the whole handler wrapper",
			engine: func(spoof string) *probeScriptedEngine {
				return &probeScriptedEngine{result: sandboxruntime.ExecResult{
					ExitCode: 2,
					Stderr: fmt.Sprintf(
						`action action.tool.ready_check tool "check_tool" failed: %s`, spoof,
					),
				}}
			},
		},
	}
	for _, sc := range spoofs {
		for _, tc := range tests {
			t.Run(sc.label+"/"+tc.name, func(t *testing.T) {
				handler, err := NewProbeHandler(ProbeHandlerOptions{
					Runner: newProbeRealToolRunner(t, tc.engine(sc.spoof)),
				})
				require.NoError(t, err)

				cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
					cfg.Input = cty.ObjectVal(map[string]cty.Value{"pattern": cty.StringVal(".go")})
				})
				outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})

				require.Error(t, err)
				require.NotErrorIs(t, err, ErrProbeOutput,
					"a command failure must stay an ordinary invocation error so 052c keeps polling")
				require.NotEqual(t, PollWaiting, outcome.State)
				require.Contains(t, err.Error(), cfg.Address)
				require.Contains(t, err.Error(), "check_tool")
				require.NotContains(t, err.Error(), payloadKey)
				require.NotContains(t, err.Error(), payloadValue)
				require.NotContains(t, err.Error(), sc.spoof)
			})
		}
	}
}

func TestProbeHandlerStillClassifiesGenuineTypedOutputMismatch(t *testing.T) {
	const payloadKey = "unexpected_payload_key"
	engine := &probeScriptedEngine{result: sandboxruntime.ExecResult{
		Stdout: fmt.Sprintf(`{"accepted":true,"output":{"count":1,%q:",v"}}`, payloadKey),
	}}

	handler, err := NewProbeHandler(ProbeHandlerOptions{Runner: newProbeRealToolRunner(t, engine)})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.Input = cty.ObjectVal(map[string]cty.Value{"pattern": cty.StringVal(".go")})
	})
	_, err = handler.Poll(context.Background(), PollRequest{Config: cfg})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrProbeOutput)
	require.NotContains(t, err.Error(), payloadKey)
}

// ---------------------------------------------------------------------------
// QC-010 — the handler redacts materialized env values from its own message, so
// a declared value that overlaps the output marker must not defeat
// classification. The rendered diagnostic stays sanitized either way.
// ---------------------------------------------------------------------------

func TestProbeHandlerClassifiesTypedOutputMismatchWhenEnvValueOverlapsMarker(t *testing.T) {
	const (
		secretValue  = "mismatch"
		payloadKey   = "unexpected_payload_key"
		payloadValue = "do-not-leak-c47e"
	)
	engine := &probeScriptedEngine{result: sandboxruntime.ExecResult{
		Stdout: fmt.Sprintf(
			`{"accepted":true,"output":{"count":1,%q:%q}}`, payloadKey, payloadValue,
		),
	}}

	handler, err := NewProbeHandler(ProbeHandlerOptions{
		Runner:    newProbeRealToolRunner(t, engine),
		LookupEnv: func(string) (string, bool) { return secretValue, true },
	})
	require.NoError(t, err)

	cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
		cfg.Input = cty.ObjectVal(map[string]cty.Value{"pattern": cty.StringVal(".go")})
		cfg.EnvRefs = map[string]string{"TOKEN": "HOST_TOKEN"}
	})
	outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})

	require.Error(t, err)
	require.ErrorIs(t, err, ErrProbeOutput,
		"handler redaction of an overlapping env value must not lose the output classification")
	require.NotEqual(t, PollWaiting, outcome.State, "an output violation must never become WAITING")

	// Prove the fixture exercised the redaction path: the underlying handler message has the
	// marker rewritten, which is exactly what defeated the old anchored regex.
	var toolFailure *probeToolFailureError
	require.ErrorAs(t, err, &toolFailure)
	require.Contains(t, toolFailure.Unwrap().Error(), "[REDACTED]",
		"the handler must have redacted the overlapping value out of its own message")
	require.NotContains(t, toolFailure.Unwrap().Error(), "output type mismatch:",
		"the marker must have been rewritten by the handler's redaction")

	require.Contains(t, err.Error(), cfg.Address)
	require.Contains(t, err.Error(), "check_tool")
	require.NotContains(t, err.Error(), secretValue, "the declared secret must never leak")
	require.NotContains(t, err.Error(), payloadKey)
	require.NotContains(t, err.Error(), payloadValue)
}

// ---------------------------------------------------------------------------
// QC-011 — a successful tool process whose response cannot be decoded violates
// the output contract too. These failures surface before typed decoding as the
// executor's `invalid response:` / `invalid JSON stdout:` prefixes and must be
// classified without swallowing genuine command failures (QC-009).
// ---------------------------------------------------------------------------

func TestProbeHandlerClassifiesMalformedSuccessfulToolResponse(t *testing.T) {
	const payloadText = "not-json-payload-9a13"

	tests := []struct {
		name   string
		tool   plan.ToolSpec
		stdout string
	}{
		{
			name:   "go tool success response is not valid JSON",
			tool:   probeTestGoSpec(t, "check_tool"),
			stdout: `{"accepted":true,` + payloadText,
		},
		{
			name:   "external tool success stdout is not valid JSON",
			tool:   probeTestExternalSpec(t, "check_tool"),
			stdout: payloadText,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			engine := &probeScriptedEngine{result: sandboxruntime.ExecResult{Stdout: tc.stdout}}

			handler, err := NewProbeHandler(ProbeHandlerOptions{
				Runner: newProbeRealToolRunnerForTool(t, tc.tool, engine),
			})
			require.NoError(t, err)

			cfg := testProbeConfig(func(cfg *trapspec.TrapConfig) {
				cfg.Input = cty.ObjectVal(map[string]cty.Value{"pattern": cty.StringVal(".go")})
			})
			outcome, err := handler.Poll(context.Background(), PollRequest{Config: cfg})

			require.Error(t, err)
			require.ErrorIs(t, err, ErrProbeOutput,
				"an undecodable successful-process response is an output-contract violation")
			require.NotEqual(t, PollWaiting, outcome.State)

			require.Contains(t, err.Error(), cfg.Address)
			require.Contains(t, err.Error(), "check_tool")
			require.NotContains(t, err.Error(), payloadText, "parser detail must not leak")
			require.NotContains(t, err.Error(), "invalid response")
			require.NotContains(t, err.Error(), "invalid JSON stdout")
		})
	}
}

// probeTestStripResultPath returns the probe env minus the runtime-reserved out-of-band
// result channel, asserting the channel is a well-formed per-call result file.
func probeTestStripResultPath(t *testing.T, env map[string]string) map[string]string {
	t.Helper()
	path, ok := env[toolruntime.ToolResultPathEnv]
	require.True(t, ok, "probe tool env must carry %s", toolruntime.ToolResultPathEnv)
	require.Equal(t, "result.json", filepath.Base(path))
	stripped := make(map[string]string, len(env))
	for key, value := range env {
		if key == toolruntime.ToolResultPathEnv {
			continue
		}
		stripped[key] = value
	}
	return stripped
}
