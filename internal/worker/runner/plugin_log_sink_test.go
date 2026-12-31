package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	"github.com/lonegunmanb/sofa/internal/provider"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingWarnings collects onWarn callbacks in a concurrency-safe slice.
type recordingWarnings struct {
	mu   sync.Mutex
	msgs []string
}

func (r *recordingWarnings) warn(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, line)
}

func (r *recordingWarnings) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

func (r *recordingWarnings) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.msgs)
}

func TestPluginLogSinkPersistsAfterExecRootRemoval(t *testing.T) {
	baseTempRoot := t.TempDir()
	execRoot := filepath.Join(baseTempRoot, "exec-abc")
	require.NoError(t, os.MkdirAll(execRoot, 0o700))

	logPath := filepath.Join(baseTempRoot, "plugin-logs", "run-1", "node-a-e1-work-r0.log")
	sink, err := newPluginLogSink(logPath, nil)
	require.NoError(t, err)
	require.NotNil(t, sink)

	stderr := sink.StderrWriter()
	require.NotNil(t, stderr)
	_, err = stderr.Write([]byte("plugin-stderr-line\nsecond-line\n"))
	require.NoError(t, err)
	sink.Logger().Info("hclog-line")
	require.NoError(t, sink.Close())

	// The exec root is destroyed by the runner's deferred cleanup; the log must survive it.
	require.NoError(t, os.RemoveAll(execRoot))
	assert.NoDirExists(t, execRoot)

	info, err := os.Stat(logPath)
	require.NoError(t, err, "plugin log must survive execRoot removal")
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	dirInfo, err := os.Stat(filepath.Dir(logPath))
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())
	}

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	content := string(raw)
	assert.Contains(t, content, "plugin-stderr-line")
	assert.Contains(t, content, "second-line")
	assert.Contains(t, content, "hclog-line")
}

type discardWriteCloser struct{}

func (discardWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (discardWriteCloser) Close() error                { return nil }

func TestPluginLogSinkFragmentedWritesGrowAmortized(t *testing.T) {
	sink := newPluginLogSinkFromFile("", discardWriteCloser{}, nil)
	chunk := bytes.Repeat([]byte("x"), 4096)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 256 {
		n, err := sink.Write(chunk)
		require.NoError(t, err)
		require.Equal(t, len(chunk), n)
	}
	runtime.ReadMemStats(&after)
	sink.mu.Lock()
	pending := len(sink.buffers[pluginLogChannelRaw])
	sink.mu.Unlock()
	assert.Equal(t, 256*4096, pending, "every fragment must be buffered until a newline arrives")
	allocated := after.TotalAlloc - before.TotalAlloc
	assert.LessOrEqual(t, allocated, uint64(16<<20),
		"fragmented writes must grow the pending line amortized instead of copying it on every write")
	require.NoError(t, sink.Close())
}

func TestPluginLogSinkFlushesPartialLineOnClose(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "plugin-logs", "partial.log")
	sink, err := newPluginLogSink(logPath, nil)
	require.NoError(t, err)

	_, err = sink.StderrWriter().Write([]byte("no-trailing-newline"))
	require.NoError(t, err)
	require.NoError(t, sink.Close())

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, "no-trailing-newline\n", string(raw), "partial line must be flushed as a full line on Close")
}

func TestPluginLogSinkPreservesLoneTrailingCarriageReturn(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "plugin-logs", "lone-cr.log")
	sink, err := newPluginLogSink(logPath, nil)
	require.NoError(t, err)

	// No LF was ever observed, so this carriage return is not a CRLF terminator and must survive
	// byte-for-byte; only the line terminator appended by the flush is added (QC-004).
	_, err = sink.StderrWriter().Write([]byte("lone-cr-tail\r"))
	require.NoError(t, err)
	require.NoError(t, sink.Close())

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, "lone-cr-tail\r\n", string(raw), "a lone trailing CR must not be normalised away")

	// A CR that does precede an LF is still normalised.
	logPath = filepath.Join(t.TempDir(), "plugin-logs", "crlf-still.log")
	sink, err = newPluginLogSink(logPath, nil)
	require.NoError(t, err)
	_, err = sink.StderrWriter().Write([]byte("crlf-line\r\n"))
	require.NoError(t, err)
	require.NoError(t, sink.Close())
	raw, err = os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, "crlf-line\n", string(raw), "CRLF must still be normalised")
}

