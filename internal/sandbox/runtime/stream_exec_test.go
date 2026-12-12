package runtime_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// liveRecorder collects every chunk an ExecStream call forwards, preserving chunk boundaries so a
// test can prove the callback fired before the process exited rather than after the fact.
type liveRecorder struct {
	mu     sync.Mutex
	chunks []string
	seen   chan string
}

func newLiveRecorder() *liveRecorder {
	return &liveRecorder{seen: make(chan string, 32)}
}

func (r *liveRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.chunks = append(r.chunks, string(p))
	r.mu.Unlock()
	select {
	case r.seen <- string(p):
	default:
	}
	return len(p), nil
}

func (r *liveRecorder) joined() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.chunks, "")
}

// TestHostEngineExecStreamForwardsLiveChunks proves HostEngine.ExecStream mirrors stdout and stderr
// while the command is still running, and that the captured result stays complete.
func TestHostEngineExecStreamForwardsLiveChunks(t *testing.T) {
	t.Parallel()

	engine := runtime.NewHostEngine(runtime.HostEngineOptions{})
	stdout := newLiveRecorder()
	stderr := newLiveRecorder()

	res, err := engine.ExecStream(
		t.Context(), "", t.TempDir(),
		[]string{"/bin/sh", "-c", `printf 'first\n'; printf 'warn\n' 1>&2; sleep 0.2; printf 'second\n'`},
		nil, nil, stdout, stderr,
	)
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, "first\nsecond\n", res.Stdout)
	assert.Equal(t, "warn\n", res.Stderr)

	// The first chunk must be observable before the command's own finishing work completes,
	// which is what makes the output live rather than a post-mortem dump.
	select {
	case chunk := <-stdout.seen:
		assert.Equal(t, "first\n", chunk)
	case <-time.After(5 * time.Second):
		t.Fatal("stdout was never streamed while the command was running")
	}
	assert.Equal(t, "first\nsecond\n", stdout.joined())
	assert.Equal(t, "warn\n", stderr.joined())
}

// TestHostEngineExecStreamPropagatesExitCodeAndCancellation proves streaming does not change the
// captured exit semantics: a non-zero exit stays a nil-error result and cancellation is an error.
func TestHostEngineExecStreamPropagatesExitCodeAndCancellation(t *testing.T) {
	t.Parallel()

	engine := runtime.NewHostEngine(runtime.HostEngineOptions{})

	t.Run("non-zero exit", func(t *testing.T) {
		t.Parallel()
		res, err := engine.ExecStream(
			t.Context(), "", t.TempDir(),
			[]string{"/bin/sh", "-c", "printf 'boom\n'; exit 3"},
			nil, nil, newLiveRecorder(), newLiveRecorder(),
		)
		require.NoError(t, err)
		assert.Equal(t, 3, res.ExitCode)
		assert.Equal(t, "boom\n", res.Stdout)
	})

	t.Run("cancellation", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := engine.ExecStream(
			ctx, "", t.TempDir(),
			[]string{"/bin/sh", "-c", "sleep 5"},
			nil, nil, newLiveRecorder(), newLiveRecorder(),
		)
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.DeadlineExceeded), "expected deadline exceeded, got %v", err)
	})
}

// streamingCmdRunner is a CommandRunner that also implements StreamCommandRunner, so a fake podman
// runtime can prove the PodmanEngine streaming path without a container.
type streamingCmdRunner struct {
	mu       sync.Mutex
	recorded []string
	stdout   []string
	stderr   []string
	exitCode int
	runErr   error
	onStream func(stdout, stderr io.Writer)
	runCalls int
}

func (r *streamingCmdRunner) Run(_ context.Context, bin string, args []string, _ io.Reader) (string, string, int, error) {
	r.mu.Lock()
	r.recorded = append(r.recorded, bin+" "+strings.Join(args, " "))
	r.runCalls++
	r.mu.Unlock()
	return strings.Join(r.stdout, ""), strings.Join(r.stderr, ""), r.exitCode, r.runErr
}

