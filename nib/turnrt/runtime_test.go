package turnrt

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type testCtrl struct {
	Value int
	Log   []string
}

type testDomain struct {
	Flag  bool
	Notes []string
}

func cloneTestCtrl(ctrl testCtrl) testCtrl {
	ctrl.Log = append([]string(nil), ctrl.Log...)
	return ctrl
}

func cloneTestDomain(dom testDomain) testDomain {
	dom.Notes = append([]string(nil), dom.Notes...)
	return dom
}

func testConfig() Config[testCtrl, testDomain] {
	return Config[testCtrl, testDomain]{
		MachineType: "test-machine",
		MachineID:   "m-1",
		CloneCtrl:   cloneTestCtrl,
		CloneDomain: cloneTestDomain,
	}
}

func appendLog(turn *Turn[testCtrl, testDomain], entry string) {
	ctrl := turn.Control()
	ctrl.Log = append(ctrl.Log, entry)
	turn.SetControl(ctrl)
}

func mustRegister(t *testing.T, m *Machine[testCtrl, testDomain], name string, handler ActionFunc[testCtrl, testDomain]) {
	t.Helper()
	if err := m.RegisterAction(name, handler); err != nil {
		t.Fatalf("register action %q: %v", name, err)
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestMachine_WakeSelfReturnsImmediatelyAndCloseReapsWorker(t *testing.T) {
	m := NewMachine(testConfig(), testCtrl{}, testDomain{})
	defer m.Close()

	effectGate := make(chan struct{})
	bStarted := make(chan struct{})
	bDone := make(chan struct{})

	mustRegister(t, m, "A", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		appendLog(turn, "A")
		if !turn.PublishWake("B") {
			return errors.New("wake rejected")
		}
		return nil
	})
	mustRegister(t, m, "B", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		close(bStarted)
		if err := turn.Cut(func() error {
			<-effectGate
			return nil
		}); err != nil {
			return err
		}
		appendLog(turn, "B")
		close(bDone)
		return nil
	})

	start := time.Now()
	if err := m.Run(context.Background(), "A"); err != nil {
		t.Fatalf("run A: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 10*time.Millisecond {
		t.Fatalf("A blocked on PublishWake for %v, want <10ms", elapsed)
	}

	waitClosed(t, bStarted, "B start")
	select {
	case <-bDone:
		t.Fatal("B completed while its Effects cut was still blocked")
	default:
	}

	close(effectGate)
	waitClosed(t, bDone, "B completion")

	ctrl, _ := m.Snapshot()
	if !slices.Equal(ctrl.Log, []string{"A", "B"}) {
		t.Fatalf("control log = %v, want [A B]", ctrl.Log)
	}

	done := m.Done()
	m.Close()
	select {
	case <-done:
	default:
		t.Fatal("background wake worker was not reaped by Close")
	}
}

func TestMachine_EffectsCutUnlocksAndRefreshesSnapshot(t *testing.T) {
	m := NewMachine(testConfig(), testCtrl{}, testDomain{})
	defer m.Close()

	inEffect := make(chan struct{})
	resume := make(chan struct{})
	aDone := make(chan error, 1)
	bDone := make(chan error, 1)

	var observedValue int
	var observedFlag bool

	mustRegister(t, m, "A", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		appendLog(turn, "A-before")
		ctrl := turn.Control()
		ctrl.Value = 1
		turn.SetControl(ctrl)
		if err := turn.Cut(func() error {
			close(inEffect)
			<-resume
			return nil
		}); err != nil {
			return err
		}
		observedValue = turn.Control().Value
		observedFlag = turn.Domain().Flag
		appendLog(turn, "A-after")
		return nil
	})
	mustRegister(t, m, "B", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		ctrl := turn.Control()
		ctrl.Value = 2
		turn.SetControl(ctrl)
		dom := turn.Domain()
		dom.Flag = true
		dom.Notes = append(dom.Notes, "B")
		turn.SetDomain(dom)
		appendLog(turn, "B")
		return nil
	})

	go func() { aDone <- m.Run(context.Background(), "A") }()
	waitClosed(t, inEffect, "A cut entry")

	go func() { bDone <- m.Run(context.Background(), "B") }()
	select {
	case err := <-bDone:
		if err != nil {
			t.Fatalf("run B interleaved: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("B blocked while A was inside its Effects cut; turnMu was not released")
	}

	close(resume)
	if err := <-aDone; err != nil {
		t.Fatalf("run A: %v", err)
	}
	if observedValue != 2 || !observedFlag {
		t.Fatalf("A did not refresh snapshot after cut: value=%d flag=%v, want 2/true", observedValue, observedFlag)
	}

	ctrl, dom := m.Snapshot()
	if ctrl.Value != 2 {
		t.Fatalf("final control value = %d, want 2", ctrl.Value)
	}
	if !dom.Flag || !slices.Equal(dom.Notes, []string{"B"}) {
		t.Fatalf("final domain = %+v, want Flag=true Notes=[B]", dom)
	}
	if !slices.Equal(ctrl.Log, []string{"A-before", "B", "A-after"}) {
		t.Fatalf("control log = %v, want [A-before B A-after]", ctrl.Log)
	}
}

func TestMachine_ConcurrentRunsAndWakesRaceFree(t *testing.T) {
	m := NewMachine(testConfig(), testCtrl{}, testDomain{})
	defer m.Close()

	const (
		runWorkers   = 8
		runsPerGroup = 25
		wakeWorkers  = 20
	)
	sentinel := make(chan struct{})

	inc := func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		ctrl := turn.Control()
		ctrl.Value++
		turn.SetControl(ctrl)
		return nil
	}
	mustRegister(t, m, "inc", inc)
	mustRegister(t, m, "wakeInc", inc)
	mustRegister(t, m, "sentinel", func(_ context.Context, _ *Turn[testCtrl, testDomain], _ ...any) error {
		close(sentinel)
		return nil
	})

	var runs sync.WaitGroup
	var wakes sync.WaitGroup
	errCh := make(chan error, runWorkers*runsPerGroup)
	for range runWorkers {
		runs.Add(1)
		go func() {
			defer runs.Done()
			for range runsPerGroup {
				if err := m.Run(context.Background(), "inc"); err != nil {
					errCh <- err
				}
			}
		}()
	}
	for range wakeWorkers {
		wakes.Add(1)
		go func() {
			defer wakes.Done()
			if !m.PublishWake("wakeInc") {
				errCh <- errors.New("wake rejected")
			}
		}()
	}
	runs.Wait()
	wakes.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent turn error: %v", err)
	}
	if !m.PublishWake("sentinel") {
		t.Fatal("sentinel wake rejected")
	}
	waitClosed(t, sentinel, "sentinel wake")

	ctrl, _ := m.Snapshot()
	want := runWorkers*runsPerGroup + wakeWorkers
	if ctrl.Value != want {
		t.Fatalf("control value = %d, want %d", ctrl.Value, want)
	}
}

