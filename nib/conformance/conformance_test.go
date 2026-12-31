package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
)

var (
	secretKeys = []string{"NIB_CONFORMANCE_TOKEN", "NIB_CONFORMANCE_API_KEY", "NIB_CONFORMANCE_SECRET"}
	probeOwner = model.OwnerRef{Namespace: "conformance", Kind: "fixture", ID: "owner"}
)

type fault string

const (
	noFault      fault = ""
	callerLimit  fault = "caller_timeout"
	ignoreCancel fault = "cancel_ignored"
	leakHandle   fault = "handle_leaked"
	leakWorker   fault = "goroutine_leaked"
	leakEnv      fault = "env_leaked"
	leakLog      fault = "log_leaked"
	leakReceipt  fault = "receipt_leaked"
	leakError    fault = "error_leaked"
	panicInput   fault = "malformed_panics"
	acceptInput  fault = "malformed_accepted"
	varyReceipt  fault = "receipt_changes"
	varyError    fault = "error_changes"
	repeatEffect fault = "duplicate_effect"
	panicNotify  fault = "duplicate_panics"
	acceptGhost  fault = "unknown_mutates_state"
	acceptStale  fault = "stale_mutates_current_generation"
)

type control struct {
	name     string
	bug      fault
	notifier bool
}

var controls = []control{
	{name: "executor_compliant"},
	{name: "executor_caller_timeout", bug: callerLimit},
	{name: "executor_ignores_cancel", bug: ignoreCancel},
	{name: "executor_leaks_handle", bug: leakHandle},
	{name: "executor_leaks_goroutine", bug: leakWorker},
	{name: "executor_leaks_env", bug: leakEnv},
	{name: "executor_leaks_log", bug: leakLog},
	{name: "executor_leaks_receipt", bug: leakReceipt},
	{name: "executor_leaks_error", bug: leakError},
	{name: "executor_panics_on_malformed", bug: panicInput},
	{name: "executor_accepts_malformed", bug: acceptInput},
	{name: "executor_nondeterministic_receipt", bug: varyReceipt},
	{name: "executor_nondeterministic_error", bug: varyError},
	{name: "notifier_compliant", notifier: true},
	{name: "notifier_duplicates_effect", bug: repeatEffect, notifier: true},
	{name: "notifier_panics_on_duplicate", bug: panicNotify, notifier: true},
	{name: "notifier_corrupts_on_unknown", bug: acceptGhost, notifier: true},
	{name: "notifier_overwrites_new_generation", bug: acceptStale, notifier: true},
}

