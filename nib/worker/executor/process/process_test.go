package process

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/server"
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
	rt := &fakeRuntime{
		checkpoints: checkpoints,
		events:      events,
		decisions:   decisions,
		artifacts:   artifacts,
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
	skip, err := shouldSkipSofaExecutor(root)
	require.NoError(t, err)
	if skip {
		t.Skip("monorepo-only: ./cmd/sofa-executor absent in standalone nib module")
	}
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
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, parent, dir, "go.mod not found above %s", file)
		dir = parent
	}
}

func shouldSkipSofaExecutor(root string) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return false, err
	}
	modulePath := ""
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "module" {
			modulePath = fields[1]
			break
		}
	}
	if modulePath == "" {
		return false, errors.New("go.mod has no module directive")
	}
	_, statErr := os.Stat(filepath.Join(root, "cmd", "sofa-executor"))
	exists := statErr == nil
	if statErr != nil && !os.IsNotExist(statErr) {
		return false, statErr
	}
	return modulePath == "github.com/lonegunmanb/nib" && !exists, nil
}

func TestSofaExecutorPortabilityPredicate(t *testing.T) {
	for _, tc := range []struct {
		name, modulePath string
		executorExists   bool
		wantSkip         bool
	}{
		{"standalone nib missing executor", "github.com/lonegunmanb/nib", false, true},
		{"standalone nib present executor", "github.com/lonegunmanb/nib", true, false},
		{"monorepo missing executor", "github.com/lonegunmanb/sofa", false, false},
		{"monorepo present executor", "github.com/lonegunmanb/sofa", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module "+tc.modulePath+"\n\ngo 1.24\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.executorExists {
				if err := os.MkdirAll(filepath.Join(root, "cmd", "sofa-executor"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			got, err := shouldSkipSofaExecutor(root)
			require.NoError(t, err)
			require.Equal(t, tc.wantSkip, got)
		})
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
	defer func() { require.NoError(t, f.Close()) }()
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
	frames, err := callPluginInteract(t, impl, req)
	versions, dispatches := readHelperRPCs(t, log)
	require.Equal(t, []uint32{2}, versions)
	require.Equal(t, []helperInteractRequest{req}, dispatches)
	if mode == "unimplemented" {
		require.Empty(t, frames)
		require.ErrorIs(t, err, unsupportedInteractReference(t))
		verifyRawHelperInteract(t, impl, req, mode, want)
		return
	}
	require.NoError(t, err)
	require.Equal(t, want, frames)
	verifyRawHelperInteract(t, impl, req, mode, want)
}

func verifyRawHelperInteract(t *testing.T, impl *pluginInstance, req helperInteractRequest, mode string, want []helperInteractEvent) {
	t.Helper()
	frames, err := callRawHelperInteract(t, impl, req)
	if mode == "stream" {
		require.NoError(t, err)
		require.Equal(t, want, frames)
		return
	}
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.Empty(t, frames)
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
			if errors.Is(err, io.EOF) {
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

func unsupportedInteractReference(t *testing.T) error {
	t.Helper()
	events, err := callPluginInteract(t, &pluginInstance{}, pluginInteractInput())
	require.Empty(t, events)
	require.ErrorIs(t, err, executor.ErrUnsupportedCapability)
	return executor.ErrUnsupportedCapability
}

type readinessContextKey struct{}

type processReadinessCall struct {
	ready       bool
	message     string
	annotations map[string]string
	parent      any
	deadline    time.Time
	observedAt  time.Time
}

type processReadinessRuntime struct {
	fakeRuntime
	calls []processReadinessCall
}

var _ executor.ReadinessRuntime = (*processReadinessRuntime)(nil)

func (r *processReadinessRuntime) ReportReadiness(ctx context.Context, ready bool, message string, annotations map[string]string) error {
	deadline, _ := ctx.Deadline()
	r.calls = append(r.calls, processReadinessCall{ready, message, annotations, ctx.Value(readinessContextKey{}), deadline, time.Now()})
	return status.Error(codes.Unavailable, "test readiness sink unavailable")
}

func TestProcessExecutorStatusReportAndLastAttemptReason(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), readinessContextKey{}, "execution"), protocol.DefaultStepRPCTimeout+10*time.Second)
	defer cancel()
	pe := startTestProcessExecutor(t, helperPluginConfig(t, "status-report", nil))
	defer func() { _ = pe.Close(context.Background()) }()
	raw := "worker lost \xff"
	task := helperTask(helperPayload{Mode: "status_report", StatusReport: &helperStatusReport{TaskID: "task-1", Generation: 2, Attempt: 1, Ready: true, Message: "ready 雪", Annotations: map[string]string{"probe": "ok"}}}, "sofa.worker.v1")
	task.LastAttemptReason = raw
	rt := &processReadinessRuntime{}
	outcome, err := pe.Execute(ctx, task, rt)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	require.Equal(t, "reason:worker lost �", outcome.OutcomeDigest, "reason echoed by the plugin")
	require.Len(t, rt.calls, 2)
	first, second := rt.calls[0], rt.calls[1]
	require.True(t, first.ready)
	require.Equal(t, "ready 雪", first.message)
	require.Equal(t, map[string]string{"probe": "ok"}, first.annotations)
	require.False(t, second.ready)
	require.Equal(t, "follow-up", second.message)
	parentDeadline, _ := ctx.Deadline()
	for _, call := range rt.calls {
		require.Equal(t, "execution", call.parent)
		require.False(t, call.deadline.IsZero())
		require.False(t, call.deadline.After(parentDeadline))
		require.False(t, call.deadline.After(call.observedAt.Add(protocol.DefaultStepRPCTimeout)), "readiness RPC must be bounded independently of Execute")
	}
}

func TestProcessExecutorIgnoresMismatchedStatusReport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pe := startTestProcessExecutor(t, helperPluginConfig(t, "status-report-mismatch", nil))
	defer func() { _ = pe.Close(context.Background()) }()
	for _, tc := range []struct {
		name   string
		report *helperStatusReport
	}{
		{"task_id", &helperStatusReport{TaskID: "other", Generation: 2, Attempt: 1, Ready: true}},
		{"generation", &helperStatusReport{TaskID: "task-1", Generation: 99, Attempt: 1, Ready: true}},
		{"attempt", &helperStatusReport{TaskID: "task-1", Generation: 2, Attempt: 99, Ready: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := helperTask(helperPayload{Mode: "status_report", StatusReport: tc.report}, "sofa.worker.v1")
			rt := &processReadinessRuntime{}
			outcome, err := pe.Execute(ctx, task, rt)
			require.NoError(t, err)
			require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
			require.Len(t, rt.calls, 1, "only the valid follow-up may reach the runtime")
			require.Equal(t, "follow-up", rt.calls[0].message)
		})
	}
}

type cancelingReadinessRuntime struct {
	fakeRuntime
	cancelParent func()
	causes       []error
}

var _ executor.ReadinessRuntime = (*cancelingReadinessRuntime)(nil)

func (r *cancelingReadinessRuntime) ReportReadiness(ctx context.Context, _ bool, _ string, _ map[string]string) error {
	r.cancelParent()
	// Check synchronously so a detached context fails without waiting for its timeout.
	cause := context.Cause(ctx)
	r.causes = append(r.causes, cause)
	return cause
}

func matchingStatusReportTask() executor.AssignedTask {
	return helperTask(helperPayload{Mode: "status_report", StatusReport: &helperStatusReport{
		TaskID: "task-1", Generation: 2, Attempt: 1, Ready: true, Message: "ready",
	}}, "sofa.worker.v1")
}

func TestProcessExecutorStatusReportInheritsCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	execCtx, cancelExecute := context.WithCancelCause(ctx)
	defer cancelExecute(nil)
	pe := startTestProcessExecutor(t, helperPluginConfig(t, "status-report-cancel", nil))
	defer func() { _ = pe.Close(context.Background()) }()
	cause := errors.New("test canceled the running execution")
	rt := &cancelingReadinessRuntime{cancelParent: func() { cancelExecute(cause) }}
	outcome, err := pe.Execute(execCtx, matchingStatusReportTask(), rt)
	if !errors.Is(context.Cause(execCtx), cause) {
		require.NoError(t, err)
		require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	}
	require.NotEmpty(t, rt.causes, "readiness callback did not run")
	for _, observed := range rt.causes {
		require.ErrorIs(t, observed, cause)
	}
}