func TestMachine_RegistrationValidationAndClosedLifecycle(t *testing.T) {
	m := NewMachine(testConfig(), testCtrl{}, testDomain{})
	handler := func(context.Context, *Turn[testCtrl, testDomain], ...any) error { return nil }

	if err := m.RegisterAction("", handler); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("empty action error = %v, want ErrInvalidAction", err)
	}
	if err := m.RegisterAction("A", nil); !errors.Is(err, ErrNilActionHandler) {
		t.Fatalf("nil handler error = %v, want ErrNilActionHandler", err)
	}
	if err := m.RegisterAction("A", handler); err != nil {
		t.Fatalf("register A: %v", err)
	}
	if err := m.RegisterAction("A", handler); !errors.Is(err, ErrDuplicateAction) {
		t.Fatalf("duplicate action error = %v, want ErrDuplicateAction", err)
	}
	if err := m.Run(context.Background(), "missing"); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("unknown action error = %v, want ErrUnknownAction", err)
	}
	if m.PublishWake("") {
		t.Fatal("empty wake action was accepted")
	}

	done := m.Done()
	m.Close()
	m.Close()

	select {
	case <-done:
	default:
		t.Fatal("Done channel not closed after Close")
	}
	if err := m.Run(context.Background(), "A"); !errors.Is(err, ErrClosed) {
		t.Fatalf("run after close error = %v, want ErrClosed", err)
	}
	if err := m.RegisterAction("B", handler); !errors.Is(err, ErrClosed) {
		t.Fatalf("register after close error = %v, want ErrClosed", err)
	}
	if m.PublishWake("A") || m.WakeSelf("A") {
		t.Fatal("wake after close was accepted")
	}

	var nilTurn *Turn[testCtrl, testDomain]
	if err := nilTurn.Cut(func() error { return nil }); !errors.Is(err, ErrInactiveTurn) {
		t.Fatalf("nil turn cut error = %v, want ErrInactiveTurn", err)
	}
	zero := &Turn[testCtrl, testDomain]{}
	if err := zero.Cut(func() error { return nil }); !errors.Is(err, ErrInactiveTurn) {
		t.Fatalf("inactive turn cut error = %v, want ErrInactiveTurn", err)
	}
	if err := zero.Cut(nil); !errors.Is(err, ErrInactiveTurn) {
		t.Fatalf("inactive turn nil cut error = %v, want ErrInactiveTurn", err)
	}
}

