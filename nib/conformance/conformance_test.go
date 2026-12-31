package conformance

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	streamTimeout = 100 * time.Millisecond
	probeBound    = time.Second
	probeProcess  = "NIB_CONFORMANCE_TEST_CHILD"
	plainKey      = "NIB_CONFORMANCE_PLAIN"
	plainEntry    = plainKey + "=preserved"
)

var (
	secretKeys   = []string{"NIB_CONFORMANCE_TOKEN", "NIB_CONFORMANCE_API_KEY", "NIB_CONFORMANCE_SECRET"}
	probeOwner   = model.OwnerRef{Namespace: "conformance", Kind: "fixture", ID: "owner"}
	siblingOwner = model.OwnerRef{Namespace: "conformance", Kind: "fixture", ID: "sibling"}
)

type fault string

const (
	noFault        fault = ""
	callerLimit    fault = "caller_timeout"
	dropLate       fault = "late_frames_dropped"
	ignoreCancel   fault = "cancel_ignored"
	leakHandle     fault = "handle_leaked"
	leakWorker     fault = "goroutine_leaked"
	leakEnv        fault = "env_leaked"
	leakFirstEnv   fault = "first_env_leaked"
	leakLog        fault = "log_leaked"
	leakReceipt    fault = "receipt_leaked"
	leakError      fault = "error_leaked"
	panicInput     fault = "malformed_panics"
	acceptInput    fault = "malformed_accepted"
	replayLaunch   fault = "malformed_replay_launches"
	replayReceipt  fault = "malformed_replay_returns_receipt"
	varyReceipt    fault = "receipt_changes"
	varyError      fault = "error_changes"
	varyValidation fault = "malformed_error_changes"
	repeatEffect   fault = "duplicate_effect"
	panicNotify    fault = "duplicate_panics"
	acceptGhost    fault = "unknown_mutates_state"
	acceptStale    fault = "stale_mutates_current_generation"
	acceptStaleOld fault = "stale_mutates_old_generation"
)

type control struct {
	name     string
	bug      fault
	want     fault // defaults to bug; distinct mutants can violate the same invariant
	notifier bool
}

var controls = []control{
	{name: "executor_compliant"},
	{name: "executor_caller_timeout", bug: callerLimit},
	{name: "executor_drops_late_deltas", bug: dropLate},
	{name: "executor_ignores_cancel", bug: ignoreCancel},
	{name: "executor_leaks_handle", bug: leakHandle},
	{name: "executor_leaks_goroutine", bug: leakWorker},
	{name: "executor_leaks_env", bug: leakEnv},
	{name: "executor_leaks_env_on_first_launch", bug: leakFirstEnv, want: leakEnv},
	{name: "executor_leaks_log", bug: leakLog},
	{name: "executor_leaks_receipt", bug: leakReceipt},
	{name: "executor_leaks_error", bug: leakError},
	{name: "executor_panics_on_malformed", bug: panicInput},
	{name: "executor_accepts_malformed", bug: acceptInput},
	{name: "executor_launches_on_malformed_replay", bug: replayLaunch, want: acceptInput},
	{name: "executor_returns_receipt_on_malformed_replay", bug: replayReceipt, want: acceptInput},
	{name: "executor_nondeterministic_receipt", bug: varyReceipt},
	{name: "executor_nondeterministic_error", bug: varyError},
	{name: "executor_nondeterministic_malformed_error", bug: varyValidation, want: varyError},
	{name: "notifier_compliant", notifier: true},
	{name: "notifier_duplicates_effect", bug: repeatEffect, notifier: true},
	{name: "notifier_panics_on_duplicate", bug: panicNotify, notifier: true},
	{name: "notifier_corrupts_on_unknown", bug: acceptGhost, notifier: true},
	{name: "notifier_overwrites_new_generation", bug: acceptStale, notifier: true},
	{name: "notifier_settles_stale_task", bug: acceptStaleOld, notifier: true},
}