func (r *streamingCmdRunner) RunStream(_ context.Context, bin string, args []string, _ io.Reader, stdout, stderr io.Writer) (int, error) {
	r.mu.Lock()
	r.recorded = append(r.recorded, bin+" "+strings.Join(args, " "))
	r.mu.Unlock()
	if r.onStream != nil {
		r.onStream(stdout, stderr)
		return r.exitCode, r.runErr
	}
	for _, chunk := range r.stdout {
		_, _ = io.WriteString(stdout, chunk)
	}
	for _, chunk := range r.stderr {
		_, _ = io.WriteString(stderr, chunk)
	}
	return r.exitCode, r.runErr
}

// TestPodmanEngineExecStreamTeesIntoCaptureAndLiveWriters proves the container engine uses the
// runner's streaming capability when it exists and still returns the captured result.
func TestPodmanEngineExecStreamTeesIntoCaptureAndLiveWriters(t *testing.T) {
	t.Parallel()

	runner := &streamingCmdRunner{
		stdout: []string{"partial-1", "-partial-2\n"},
		stderr: []string{"warn\n"},
	}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})
	stdout := newLiveRecorder()
	stderr := newLiveRecorder()

	res, err := engine.ExecStream(
		t.Context(), "ctr-1", "/workspace/sub", []string{"/bin/tool"},
		map[string]string{"B": "2", "A": "1"}, nil, stdout, stderr,
	)
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, "partial-1-partial-2\n", res.Stdout)
	assert.Equal(t, "warn\n", res.Stderr)
	assert.Equal(t, "partial-1-partial-2\n", stdout.joined())
	assert.Equal(t, "warn\n", stderr.joined())
	require.Len(t, runner.recorded, 1)
	assert.Equal(t,
		"podman exec -i -w /workspace/sub -e A=1 -e B=2 ctr-1 /bin/tool",
		runner.recorded[0],
		"streaming must reuse the buffered exec argument construction")
}

// TestPodmanEngineExecStreamFallsBackToBufferedRunner proves a runner without streaming support is
// still handled: the engine replays the buffered output into the live writers.
func TestPodmanEngineExecStreamFallsBackToBufferedRunner(t *testing.T) {
	t.Parallel()

	runner := &scriptedCmdRunner{
		handler: func(_ context.Context, _ string, _ []string, _ io.Reader) (string, string, int, error) {
			return "buffered-out", "buffered-err", 0, nil
		},
	}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})
	stdout := newLiveRecorder()
	stderr := newLiveRecorder()

	res, err := engine.ExecStream(t.Context(), "ctr-1", "/workspace", []string{"/bin/tool"}, nil, nil, stdout, stderr)
	require.NoError(t, err)
	assert.Equal(t, "buffered-out", res.Stdout)
	assert.Equal(t, "buffered-out", stdout.joined())
	assert.Equal(t, "buffered-err", stderr.joined())
}

// TestPodmanEngineExecStreamCapturesBoundedOutput proves a runaway command can never exhaust worker
// memory: the captured stdout stops at DefaultMaxCapturedStdioBytes+1 bytes and the live consumer
// still receives everything.
func TestPodmanEngineExecStreamCapturesBoundedOutput(t *testing.T) {
	t.Parallel()

	noisy := strings.Repeat("x", 32<<10)
	runner := &streamingCmdRunner{stdout: []string{noisy, noisy, noisy}}
	engine := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner})

	res, err := engine.ExecStream(
		t.Context(), "ctr-1", "/workspace", []string{"/bin/noisy"}, nil, nil,
		newLiveRecorder(), newLiveRecorder(),
	)
	require.NoError(t, err)
	assert.Len(t, res.Stdout, 3*len(noisy), "output under the cap must be captured in full")

	huge := strings.Repeat("y", runtime.DefaultMaxCapturedStdioBytes)
	runner2 := &streamingCmdRunner{stdout: []string{huge, huge}}
	engine2 := runtime.NewPodmanEngine(runtime.PodmanEngineOptions{Runner: runner2})
	live := newLiveRecorder()
	res2, err := engine2.ExecStream(
		t.Context(), "ctr-1", "/workspace", []string{"/bin/huge"}, nil, nil,
		live, newLiveRecorder(),
	)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(res2.Stdout), runtime.DefaultMaxCapturedStdioBytes+1)
	assert.Greater(t, len(res2.Stdout), runtime.DefaultMaxCapturedStdioBytes,
		"the +1 sentinel byte must survive so callers can detect truncation")
	assert.Len(t, live.joined(), 2*len(huge), "the live consumer must still see every byte")
}

