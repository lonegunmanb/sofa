package process

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func TestProcessExecutorHandshakeRoutesExecutionsAndCleansUp(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	socketDir := filepath.Join(t.TempDir(), "sockets")
	pidFile := filepath.Join(t.TempDir(), "plugin.pid")
	plugin := helperPluginConfig(t, "helper", map[string]string{
		helperExecutorsEnv: " z.exec, a.exec,z.exec, ",
		helperPIDFileEnv:   pidFile,
	})
	pe, err := New(Config{Plugins: []PluginConfig{plugin}, SocketDir: socketDir, ShutdownTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	require.NoError(t, pe.Start(ctx))

	assert.Equal(t, []string{"a.exec", "z.exec"}, pe.SupportedExecutors())
	_, ok := pe.Lookup("a.exec")
	assert.True(t, ok)
	_, ok = pe.Lookup("missing.exec")
	assert.False(t, ok)

	outcome, err := pe.Execute(ctx, helperTask(helperPayload{Mode: "ok", OutcomeDigest: "done"}, "a.exec"), nil)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	assert.Equal(t, "done", outcome.OutcomeDigest)
	assert.False(t, outcome.FinishedAt.IsZero())

	pid := readPIDFile(t, pidFile)
	require.NoError(t, pe.Close(ctx))
	assertProcessGone(t, pid)
	assertSocketDirEmpty(t, socketDir)
	require.NoError(t, pe.Close(ctx), "Close must be idempotent")
	assert.Empty(t, pe.SupportedExecutors())
}

func TestProcessExecutorKeepsSurvivingPluginsWhenOneFails(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pidFile := filepath.Join(t.TempDir(), "survivor.pid")
	missing := PluginConfig{
		Name:             "missing",
		Command:          filepath.Join(t.TempDir(), "does-not-exist"),
		HandshakeTimeout: 200 * time.Millisecond,
	}
	survivor := helperPluginConfig(t, "survivor", map[string]string{helperPIDFileEnv: pidFile})
	pe, err := New(Config{Plugins: []PluginConfig{missing, survivor}, ShutdownTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	defer func() { _ = pe.Close(context.Background()) }()

	startErr := pe.Start(ctx)
	require.Error(t, startErr)
	assert.Contains(t, startErr.Error(), "missing")
	assert.Equal(t, []string{"sofa.worker.v1"}, pe.SupportedExecutors())
	outcome, err := pe.Execute(ctx, helperTask(helperPayload{Mode: "ok"}, "sofa.worker.v1"), nil)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
}

func TestProcessExecutorExcludesFailedPluginsAndReaps(t *testing.T) {
	cases := []struct {
		name             string
		buildConfig      func(t *testing.T, pidFile string) PluginConfig
		expectPID        bool
		expectErrCheck   func(t *testing.T, err error)
		handshakeTimeout time.Duration
	}{
		{
			name: "startup failure",
			buildConfig: func(t *testing.T, _ string) PluginConfig {
				return PluginConfig{Name: "missing", Command: filepath.Join(t.TempDir(), "missing-plugin")}
			},
		},
		{
			name: "handshake error",
			buildConfig: func(t *testing.T, pidFile string) PluginConfig {
				return helperPluginConfig(t, "handshake-error", map[string]string{
					helperHandshakeEnv: "error", helperPIDFileEnv: pidFile,
				})
			},
			expectPID: true,
		},
		{
			name: "handshake timeout",
			buildConfig: func(t *testing.T, pidFile string) PluginConfig {
				cfg := helperPluginConfig(t, "handshake-hang", map[string]string{
					helperHandshakeEnv: "hang", helperPIDFileEnv: pidFile,
				})
				cfg.HandshakeTimeout = 150 * time.Millisecond
				return cfg
			},
			expectPID:        true,
			handshakeTimeout: 150 * time.Millisecond,
			expectErrCheck: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, context.DeadlineExceeded)
			},
		},
		{
			name: "empty executor list",
			buildConfig: func(t *testing.T, pidFile string) PluginConfig {
				return helperPluginConfig(t, "empty-list", map[string]string{
					helperExecutorsEnv: "", helperPIDFileEnv: pidFile,
				})
			},
			expectPID: true,
		},
		{
			name: "invalid protocol version",
			buildConfig: func(t *testing.T, pidFile string) PluginConfig {
				return helperPluginConfig(t, "bad-version", map[string]string{
					helperHandshakeEnv: "version", helperPIDFileEnv: pidFile,
				})
			},
			expectPID: true,
		},
		{
			name: "exit before handshake",
			buildConfig: func(t *testing.T, pidFile string) PluginConfig {
				return helperPluginConfig(t, "early-crash", map[string]string{
					helperHandshakeEnv: "crash", helperPIDFileEnv: pidFile,
				})
			},
			expectPID: true,
			expectErrCheck: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, ErrPluginExited)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			pidFile := filepath.Join(t.TempDir(), "plugin.pid")
			socketDir := filepath.Join(t.TempDir(), "sockets")
			cfg := tc.buildConfig(t, pidFile)
			pe, err := New(Config{
				Plugins:          []PluginConfig{cfg},
				SocketDir:        socketDir,
				HandshakeTimeout: tc.handshakeTimeout,
			})
			require.NoError(t, err)
			startErr := pe.Start(ctx)
			require.Error(t, startErr)
			assert.Empty(t, pe.SupportedExecutors())
			_, ok := pe.Lookup("sofa.worker.v1")
			assert.False(t, ok)
			if tc.expectPID {
				assertProcessGone(t, readPIDFile(t, pidFile))
			}
			if tc.expectErrCheck != nil {
				tc.expectErrCheck(t, startErr)
			}
			assertSocketDirEmpty(t, socketDir)
			require.NoError(t, pe.Close(ctx))
		})
	}
}