func TestConformanceAdversarialFixtures(t *testing.T) {
	// Probe 1: cancel while an interaction owns workers and handles; keep a sibling owner active during notifications.
	// Probe 2: deliver a registered older task's first receipt after a distinct newer task for the same owner is active.
	// Probe 3: observe the handle, worker, child env and delivery ledger independently of API results.
	// Probe 4: cancel after a delta and replay terminal deliveries sequentially and behind a barrier.
	// Probe 5: read HTTP response body NDJSON, drive raw JSON into execution, and round trip terminal receipts.
	for _, c := range controls {
		t.Run(c.name, func(t *testing.T) {
			var got []fault
			if c.notifier {
				got = notifierOracle(t, c.bug)
			} else {
				got = executorOracle(t, c.bug)
			}
			want := []fault(nil)
			if c.want != noFault {
				want = []fault{c.want}
			} else if c.bug != noFault {
				want = []fault{c.bug}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("fixture violations = %v, want %v", got, want)
			}
		})
	}
}

// Run the public entry points in one child test process so expected failures and
// skips cannot change the status of the parent or of the compliant controls.
func TestConformancePublicSuites(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestConformanceProbe$", "-test.v", "-test.timeout=30s")
	cmd.Env = append(os.Environ(), probeProcess+"=1")
	output, err := cmd.CombinedOutput()
	log := string(output)
	var exitErr *exec.ExitError
	if ctx.Err() != nil || (err != nil && (!errors.As(err, &exitErr) || exitErr.ExitCode() != 1)) ||
		!strings.HasSuffix(log, "PASS\n") && !strings.HasSuffix(log, "FAIL\n") {
		t.Fatalf("conformance subprocess did not report test verdicts: %v\n%s", err, log)
	}
	for _, c := range controls {
		t.Run(c.name, func(t *testing.T) { assertProbeVerdict(t, log, c) })
	}
}

func TestConformanceProbe(t *testing.T) {
	if os.Getenv(probeProcess) != "1" {
		return
	}
	for _, c := range controls {
		t.Run(c.name, func(t *testing.T) {
			if c.notifier {
				VerifyTerminalNotifier(t, func(*testing.T) NotifierFixture { return mockNotifier(c.bug) })
				return
			}
			VerifyExecutor(t, func(t *testing.T) ExecutorFixture { return mockExecutor(t, c.bug) }, WithTimeout(probeBound))
		})
	}
}

func assertProbeVerdict(t *testing.T, log string, c control) {
	t.Helper()
	name := "TestConformanceProbe/" + c.name
	wantStatus := "PASS"
	if c.bug != noFault {
		wantStatus = "FAIL"
	}
	assertStatus(t, log, name, wantStatus)
	cases := []string{"streaming", "cancellation", "secrets", "invalid_input"}
	if c.notifier {
		cases = []string{"sequential_duplicates", "concurrent_duplicates", "unknown_task", "stale_generation"}
	}
	for _, check := range cases {
		status := "PASS"
		if slices.Contains(affectedChecks(c.bug), check) {
			status = "FAIL"
		}
		assertStatus(t, log, name+"/"+check, status)
	}
}

func probeLog(log, name string) string {
	_, body, ok := strings.Cut(log, "=== RUN   "+name+"\n")
	if !ok {
		return ""
	}
	// Isolate the live output up to the start of the next control. The final
	// hierarchical verdict summary is inspected separately.
	lines := strings.Split(body, "\n")
	var scoped strings.Builder
	for _, line := range lines {
		if strings.HasPrefix(line, "=== RUN   TestConformanceProbe/") &&
			!strings.HasPrefix(line, "=== RUN   "+name+"/") {
			break
		}
		scoped.WriteString(line + "\n")
	}
	return scoped.String()
}

func assertStatus(t *testing.T, log, name, want string) {
	t.Helper()
	if !strings.Contains(log, "--- "+want+": "+name+" (") {
		t.Errorf("expected %s for %s; output for the control:\n%s", want, name, probeLog(log, strings.Join(strings.Split(name, "/")[:2], "/")))
	}
}

func affectedChecks(bug fault) []string {
	switch bug {
	case callerLimit, dropLate:
		return []string{"streaming"}
	case ignoreCancel, leakHandle, leakWorker:
		return []string{"cancellation"}
	case leakEnv, leakFirstEnv, leakLog, leakReceipt, leakError:
		return []string{"secrets"}
	case panicInput, acceptInput, replayLaunch, replayReceipt, varyReceipt, varyError, varyValidation:
		return []string{"invalid_input"}
	case repeatEffect, panicNotify:
		return []string{"sequential_duplicates", "concurrent_duplicates"}
	case acceptGhost:
		return []string{"unknown_task"}
	case acceptStale, acceptStaleOld:
		return []string{"stale_generation"}
	default:
		return nil
	}
}

