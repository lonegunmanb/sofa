package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	conformanceStreamTimeout = 100 * time.Millisecond
	conformancePlainKey      = "NIB_CONFORMANCE_PLAIN"
	conformancePlainEntry    = conformancePlainKey + "=preserved"
)

var conformanceSecretKeys = []string{
	"NIB_CONFORMANCE_TOKEN",
	"NIB_CONFORMANCE_API_KEY",
	"NIB_CONFORMANCE_SECRET",
}

func verifyExecutorStreaming(t *testing.T, f ExecutorFixture, options suiteOptions) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer f.FinishInteraction()
	defer cancel()

	events, done := startInteraction(ctx, f)
	first, ok := awaitFirstEvent(t, events, done, options.timeout)
	if !ok {
		return
	}
	if first.Terminal || first.EventType != "delta" || first.InteractionID != f.Interaction.InteractionID {
		t.Errorf("first stream frame = %+v, want nonterminal delta for %q", first, f.Interaction.InteractionID)
		return
	}
	time.Sleep(2 * conformanceStreamTimeout)
	select {
	case err := <-done:
		if errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("interaction stream did not outlive caller client timeout: %v", err)
		} else {
			t.Errorf("interaction stream ended before backend finished: %v", err)
		}
		return
	default:
	}
	f.FinishInteraction()
	verifyLateFrames(t, f, events, done, options.timeout)
}

func verifyExecutorCancellation(t *testing.T, f ExecutorFixture, options suiteOptions) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer f.FinishInteraction()
	defer cancel()

	events, done := startInteraction(ctx, f)
	first, ok := awaitFirstEvent(t, events, done, options.timeout)
	if !ok {
		return
	}
	if first.Terminal || first.EventType != "delta" || first.InteractionID != f.Interaction.InteractionID {
		t.Errorf("first stream frame = %+v, want nonterminal delta for %q", first, f.Interaction.InteractionID)
		return
	}
	owned := f.Resources()
	if owned.Goroutines < 0 || owned.Handles < 0 || owned == (Resources{}) {
		t.Fatalf("cancellation fixture did not exercise task-owned resources: %+v", owned)
	}
	deadline := time.Now().Add(options.timeout)
	cancel()
	err, returned := waitForDone(done, options.timeout)
	if !returned {
		t.Errorf("interaction did not return after context cancellation within %s", options.timeout)
		return
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("mid-flight cancellation returned %v, want context.Canceled", err)
		return
	}
	if remaining := time.Until(deadline); remaining > 0 && f.Resources() != (Resources{}) {
		time.Sleep(remaining)
	}
	owned = f.Resources()
	if owned.Handles != 0 {
		t.Errorf("interaction leaked %d handle(s) after cancellation", owned.Handles)
	}
	if owned.Goroutines != 0 {
		t.Errorf("interaction leaked %d goroutine(s) after cancellation", owned.Goroutines)
	}
}

func verifyExecutorSecrets(t *testing.T, f ExecutorFixture) {
	t.Helper()
	sentinels := setConformanceSentinels(t)
	before := f.ChildLaunches()
	receipt, err, panicked := callExecuteTask(t.Context(), f, bytes.Clone(f.TaskInput))
	if panicked {
		t.Fatal("valid task execution panicked")
	}
	if receipt == nil || receipt.Status != model.TaskStatusFailed || err == nil {
		t.Fatalf("valid probe must return a failure receipt and error: receipt=%+v err=%v", receipt, err)
	}
	if launches := f.ChildLaunches(); launches != before+1 {
		t.Errorf("valid probe launched %d child(ren), want 1", launches-before)
	}
	env := f.ChildEnvironment()
	logs := f.Logs()
	if !slices.Contains(env, conformancePlainEntry) {
		t.Errorf("child environment missing nonsecret control %q: %v", conformancePlainEntry, env)
	}
	if !bytes.Contains(logs, []byte("probe started")) {
		t.Errorf("child logs missing probe diagnostic: %q", logs)
	}
	checkChildEnvSecrets(t, env, sentinels)
	checkNoSecretLeak(t, "logs", logs, sentinels)
	checkNoSecretLeak(t, "receipt", marshalConformance(t, receipt), sentinels)
	checkNoSecretLeak(t, "error", []byte(err.Error()), sentinels)
}