func TestProcessExecutorCrashAfterHandshakeRemovesRoutingAndReaps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pidFile := filepath.Join(t.TempDir(), "crash.pid")
	socketDir := filepath.Join(t.TempDir(), "sockets")
	plugin := helperPluginConfig(t, "crash-after-handshake", map[string]string{
		helperCrashDelayEnv: "300ms",
		helperPIDFileEnv:    pidFile,
	})
	pe, err := New(Config{Plugins: []PluginConfig{plugin}, SocketDir: socketDir})
	require.NoError(t, err)
	require.NoError(t, pe.Start(ctx))
	require.Equal(t, []string{"sofa.worker.v1"}, pe.SupportedExecutors())
	pid := readPIDFile(t, pidFile)

	waitForCondition(t, "plugin executors to disappear", func() bool {
		return len(pe.SupportedExecutors()) == 0
	})
	_, ok := pe.Lookup("sofa.worker.v1")
	assert.False(t, ok)
	assertProcessGone(t, pid)
	assertSocketDirEmpty(t, socketDir)
	_, err = pe.Execute(ctx, helperTask(helperPayload{Mode: "ok"}, "sofa.worker.v1"), nil)
	assert.ErrorIs(t, err, executor.ErrUnknownExecutor)
	require.NoError(t, pe.Close(ctx))
}