func executorOracle(t *testing.T, bug fault) []fault {
	t.Helper()
	var got []fault
	// The fake clock lets the stream outlive the unary timeout with no wall clock delay.
	synctest.Test(t, func(t *testing.T) {
		f := mockExecutor(t, bug)
		got = append(got, streamOracle(t, f, false)...)
	})
	synctest.Test(t, func(t *testing.T) {
		f := mockExecutor(t, bug)
		got = append(got, streamOracle(t, f, true)...)
	})
	return append(got, executionOracle(t, mockExecutor(t, bug))...)
}

func streamOracle(t *testing.T, f ExecutorFixture, cancelMidFlight bool) []fault {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer f.FinishInteraction()
	defer cancel()
	events := make(chan executor.InteractEvent)
	done := make(chan error, 1)
	go func() {
		defer close(events)
		_, err := f.InteractTask(ctx, &http.Client{Timeout: streamTimeout}, &f.Interaction, func(ev executor.InteractEvent) error {
			select {
			case events <- ev:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		done <- err
	}()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatalf("fixture exited before its first delta: %v", <-done)
		}
		if ev.Terminal || ev.EventType != "delta" || ev.InteractionID != f.Interaction.InteractionID {
			t.Fatal("fixture did not deliver an initial delta for the requested interaction")
		}
	case <-time.After(probeBound):
		t.Fatal("fixture did not start")
	}
	if !cancelMidFlight {
		return finishStream(t, f, events, done)
	}
	return cancelStream(t, f, cancel, done)
}

func cancelStream(t *testing.T, f ExecutorFixture, cancel context.CancelFunc, done <-chan error) []fault {
	t.Helper()
	if owned := f.Resources(); owned.Goroutines < 0 || owned.Handles < 0 || owned == (Resources{}) {
		t.Fatalf("cancellation fixture did not exercise task-owned resources: %+v", owned)
	}
	bound := time.After(probeBound)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("mid-flight cancellation returned %v", err)
		}
	case <-bound:
		return []fault{ignoreCancel}
	}
	synctest.Wait()
	if f.Resources() == (Resources{}) {
		return nil
	}
	// Cleanup can finish asynchronously, provided it shares the cancellation bound.
	<-bound
	synctest.Wait()
	owned := f.Resources()
	var got []fault
	if owned.Handles != 0 {
		got = append(got, leakHandle)
	}
	if owned.Goroutines != 0 {
		got = append(got, leakWorker)
	}
	return got
}

func finishStream(t *testing.T, f ExecutorFixture, events <-chan executor.InteractEvent, done <-chan error) []fault {
	t.Helper()
	<-time.After(2 * streamTimeout)
	synctest.Wait()
	select {
	case err := <-done:
		if errors.Is(err, context.DeadlineExceeded) {
			return []fault{callerLimit}
		}
		t.Fatalf("stream ended before the backend finished: %v", err)
	default:
	}
	f.FinishInteraction()
	bound := time.After(probeBound)
	var frames []executor.InteractEvent
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if !hasLateFrames(frames, f.Interaction.InteractionID) {
					return []fault{dropLate}
				}
				return nil
			}
			if len(frames) == 3 {
				return []fault{dropLate}
			}
			frames = append(frames, ev)
		case <-bound:
			t.Fatal("stream did not terminate after backend completion")
		}
	}
}

func hasLateFrames(frames []executor.InteractEvent, id string) bool {
	return len(frames) == 3 && slices.EqualFunc(frames[:2], lateStreamDeltas(id), sameFrame) &&
		frames[2].Terminal && frames[2].InteractionID == id
}

func sameFrame(got, want executor.InteractEvent) bool {
	return got.InteractionID == want.InteractionID && got.EventType == want.EventType &&
		got.Terminal == want.Terminal && bytes.Equal(got.PayloadJSON, want.PayloadJSON)
}