func TestPluginLogSinkNormalizesCarriageReturns(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "plugin-logs", "crlf.log")
	sink, err := newPluginLogSink(logPath, nil)
	require.NoError(t, err)

	_, err = sink.StderrWriter().Write([]byte("first\r\nsecond\r\n"))
	require.NoError(t, err)
	require.NoError(t, sink.Close())

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, "first\nsecond\n", string(raw))
}

func TestPluginLogSinkWarnsTruncatesAndRedacts(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "plugin-logs", "warn.log")
	rec := &recordingWarnings{}
	sink, err := newPluginLogSink(logPath, rec.warn)
	require.NoError(t, err)

	longLine := "warn " + strings.Repeat("x", 2000)
	secretLine := "error sk_live_ABC123SECRET ghp_TOKEN456SECRET api_key=KEY789SECRET"
	payload := strings.Join([]string{
		"ordinary progress line",
		"ERROR something failed",
		"Traceback (most recent call last):",
		longLine,
		secretLine,
		"fatal " + strings.Repeat("事故", 400),
		"harmless info",
	}, "\n") + "\n"
	_, err = sink.StderrWriter().Write([]byte(payload))
	require.NoError(t, err)
	require.NoError(t, sink.Close())

	msgs := rec.all()
	require.Len(t, msgs, 5, "only the five warning lines may reach onWarn")

	for _, msg := range msgs {
		assert.LessOrEqual(t, len(msg), 512, "callback line must be truncated to <= 512 bytes")
		assert.True(t, utf8.ValidString(msg), "truncation must not split a UTF-8 rune")
	}

	assert.Contains(t, msgs[0], "ERROR something failed")
	assert.Contains(t, msgs[1], "Traceback")

	var longMsg string
	for _, msg := range msgs {
		if strings.Contains(msg, "xxxx") {
			longMsg = msg
		}
	}
	require.NotEmpty(t, longMsg, "the 2000-byte warning line must be forwarded truncated")

	secretMsg := msgs[len(msgs)-2]
	for _, leaked := range []string{"ABC123SECRET", "TOKEN456SECRET", "KEY789SECRET"} {
		assert.NotContains(t, secretMsg, leaked, "secret %q must never be forwarded", leaked)
	}
	assert.Contains(t, secretMsg, "[REDACTED]")

	// The file always keeps the original, untruncated, unredacted lines.
	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	content := string(raw)
	assert.Contains(t, content, longLine, "file must keep the full untruncated warning line")
	assert.Contains(t, content, secretLine, "file must keep the original secret-bearing line")
	assert.Contains(t, content, "ordinary progress line")
}

func TestPluginLogSinkCapsWarningsAt50(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "plugin-logs", "cap.log")
	rec := &recordingWarnings{}
	sink, err := newPluginLogSink(logPath, rec.warn)
	require.NoError(t, err)

	payload := strings.Repeat("WARN line w\nWARN line ww\nWARN line www\n", 17)
	_, err = sink.StderrWriter().Write([]byte(payload))
	require.NoError(t, err)
	require.NoError(t, sink.Close())

	assert.Equal(t, pluginLogWarnCallbackCap, rec.count(), "onWarn must be capped at 50 invocations per sink")

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, 51, strings.Count(string(raw), "WARN line"), "the file must record every line")
}

func TestPluginLogSinkConcurrentWriters(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "plugin-logs", "concurrent.log")
	rec := &recordingWarnings{}
	sink, err := newPluginLogSink(logPath, rec.warn)
	require.NoError(t, err)

	const writers = 4
	const linesPerWriter = 5
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(writers)
	for w := 0; w < writers; w++ {
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < linesPerWriter; i++ {
				_, _ = sink.StderrWriter().Write([]byte("worker-write-line\n"))
			}
			sink.Logger().Info("hclog-direct-write")
		}()
	}
	close(start)
	wg.Wait()
	require.NoError(t, sink.Close())

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	content := string(raw)
	assert.Equal(t, writers*linesPerWriter, strings.Count(content, "worker-write-line"), "every whole line must be written")
	for _, line := range strings.Split(strings.TrimSuffix(content, "\n"), "\n") {
		assert.NotEmpty(t, line, "no interleaved partial lines may produce empty rows")
	}
}

// blockingLogFile is an io.WriteCloser whose Write blocks while persisting one nominated line, so a
// test can hold a sink write mid-payload and interleave a Close deterministically.
type blockingLogFile struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	blockOn string
	blocked chan struct{}
	release chan struct{}
	once    sync.Once
	closed  bool
}