// TestDispatchEngineExecStreamRoutesByContainerName proves the dispatch engine forwards streams to
// the host engine for an empty container name and to the container engine otherwise.
func TestDispatchEngineExecStreamRoutesByContainerName(t *testing.T) {
	t.Parallel()

	host := runtime.NewHostEngine(runtime.HostEngineOptions{})
	containerRunner := &streamingCmdRunner{stdout: []string{"container-out\n"}}
	dispatch := runtime.NewDispatchEngine(runtime.DispatchEngineOptions{
		Host: host,
		Container: runtime.NewPodmanEngine(runtime.PodmanEngineOptions{
			Runner: containerRunner,
		}),
	})

	t.Run("host route streams from the host engine", func(t *testing.T) {
		t.Parallel()
		stdout := newLiveRecorder()
		res, err := dispatch.ExecStream(
			t.Context(), "", t.TempDir(), []string{"/bin/sh", "-c", "printf 'host-out\n'"},
			nil, nil, stdout, newLiveRecorder(),
		)
		require.NoError(t, err)
		assert.Equal(t, "host-out\n", res.Stdout)
		assert.Equal(t, "host-out\n", stdout.joined())
	})

	t.Run("container route streams from the container engine", func(t *testing.T) {
		t.Parallel()
		stdout := newLiveRecorder()
		res, err := dispatch.ExecStream(
			t.Context(), "ctr-1", "/workspace", []string{"/bin/tool"},
			nil, nil, stdout, newLiveRecorder(),
		)
		require.NoError(t, err)
		assert.Equal(t, "container-out\n", res.Stdout)
		assert.Equal(t, "container-out\n", stdout.joined())
	})
}

// TestExecOutputStreamsContextRoundTrip proves the ctx hook used to reach an engine without changing
// any Exec signature carries both writers and tolerates a nil context.
func TestExecOutputStreamsContextRoundTrip(t *testing.T) {
	t.Parallel()

	stdout := newLiveRecorder()
	stderr := newLiveRecorder()

	ctx := runtime.WithExecOutputStreams(context.Background(), stdout, stderr)
	gotOut, gotErr := runtime.ExecOutputStreamsFromContext(ctx)
	require.NotNil(t, gotOut)
	require.NotNil(t, gotErr)
	_, _ = io.WriteString(gotOut, "out")
	_, _ = io.WriteString(gotErr, "err")
	assert.Equal(t, "out", stdout.joined())
	assert.Equal(t, "err", stderr.joined())

	out, errOut := runtime.ExecOutputStreamsFromContext(context.Background())
	assert.Nil(t, out)
	assert.Nil(t, errOut)
	assert.NotNil(t, runtime.WithExecOutputStreams(context.TODO(), nil, nil))
}

// TestSafeStreamWriterSwallowsFailingWriter proves a broken live consumer can never kill the tool
// process: the engine keeps writing to its own capture and just stops forwarding.
func TestSafeStreamWriterSwallowsFailingWriter(t *testing.T) {
	t.Parallel()

	buf := runtime.NewCappedBuffer(runtime.DefaultMaxCapturedStdioBytes + 1)
	writer := io.MultiWriter(buf, runtime.NewSafeStreamWriter(brokenStreamConsumer{}))
	n, err := writer.Write([]byte("kept"))
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	assert.Equal(t, "kept", buf.String())
}

type brokenStreamConsumer struct{}

func (brokenStreamConsumer) Write([]byte) (int, error) { return 0, errors.New("consumer is gone") }