type scriptedExecuteStream struct {
	nibexecutorv1.ExecutorPlugin_ExecuteClient
	ctx    context.Context
	events chan *nibexecutorv1.ExecuteEvent
}

func (s *scriptedExecuteStream) Recv() (*nibexecutorv1.ExecuteEvent, error) {
	select {
	case event := <-s.events:
		return event, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

type pauseRecordingClient struct {
	nibexecutorv1.ExecutorPluginClient
	pauseOnce sync.Once
	pauseSeen chan struct{}
}

func (c *pauseRecordingClient) Pause(context.Context, *nibexecutorv1.PauseRequest, ...grpc.CallOption) (*nibexecutorv1.PauseResponse, error) {
	c.pauseOnce.Do(func() { close(c.pauseSeen) })
	return &nibexecutorv1.PauseResponse{Accepted: true}, nil
}

func (c *pauseRecordingClient) Cancel(context.Context, *nibexecutorv1.CancelRequest, ...grpc.CallOption) (*nibexecutorv1.CancelResponse, error) {
	return &nibexecutorv1.CancelResponse{Accepted: true}, nil
}

type slowPauseReadiness struct {
	entered    chan struct{}
	canceled   chan struct{}
	enterOnce  sync.Once
	cancelOnce sync.Once
}

func (r *slowPauseReadiness) ReportReadiness(ctx context.Context, _ bool, _ string, _ map[string]string) error {
	r.enterOnce.Do(func() { close(r.entered) })
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		r.cancelOnce.Do(func() { close(r.canceled) })
		return ctx.Err()
	case <-timer.C:
		return status.Error(codes.Unavailable, "sidecar reconnecting")
	}
}

type collectExecutionResult struct {
	outcome executor.Outcome
	err     error
}

func TestProcessExecutorSlowReadinessDoesNotBlockPauseOrOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		streamCtx, stopStream := context.WithCancel(t.Context())
		defer stopStream()
		events := make(chan *nibexecutorv1.ExecuteEvent, 2)
		events <- &nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_StatusReport{
			StatusReport: &nibexecutorv1.StatusReport{TaskId: "service", Ready: true, Message: "ready"},
		}}
		readiness := &slowPauseReadiness{entered: make(chan struct{}), canceled: make(chan struct{})}
		client := &pauseRecordingClient{pauseSeen: make(chan struct{})}
		p := &pluginInstance{client: client, done: make(chan struct{})}
		pause := make(chan struct{})
		result := make(chan collectExecutionResult, 1)
		go func() {
			outcome, err := p.collectExecution(
				ctx,
				executor.AssignedTask{TaskID: "service"},
				&scriptedExecuteStream{ctx: streamCtx, events: events},
				stopStream,
				pause,
				readiness,
			)
			result <- collectExecutionResult{outcome: outcome, err: err}
		}()
		<-readiness.entered
		close(pause)
		handoff := time.NewTimer(10 * time.Second)
		defer handoff.Stop()
		select {
		case <-client.pauseSeen:
		case <-handoff.C:
			t.Fatal("pause RPC was not sent before the worker handoff deadline")
		}
		events <- &nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_Outcome{
			Outcome: &nibexecutorv1.Outcome{Status: string(model.TaskStatusSucceeded), OutcomeDigest: "paused"},
		}}
		var collected collectExecutionResult
		select {
		case collected = <-result:
		case <-handoff.C:
			t.Fatal("paused outcome was not collected before the worker handoff deadline")
		}
		require.NoError(t, collected.err)
		require.Equal(t, model.TaskStatusSucceeded, collected.outcome.Status)
		require.Equal(t, "paused", collected.outcome.OutcomeDigest)
		select {
		case <-readiness.canceled:
		case <-handoff.C:
			t.Fatal("pending readiness report was not canceled promptly")
		}
	})
}