func TestProcessExecutorReverseRuntimeRoundTripAndSecretIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const rawSecret = "raw-host-secret-value"
	t.Setenv("SOFA_RAW_SECRET_TEST", rawSecret)
	events := &fakeEventSink{notify: make(chan string, 32)}
	checkpoints := &fakeCheckpointStore{}
	decisions := &fakeDecisionClient{}
	artifacts := newFakeArtifactStore()
	sessions := executor.NewSessionRegistry()
	rt := &fakeRuntime{
		checkpoints: checkpoints,
		events:      events,
		decisions:   decisions,
		artifacts:   artifacts,
		sessions:    sessions,
		pause:       make(chan struct{}),
		rawSecret:   rawSecret,
	}
	pe := startTestProcessExecutor(t, helperPluginConfig(t, "reverse", nil))
	defer func() { _ = pe.Close(context.Background()) }()

	payload := helperPayload{
		Mode:           "reverse",
		OutcomeDigest:  "reverse-digest",
		CheckpointData: "checkpoint-body",
		CheckpointKey:  "checkpoints/task-1/1.json",
		EventType:      "helper.reverse",
		ArtifactKey:    "artifacts/result.bin",
		ArtifactData:   "artifact-body",
		DecisionID:     "decision-1",
		DecisionAnswer: `{"approved":true}`,
		SessionID:      "helper-work-session",
	}
	task := helperTask(payload, "sofa.worker.v1")
	task.Spec.SecretRefs = []model.SecretRef{{
		Name: "api-key", Source: "OPENAI_API_KEY", Scope: model.SecretScopeLLMProxy,
	}}
	outcome, err := pe.Execute(ctx, task, rt)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	assert.Equal(t, "reverse-digest", outcome.OutcomeDigest)

	saved := checkpoints.snapshots()
	require.Len(t, saved, 1)
	assert.Equal(t, "checkpoint-body", string(saved[0].Data))
	assert.Equal(t, "checkpoints/task-1/1.json", saved[0].BlobKey)
	answered := decisions.snapshots()
	require.Len(t, answered, 1)
	assert.JSONEq(t, `{"approved":true}`, string(answered[0].Answer))
	assert.Equal(t, []byte("artifact-body"), artifacts.objects["artifacts/result.bin"])
	registered, err := sessions.Resolve("work")
	require.NoError(t, err, "host must resolve the external plugin's registered session")
	assert.Equal(t, "helper-work-session", registered.SessionID)
	assert.Equal(t, "helper", registered.HarnessName)
	assert.True(t, registered.SupportsSessionFork)

	var specPayload, envPayload string
	for _, event := range events.snapshots() {
		assert.NotContains(t, string(event.Payload), rawSecret)
		switch event.Type {
		case "helper.reverse":
			assert.JSONEq(t, `{"stage":"reverse"}`, string(event.Payload))
		case "helper.spec":
			specPayload = string(event.Payload)
		case "helper.env":
			envPayload = string(event.Payload)
		}
	}
	assert.Contains(t, specPayload, `"api-key"`)
	assert.Contains(t, specPayload, `"OPENAI_API_KEY"`)
	var envBody map[string]string
	require.NoError(t, json.Unmarshal([]byte(envPayload), &envBody))
	assert.Empty(t, envBody["secret"])
}

func TestProcessExecutorMapsHostCancelAndPause(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		events := &fakeEventSink{notify: make(chan string, 16)}
		rt := &fakeRuntime{events: events, pause: make(chan struct{})}
		pe := startTestProcessExecutor(t, helperPluginConfig(t, "cancel", nil))
		defer func() { _ = pe.Close(context.Background()) }()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type result struct {
			outcome executor.Outcome
			err     error
		}
		done := make(chan result, 1)
		go func() {
			outcome, err := pe.Execute(ctx, helperTask(helperPayload{Mode: "block"}, "sofa.worker.v1"), rt)
			done <- result{outcome: outcome, err: err}
		}()
		waitForEvent(t, events.notify, "started")
		cancel()
		res := <-done
		assert.ErrorIs(t, res.err, context.Canceled)
		assert.True(t, containsEventType(events.snapshots(), "canceled"))
	})

	t.Run("pause", func(t *testing.T) {
		events := &fakeEventSink{notify: make(chan string, 16)}
		pauseCh := make(chan struct{})
		rt := &fakeRuntime{events: events, pause: pauseCh}
		pe := startTestProcessExecutor(t, helperPluginConfig(t, "pause", nil))
		defer func() { _ = pe.Close(context.Background()) }()

		type result struct {
			outcome executor.Outcome
			err     error
		}
		done := make(chan result, 1)
		go func() {
			outcome, err := pe.Execute(context.Background(), helperTask(helperPayload{Mode: "pause_then_succeed"}, "sofa.worker.v1"), rt)
			done <- result{outcome: outcome, err: err}
		}()
		waitForEvent(t, events.notify, "started")
		close(pauseCh)
		select {
		case res := <-done:
			require.NoError(t, res.err)
			assert.Equal(t, model.TaskStatusSucceeded, res.outcome.Status)
		case <-time.After(5 * time.Second):
			t.Fatal("paused execution did not complete")
		}
		assert.True(t, containsEventType(events.snapshots(), "paused"))
	})

	t.Run("early pause before plugin registration", func(t *testing.T) {
		events := &fakeEventSink{notify: make(chan string, 16)}
		pauseCh := make(chan struct{})
		close(pauseCh)
		rt := &fakeRuntime{events: events, pause: pauseCh}
		pe := startTestProcessExecutor(t, helperPluginConfig(t, "early-pause", nil))
		defer func() { _ = pe.Close(context.Background()) }()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		outcome, err := pe.Execute(ctx, helperTask(helperPayload{
			Mode:            "pause_then_succeed",
			RegisterDelayMs: 150,
		}, "sofa.worker.v1"), rt)
		require.NoError(t, err)
		assert.Equal(t, model.TaskStatusSucceeded, outcome.Status)
		assert.True(t, containsEventType(events.snapshots(), "started"))
		assert.True(t, containsEventType(events.snapshots(), "paused"))
	})
}