func newBlockingLogFile(blockOn string) *blockingLogFile {
	return &blockingLogFile{
		blockOn: blockOn,
		blocked: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (f *blockingLogFile) Write(p []byte) (int, error) {
	if string(p) == f.blockOn {
		f.once.Do(func() { close(f.blocked) })
		<-f.release
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, os.ErrClosed
	}
	return f.buf.Write(p)
}

func (f *blockingLogFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *blockingLogFile) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buf.String()
}

func (f *blockingLogFile) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// TestPluginLogSinkCloseDoesNotDropPartialWrite is the QC-009 regression: Close must not close the
// file between two lines of a payload it has already accepted. The entire payload is persisted, or
// (for a write that starts after Close) the entire payload is discarded -- never a persisted prefix.
func TestPluginLogSinkCloseDoesNotDropPartialWrite(t *testing.T) {
	file := newBlockingLogFile("second\n")
	sink := newPluginLogSinkFromFile("atomic.log", file, nil)

	writeDone := make(chan error, 1)
	go func() {
		_, err := sink.StderrWriter().Write([]byte("first\nsecond\nthird\n"))
		writeDone <- err
	}()
	<-file.blocked // "first" is persisted, "second" is being written: the payload is mid-flight.

	closeDone := make(chan error, 1)
	go func() { closeDone <- sink.Close() }()

	select {
	case err := <-closeDone:
		t.Fatalf("Close must wait for the in-flight write instead of closing the file mid-payload: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(file.release)
	require.NoError(t, <-writeDone, "the in-flight write must be accepted")
	require.NoError(t, <-closeDone, "Close must succeed once the write completes")

	assert.Equal(t, "first\nsecond\nthird\n", file.String(),
		"an accepted write must be persisted entirely; Close may never drop its tail")
	assert.True(t, file.isClosed(), "Close must still close the underlying file")

	// The mirror case: a write that starts after Close is discarded whole, never partially.
	n, err := sink.StderrWriter().Write([]byte("late-1\nlate-2\n"))
	require.NoError(t, err)
	assert.Equal(t, len("late-1\nlate-2\n"), n, "post-close writes are accepted and discarded")
	assert.Equal(t, "first\nsecond\nthird\n", file.String(), "a discarded write must leave no prefix")
}

func TestPluginLogSinkCloseIsIdempotent(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "plugin-logs", "close.log")
	sink, err := newPluginLogSink(logPath, nil)
	require.NoError(t, err)

	_, err = sink.StderrWriter().Write([]byte("before-close\n"))
	require.NoError(t, err)
	require.NoError(t, sink.Close())
	require.NoError(t, sink.Close(), "second Close must be a no-op")
	require.NoError(t, sink.Close(), "close must stay idempotent")

	n, err := sink.StderrWriter().Write([]byte("after-close\n"))
	require.NoError(t, err, "post-close writes must not error")
	assert.Equal(t, len("after-close\n"), n)

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "before-close")
	assert.NotContains(t, string(raw), "after-close")
}

func TestPluginLogSinkRejectsEmptyPath(t *testing.T) {
	sink, err := newPluginLogSink("  ", nil)
	require.Error(t, err)
	assert.Nil(t, sink)
	assert.Contains(t, err.Error(), "path")
}

func TestPluginLogSinkNilIsSafe(t *testing.T) {
	var sink *pluginLogSink
	assert.NotNil(t, sink.Logger(), "nil sink must still yield a usable logger")
	_, err := sink.StderrWriter().Write([]byte("discarded"))
	require.NoError(t, err)
	require.NoError(t, sink.Close())
}

func TestPluginLogSinkDeliversWarningsInFileOrder(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "plugin-logs", "order.log")
	rec := &recordingWarnings{}
	sink, err := newPluginLogSink(logPath, rec.warn)
	require.NoError(t, err)

	const writers = 4
	const linesPerWriter = 3
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(writers)
	for w := 0; w < writers; w++ {
		go func(id int) {
			defer wg.Done()
			<-start
			for i := 0; i < linesPerWriter; i++ {
				_, _ = fmt.Fprintf(sink.StderrWriter(), "WARN ordered-%d-%03d\n", id, i)
			}
		}(w)
	}
	close(start)
	wg.Wait()
	require.NoError(t, sink.Close())

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	var want []string
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		if strings.Contains(line, "WARN ordered-") {
			want = append(want, line)
		}
	}
	require.Len(t, want, writers*linesPerWriter)
	// The dispatcher must deliver callbacks in exactly the order the lines were persisted.
	assert.Equal(t, want, rec.all(), "onWarn callbacks must follow file order")
}

