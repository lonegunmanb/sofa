package process

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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