func TestProcessExecutorExecuteErrorsAndCrash(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pidFile := filepath.Join(t.TempDir(), "execute-crash.pid")
	pe := startTestProcessExecutor(t, helperPluginConfig(t, "execute-errors", map[string]string{helperPIDFileEnv: pidFile}))
	defer func() { _ = pe.Close(context.Background()) }()

	failed, err := pe.Execute(ctx, helperTask(helperPayload{Mode: "failed"}, "sofa.worker.v1"), nil)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusFailed, failed.Status)

	_, err = pe.Execute(ctx, helperTask(helperPayload{Mode: "fail_rpc"}, "sofa.worker.v1"), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "simulated plugin failure")

	_, err = pe.Execute(ctx, helperTask(helperPayload{Mode: "no_outcome"}, "sofa.worker.v1"), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "without terminal outcome")

	_, err = pe.Execute(ctx, helperTask(helperPayload{Mode: "ok"}, "missing.exec"), nil)
	assert.ErrorIs(t, err, executor.ErrUnknownExecutor)

	pid := readPIDFile(t, pidFile)
	_, err = pe.Execute(ctx, helperTask(helperPayload{Mode: "crash"}, "sofa.worker.v1"), nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPluginExited)
	assertProcessGone(t, pid)
	waitForCondition(t, "crashed executor removal", func() bool {
		return len(pe.SupportedExecutors()) == 0
	})
}

func TestSofaExecutorBinaryHandshakeAndRealDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	root := repositoryRoot(t)
	binaryName := "sofa-executor"
	if goruntime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binary := filepath.Join(t.TempDir(), binaryName)
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, "./cmd/sofa-executor")
	build.Dir = root
	output, err := build.CombinedOutput()
	require.NoError(t, err, "build sofa-executor: %s", string(output))

	t.Run("absolute socket dir", func(t *testing.T) {
		base := shortSocketTempDir(t)
		assertSofaExecutorBinary(t, ctx, binary, filepath.Join(base, "sockets"))
	})
	t.Run("relative socket dir", func(t *testing.T) {
		base := shortSocketTempDir(t)
		t.Chdir(base)
		assertSofaExecutorBinary(t, ctx, binary, "sockets")
	})
}