func TestPluginLogSinkKeepsStderrStreamsIndependent(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "plugin-logs", "streams.log")
	rec := &recordingWarnings{}
	sink, err := newPluginLogSink(logPath, rec.warn)
	require.NoError(t, err)

	raw := sink.StderrWriter()
	synced := sink.SyncStderrWriter()
	require.NotSame(t, raw, synced, "each stderr channel needs its own line-assembly buffer")

	// Deterministic interleaving: the raw channel emits half a line, the muxer channel a whole
	// line, then the raw channel finishes its line. A shared buffer would splice these into
	// "harmless-error-line", wrongly turning a harmless line into a warning (QC-003).
	_, err = raw.Write([]byte("harmless-"))
	require.NoError(t, err)
	_, err = synced.Write([]byte("error-line\n"))
	require.NoError(t, err)
	_, err = raw.Write([]byte("tail\n"))
	require.NoError(t, err)
	require.NoError(t, sink.Close())

	fileRaw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Equal(t, "error-line\nharmless-tail\n", string(fileRaw),
		"fragments from different stderr channels must never be concatenated")

	assert.Equal(t, []string{"error-line"}, rec.all(),
		"only the real muxer line is a warning; the spliced raw line must not become one")
}

// --- WorkerRunner round wiring (QC-002) -------------------------------------------------------
// These tests drive the real runWorkAttempt/runQCRound code paths with an injected launcher so the
// per-round sink wiring, the warning->Event mapping and the handle-close/sink-close ordering are
// asserted directly instead of being inferred from sink/launcher unit tests.

type pluginSinkOpener struct {
	openErr error
	opens   int
}

func (o *pluginSinkOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	return V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: "fake"}), nil
}

func (o *pluginSinkOpener) Open(context.Context, harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	o.opens++
	return nil, o.openErr
}

type pluginSinkHandle struct {
	opener    *pluginSinkOpener
	closeErrs []error
	closed    int
	inClose   func()
}

func (h *pluginSinkHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *pluginSinkHandle) ContainerID() string           { return "" }
func (h *pluginSinkHandle) Close() error {
	h.closed++
	if h.inClose != nil {
		h.inClose()
	}
	if len(h.closeErrs) > 0 {
		err := h.closeErrs[0]
		h.closeErrs = h.closeErrs[1:]
		return err
	}
	return nil
}

type pluginSinkLauncher struct {
	mu       sync.Mutex
	requests []SessionLaunchRequest
	handle   *pluginSinkHandle
	// onLaunch simulates plugin diagnostics emitted during the round, before the handle closes.
	onLaunch func(SessionLaunchRequest)
}

func (l *pluginSinkLauncher) Launch(_ context.Context, req SessionLaunchRequest) (SessionHandle, error) {
	l.mu.Lock()
	l.requests = append(l.requests, req)
	l.mu.Unlock()
	if l.onLaunch != nil {
		l.onLaunch(req)
	}
	return l.handle, nil
}

func (l *pluginSinkLauncher) lastRequest(t *testing.T) SessionLaunchRequest {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	require.NotEmpty(t, l.requests, "the round must reach the session launcher exactly once")
	return l.requests[len(l.requests)-1]
}

type pluginSinkEvents struct {
	mu     sync.Mutex
	events []harnessruntime.Event
}

func (e *pluginSinkEvents) record(ev harnessruntime.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, ev)
}

func (e *pluginSinkEvents) warnings() []harnessruntime.Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]harnessruntime.Event, 0, len(e.events))
	for _, ev := range e.events {
		if ev.Kind == harnessruntime.EventSessionWarning {
			out = append(out, ev)
		}
	}
	return out
}

func newPluginSinkRunner(launcher *pluginSinkLauncher) *WorkerRunner {
	return &WorkerRunner{deps: WorkerRunnerDeps{SessionLauncher: launcher}}
}

func pluginLogTestRound(t *testing.T, tempRoot, runID, nodeAddr string, epoch uint64, events *pluginSinkEvents) NodeExecutionRequest {
	t.Helper()
	return NodeExecutionRequest{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Epoch:    epoch,
		TempRoot: tempRoot,
		OnEvent:  events.record,
		Worker:   workerspec.Config{QC: &workerspec.QCConfig{}},
	}
}