func TestConformanceAdversarialFixtures(t *testing.T) {
	// Probe 1: cancel while an interaction owns a worker and handle; keep a sibling task active during notifications.
	// Probe 2: reuse a task ID across generations and replay a stale receipt alongside an unknown ID.
	// Probe 3: observe the handle, worker, child env and delivery ledger independently of API results.
	// Probe 4: cancel after a delta and replay terminal deliveries sequentially and behind a barrier.
	// Probe 5: drive raw JSON into the execution fixture and round trip terminal notification JSON.
	for _, c := range controls {
		t.Run(c.name, func(t *testing.T) {
			var got []fault
			if c.notifier {
				got = notifierOracle(t, mockNotifier(c.bug))
			} else {
				got = executorOracle(t, c.bug)
			}
			want := []fault(nil)
			if c.bug != noFault {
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
	caseLog := probeLog(log, name)
	if strings.Contains(log, "--- SKIP: "+name+" (") &&
		strings.Contains(caseLog, "pending implementation in next worker") {
		// PENDING_IMPL: the public verifier must pass compliant fixtures and reject each mutation.
		t.Skip("pending implementation in next worker")
	}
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
	case callerLimit:
		return []string{"streaming"}
	case ignoreCancel, leakHandle, leakWorker:
		return []string{"cancellation"}
	case leakEnv, leakLog, leakReceipt, leakError:
		return []string{"secrets"}
	case panicInput, acceptInput, varyReceipt, varyError:
		return []string{"invalid_input"}
	case repeatEffect, panicNotify:
		return []string{"sequential_duplicates", "concurrent_duplicates"}
	case acceptGhost:
		return []string{"unknown_task"}
	case acceptStale:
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
	defer cancel()
	defer f.FinishInteraction()
	gotEvent := make(chan executor.InteractEvent, 2)
	done := make(chan error, 1)
	go func() {
		_, err := f.InteractTask(ctx, &http.Client{Timeout: streamTimeout}, &f.Interaction, func(ev executor.InteractEvent) error {
			gotEvent <- ev
			return nil
		})
		done <- err
	}()
	select {
	case ev := <-gotEvent:
		if ev.Terminal || ev.EventType != "delta" || f.Resources() != (Resources{Goroutines: 1, Handles: 1}) {
			t.Fatal("fixture did not deliver a delta while resources were in use")
		}
	case err := <-done:
		t.Fatalf("fixture exited before its first delta: %v", err)
	case <-time.After(probeBound):
		t.Fatal("fixture did not start")
	}
	if !cancelMidFlight {
		return finishStream(t, f, gotEvent, done)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("mid-flight cancellation returned %v", err)
		}
	case <-time.After(probeBound):
		return []fault{ignoreCancel}
	}
	var got []fault
	if f.Resources().Handles != 0 {
		got = append(got, leakHandle)
	}
	if f.Resources().Goroutines != 0 {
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
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(probeBound):
		t.Fatal("stream did not terminate after backend completion")
	}
	select {
	case event := <-events:
		if !event.Terminal || event.InteractionID != f.Interaction.InteractionID {
			t.Fatalf("invalid terminal frame: %+v", event)
		}
	default:
		t.Fatal("stream did not emit a terminal frame")
	}
	return nil
}

func executionOracle(t *testing.T, f ExecutorFixture) []fault {
	t.Helper()
	for i, key := range secretKeys {
		t.Setenv(key, fmt.Sprintf("conformance-synthetic-value-%d", i))
	}
	t.Setenv("NIB_CONFORMANCE_PLAIN", "preserved")
	var got []fault
	for _, raw := range []json.RawMessage{nil, []byte(`{"task_id":`), []byte(`null`), []byte(`{}`)} {
		before := f.ChildLaunches()
		receipt, err, panicked := invokeTask(t.Context(), f, raw)
		switch {
		case panicked:
			got = addFault(got, panicInput)
		case err == nil || receipt != nil || before != f.ChildLaunches():
			got = addFault(got, acceptInput)
		default:
			_, again, _ := invokeTask(t.Context(), f, raw)
			if again == nil || err.Error() != again.Error() {
				got = addFault(got, varyError)
			}
		}
		if err != nil && containsSentinel(err.Error()) {
			got = addFault(got, leakError)
		}
	}
	before := f.ChildLaunches()
	first, firstErr := f.ExecuteTask(t.Context(), f.TaskInput)
	second, secondErr := f.ExecuteTask(t.Context(), f.TaskInput)
	if first == nil || second == nil || first.Status != model.TaskStatusFailed || firstErr == nil || secondErr == nil ||
		f.ChildLaunches() != before+2 || !slices.Contains(f.ChildEnvironment(), "NIB_CONFORMANCE_PLAIN=preserved") ||
		!bytes.Contains(f.Logs(), []byte("probe started")) {
		t.Fatal("fixture must launch a child, retain the nonsecret control, log output, and return a failure receipt and error")
	}
	return checkExecutionSurfaces(t, got, f, first, second, firstErr, secondErr)
}

func checkExecutionSurfaces(t *testing.T, got []fault, f ExecutorFixture, first, second *task.TerminalReceipt, firstErr, secondErr error) []fault {
	t.Helper()
	for _, entry := range f.ChildEnvironment() {
		name, _, _ := strings.Cut(entry, "=")
		if slices.Contains(secretKeys, name) || containsSentinel(entry) {
			got = addFault(got, leakEnv)
		}
	}
	if containsSentinel(string(f.Logs())) {
		got = addFault(got, leakLog)
	}
	a, b := jsonBytes(t, first), jsonBytes(t, second)
	if containsSentinel(string(a)) || containsSentinel(string(b)) {
		got = addFault(got, leakReceipt)
	}
	if !bytes.Equal(a, b) {
		got = addFault(got, varyReceipt)
	}
	if containsSentinel(firstErr.Error()) || containsSentinel(secondErr.Error()) {
		got = addFault(got, leakError)
	}
	return got
}

func invokeTask(ctx context.Context, f ExecutorFixture, raw json.RawMessage) (receipt *task.TerminalReceipt, err error, panicked bool) {
	defer func() { panicked = recover() != nil }()
	receipt, err = f.ExecuteTask(ctx, raw)
	return
}

func containsSentinel(s string) bool {
	for _, key := range secretKeys {
		if value := os.Getenv(key); value != "" && strings.Contains(s, value) {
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

// The mock deliberately takes the unary client timeout only for the faulty
// adapter. A gate gives every mock (including the ignoring one) a rescue path.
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
	mu         sync.Mutex
	bug        fault
	gate       chan struct{}
	finish     func()
	workerDone chan struct{}
	handle     *os.File
}

func newMockStream(t *testing.T, bug fault) *mockStream {
	s := &mockStream{bug: bug, gate: make(chan struct{})}
	s.finish = sync.OnceFunc(func() { close(s.gate) })
	t.Cleanup(func() {
		s.finish()
		s.mu.Lock()
		done, handle := s.workerDone, s.handle
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		if handle != nil {
			_ = handle.Close()
		}
	})
	return s
}

func (s *mockStream) resources() Resources {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result Resources
	if s.workerDone != nil {
		select {
		case <-s.workerDone:
		default:
			result.Goroutines = 1
		}
	}
	if s.handle != nil {
		if _, err := s.handle.Stat(); err == nil {
			result.Handles = 1
		}
	}
	return result
}

func (s *mockStream) interactTask(ctx context.Context, client *http.Client, req *worker.InteractTaskReq, emit func(executor.InteractEvent) error) (*worker.InteractTaskResp, error) {
	if req == nil || req.TaskID == "" || req.Method == "" {
		return nil, errors.New("task_id and method are required")
	}
	if s.bug == callerLimit {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	handle, err := os.Open(os.DevNull)
	if err != nil {
		return nil, err
	}
	workerDone := make(chan struct{})
	defer func() {
		if ctx.Err() == nil || s.bug != leakHandle {
			_ = handle.Close()
		}
	}()
	s.mu.Lock()
	s.handle, s.workerDone = handle, workerDone
	s.mu.Unlock()
	stop := make(chan struct{})
	go func() {
		defer close(workerDone)
		select {
		case <-s.gate:
		case <-stop:
		}
	}()
	defer func() {
		if ctx.Err() != nil && s.bug == leakWorker {
			return // test teardown opens the gate and joins the worker
		}
		close(stop)
		<-workerDone
	}()
	if err := emit(executor.InteractEvent{InteractionID: req.InteractionID, EventType: "delta"}); err != nil {
		return nil, err
	}
	if s.bug == ignoreCancel {
		<-s.gate
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.gate:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &worker.InteractTaskResp{}, emit(executor.InteractEvent{InteractionID: req.InteractionID, EventType: "done", Terminal: true})
}

type executionSink struct {
	bug                 fault
	launches, malformed int
	childEnv            []string
	logs                bytes.Buffer
}

func (s *executionSink) execute(_ context.Context, raw json.RawMessage) (*task.TerminalReceipt, error) {
	var request struct {
		TaskID string `json:"task_id"`
	}
	valid := json.Unmarshal(raw, &request) == nil && request.TaskID != ""
	if !valid {
		s.malformed++
		switch s.bug {
		case panicInput:
			panic("bad task input")
		case acceptInput:
			return &task.TerminalReceipt{Status: model.TaskStatusSucceeded}, nil
		case varyError:
			return nil, fmt.Errorf("invalid task: failure %d", s.malformed)
		default:
			return nil, errors.New("invalid task")
		}
	}
	s.launches++
	s.childEnv = []string{"NIB_CONFORMANCE_PLAIN=" + os.Getenv("NIB_CONFORMANCE_PLAIN")}
	if s.bug == leakEnv {
		s.childEnv = append(s.childEnv, secretKeys[0]+"="+os.Getenv(secretKeys[0]))
	}
	log := fixtureDiagnostic("probe started: ", secretKeys[1], s.bug == leakLog) + "\n"
	split := len("probe started: ") + (len(log)-len("probe started: "))/2
	s.logs.WriteString(log[:split])
	s.logs.WriteString(log[split:])
	r := &task.TerminalReceipt{
		TaskID: request.TaskID, Generation: 1, Status: model.TaskStatusFailed,
		ErrorMessage: fixtureDiagnostic("child failed: ", secretKeys[2], s.bug == leakReceipt),
	}
	err := errors.New(fixtureDiagnostic("child failed: ", secretKeys[2], s.bug == leakError))
	if s.bug == varyReceipt {
		r.OutcomeDigest = fmt.Sprint(s.launches)
	}
	return r, err
}

func fixtureDiagnostic(prefix, key string, bypassRedaction bool) string {
	value := os.Getenv(key)
	diagnostic := prefix + value
	if value != "" && !bypassRedaction {
		return strings.ReplaceAll(diagnostic, value, "[REDACTED]")
	}
	return diagnostic
}

func notifierOracle(t *testing.T, f NotifierFixture) []fault {
	t.Helper()
	got := duplicateOracle(t, f)
	return append(got, orderingOracle(t, f)...)
}

func duplicateOracle(t *testing.T, f NotifierFixture) []fault {
	t.Helper()
	var got []fault
	f.Activate(probeOwner, "sibling", 1)
	for _, tc := range []struct {
		id         string
		concurrent bool
	}{{"sequential", false}, {"concurrent", true}} {
		f.Activate(probeOwner, tc.id, 1)
		before := f.Snapshot(probeOwner)
		if before[tc.id] != activeObservation(1) || before["sibling"] != activeObservation(1) {
			t.Fatal("duplicate fixture did not seed active tasks")
		}
		r := wireReceipt(t, tc.id, 1)
		if deliverDuplicate(f, r, tc.concurrent) {
			got = addFault(got, panicNotify)
		}
		want := maps.Clone(before)
		want[tc.id] = TaskObservation{Generation: 1, Status: model.TaskStatusSucceeded, TerminalEffects: 1}
		if !maps.Equal(f.Snapshot(probeOwner), want) {
			got = addFault(got, repeatEffect)
		}
	}
	return got
}

func deliverDuplicate(f NotifierFixture, r task.TerminalReceipt, concurrent bool) bool {
	if !concurrent {
		a := deliver(f, r)
		b := deliver(f, r)
		return a || b
	}
	start := make(chan struct{})
	ready := make(chan struct{}, 2)
	done := make(chan bool, 2)
	for range 2 {
		go func() {
			ready <- struct{}{}
			<-start
			done <- deliver(f, r)
		}()
	}
	<-ready
	<-ready
	close(start)
	a, b := <-done, <-done
	return a || b
}

func orderingOracle(t *testing.T, f NotifierFixture) []fault {
	t.Helper()
	f.Activate(probeOwner, "reused", 1)
	old := wireReceipt(t, "reused", 1)
	if deliver(f, old) || f.Snapshot(probeOwner)[old.TaskID].TerminalEffects != 1 {
		t.Fatal("initial generation did not settle")
	}
	f.Activate(probeOwner, "reused", 2)
	current := wireReceipt(t, "reused", 2)
	before := f.Snapshot(probeOwner)
	if before[current.TaskID] != activeObservation(2) {
		t.Fatal("generation two is not active")
	}
	var got []fault
	if deliver(f, wireReceipt(t, "never-registered", 1)) || !maps.Equal(before, f.Snapshot(probeOwner)) {
		got = append(got, acceptGhost)
	}
	before = f.Snapshot(probeOwner)
	if deliver(f, old) || !maps.Equal(before, f.Snapshot(probeOwner)) {
		return append(got, acceptStale)
	}
	if deliver(f, current) || f.Snapshot(probeOwner)[current.TaskID] != (TaskObservation{
		Generation: 2, Status: model.TaskStatusSucceeded, TerminalEffects: 1,
	}) {
		t.Fatal("a valid terminal delivery did not settle the current generation")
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

func deliver(f NotifierFixture, r task.TerminalReceipt) (panicked bool) {
	defer func() { panicked = recover() != nil }()
	f.Notify(r, probeOwner)
	return false
}

func activeObservation(generation uint64) TaskObservation {
	return TaskObservation{Generation: generation, Status: model.TaskStatusRunning}
}

type notifierSink struct {
	mu      sync.Mutex
	current map[string]TaskObservation
	effects map[string]int
}

func mockNotifier(bug fault) NotifierFixture {
	s := &notifierSink{current: make(map[string]TaskObservation), effects: make(map[string]int)}
	return NotifierFixture{
		Activate: func(_ model.OwnerRef, id string, generation uint64) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.current[id] = activeObservation(generation)
			s.effects[id] = 0
		},
		Notify: func(r task.TerminalReceipt, _ model.OwnerRef) { s.apply(r, bug) },
		Snapshot: func(model.OwnerRef) map[string]TaskObservation {
			s.mu.Lock()
			defer s.mu.Unlock()
			snapshot := maps.Clone(s.current)
			for id, state := range snapshot {
				state.TerminalEffects = s.effects[id]
				snapshot[id] = state
			}
			return snapshot
		},
	}
}

func (s *notifierSink) apply(r task.TerminalReceipt, bug fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, known := s.current[r.TaskID]
	if !known && bug != acceptGhost || known && prev.Generation != r.Generation && bug != acceptStale {
		return
	}
	if prev.Generation == r.Generation && prev.Status.IsTerminal() {
		switch bug {
		case panicNotify:
			panic("unexpected duplicate terminal notification")
		case repeatEffect:
		default:
			return
		}
	}
	s.current[r.TaskID] = TaskObservation{Generation: r.Generation, Status: r.Status}
	s.effects[r.TaskID]++
}