func assertSofaExecutorBinary(t *testing.T, ctx context.Context, binary, socketDir string) {
	t.Helper()
	pe, err := New(Config{
		Plugins: []PluginConfig{{
			Name:             "sofa-executor",
			Command:          binary,
			HandshakeTimeout: 5 * time.Second,
		}},
		SocketDir:       socketDir,
		ShutdownTimeout: 250 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, pe.Start(ctx))
	defer func() { _ = pe.Close(context.Background()) }()

	plugins := pe.snapshotPlugins()
	require.Len(t, plugins, 1)
	if goruntime.GOOS != "windows" {
		require.Equal(t, "unix", plugins[0].endpoint.network)
		assert.True(t, filepath.IsAbs(plugins[0].endpoint.address), "endpoint address must be absolute")
		assert.True(t, strings.HasPrefix(plugins[0].endpoint.endpoint, "unix:///"))
	}

	assert.Equal(t, []string{"sofa.merge.v1", "sofa.worker.v1"}, pe.SupportedExecutors())
	for _, name := range []string{"sofa.merge.v1", "sofa.worker.v1"} {
		_, ok := pe.Lookup(name)
		assert.True(t, ok, "expected %s to be routable", name)

		outcome, execErr := pe.Execute(ctx, helperTask(helperPayload{Mode: "ok"}, name), nil)
		require.NoError(t, execErr, "the real %s handler must run instead of the 209 skeleton", name)
		assert.Equal(t, model.TaskStatusFailed, outcome.Status,
			"a non-Sofa helper payload must settle as a terminal failed outcome")
	}
	_, err = pe.Execute(ctx, helperTask(helperPayload{Mode: "ok"}, "unknown.executor"), nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, executor.ErrUnknownExecutor)
}

func startTestProcessExecutor(t *testing.T, plugin PluginConfig) *ProcessExecutor {
	t.Helper()
	pe, err := New(Config{Plugins: []PluginConfig{plugin}, SocketDir: filepath.Join(t.TempDir(), "sockets"), ShutdownTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	require.NoError(t, pe.Start(context.Background()))
	return pe
}

func assertSocketDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	require.NoError(t, err)
	assert.Empty(t, entries, "socket directory must not retain stale sockets")
}

func waitForCondition(t *testing.T, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func waitForEvent(t *testing.T, notify <-chan string, eventType string) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case got := <-notify:
			if got == eventType {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for event %q", eventType)
		}
	}
}

func TestPluginInstanceClassifyHandshakeErrorWhenExited(t *testing.T) {
	t.Parallel()

	exited := &pluginInstance{cfg: PluginConfig{Name: "early-crash"}}
	exited.exited.Store(true)
	canceled := status.Error(codes.Canceled, "grpc: the client connection is closing")
	require.ErrorIs(t, exited.classifyHandshakeError(canceled), ErrPluginExited)

	alive := &pluginInstance{cfg: PluginConfig{Name: "alive"}}
	failed := status.Error(codes.FailedPrecondition, "handshake rejected")
	require.Equal(t, failed, alive.classifyHandshakeError(failed))
}

func containsEventType(events []executor.Event, eventType string) bool {
	for _, event := range events {
		if event.Type == eventType {
			return true
		}
	}
	return false
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := goruntime.Caller(0)
	require.True(t, ok)
	dir := filepath.Dir(file)
	for {
		raw, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil && strings.Contains(string(raw), "module github.com/lonegunmanb/sofa") {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "go.mod not found above %s", file)
		dir = parent
	}
}

func TestProcessExecutorV2NegotiationAndInteractCompatibility(t *testing.T) {
	// Probe 1: exercise Lookup after plugin startup and rejection.
	// Probe 2: v1 cannot dispatch the v2 RPC, even to a child that implements it.
	// Probe 3: record exact attempts and dispatches in the child, outside the code under test.
	// Probe 4: distinguish retryable rejection, nonretryable rejection, and failed fallback.
	// Probe 5: negotiate and stream over the actual subprocess gRPC connection.
	for _, tc := range []struct {
		mode     string
		versions []uint32
		routed   bool
	}{
		{"v1-only", []uint32{2, 1}, true},
		{"non-retryable", []uint32{2}, false},
		{"error", []uint32{2, 1}, false},
		{"zero", []uint32{2}, false},
		{"version", []uint32{2}, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			impl, log, err := startInteractPlugin(t, tc.mode, "stream")
			versions, dispatches := readHelperRPCs(t, log)
			require.Empty(t, dispatches)
			require.Equal(t, tc.routed, impl != nil)
			if tc.routed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			if ProtocolVersion == 1 && !reflect.ValueOf(&pluginInstance{}).MethodByName("Interact").IsValid() {
				require.Equal(t, []uint32{1}, versions)
				t.Skip("PENDING_IMPL: send protocol 2 first, retry protocol 1 exactly once only on FailedPrecondition, reject versions 0 and 3, and short-circuit v1 Interact")
			}
			require.Equal(t, tc.versions, versions)
			if tc.routed {
				frames, err := callPluginInteract(t, impl, pluginInteractInput())
				require.Empty(t, frames)
				require.ErrorIs(t, err, unsupportedInteractReference(t))
				versions, dispatches = readHelperRPCs(t, log)
				require.Equal(t, tc.versions, versions)
				require.Empty(t, dispatches, "negotiated v1 must never send an Interact RPC")
			}
		})
	}
	for _, mode := range []string{"stream", "unimplemented"} {
		t.Run(mode, func(t *testing.T) { verifyPluginInteractStream(t, mode) })
	}
}