func expectedPluginLogPath(tempRoot, runID, nodeAddr, phase string, epoch uint64, round int) string {
	return filepath.Join(
		tempRoot,
		"plugin-logs",
		sanitizePathSegment(runID, "run"),
		fmt.Sprintf("%s-e%d-%s-r%d.log", sanitizeNodeDirSegment(nodeAddr), epoch, phase, round),
	)
}

// workAttemptParamsForTest builds the minimal Work params that reach the launcher. The fake opener
// fails so RunWorkPhase returns immediately, which still exercises the close ordering.
func workAttemptParamsForTest(t *testing.T, req NodeExecutionRequest, round int) workAttemptParams {
	t.Helper()
	return workAttemptParams{
		Req:     req,
		Round:   round,
		Harness: harnessspec.HarnessConfig{Name: "fake"},
		RetryPolicy: provider.RetryPolicy{
			Interval:         time.Millisecond,
			MaxInterval:      time.Millisecond,
			LifecycleRetries: 0,
		},
	}
}

func TestRunWorkAttemptWiresPerRoundPluginLogSink(t *testing.T) {
	tempRoot := t.TempDir()
	events := &pluginSinkEvents{}
	openErr := errors.New("fake open failure")
	opener := &pluginSinkOpener{openErr: openErr}
	handle := &pluginSinkHandle{opener: opener}
	launcher := &pluginSinkLauncher{handle: handle}
	launcher.onLaunch = func(req SessionLaunchRequest) {
		require.NotNil(t, req.PluginStderr, "Work rounds must pass the per-round sink writer")
		require.NotNil(t, req.PluginLogger, "Work rounds must pass the per-round sink logger")
		_, _ = req.PluginStderr.Write([]byte("ERROR plugin-boom\n"))
		req.PluginLogger.Warn("plugin-sdk-line")
	}
	handle.inClose = func() {
		req := launcher.lastRequest(t)
		// A post-close sink would silently drop these, so their presence proves the ordering. The
		// unterminated tail additionally proves the sink's flush ran after this write.
		_, _ = req.PluginStderr.Write([]byte("handle-close-marker\n"))
		_, _ = req.PluginStderr.Write([]byte("handle-close-partial"))
	}

	runner := newPluginSinkRunner(launcher)
	req := pluginLogTestRound(t, tempRoot, "run-plug-work", "worker.a", 2, events)
	_, err := runner.runWorkAttempt(context.Background(), workAttemptParamsForTest(t, req, 3))
	require.Error(t, err, "the fake opener fails so the attempt must report the error")
	require.Equal(t, 1, opener.opens, "the round must reach the plugin opener despite capturing diagnostics")
	assert.Contains(t, err.Error(), openErr.Error(),
		"the opener error must survive the plugin-log capture path instead of being replaced")

	assert.Equal(t, 1, handle.closed, "the handle must be closed exactly once")

	logPath := expectedPluginLogPath(tempRoot, "run-plug-work", "worker.a", "work", 2, 3)
	raw, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr, "the Work round must write its own plugin log file")
	content := string(raw)
	assert.Contains(t, content, "plugin-boom", "stderr from the round must land in that round's file")
	assert.Contains(t, content, "plugin-sdk-line",
		"the hclog logger passed to the round must write into that round's file, not only be non-nil")
	assert.Contains(t, content, "handle-close-marker", "the sink must stay open until handle.Close() has run")
	assert.Contains(t, content, "handle-close-partial\n",
		"the sink must be flushed after handle.Close() so the plugin's last unterminated line is kept")

	// Writes performed after the attempt returned must be dropped, which only holds if the sink was
	// closed after handle.Close() (QC-002).
	launched := launcher.lastRequest(t)
	_, writeErr := launched.PluginStderr.Write([]byte("ERROR post-attempt-marker\n"))
	require.NoError(t, writeErr, "post-close writes must stay non-fatal")
	launched.PluginLogger.Error("post-attempt-log-marker")
	afterRaw, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	assert.NotContains(t, string(afterRaw), "post-attempt-marker", "the sink must be closed once the attempt returns")
	assert.NotContains(t, string(afterRaw), "post-attempt-log-marker", "the logger must be closed with the sink")

	warnings := events.warnings()
	require.Len(t, warnings, 1, "exactly one warning line was emitted by the fake plugin")
	assert.Equal(t, "work", warnings[0].SessionRole)
	assert.Equal(t, 3, warnings[0].Round)
	assert.Contains(t, warnings[0].Text, "plugin-boom")
}