func TestMachine_ActionErrorRollbackAndCutCoherence(t *testing.T) {
	m := NewMachine(testConfig(), testCtrl{}, testDomain{})
	defer m.Close()

	runErr := errors.New("run failed")
	effectErr := errors.New("effect failed")
	panicErr := errors.New("effect panic")

	mustRegister(t, m, "uncommitted-fail", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		turn.SetControl(testCtrl{Value: 7, Log: []string{"leak"}})
		turn.SetDomain(testDomain{Flag: true, Notes: []string{"leak"}})
		return runErr
	})
	mustRegister(t, m, "cut-fail", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		turn.SetControl(testCtrl{Value: 1, Log: []string{"committed"}})
		_, err := CutValue(turn, func() (int, error) {
			return 0, effectErr
		})
		if !errors.Is(err, effectErr) {
			return err
		}
		ctrl := turn.Control()
		ctrl.Value = 2
		ctrl.Log = append(ctrl.Log, "discarded")
		turn.SetControl(ctrl)
		return err
	})
	mustRegister(t, m, "panic-cut", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		ctrl := turn.Control()
		ctrl.Value = 5
		ctrl.Log = append(ctrl.Log, "cut")
		turn.SetControl(ctrl)
		_ = turn.Cut(func() error {
			panic(panicErr)
		})
		return nil
	})
	mustRegister(t, m, "uncommitted-panic", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		turn.SetControl(testCtrl{Value: 99})
		panic("run panic")
	})
	readCh := make(chan testCtrl, 1)
	mustRegister(t, m, "read", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		readCh <- turn.Control()
		return nil
	})

	if err := m.Run(context.Background(), "uncommitted-fail"); !errors.Is(err, runErr) {
		t.Fatalf("uncommitted-fail error = %v, want runErr", err)
	}
	if ctrl, dom := m.Snapshot(); ctrl.Value != 0 || len(ctrl.Log) != 0 || dom.Flag || len(dom.Notes) != 0 {
		t.Fatalf("failed action leaked uncommitted state: ctrl=%+v dom=%+v", ctrl, dom)
	}

	if err := m.Run(context.Background(), "cut-fail"); !errors.Is(err, effectErr) {
		t.Fatalf("cut-fail error = %v, want effectErr", err)
	}
	ctrl, _ := m.Snapshot()
	if ctrl.Value != 1 || !slices.Equal(ctrl.Log, []string{"committed"}) {
		t.Fatalf("cut-fail state = %+v, want pre-cut committed state only", ctrl)
	}

	func() {
		defer func() {
			recovered := recover()
			recoveredErr, ok := recovered.(error)
			if !ok || !errors.Is(recoveredErr, panicErr) {
				t.Fatalf("panic-cut recovered %v, want %v", recovered, panicErr)
			}
		}()
		_ = m.Run(context.Background(), "panic-cut")
	}()
	ctrl, _ = m.Snapshot()
	if ctrl.Value != 5 || !slices.Equal(ctrl.Log, []string{"committed", "cut"}) {
		t.Fatalf("panic-cut state = %+v, want cut state committed", ctrl)
	}

	func() {
		defer func() {
			if recovered := recover(); recovered != "run panic" {
				t.Fatalf("uncommitted-panic recovered %v", recovered)
			}
		}()
		_ = m.Run(context.Background(), "uncommitted-panic")
	}()
	ctrl, _ = m.Snapshot()
	if ctrl.Value != 5 || !slices.Equal(ctrl.Log, []string{"committed", "cut"}) {
		t.Fatalf("uncommitted-panic leaked state: %+v", ctrl)
	}

	if err := m.Run(context.Background(), "read"); err != nil {
		t.Fatalf("lock not coherent after errors: %v", err)
	}
	if read := <-readCh; read.Value != 5 {
		t.Fatalf("next action observed value=%d, want 5", read.Value)
	}
}