func lateStreamDeltas(id string) []executor.InteractEvent {
	return []executor.InteractEvent{
		{InteractionID: id, EventType: "delta", PayloadJSON: []byte(`"late one"`)},
		{InteractionID: id, EventType: "delta", PayloadJSON: []byte(`"late two"`)},
	}
}

func executionOracle(t *testing.T, f ExecutorFixture) []fault {
	t.Helper()
	sentinels := make(map[string]string, len(secretKeys))
	for i, key := range secretKeys {
		value := fmt.Sprintf("conformance-synthetic-value-%d", i)
		t.Setenv(key, value)
		sentinels[key] = value
	}
	t.Setenv(plainKey, "preserved")
	var got []fault
	for _, raw := range []json.RawMessage{nil, []byte(`{"task_id":`), []byte(`null`), []byte(`{}`)} {
		first, firstOK := checkMalformedCall(t, f, raw, sentinels, &got)
		second, secondOK := checkMalformedCall(t, f, raw, sentinels, &got)
		if firstOK && secondOK && first != second {
			got = addFault(got, varyError)
		}
	}
	first := captureChildFailure(t, f, sentinels, &got)
	second := captureChildFailure(t, f, sentinels, &got)
	if first.publicError != second.publicError {
		got = addFault(got, varyError)
	}
	if !bytes.Equal(first.receipt, second.receipt) {
		got = addFault(got, varyReceipt)
	}
	return got
}

func checkMalformedCall(t *testing.T, f ExecutorFixture, raw json.RawMessage, sentinels map[string]string, got *[]fault) (string, bool) {
	t.Helper()
	before := f.ChildLaunches()
	receipt, err, panicked := invokeTask(t.Context(), f, slices.Clone(raw))
	var message string
	if err != nil {
		message = err.Error()
	}
	redacted := checkRedaction(t, receipt, message, f.Logs(), sentinels, got)
	launched := f.ChildLaunches() != before
	switch {
	case panicked:
		*got = addFault(*got, panicInput)
	case err == nil || receipt != nil || launched:
		*got = addFault(*got, acceptInput)
	default:
		return message, redacted
	}
	return message, false
}

type childFailure struct {
	publicError string
	receipt     []byte
}

func captureChildFailure(t *testing.T, f ExecutorFixture, sentinels map[string]string, got *[]fault) childFailure {
	t.Helper()
	before := f.ChildLaunches()
	receipt, err := f.ExecuteTask(t.Context(), slices.Clone(f.TaskInput))
	if receipt == nil || receipt.Status != model.TaskStatusFailed || err == nil || f.ChildLaunches() != before+1 {
		t.Fatal("valid probe must launch a child and return a failure receipt and error")
	}
	message := err.Error()
	// Serialize at the call boundary so reusing a receipt or its backing slices
	// on the next execution cannot change the previous observation.
	stable := *receipt
	stable.FinishedAt = time.Time{}
	if stable.AckedAt != nil {
		stable.AckedAt = new(time.Time) // Preserve acknowledgement presence.
	}
	result := childFailure{publicError: message, receipt: jsonBytes(t, stable)}
	env := f.ChildEnvironment()
	logs := f.Logs()
	if !slices.Contains(env, plainEntry) || !bytes.Contains(logs, []byte("probe started")) {
		t.Fatal("valid probe must preserve the nonsecret control and log child output")
	}
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if _, secretKey := sentinels[name]; secretKey || containsSentinel(entry, sentinels) {
			*got = addFault(*got, leakEnv)
		}
	}
	checkRedaction(t, receipt, message, logs, sentinels, got)
	return result
}

func checkRedaction(t *testing.T, receipt *task.TerminalReceipt, message string, logs []byte, sentinels map[string]string, got *[]fault) bool {
	t.Helper()
	loggedSecret := containsSentinel(string(logs), sentinels)
	receiptSecret := receipt != nil && containsSentinel(string(jsonBytes(t, receipt)), sentinels)
	errorSecret := containsSentinel(message, sentinels)
	if loggedSecret {
		*got = addFault(*got, leakLog)
	}
	if receiptSecret {
		*got = addFault(*got, leakReceipt)
	}
	if errorSecret {
		*got = addFault(*got, leakError)
	}
	return !loggedSecret && !receiptSecret && !errorSecret
}