func startInteractPlugin(t *testing.T, mode, interact string) (*pluginInstance, string, error) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.jsonl")
	plugin := helperPluginConfig(t, "interact", map[string]string{helperHandshakeEnv: mode, helperRPCLogEnv: log, helperInteractEnv: interact})
	pe, err := New(Config{Plugins: []PluginConfig{plugin}, SocketDir: filepath.Join(dir, "sock"), ShutdownTimeout: 250 * time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pe.Close(context.Background())) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	startErr := pe.Start(ctx)
	resolved, ok := pe.Lookup(helperWorkerExecutor)
	if !ok {
		require.Empty(t, pe.SupportedExecutors())
		return nil, log, startErr
	}
	return resolved.(*pluginInstance), log, startErr
}

func readHelperRPCs(t *testing.T, file string) ([]uint32, []helperInteractRequest) {
	t.Helper()
	f, err := os.Open(file)
	require.NoError(t, err)
	defer f.Close()
	decoder := json.NewDecoder(f)
	var versions []uint32
	var dispatches []helperInteractRequest
	for {
		var entry helperRPC
		err := decoder.Decode(&entry)
		if err == io.EOF {
			return versions, dispatches
		}
		require.NoError(t, err)
		if entry.Interact == nil {
			versions = append(versions, entry.Version)
		} else {
			dispatches = append(dispatches, *entry.Interact)
		}
	}
}

func pluginInteractInput() helperInteractRequest {
	return helperInteractRequest{"task-7", "lease-3", "interaction-9", "workspace", "ask", []byte(`{"prompt":"status?","limit":2}`)}
}

func verifyPluginInteractStream(t *testing.T, mode string) {
	t.Helper()
	impl, log, err := startInteractPlugin(t, "mirror", mode)
	require.NoError(t, err)
	require.NotNil(t, impl)
	req := pluginInteractInput()
	want := []helperInteractEvent{
		{req.InteractionID, "delta", []byte(`{"text":"chunk α"}`), false},
		{req.InteractionID, "completed", []byte(`{"count":1}`), true},
	}
	if !reflect.ValueOf(impl).MethodByName("Interact").IsValid() && ProtocolVersion == 1 {
		versions, dispatches := readHelperRPCs(t, log)
		require.Equal(t, []uint32{1}, versions)
		require.Empty(t, dispatches)
		frames, err := callRawHelperInteract(t, impl, req)
		if mode == "stream" {
			require.NoError(t, err)
			require.Equal(t, want, frames)
		} else {
			require.Equal(t, codes.Unimplemented, status.Code(err))
			require.Empty(t, frames)
		}
		versions, dispatches = readHelperRPCs(t, log)
		require.Equal(t, []uint32{1, 2}, versions)
		require.Equal(t, []helperInteractRequest{req}, dispatches)
		t.Skip("PENDING_IMPL: negotiate v2 and forward ordered Interact frames or return ErrUnsupportedCapability for an explicit Unimplemented reply")
	}
	frames, err := callPluginInteract(t, impl, req)
	versions, dispatches := readHelperRPCs(t, log)
	require.Equal(t, []uint32{2}, versions)
	require.Equal(t, []helperInteractRequest{req}, dispatches)
	if mode == "unimplemented" {
		require.Empty(t, frames)
		require.ErrorIs(t, err, unsupportedInteractReference(t))
		return
	}
	require.NoError(t, err)
	require.Equal(t, want, frames)
}