func TestMachine_PublishWakeFIFOAndUnknownActions(t *testing.T) {
	m := NewMachine(testConfig(), testCtrl{}, testDomain{})
	defer m.Close()

	w3Done := make(chan struct{})
	for _, name := range []string{"w1", "w2", "w3"} {
		entry := name
		mustRegister(t, m, name, func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
			appendLog(turn, entry)
			if entry == "w3" {
				close(w3Done)
			}
			return nil
		})
	}
	mustRegister(t, m, "trigger", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		if !turn.PublishWake("w1") || !turn.PublishWake("missing") || !turn.PublishWake("w2") ||
			!turn.PublishWake("w3") || !turn.WakeSelf("w1") {
			return errors.New("wake rejected")
		}
		return nil
	})

	if err := m.Run(context.Background(), "trigger"); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	waitClosed(t, w3Done, "w3 wake")
	// The trailing duplicate w1 was queued after w3; wait for it before reading.
	deadline := time.After(5 * time.Second)
	for {
		ctrl, _ := m.Snapshot()
		if slices.Equal(ctrl.Log, []string{"w1", "w2", "w3", "w1"}) {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("wake FIFO log = %v, want [w1 w2 w3 w1]", ctrl.Log)
		default:
			runtime.Gosched()
		}
	}
}