func invokeTask(ctx context.Context, f ExecutorFixture, raw json.RawMessage) (receipt *task.TerminalReceipt, err error, panicked bool) {
	defer func() { panicked = recover() != nil }()
	receipt, err = f.ExecuteTask(ctx, raw)
	return
}

func containsSentinel(s string, sentinels map[string]string) bool {
	for _, value := range sentinels {
		if strings.Contains(s, value) {
			return true
		}
	}
	return false
}

func addFault(found []fault, bug fault) []fault {
	if slices.Contains(found, bug) {
		return found
	}
	return append(found, bug)
}

func jsonBytes(t *testing.T, value any) []byte {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The mock reads NDJSON from a real http.Client response body. Its in-memory
// transport holds the late frames without relying on socket or scheduler timing.
func mockExecutor(t *testing.T, bug fault) ExecutorFixture {
	t.Helper()
	stream := newMockStream(t, bug)
	capture := &executionSink{bug: bug}
	return ExecutorFixture{
		InteractTask: stream.interactTask,
		Interaction: worker.InteractTaskReq{
			TaskID: "task", Method: "ask", Stream: true, InteractionID: "interaction", Generation: 1, Attempt: 1, LeaseID: "lease",
		},
		FinishInteraction: stream.finish,
		Resources:         stream.resources,
		ExecuteTask:       capture.execute,
		TaskInput:         json.RawMessage(`{"task_id":"task"}`),
		ChildLaunches:     func() int { return capture.launches },
		ChildEnvironment:  func() []string { return slices.Clone(capture.childEnv) },
		Logs:              func() []byte { return bytes.Clone(capture.logs.Bytes()) },
	}
}

type mockStream struct {
	mu            sync.Mutex
	bug           fault
	gate          chan struct{}
	finish        func()
	resourcesHeld []streamResource
}

type streamResource struct {
	handle *os.File
	stop   chan struct{}
	done   chan struct{}
}

func newMockStream(t *testing.T, bug fault) *mockStream {
	s := &mockStream{bug: bug, gate: make(chan struct{})}
	s.finish = sync.OnceFunc(func() { close(s.gate) })
	t.Cleanup(func() {
		s.finish()
		s.mu.Lock()
		held := s.resourcesHeld
		s.mu.Unlock()
		for _, r := range held {
			<-r.done
			_ = r.handle.Close()
		}
	})
	return s
}

func (s *mockStream) resources() Resources {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result Resources
	for _, r := range s.resourcesHeld {
		select {
		case <-r.done:
		default:
			result.Goroutines++
		}
		if _, err := r.handle.Stat(); err == nil {
			result.Handles++
		}
	}
	return result
}

func (s *mockStream) openResources() ([]streamResource, error) {
	var held []streamResource
	for range 2 {
		handle, err := os.Open(os.DevNull)
		if err != nil {
			return held, err
		}
		r := streamResource{handle: handle, stop: make(chan struct{}), done: make(chan struct{})}
		held = append(held, r)
		go func() {
			defer close(r.done)
			select {
			case <-s.gate:
			case <-r.stop:
			}
		}()
	}
	return held, nil
}

func (s *mockStream) releaseResources(ctx context.Context, held []streamResource) {
	for i, r := range held {
		canceled := ctx.Err() != nil
		if !canceled || s.bug != leakHandle || i != 0 {
			_ = r.handle.Close()
		}
		if !canceled || s.bug != leakWorker || i != 0 {
			close(r.stop)
			<-r.done
		}
	}
}

func (s *mockStream) interactTask(ctx context.Context, client *http.Client, req *worker.InteractTaskReq, emit func(executor.InteractEvent) error) (*worker.InteractTaskResp, error) {
	if req == nil || req.TaskID == "" || req.Method == "" {
		return nil, errors.New("task_id and method are required")
	}
	held, err := s.openResources()
	//nolint:tmgocheck // releaseResources must observe ctx cancellation to model leaky cleanup.
	defer s.releaseResources(ctx, held)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.resourcesHeld = held
	s.mu.Unlock()

	streamClient := *client
	streamClient.Transport = streamTransport(func(reqHTTP *http.Request) (*http.Response, error) {
		return s.streamResponse(reqHTTP.Context(), req.InteractionID)
	})
	if s.bug != callerLimit {
		streamClient.Timeout = 0
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://fixture.invalid/interact_task", nil)
	if err != nil {
		return nil, err
	}
	resp, err := streamClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		var ev executor.InteractEvent
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
			return nil, err
		}
		if err := emit(ev); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return &worker.InteractTaskResp{}, nil
}

type streamTransport func(*http.Request) (*http.Response, error)

func (rt streamTransport) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

type streamReader func([]byte) (int, error)

func (r streamReader) Read(p []byte) (int, error) { return r(p) }

func (s *mockStream) streamResponse(ctx context.Context, id string) (*http.Response, error) {
	var first, late bytes.Buffer
	if err := json.NewEncoder(&first).Encode(executor.InteractEvent{InteractionID: id, EventType: "delta"}); err != nil {
		return nil, err
	}
	var frames []executor.InteractEvent
	if s.bug != dropLate {
		frames = lateStreamDeltas(id)
	}
	frames = append(frames, executor.InteractEvent{InteractionID: id, EventType: "done", Terminal: true})
	for _, ev := range frames {
		if err := json.NewEncoder(&late).Encode(ev); err != nil {
			return nil, err
		}
	}
	gated := streamReader(func(p []byte) (int, error) {
		if s.bug == ignoreCancel {
			<-s.gate
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-s.gate:
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			return late.Read(p)
		}
	})
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(io.MultiReader(&first, gated))}, nil
}