func TestRunQCRoundWiresPerRoundPluginLogSink(t *testing.T) {
	tempRoot := t.TempDir()
	events := &pluginSinkEvents{}
	execRoot := filepath.Join(tempRoot, "exec-qc")
	require.NoError(t, os.MkdirAll(execRoot, 0o700))
	openErr := errors.New("fake open failure")
	opener := &pluginSinkOpener{openErr: openErr}
	handle := &pluginSinkHandle{opener: opener}
	launcher := &pluginSinkLauncher{handle: handle}
	launcher.onLaunch = func(req SessionLaunchRequest) {
		require.Equal(t, "qc", req.Phase)
		require.NotNil(t, req.PluginStderr, "QC rounds must pass the per-round sink writer")
		require.NotNil(t, req.PluginLogger, "QC rounds must pass the per-round sink logger")
		_, _ = req.PluginStderr.Write([]byte("Traceback (most recent call last):\n"))
		req.PluginLogger.Warn("qc-sdk-line")
	}
	handle.inClose = func() {
		req := launcher.lastRequest(t)
		_, _ = req.PluginStderr.Write([]byte("handle-close-marker\n"))
		_, _ = req.PluginStderr.Write([]byte("handle-close-partial"))
	}

	runner := newPluginSinkRunner(launcher)
	req := pluginLogTestRound(t, tempRoot, "run-plug-qc", "worker.qc", 5, events)
	// The fake opener always fails, so disable lifecycle retries and the backoff sleep: the QC round
	// must reach the opener exactly once instead of retrying for the default 10 attempts.
	noRetries := 0
	req.Worker.Retry = provider.RetryOverride{LifecycleRetries: &noRetries}
	req.Sleep = func(context.Context, time.Duration) error { return nil }
	_, err := runner.runQCRound(context.Background(), req, qcRoundParams{
		Round:    1,
		Criteria: map[string]string{"tests": "must pass"},
		ExecRoot: execRoot,
	})
	require.Error(t, err, "the fake opener fails so the QC round must report the error")
	require.Equal(t, 1, opener.opens, "the QC round must reach the plugin opener despite capturing diagnostics")
	assert.Contains(t, err.Error(), openErr.Error(),
		"the opener error must survive the plugin-log capture path instead of being replaced")
	assert.Equal(t, 1, handle.closed, "the handle must be closed exactly once")

	logPath := expectedPluginLogPath(tempRoot, "run-plug-qc", "worker.qc", "qc", 5, 1)
	raw, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr, "the QC round must write its own plugin log file")
	content := string(raw)
	assert.Contains(t, content, "Traceback")
	assert.Contains(t, content, "qc-sdk-line",
		"the hclog logger passed to the QC round must write into that round's file, not only be non-nil")
	assert.Contains(t, content, "handle-close-marker", "the sink must stay open until handle.Close() has run")
	assert.Contains(t, content, "handle-close-partial\n",
		"the sink must be flushed after handle.Close() so the plugin's last unterminated line is kept")

	launched := launcher.lastRequest(t)
	_, writeErr := launched.PluginStderr.Write([]byte("ERROR post-attempt-marker\n"))
	require.NoError(t, writeErr)
	launched.PluginLogger.Error("post-attempt-log-marker")
	afterRaw, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	assert.NotContains(t, string(afterRaw), "post-attempt-marker", "the sink must be closed once the round returns")
	assert.NotContains(t, string(afterRaw), "post-attempt-log-marker")

	warnings := events.warnings()
	require.Len(t, warnings, 1)
	assert.Equal(t, "qc", warnings[0].SessionRole)
	assert.Equal(t, 1, warnings[0].Round)
	assert.Contains(t, warnings[0].Text, "Traceback")
}