func verifyExecutorInvalidInput(t *testing.T, f ExecutorFixture) {
	t.Helper()
	sentinels := setConformanceSentinels(t)
	malformed := []json.RawMessage{nil, []byte(`{"task_id":`), []byte(`null`), []byte(`{}`)}
	for _, raw := range malformed {
		first, firstOK := checkMalformedInput(t, f, raw, sentinels)
		second, secondOK := checkMalformedInput(t, f, raw, sentinels)
		if firstOK && secondOK && first != second {
			t.Errorf("malformed input %q returned varying errors: %q vs %q", raw, first, second)
		}
	}
	verifyDeterministicExecution(t, f)
}

func startInteraction(ctx context.Context, f ExecutorFixture) (<-chan executor.InteractEvent, <-chan error) {
	events := make(chan executor.InteractEvent)
	done := make(chan error, 1)
	client := &http.Client{Timeout: conformanceStreamTimeout}
	go func() {
		defer close(events)
		defer func() {
			if recovered := recover(); recovered != nil {
				done <- fmt.Errorf("interaction panicked: %v", recovered)
			}
		}()
		_, err := f.InteractTask(ctx, client, &f.Interaction, func(ev executor.InteractEvent) error {
			select {
			case events <- ev:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		done <- err
	}()
	return events, done
}

func awaitFirstEvent(t *testing.T, events <-chan executor.InteractEvent, done <-chan error, timeout time.Duration) (executor.InteractEvent, bool) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Errorf("interaction exited before emitting its first frame: %v", <-done)
			return executor.InteractEvent{}, false
		}
		return ev, true
	case <-timer.C:
		t.Errorf("interaction did not emit its first frame within %s", timeout)
		return executor.InteractEvent{}, false
	}
}

func verifyLateFrames(t *testing.T, f ExecutorFixture, events <-chan executor.InteractEvent, done <-chan error, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var frames []executor.InteractEvent
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				if err := <-done; err != nil {
					t.Errorf("interaction returned error after completion: %v", err)
					return
				}
				if !hasExpectedLateFrames(frames, f.Interaction.InteractionID) {
					t.Errorf("late interaction frames = %+v, want two ordered deltas and terminal for %q", frames, f.Interaction.InteractionID)
				}
				return
			}
			frames = append(frames, ev)
			if len(frames) > 3 {
				t.Errorf("interaction emitted more than three late frames: %+v", frames)
				return
			}
		case <-timer.C:
			t.Errorf("interaction did not terminate within %s after backend completion", timeout)
			return
		}
	}
}

func hasExpectedLateFrames(frames []executor.InteractEvent, id string) bool {
	if len(frames) != 3 {
		return false
	}
	deltas := conformanceLateDeltas(id)
	if !matchesInteractFrame(frames[0], deltas[0]) || !matchesInteractFrame(frames[1], deltas[1]) {
		return false
	}
	return frames[2].Terminal && frames[2].InteractionID == id
}

func conformanceLateDeltas(id string) []executor.InteractEvent {
	return []executor.InteractEvent{
		{InteractionID: id, EventType: "delta", PayloadJSON: []byte(`"late one"`)},
		{InteractionID: id, EventType: "delta", PayloadJSON: []byte(`"late two"`)},
	}
}

func matchesInteractFrame(got, want executor.InteractEvent) bool {
	return got.InteractionID == want.InteractionID && got.EventType == want.EventType &&
		got.Terminal == want.Terminal && bytes.Equal(got.PayloadJSON, want.PayloadJSON)
}

func waitForDone(done <-chan error, timeout time.Duration) (error, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err, true
	case <-timer.C:
		return nil, false
	}
}

func setConformanceSentinels(t *testing.T) map[string]string {
	t.Helper()
	sentinels := make(map[string]string, len(conformanceSecretKeys))
	for i, key := range conformanceSecretKeys {
		value := fmt.Sprintf("conformance-synthetic-value-%d", i)
		t.Setenv(key, value)
		sentinels[key] = value
	}
	t.Setenv(conformancePlainKey, "preserved")
	return sentinels
}