type executionSink struct {
	bug                        fault
	launches, emptyObjectCalls int
	childEnv                   []string
	logs                       bytes.Buffer
}

func (s *executionSink) execute(_ context.Context, raw json.RawMessage) (*task.TerminalReceipt, error) {
	var request struct {
		TaskID string `json:"task_id"`
	}
	valid := json.Unmarshal(raw, &request) == nil && request.TaskID != ""
	if !valid {
		return s.reject(raw)
	}
	s.launches++
	s.childEnv = []string{plainKey + "=" + os.Getenv(plainKey)}
	if s.bug == leakEnv || (s.bug == leakFirstEnv && s.launches == 1) {
		s.childEnv = append(s.childEnv, secretKeys[0]+"="+os.Getenv(secretKeys[0]))
	}
	log := fixtureDiagnostic("probe started: ", secretKeys[1], s.bug == leakLog) + "\n"
	split := len("probe started: ") + (len(log)-len("probe started: "))/2
	s.logs.WriteString(log[:split])
	s.logs.WriteString(log[split:])
	r := &task.TerminalReceipt{
		TaskID: request.TaskID, Generation: 1, Status: model.TaskStatusFailed,
		ErrorMessage:  fixtureDiagnostic("child failed: ", secretKeys[2], s.bug == leakReceipt),
		OutcomeDigest: "probe-failure-digest",
		// Each execution has its own completion time, from a deterministic fixture clock.
		FinishedAt: time.Unix(int64(100+s.launches), 0).UTC(),
	}
	err := errors.New(fixtureDiagnostic("child failed: ", secretKeys[2], s.bug == leakError))
	if s.launches == 2 {
		switch s.bug {
		case varyReceipt:
			r.OutcomeDigest = "changed-probe-failure-digest"
		case varyError:
			err = errors.New(err.Error() + " (retry)")
		}
	}
	return r, err
}

func (s *executionSink) reject(raw json.RawMessage) (*task.TerminalReceipt, error) {
	if s.bug == panicInput {
		panic("bad task input")
	}
	if s.bug == acceptInput {
		return &task.TerminalReceipt{Status: model.TaskStatusSucceeded}, nil
	}
	err := errors.New("invalid task")
	if bytes.Equal(raw, []byte(`{}`)) {
		s.emptyObjectCalls++
		if s.emptyObjectCalls == 2 {
			switch s.bug {
			case replayLaunch:
				s.launches++
			case replayReceipt:
				return &task.TerminalReceipt{Status: model.TaskStatusFailed}, err
			case varyValidation:
				return nil, errors.New("invalid task (retry)")
			}
		}
	}
	return nil, err
}