func TestRunWorkAttemptContinuesWhenPluginLogSinkCannotBeCreated(t *testing.T) {
	tempRoot := t.TempDir()
	// A regular file where the plugin-logs directory belongs makes sink creation fail.
	require.NoError(t, os.WriteFile(filepath.Join(tempRoot, "plugin-logs"), []byte("blocked"), 0o600))

	events := &pluginSinkEvents{}
	openErr := errors.New("fake open failure")
	opener := &pluginSinkOpener{openErr: openErr}
	handle := &pluginSinkHandle{opener: opener}
	launcher := &pluginSinkLauncher{handle: handle}

	runner := newPluginSinkRunner(launcher)
	req := pluginLogTestRound(t, tempRoot, "run-plug-fail", "worker.a", 1, events)
	_, err := runner.runWorkAttempt(context.Background(), workAttemptParamsForTest(t, req, 0))
	require.Error(t, err, "the attempt reports the fake opener error, not a capture error")
	require.Equal(t, 1, opener.opens, "a capture failure must not prevent the plugin opener from running")
	assert.Contains(t, err.Error(), openErr.Error(),
		"the opener error must survive instead of being replaced by the capture error")

	assert.Equal(t, 1, handle.closed, "a capture failure must not stop the round from running")
	lastReq := launcher.lastRequest(t)
	assert.NotNil(t, lastReq.PluginLogger, "the nil sink must still yield a usable logger")
	assert.NotNil(t, lastReq.PluginStderr, "the nil sink must still yield a usable writer")

	warnings := events.warnings()
	require.Len(t, warnings, 1, "sink creation failure must emit exactly one best-effort warning")
	assert.Equal(t, "work", warnings[0].SessionRole)
	assert.Equal(t, 0, warnings[0].Round)
	assert.Contains(t, warnings[0].Text, "plugin log capture disabled")
}

func TestRunQCRoundContinuesWhenPluginLogSinkCannotBeCreated(t *testing.T) {
	tempRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tempRoot, "plugin-logs"), []byte("blocked"), 0o600))

	events := &pluginSinkEvents{}
	execRoot := filepath.Join(tempRoot, "exec-qc-fail")
	require.NoError(t, os.MkdirAll(execRoot, 0o700))
	openErr := errors.New("fake open failure")
	opener := &pluginSinkOpener{openErr: openErr}
	handle := &pluginSinkHandle{opener: opener}
	launcher := &pluginSinkLauncher{handle: handle}

	runner := newPluginSinkRunner(launcher)
	req := pluginLogTestRound(t, tempRoot, "run-plug-qc-fail", "worker.qc", 7, events)
	noRetries := 0
	req.Worker.Retry = provider.RetryOverride{LifecycleRetries: &noRetries}
	req.Sleep = func(context.Context, time.Duration) error { return nil }
	_, err := runner.runQCRound(context.Background(), req, qcRoundParams{
		Round:    2,
		Criteria: map[string]string{"tests": "must pass"},
		ExecRoot: execRoot,
	})
	require.Error(t, err, "the round reports the fake opener error, not a capture error")
	require.Equal(t, 1, opener.opens, "a capture failure must not prevent the plugin opener from running")
	assert.Contains(t, err.Error(), openErr.Error(),
		"the opener error must survive instead of being replaced by the capture error")

	assert.Equal(t, 1, handle.closed, "a capture failure must not stop the QC round from running")
	lastReq := launcher.lastRequest(t)
	assert.NotNil(t, lastReq.PluginLogger, "the nil sink must still yield a usable logger")
	assert.NotNil(t, lastReq.PluginStderr, "the nil sink must still yield a usable writer")

	warnings := events.warnings()
	require.Len(t, warnings, 1, "sink creation failure must emit exactly one best-effort warning")
	assert.Equal(t, "qc", warnings[0].SessionRole)
	assert.Equal(t, 2, warnings[0].Round)
	assert.Contains(t, warnings[0].Text, "plugin log capture disabled")
}

func TestNewRoundPluginLogSinkRejectsUnwritableTempRoot(t *testing.T) {
	tempRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tempRoot, "plugin-logs"), []byte("blocked"), 0o600))
	events := &pluginSinkEvents{}

	sink, err := newRoundPluginLogSink(pluginLogTestRound(t, tempRoot, "run-x", "worker.a", 1, events), "qc", 4)
	require.Error(t, err)
	assert.Nil(t, sink, "a failed sink must be nil so callers can continue")

	warnings := events.warnings()
	require.Len(t, warnings, 1)
	assert.Equal(t, "qc", warnings[0].SessionRole)
	assert.Equal(t, 4, warnings[0].Round)

	require.NotNil(t, sink.Logger())
	_, writeErr := sink.StderrWriter().Write([]byte("discarded"))
	require.NoError(t, writeErr)
	require.NoError(t, sink.Close())
}