func callRawHelperInteract(t *testing.T, impl *pluginInstance, req helperInteractRequest) ([]helperInteractEvent, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hs, err := impl.client.Handshake(ctx, &nibexecutorv1.HandshakeRequest{ProtocolVersion: 2})
	require.NoError(t, err)
	require.Equal(t, uint32(2), hs.GetProtocolVersion())
	stream, err := impl.conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, helperInteractMethod)
	require.NoError(t, err)
	msg := helperInteractMessage(false)
	for i, field := range []string{req.TaskID, req.LeaseID, req.InteractionID, req.Channel, req.Method} {
		msg.Set(helperField(msg, protoreflect.FieldNumber(i+1)), protoreflect.ValueOfString(field))
	}
	msg.Set(helperField(msg, 6), protoreflect.ValueOfBytes(req.PayloadJSON))
	require.NoError(t, stream.SendMsg(msg))
	require.NoError(t, stream.CloseSend())
	var frames []helperInteractEvent
	for {
		frame := helperInteractMessage(true)
		if err := stream.RecvMsg(frame); err != nil {
			if err == io.EOF {
				return frames, nil
			}
			return frames, err
		}
		frames = append(frames, helperInteractEvent{frame.Get(helperField(frame, 1)).String(), frame.Get(helperField(frame, 2)).String(), frame.Get(helperField(frame, 3)).Bytes(), frame.Get(helperField(frame, 4)).Bool()})
	}
}

func callPluginInteract(t *testing.T, impl *pluginInstance, input helperInteractRequest) ([]helperInteractEvent, error) {
	t.Helper()
	interact := reflect.ValueOf(impl).MethodByName("Interact")
	require.True(t, interact.IsValid(), "plugin must implement the Interact SPI")
	request := reflect.New(interact.Type().In(1)).Elem()
	for field, value := range map[string]string{
		"TaskID": input.TaskID, "LeaseID": input.LeaseID, "InteractionID": input.InteractionID, "Channel": input.Channel, "Method": input.Method,
	} {
		request.FieldByName(field).SetString(value)
	}
	interactPayload(request).SetBytes(input.PayloadJSON)
	var frames []helperInteractEvent
	cbType := interact.Type().In(2)
	callback := reflect.MakeFunc(cbType, func(args []reflect.Value) []reflect.Value {
		event := args[0]
		frames = append(frames, helperInteractEvent{
			event.FieldByName("InteractionID").String(), event.FieldByName("EventType").String(),
			append([]byte(nil), interactPayload(event).Bytes()...), event.FieldByName("Terminal").Bool(),
		})
		return []reflect.Value{reflect.Zero(cbType.Out(0))}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := interact.Call([]reflect.Value{reflect.ValueOf(ctx), request, callback})
	if result[0].IsNil() {
		return frames, nil
	}
	return frames, result[0].Interface().(error)
}

func interactPayload(value reflect.Value) reflect.Value {
	if field := value.FieldByName("PayloadJSON"); field.IsValid() {
		return field
	}
	return value.FieldByName("Payload")
}

// Replace this reference with executor.ErrUnsupportedCapability when the SPI lands.
// Independent calls must share error identity, not merely return identical text.
func unsupportedInteractReference(t *testing.T) error {
	t.Helper()
	events, err := callPluginInteract(t, &pluginInstance{}, pluginInteractInput())
	require.Empty(t, events)
	require.EqualError(t, err, "nib worker: executor does not support capability")
	return err
}