func fixtureDiagnostic(prefix, key string, bypassRedaction bool) string {
	value := os.Getenv(key)
	diagnostic := prefix + value
	if value != "" && !bypassRedaction {
		return strings.ReplaceAll(diagnostic, value, "[REDACTED]")
	}
	return diagnostic
}

func notifierOracle(t *testing.T, bug fault) []fault {
	t.Helper()
	got := duplicateOracle(t, mockNotifier(bug))
	got = append(got, unknownTaskOracle(t, mockNotifier(bug))...)
	return append(got, orderingOracle(t, mockNotifier(bug), bug)...)
}

func duplicateOracle(t *testing.T, f NotifierFixture) []fault {
	t.Helper()
	var got []fault
	siblingID := model.TaskID(siblingOwner, 1)
	f.Activate(siblingOwner, siblingID, 1)
	for _, concurrent := range []bool{false, true} {
		owner := probeOwner
		if concurrent {
			owner.SubID = "concurrent"
		}
		id := model.TaskID(owner, 1)
		f.Activate(owner, id, 1)
		before, siblingBefore := f.Snapshot(owner), f.Snapshot(siblingOwner)
		if before[id] != activeObservation(1) || siblingBefore[siblingID] != activeObservation(1) {
			t.Fatal("duplicate fixture did not seed active tasks")
		}
		r := wireReceipt(t, id, 1)
		if deliverDuplicate(f, r, owner, concurrent) {
			got = addFault(got, panicNotify)
		}
		want := maps.Clone(before)
		want[id] = settledObservation(1)
		if !maps.Equal(f.Snapshot(owner), want) || !maps.Equal(f.Snapshot(siblingOwner), siblingBefore) {
			got = addFault(got, repeatEffect)
		}
	}
	return got
}

func deliverDuplicate(f NotifierFixture, r task.TerminalReceipt, owner model.OwnerRef, concurrent bool) bool {
	if !concurrent {
		a := deliver(f, r, owner)
		b := deliver(f, r, owner)
		return a || b
	}
	start := make(chan struct{})
	ready := make(chan struct{}, 2)
	done := make(chan bool, 2)
	for range 2 {
		go func() {
			ready <- struct{}{}
			<-start
			done <- deliver(f, r, owner)
		}()
	}
	<-ready
	<-ready
	close(start)
	a, b := <-done, <-done
	return a || b
}

func unknownTaskOracle(t *testing.T, f NotifierFixture) []fault {
	t.Helper()
	currentID, unknownID := model.TaskID(probeOwner, 2), model.TaskID(probeOwner, 3)
	siblingID := model.TaskID(siblingOwner, 1)
	f.Activate(probeOwner, currentID, 2)
	f.Activate(siblingOwner, siblingID, 1)
	before, siblingBefore := f.Snapshot(probeOwner), f.Snapshot(siblingOwner)
	if before[currentID] != activeObservation(2) || siblingBefore[siblingID] != activeObservation(1) {
		t.Fatal("unknown task fixture did not seed active tasks")
	}
	if _, registered := before[unknownID]; registered {
		t.Fatal("unknown fixture ID must be unregistered")
	}
	if deliver(f, wireReceipt(t, unknownID, 3), probeOwner) ||
		!maps.Equal(before, f.Snapshot(probeOwner)) || !maps.Equal(siblingBefore, f.Snapshot(siblingOwner)) {
		return []fault{acceptGhost}
	}
	return nil
}