func TestProcessExecutorStatusReportWithLegacyRuntime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pe := startTestProcessExecutor(t, helperPluginConfig(t, "status-report-legacy", nil))
	defer func() { _ = pe.Close(context.Background()) }()
	var rt executor.Runtime = &fakeRuntime{}
	_, hasReadiness := rt.(executor.ReadinessRuntime)
	require.False(t, hasReadiness, "fixture must use a runtime without the optional capability")
	outcome, err := pe.Execute(ctx, matchingStatusReportTask(), rt)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
}

func TestTaskToProtoNormalizesLastAttemptReason(t *testing.T) {
	assignment := matchingStatusReportTask()
	assignment.LastAttemptReason = "worker lost \xff"
	wire, err := taskToProto(assignment)
	require.NoError(t, err)
	require.Equal(t, assignment.TaskID, wire.GetTaskId())
	require.Equal(t, "worker lost �", wire.GetLastAttemptReason())
}

// Keep dispatch coverage here because the server test files are outside this slice's test-author scope.
func TestDispatcherSendsLastAttemptReasonOnReplacement(t *testing.T) {
	t.Parallel()
	assignment := matchingStatusReportTask()
	tasks := &replacementDispatchTasks{queued: task.GetTaskResp{
		Found: true, Spec: assignment.Spec, Generation: assignment.Generation,
		Status: model.TaskStatusQueued, Attempt: 1, LastAttemptReason: model.AttemptReasonWorkerLost,
	}}
	grant := registry.ClaimSlotResp{Granted: true, LeaseID: "replacement-lease", ProcessID: "replacement-process", AppID: "replacement-app"}
	transport := &replacementDispatchTransport{t: t, appID: grant.AppID}
	dispatcher := &server.Dispatcher{
		Tasks: tasks, Registry: replacementDispatchRegistry{grant: grant},
		Workers: server.DaprWorkerInvoker{ClientProvider: func() daprclient.Client { return transport }},
	}
	dispatcher.TrackTask(assignment.TaskID, assignment.Generation)
	require.NoError(t, dispatcher.Step(t.Context()))
	require.NotNil(t, tasks.bound)
	require.Equal(t, uint64(1), tasks.bound.Attempt)
	require.Equal(t, grant.LeaseID, tasks.bound.LeaseID)
	require.Len(t, transport.bodies, 1)
	var start struct {
		TaskID     string `json:"task_id"`
		Generation uint64 `json:"generation"`
		Attempt    uint64 `json:"attempt"`
		LeaseID    string `json:"lease_id"`
		Reason     string `json:"last_attempt_reason"`
	}
	require.NoError(t, json.Unmarshal(transport.bodies[0], &start))
	require.Equal(t, assignment.TaskID, start.TaskID)
	require.Equal(t, assignment.Generation, start.Generation)
	require.Equal(t, uint64(2), start.Attempt)
	require.Equal(t, grant.LeaseID, start.LeaseID)
	require.Equal(t, "WORKER_LOST", start.Reason)
}