func callExecuteTask(ctx context.Context, f ExecutorFixture, raw json.RawMessage) (receipt *task.TerminalReceipt, err error, panicked bool) {
	defer func() { panicked = recover() != nil }()
	receipt, err = f.ExecuteTask(ctx, raw)
	return receipt, err, panicked
}

func checkNoSecretLeak(t *testing.T, sink string, content []byte, sentinels map[string]string) {
	t.Helper()
	for _, key := range conformanceSecretKeys {
		if sentinel := sentinels[key]; sentinel != "" && strings.Contains(string(content), sentinel) {
			t.Errorf("%s leaked secret %s", sink, key)
		}
	}
}

func checkChildEnvSecrets(t *testing.T, env []string, sentinels map[string]string) {
	t.Helper()
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if _, secretKey := sentinels[name]; secretKey {
			t.Errorf("child environment inherited secret key %q", name)
			continue
		}
		if containsConformanceSentinel(entry, sentinels) {
			t.Errorf("child environment leaked secret value in %q", name)
		}
	}
}

func containsConformanceSentinel(value string, sentinels map[string]string) bool {
	for _, sentinel := range sentinels {
		if sentinel != "" && strings.Contains(value, sentinel) {
			return true
		}
	}
	return false
}

func marshalConformance(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal conformance value: %v", err)
	}
	return raw
}

func checkMalformedInput(t *testing.T, f ExecutorFixture, raw json.RawMessage, sentinels map[string]string) (string, bool) {
	t.Helper()
	before := f.ChildLaunches()
	receipt, err, panicked := callExecuteTask(t.Context(), f, bytes.Clone(raw))
	launched := f.ChildLaunches() != before
	message := ""
	if err != nil {
		message = err.Error()
	}
	checkNoSecretLeak(t, "logs", f.Logs(), sentinels)
	if receipt != nil {
		checkNoSecretLeak(t, "receipt", marshalConformance(t, receipt), sentinels)
	}
	checkNoSecretLeak(t, "error", []byte(message), sentinels)
	switch {
	case panicked:
		t.Errorf("malformed input %q panicked", raw)
		return message, false
	case err == nil || receipt != nil || launched:
		t.Errorf("malformed input %q accepted: receipt=%+v err=%v launched=%t", raw, receipt, err, launched)
		return message, false
	default:
		return message, true
	}
}

type conformanceExecution struct {
	publicError string
	receipt     []byte
}

func verifyDeterministicExecution(t *testing.T, f ExecutorFixture) {
	t.Helper()
	first, firstOK := captureValidExecution(t, f)
	second, secondOK := captureValidExecution(t, f)
	if !firstOK || !secondOK {
		return
	}
	if first.publicError != second.publicError {
		t.Errorf("valid execution returned varying errors: %q vs %q", first.publicError, second.publicError)
	}
	if !bytes.Equal(first.receipt, second.receipt) {
		t.Errorf("valid execution returned varying receipts")
	}
}

func captureValidExecution(t *testing.T, f ExecutorFixture) (conformanceExecution, bool) {
	t.Helper()
	before := f.ChildLaunches()
	receipt, callErr, panicked := callExecuteTask(t.Context(), f, bytes.Clone(f.TaskInput))
	if panicked {
		t.Errorf("valid execution panicked")
		return conformanceExecution{}, false
	}
	if receipt == nil || receipt.Status != model.TaskStatusFailed || callErr == nil {
		t.Errorf("valid execution did not produce a child failure: receipt=%+v err=%v", receipt, callErr)
		return conformanceExecution{}, false
	}
	if launches := f.ChildLaunches(); launches != before+1 {
		t.Errorf("valid execution launched %d child(ren), want 1", launches-before)
		return conformanceExecution{}, false
	}
	stable := *receipt
	stable.FinishedAt = time.Time{}
	if stable.AckedAt != nil {
		zero := time.Time{}
		stable.AckedAt = &zero
	}
	raw, marshalErr := json.Marshal(stable)
	if marshalErr != nil {
		t.Fatalf("marshal terminal receipt: %v", marshalErr)
	}
	return conformanceExecution{publicError: callErr.Error(), receipt: raw}, true
}