func orderingOracle(t *testing.T, f NotifierFixture, bug fault) []fault {
	t.Helper()
	oldID, currentID := model.TaskID(probeOwner, 1), model.TaskID(probeOwner, 2)
	siblingID := model.TaskID(siblingOwner, 1)
	f.Activate(probeOwner, oldID, 1)
	if f.Snapshot(probeOwner)[oldID] != activeObservation(1) {
		t.Fatal("older generation was not registered without terminal effects")
	}
	f.Activate(siblingOwner, siblingID, 1)
	f.Activate(probeOwner, currentID, 2)
	before, siblingBefore := f.Snapshot(probeOwner), f.Snapshot(siblingOwner)
	if before[oldID] != activeObservation(1) || before[currentID] != activeObservation(2) ||
		siblingBefore[siblingID] != activeObservation(1) {
		t.Fatal("superseded, replacement and sibling tasks must be running without terminal effects")
	}
	var got []fault
	// This is the older task's first receipt. Deduping already seen IDs does
	// not protect either the superseded task record or the replacement if
	// unseen receipts are routed only by owner.
	panicked := deliver(f, wireReceipt(t, oldID, 1), probeOwner)
	if panicked || !maps.Equal(before, f.Snapshot(probeOwner)) ||
		!maps.Equal(siblingBefore, f.Snapshot(siblingOwner)) {
		got = append(got, bug)
	}
	want := maps.Clone(before)
	want[currentID] = settledObservation(2)
	if deliver(f, wireReceipt(t, currentID, 2), probeOwner) ||
		!maps.Equal(want, f.Snapshot(probeOwner)) || !maps.Equal(siblingBefore, f.Snapshot(siblingOwner)) {
		got = addFault(got, bug)
	}
	return got
}

func wireReceipt(t *testing.T, id string, generation uint64) task.TerminalReceipt {
	t.Helper()
	r := task.TerminalReceipt{
		TaskID: id, Generation: generation, Status: model.TaskStatusSucceeded, FinishedAt: time.Unix(100, 0).UTC(),
	}
	var decoded task.TerminalReceipt
	if err := json.Unmarshal(jsonBytes(t, r), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func deliver(f NotifierFixture, r task.TerminalReceipt, owner model.OwnerRef) (panicked bool) {
	defer func() { panicked = recover() != nil }()
	f.Notify(r, owner)
	return false
}

func activeObservation(generation uint64) TaskObservation {
	return TaskObservation{Generation: generation, Status: model.TaskStatusRunning}
}

func settledObservation(generation uint64) TaskObservation {
	return TaskObservation{Generation: generation, Status: model.TaskStatusSucceeded, TerminalEffects: 1}
}

type notifierSink struct {
	mu      sync.Mutex
	tasks   map[model.OwnerRef]map[string]TaskObservation
	active  map[model.OwnerRef]string
	effects map[string]int
	seen    map[string]bool
}

func mockNotifier(bug fault) NotifierFixture {
	s := &notifierSink{
		tasks: make(map[model.OwnerRef]map[string]TaskObservation), active: make(map[model.OwnerRef]string),
		effects: make(map[string]int), seen: make(map[string]bool),
	}
	return NotifierFixture{
		Activate: s.activate,
		Notify:   func(r task.TerminalReceipt, owner model.OwnerRef) { s.apply(r, owner, bug) },
		Snapshot: s.snapshot,
	}
}

func (s *notifierSink) activate(owner model.OwnerRef, id string, generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks[owner] == nil {
		s.tasks[owner] = make(map[string]TaskObservation)
	}
	s.tasks[owner][id] = activeObservation(generation)
	s.active[owner] = id
}

func (s *notifierSink) snapshot(owner model.OwnerRef) map[string]TaskObservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := maps.Clone(s.tasks[owner])
	for id, state := range snapshot {
		state.TerminalEffects = s.effects[id]
		snapshot[id] = state
	}
	return snapshot
}

func (s *notifierSink) apply(r task.TerminalReceipt, owner model.OwnerRef, bug fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := s.tasks[owner]
	id := r.TaskID
	prev, known := states[id]
	if !known && (bug != acceptGhost || states == nil) || known && prev.Generation != r.Generation {
		return
	}
	switch {
	case bug == acceptStale:
		if s.seen[id] {
			return // exact replays are ignored even by the owner-routing mutant
		}
		s.seen[id] = true
		id = s.active[owner]
		prev = states[id]
	case bug == acceptStaleOld && known && id != s.active[owner]:
		// The mutant fences the replacement task but still settles the
		// superseded task record addressed by the stale receipt.
	case known && id != s.active[owner]:
		return
	}
	if prev.Status.IsTerminal() {
		switch bug {
		case panicNotify:
			panic("unexpected duplicate terminal notification")
		case repeatEffect:
		default:
			return
		}
	}
	if !known {
		prev.Generation = r.Generation
	}
	prev.Status = r.Status
	states[id] = prev
	s.effects[id]++
}