type replacementDispatchTasks struct {
	server.TaskClient
	queued task.GetTaskResp
	bound  *task.BindLeaseReq
}

func (f *replacementDispatchTasks) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	return &f.queued, nil
}

func (f *replacementDispatchTasks) RecordPendingClaim(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	return &task.RecordPendingClaimResp{Accepted: true}, nil
}

func (f *replacementDispatchTasks) BindLease(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	f.bound = req
	return &task.BindLeaseResp{Accepted: true, Attempt: 2}, nil
}

type replacementDispatchRegistry struct {
	server.RegistryClient
	grant registry.ClaimSlotResp
}

func (f replacementDispatchRegistry) ClaimSlot(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	return &f.grant, nil
}

type replacementDispatchTransport struct {
	daprclient.Client
	t      *testing.T
	appID  string
	bodies [][]byte
}

func (f *replacementDispatchTransport) InvokeMethodWithContent(_ context.Context, appID, method, verb string, content *daprclient.DataContent) ([]byte, error) {
	require.Equal(f.t, f.appID, appID)
	require.Equal(f.t, "start_task", method)
	require.Equal(f.t, http.MethodPost, verb)
	require.Equal(f.t, "application/json", content.ContentType)
	f.bodies = append(f.bodies, append([]byte(nil), content.Data...))
	return []byte(`{"accepted":true}`), nil
}