func TestMachine_CloseDiscardsQueuedWakesAndWaitsInFlight(t *testing.T) {
	m := NewMachine(testConfig(), testCtrl{}, testDomain{})

	blocked := make(chan struct{})
	release := make(chan struct{})
	afterRan := make(chan struct{}, 1)

	mustRegister(t, m, "block", func(_ context.Context, _ *Turn[testCtrl, testDomain], _ ...any) error {
		close(blocked)
		<-release
		return nil
	})
	mustRegister(t, m, "after", func(_ context.Context, _ *Turn[testCtrl, testDomain], _ ...any) error {
		afterRan <- struct{}{}
		return nil
	})

	if !m.PublishWake("block") || !m.PublishWake("after") {
		t.Fatal("wake rejected before Close")
	}
	waitClosed(t, blocked, "block action start")

	closeDone := make(chan struct{})
	go func() {
		m.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
		t.Fatal("Close returned while an in-flight action was still blocked")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	waitClosed(t, closeDone, "Close completion")

	select {
	case <-afterRan:
		t.Fatal("queued wake after in-flight action ran despite Close")
	default:
	}
}

func TestMachine_CloseRacingEffectCallbackReentry(t *testing.T) {
	for _, mode := range []string{"direct", "worker"} {
		t.Run(mode, func(t *testing.T) {
			m := NewMachine(testConfig(), testCtrl{}, testDomain{})
			effectEntered := make(chan struct{})
			startCallback := make(chan struct{})
			callbackDone := make(chan error, 1)
			closeDone := make(chan struct{})

			mustRegister(t, m, "outer", func(ctx context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
				return turn.Cut(func() error {
					close(effectEntered)
					<-startCallback
					callbackDone <- m.Run(ctx, "ack")
					return nil
				})
			})
			mustRegister(t, m, "ack", func(_ context.Context, _ *Turn[testCtrl, testDomain], _ ...any) error {
				return nil
			})

			outerDone := make(chan error, 1)
			if mode == "direct" {
				go func() {
					outerDone <- m.Run(context.Background(), "outer")
				}()
			} else if !m.PublishWake("outer") {
				t.Fatal("PublishWake rejected before Close")
			}

			waitClosed(t, effectEntered, "outer effect entry")
			go func() {
				m.Close()
				close(closeDone)
			}()
			time.Sleep(20 * time.Millisecond)
			close(startCallback)

			select {
			case err := <-callbackDone:
				if err != nil && !errors.Is(err, ErrClosed) {
					t.Fatalf("callback Run error = %v, want nil or ErrClosed", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("effect callback re-entry deadlocked while Close waited")
			}

			waitClosed(t, closeDone, "Close completion")
			if mode == "direct" {
				if err := <-outerDone; err != nil {
					t.Fatalf("outer Run: %v", err)
				}
			}
			waitClosed(t, m.Done(), "wake worker exit")
		})
	}
}

func TestMachine_DefensiveSnapshotCloning(t *testing.T) {
	initial := testCtrl{Log: []string{"init"}}
	m := NewMachine(testConfig(), initial, testDomain{Notes: []string{"dom"}})
	defer m.Close()

	initial.Log[0] = "caller-mutated"
	ctrl, dom := m.Snapshot()
	if !slices.Equal(ctrl.Log, []string{"init"}) || !slices.Equal(dom.Notes, []string{"dom"}) {
		t.Fatalf("constructor did not clone initial state: ctrl=%+v dom=%+v", ctrl, dom)
	}
	ctrl.Log[0] = "snapshot-mutated"
	dom.Notes[0] = "snapshot-mutated"
	ctrl, dom = m.Snapshot()
	if !slices.Equal(ctrl.Log, []string{"init"}) || !slices.Equal(dom.Notes, []string{"dom"}) {
		t.Fatalf("Snapshot aliased internal state: ctrl=%+v dom=%+v", ctrl, dom)
	}

	mustRegister(t, m, "set", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		next := testCtrl{Log: []string{"input"}}
		turn.SetControl(next)
		next.Log[0] = "input-mutated"
		return nil
	})
	if err := m.Run(context.Background(), "set"); err != nil {
		t.Fatalf("set: %v", err)
	}
	ctrl, _ = m.Snapshot()
	if !slices.Equal(ctrl.Log, []string{"input"}) {
		t.Fatalf("SetControl did not defensively clone input: %v", ctrl.Log)
	}
}

func TestMachine_TransitionTraceNDJSON(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "trace.ndjson")
	t.Setenv("SOFA_TLA_TRACE_FILE", tracePath)

	m := NewMachine(testConfig(), testCtrl{Value: 1, Log: []string{"seed"}}, testDomain{Flag: true})
	mustRegister(t, m, "set", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		ctrl := turn.Control()
		ctrl.Value = 2
		turn.SetControl(ctrl)
		return nil
	})
	if err := m.Run(context.Background(), "set"); err != nil {
		t.Fatalf("set: %v", err)
	}
	m.Close()

	raw, err := os.ReadFile(tracePath)
	if !traceEnabled {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("trace disabled read error: %v", err)
		}
		if len(raw) != 0 {
			t.Fatalf("trace disabled but wrote %q", raw)
		}
		return
	}
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("trace lines = %d (%q), want 1", len(lines), raw)
	}
	var record struct {
		MachineType string                     `json:"machine_type"`
		MachineID   string                     `json:"machine_id"`
		Action      string                     `json:"action"`
		Fields      map[string]json.RawMessage `json:"fields"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("decode trace: %v", err)
	}
	if record.MachineType != "test-machine" || record.MachineID != "m-1" || record.Action != "set" {
		t.Fatalf("trace header = %+v", record)
	}
	var tracedCtrl testCtrl
	if err := json.Unmarshal(record.Fields["ctrl"], &tracedCtrl); err != nil {
		t.Fatalf("decode traced ctrl: %v", err)
	}
	if tracedCtrl.Value != 2 {
		t.Fatalf("traced ctrl = %+v, want Value=2", tracedCtrl)
	}
	var tracedDom testDomain
	if err := json.Unmarshal(record.Fields["domain"], &tracedDom); err != nil {
		t.Fatalf("decode traced domain: %v", err)
	}
	if !tracedDom.Flag {
		t.Fatalf("traced domain = %+v, want Flag=true", tracedDom)
	}
}

func TestMachine_ReadOnlyTransitionTraceNDJSON(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "readonly-trace.ndjson")
	t.Setenv("SOFA_TLA_TRACE_FILE", tracePath)

	m := NewMachine(testConfig(), testCtrl{Value: 1, Log: []string{"seed"}}, testDomain{Flag: true})
	if err := m.RegisterReadOnlyAction("ping", func(_ context.Context, turn *Turn[testCtrl, testDomain], _ ...any) error {
		if turn.ReadControl().Value != 1 || !turn.ReadDomain().Flag {
			return errors.New("unexpected live state")
		}
		return nil
	}); err != nil {
		t.Fatalf("register ping: %v", err)
	}
	if err := m.RunReadOnly(context.Background(), "ping"); err != nil {
		t.Fatalf("RunReadOnly: %v", err)
	}
	m.Close()

	raw, err := os.ReadFile(tracePath)
	if !traceEnabled {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("trace disabled read error: %v", err)
		}
		if len(raw) != 0 {
			t.Fatalf("trace disabled but wrote %q", raw)
		}
		return
	}
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("trace lines = %d (%q), want 1", len(lines), raw)
	}
	var record struct {
		MachineType string                     `json:"machine_type"`
		MachineID   string                     `json:"machine_id"`
		Action      string                     `json:"action"`
		Fields      map[string]json.RawMessage `json:"fields"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("decode trace: %v", err)
	}
	if record.MachineType != "test-machine" || record.MachineID != "m-1" || record.Action != "ping" {
		t.Fatalf("trace header = %+v", record)
	}
	if _, ok := record.Fields["ctrl"]; !ok {
		t.Fatalf("read-only trace omitted ctrl: %s", lines[0])
	}
	if _, ok := record.Fields["domain"]; !ok {
		t.Fatalf("read-only trace omitted domain: %s", lines[0])
	}
}
