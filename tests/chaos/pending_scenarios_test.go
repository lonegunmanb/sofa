//go:build chaos

package chaos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/tests/chaos/composeutil"
)

const chaosTaskActorType = "TaskActor"

var errChaosTaskNotFound = errors.New("chaos task not found")

// pendingScenario binds one not-yet-green chaos scenario to the Stage-D/F slices that implement
// the protocol it needs and to the Stage-H slice that flips it into the passing set.
type pendingScenario struct {
	Name   string
	Slices string
	Reason string
}

// pendingScenarioMatrix is the single source of truth for every explicit Pending entry. The
// daemon-free matrix test below fails if an entry is added, removed, duplicated, or left without
// a transition slice, so no scenario can be silently skipped or deleted (iron rule 3).
var pendingScenarioMatrix = []pendingScenario{
	{
		Name:   "TestPendingStaleAttemptLateWriteIsolation",
		Slices: "202/203",
		Reason: "stale g{Gen}-a{Attempt} late checkpoint and terminal writes must be rejected by the four-tuple fence",
	},
	{
		Name:   "TestPendingClosedClaimsThreePathClose",
		Slices: "202",
		Reason: "freed, reservation-cancel and pre-close releases must all write ClosedClaims and deny a replayed ClaimKey",
	},
	{
		Name:   "TestPendingOutOfOrderClaimRelease",
		Slices: "202",
		Reason: "a delayed ClaimKey arriving after its close must never resurrect an orphan lease",
	},
	{
		Name:   "TestPendingAckTaskTerminalPreventsRerun",
		Slices: "203/207",
		Reason: "a persisted TerminalReceipt must survive a control-plane crash and every ACK must be idempotent with no rerun",
	},
	{
		Name:   "TestPendingOutboxFirstCrashRecovery",
		Slices: "203/207",
		Reason: "a crash after the first Outbox SaveState must recover through the pre-armed Reminder without duplicate execution",
	},
	{
		Name:   "TestPendingOutboxSurvivesRedisFlash",
		Slices: "207",
		Reason: "an Outbox event must survive a toxi_redis flash with exactly-once terminal delivery",
	},
	{
		Name:   "TestPendingDecisionDoubleKeyResume",
		Slices: "204",
		Reason: "DECISION_ANSWERED resume must require both a strictly increasing ControlVersion and the exact DecisionID",
	},
}

func pendingSkip(name string) string {
	for _, scenario := range pendingScenarioMatrix {
		if scenario.Name == name {
			return fmt.Sprintf("Pending: %s — transition slices %s; activated by slice 216", scenario.Reason, scenario.Slices)
		}
	}
	return "Pending: unregistered scenario; activated by slice 216"
}

// TestPendingScenarioMatrixIsFullyBound runs without a container daemon and proves the Pending
// registry is complete, unique, and every entry carries its transition slices and Stage-H target.
func TestPendingScenarioMatrixIsFullyBound(t *testing.T) {
	want := []string{
		"TestPendingStaleAttemptLateWriteIsolation",
		"TestPendingClosedClaimsThreePathClose",
		"TestPendingOutOfOrderClaimRelease",
		"TestPendingAckTaskTerminalPreventsRerun",
		"TestPendingOutboxFirstCrashRecovery",
		"TestPendingOutboxSurvivesRedisFlash",
		"TestPendingDecisionDoubleKeyResume",
	}
	if len(pendingScenarioMatrix) != len(want) {
		t.Fatalf("pending matrix has %d entries, want %d", len(pendingScenarioMatrix), len(want))
	}
	seen := map[string]bool{}
	for _, scenario := range pendingScenarioMatrix {
		if strings.TrimSpace(scenario.Name) == "" || strings.TrimSpace(scenario.Slices) == "" || strings.TrimSpace(scenario.Reason) == "" {
			t.Fatalf("incomplete pending entry: %+v", scenario)
		}
		if seen[scenario.Name] {
			t.Fatalf("duplicate pending entry %q", scenario.Name)
		}
		seen[scenario.Name] = true
		skip := pendingSkip(scenario.Name)
		if !strings.Contains(skip, scenario.Slices) {
			t.Fatalf("%s skip text %q does not name its transition slices %q", scenario.Name, skip, scenario.Slices)
		}
		if !strings.Contains(skip, "216") {
			t.Fatalf("%s skip text %q does not name the Stage-H activation slice 216", scenario.Name, skip)
		}
		bound := false
		for _, slice := range []string{"202", "203", "204", "207"} {
			if strings.Contains(scenario.Slices, slice) {
				bound = true
				break
			}
		}
		if !bound {
			t.Fatalf("%s has no Stage-D/F transition slice: %q", scenario.Name, scenario.Slices)
		}
	}
	for _, name := range want {
		if !seen[name] {
			t.Fatalf("pending scenario %q is missing from the matrix", name)
		}
	}
}

func chaosTaskSnapshot(ctx context.Context, taskID string) (map[string]any, error) {
	status, raw, err := daprActorPost(ctx, chaosTaskActorType, taskID, "GetTask", map[string]any{"task_id": taskID})
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, errChaosTaskNotFound
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("GetTask %s: status %d: %s", taskID, status, strings.TrimSpace(string(raw)))
	}
	var snap map[string]any
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("GetTask %s: decode: %w", taskID, err)
	}
	return snap, nil
}

func taskString(snap map[string]any, key string) string {
	value, _ := snap[key].(string)
	return value
}

func taskInt(snap map[string]any, key string) int {
	switch value := snap[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	default:
		return 0
	}
}

func submitChaosTask(ctx context.Context, taskID string, generation int, payload map[string]any) (int, []byte, error) {
	spec := map[string]any{
		"task_id":    taskID,
		"generation": generation,
		"owner":      map[string]any{"actor_type": "ChaosRun", "actor_id": "chaos-run-195"},
		"executor":   "chaos.probe.v1",
		"payload":    payload,
	}
	return daprActorPost(ctx, chaosTaskActorType, taskID, "SubmitTask", spec)
}

func mustSubmitChaosTask(t *testing.T, ctx context.Context, taskID string, generation int, payload map[string]any) {
	t.Helper()
	status, raw, err := submitChaosTask(ctx, taskID, generation, payload)
	if err != nil {
		t.Fatalf("SubmitTask %s: %v", taskID, err)
	}
	if status < 200 || status >= 300 {
		t.Fatalf("SubmitTask %s: status %d: %s", taskID, status, strings.TrimSpace(string(raw)))
	}
}

func cancelChaosTask(ctx context.Context, taskID string) {
	_, _, _ = daprActorPost(ctx, chaosTaskActorType, taskID, "CancelTask", map[string]any{"task_id": taskID})
}

func waitChaosTaskCondition(t *testing.T, ctx context.Context, taskID string, accept func(map[string]any) (bool, string)) map[string]any {
	t.Helper()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	last := "no observation yet"
	for {
		snap, err := chaosTaskSnapshot(ctx, taskID)
		if err == nil {
			ok, why := accept(snap)
			if ok {
				return snap
			}
			last = why
		} else {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			t.Fatalf("task %s never satisfied condition: %s: %v", taskID, last, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitChaosTaskStatus(t *testing.T, ctx context.Context, taskID, want string) map[string]any {
	t.Helper()
	return waitChaosTaskCondition(t, ctx, taskID, func(snap map[string]any) (bool, string) {
		got := taskString(snap, "status")
		return got == want, fmt.Sprintf("status=%q", got)
	})
}

func waitChaosTaskAttemptAtLeast(t *testing.T, ctx context.Context, taskID string, want int) map[string]any {
	t.Helper()
	return waitChaosTaskCondition(t, ctx, taskID, func(snap map[string]any) (bool, string) {
		got := taskInt(snap, "attempt")
		return got >= want, fmt.Sprintf("attempt=%d", got)
	})
}

func reportChaosCheckpoint(ctx context.Context, taskID string, generation, attempt int, leaseID string, seq int) (int, []byte, error) {
	return daprActorPost(ctx, chaosTaskActorType, taskID, "ReportCheckpoint", map[string]any{
		"task_id":        taskID,
		"generation":     generation,
		"attempt":        attempt,
		"lease_id":       leaseID,
		"checkpoint_seq": seq,
		"digest":         fmt.Sprintf("chaos-late-%d", seq),
	})
}

func reportChaosTerminal(ctx context.Context, taskID string, generation, attempt int, leaseID, status string) (int, []byte, error) {
	return daprActorPost(ctx, chaosTaskActorType, taskID, "ReportTerminal", map[string]any{
		"task_id":    taskID,
		"generation": generation,
		"attempt":    attempt,
		"lease_id":   leaseID,
		"status":     status,
		"digest":     "chaos-terminal",
	})
}

func ackChaosTerminal(ctx context.Context, taskID string, generation int) (int, []byte, error) {
	return daprActorPost(ctx, chaosTaskActorType, taskID, "AckTaskTerminal", map[string]any{
		"task_id":    taskID,
		"generation": generation,
	})
}

func resumeChaosTask(ctx context.Context, taskID string, controlVersion int, decisionID string) (int, []byte, error) {
	return daprActorPost(ctx, chaosTaskActorType, taskID, "ResumeTask", map[string]any{
		"task_id":         taskID,
		"control_version": controlVersion,
		"decision_id":     decisionID,
	})
}

func rejectionLooksFenced(body []byte) bool {
	text := strings.ToLower(string(body))
	return strings.Contains(text, "stale") || strings.Contains(text, "fence") || strings.Contains(text, "attempt")
}

func assertClaimClosed(t *testing.T, ctx context.Context, key string) {
	t.Helper()
	resp, err := claimChaosSlot(ctx, key, nil)
	if err != nil {
		t.Fatalf("replay closed claim %s: %v", key, err)
	}
	if resp.Granted {
		t.Fatalf("closed claim %s regained a lease %s", key, resp.LeaseID)
	}
	if !strings.Contains(strings.ToLower(resp.Reason), "closed") {
		t.Fatalf("closed claim %s reason = %q, want a closed-claim rejection", key, resp.Reason)
	}
}

func countChaosLeasesForTask(payload *chaosWorkersPayload, taskID string) int {
	count := 0
	for _, worker := range payload.Workers {
		for _, lease := range worker.ActiveLeases {
			if strings.Contains(lease.LeaseKey, taskID) {
				count++
			}
		}
	}
	return count
}

func waitChaosCPHealthy(t *testing.T, ctx context.Context) {
	t.Helper()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	last := "no attempt yet"
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(chaosCPAPI(), "/")+"/healthz", nil)
		if err == nil {
			resp, doErr := http.DefaultClient.Do(req)
			if doErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return
				}
				last = fmt.Sprintf("status %d", resp.StatusCode)
			} else {
				last = doErr.Error()
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("control plane never healthy: %s: %v", last, ctx.Err())
		case <-ticker.C:
		}
	}
}

// TestPendingStaleAttemptLateWriteIsolation is green once slices 202/203 land the four-tuple
// fence. Until then it documents the exact assertion Stage-H slice 216 will enforce.
func TestPendingStaleAttemptLateWriteIsolation(t *testing.T) {
	t.Skip(pendingSkip("TestPendingStaleAttemptLateWriteIsolation"))
	backend, dir := ensureStack(t)
	composeFile := composeutil.File(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	taskID := newChaosKey("task-stale")
	t.Cleanup(func() { cancelChaosTask(context.Background(), taskID) })
	mustSubmitChaosTask(t, ctx, taskID, 1, map[string]any{"sleep_ms": 60000})

	running := waitChaosTaskStatus(t, ctx, taskID, "RUNNING")
	generation := taskInt(running, "generation")
	attempt := taskInt(running, "attempt")
	leaseID := taskString(running, "lease_id")
	victim := taskString(running, "app_id")
	if leaseID == "" || victim == "" {
		t.Fatalf("running snapshot lacks lease/app identity: %v", running)
	}

	killChaosService(t, ctx, backend, dir, composeFile, victim)
	takeover := waitChaosTaskAttemptAtLeast(t, ctx, taskID, attempt+1)
	if got := taskString(takeover, "status"); got != "RUNNING" && got != "LAUNCHING" {
		t.Fatalf("takeover status = %q, want RUNNING/LAUNCHING", got)
	}

	status, body, err := reportChaosCheckpoint(ctx, taskID, generation, attempt, leaseID, 9001)
	if err != nil {
		t.Fatalf("stale checkpoint request: %v", err)
	}
	if status < 400 || !rejectionLooksFenced(body) {
		t.Fatalf("stale checkpoint accepted: status=%d body=%s", status, body)
	}
	after, err := chaosTaskSnapshot(ctx, taskID)
	if err != nil {
		t.Fatalf("snapshot after stale checkpoint: %v", err)
	}
	if seq := taskInt(after, "checkpoint_seq"); seq >= 9001 {
		t.Fatalf("stale checkpoint advanced checkpoint_seq to %d", seq)
	}

	status, body, err = reportChaosTerminal(ctx, taskID, generation, attempt, leaseID, "SUCCEEDED")
	if err != nil {
		t.Fatalf("stale terminal request: %v", err)
	}
	if status < 400 {
		t.Fatalf("stale terminal accepted: status=%d body=%s", status, body)
	}
	startChaosService(t, ctx, backend, dir, composeFile, victim)
}

// TestPendingClosedClaimsThreePathClose covers the freed, reservation-cancel and pre-close paths.
func TestPendingClosedClaimsThreePathClose(t *testing.T) {
	t.Skip(pendingSkip("TestPendingClosedClaimsThreePathClose"))
	_, _ = ensureStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	prefix := newChaosKey("closed")
	freedKey := prefix + "-freed"
	queuedKey := prefix + "-queued"
	preClosedKey := prefix + "-preclosed"
	releaseOnCleanup(t, freedKey, queuedKey, preClosedKey)

	waitClaimGranted(t, ctx, freedKey, nil)
	if released, err := releaseChaosSlot(ctx, freedKey); err != nil || !released {
		t.Fatalf("ReleaseFreed %s: released=%v err=%v", freedKey, released, err)
	}
	assertClaimClosed(t, ctx, freedKey)

	queued, err := claimChaosSlot(ctx, queuedKey, gpuRequest(99))
	if err != nil {
		t.Fatalf("queue impossible claim: %v", err)
	}
	if queued.Granted || !queued.Pending {
		t.Fatalf("impossible claim = granted:%v pending:%v, want queued", queued.Granted, queued.Pending)
	}
	if released, err := releaseChaosSlot(ctx, queuedKey); err != nil || !released {
		t.Fatalf("ReleaseReservation %s: released=%v err=%v", queuedKey, released, err)
	}
	assertClaimClosed(t, ctx, queuedKey)

	if released, err := releaseChaosSlot(ctx, preClosedKey); err != nil || !released {
		t.Fatalf("ReleaseClosed %s: released=%v err=%v, want a closed-claim confirmation", preClosedKey, released, err)
	}
	assertClaimClosed(t, ctx, preClosedKey)
}

// TestPendingOutOfOrderClaimRelease delays a ClaimKey until after its close.
func TestPendingOutOfOrderClaimRelease(t *testing.T) {
	t.Skip(pendingSkip("TestPendingOutOfOrderClaimRelease"))
	_, _ = ensureStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	key := newChaosKey("out-of-order")
	releaseOnCleanup(t, key)
	if released, err := releaseChaosSlot(ctx, key); err != nil || !released {
		t.Fatalf("pre-close %s: released=%v err=%v", key, released, err)
	}
	if err := sleepContext(ctx, 750*time.Millisecond); err != nil {
		t.Fatalf("delay claim: %v", err)
	}
	resp, err := claimChaosSlot(ctx, key, nil)
	if err != nil {
		t.Fatalf("delayed claim: %v", err)
	}
	if resp.Granted || !strings.Contains(strings.ToLower(resp.Reason), "closed") {
		t.Fatalf("delayed claim resurrected: granted=%v reason=%q", resp.Granted, resp.Reason)
	}
	payload, err := fetchChaosWorkers(ctx)
	if err != nil {
		t.Fatalf("workers view: %v", err)
	}
	if leaseKeyPresent(payload.Workers, key) {
		t.Fatalf("closed claim %s still owns a lease", key)
	}
}

// TestPendingAckTaskTerminalPreventsRerun crashes the control plane after the terminal is
// persisted and proves the receipt survives, ACK is idempotent, and no rerun happens.
func TestPendingAckTaskTerminalPreventsRerun(t *testing.T) {
	t.Skip(pendingSkip("TestPendingAckTaskTerminalPreventsRerun"))
	backend, dir := ensureStack(t)
	composeFile := composeutil.File(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	taskID := newChaosKey("task-ack")
	t.Cleanup(func() { cancelChaosTask(context.Background(), taskID) })
	mustSubmitChaosTask(t, ctx, taskID, 1, map[string]any{"sleep_ms": 10})
	terminal := waitChaosTaskStatus(t, ctx, taskID, "SUCCEEDED")
	generation := taskInt(terminal, "generation")

	restartChaosService(t, ctx, backend, dir, composeFile, "cp-node")
	waitChaosCPHealthy(t, ctx)

	restored := waitChaosTaskStatus(t, ctx, taskID, "SUCCEEDED")
	if got := taskInt(restored, "generation"); got != generation {
		t.Fatalf("terminal generation changed across crash: %d -> %d", generation, got)
	}
	if status, body, err := ackChaosTerminal(ctx, taskID, generation); err != nil || status < 200 || status >= 300 {
		t.Fatalf("first AckTaskTerminal: status=%d err=%v body=%s", status, err, body)
	}
	if status, body, err := ackChaosTerminal(ctx, taskID, generation); err != nil || status < 200 || status >= 300 {
		t.Fatalf("idempotent AckTaskTerminal: status=%d err=%v body=%s", status, err, body)
	}

	status, body, err := submitChaosTask(ctx, taskID, generation, map[string]any{"sleep_ms": 10})
	if err != nil {
		t.Fatalf("re-submit terminal task: %v", err)
	}
	if status < 400 {
		t.Fatalf("re-submit reran an acked terminal task: status=%d body=%s", status, body)
	}
}

// TestPendingOutboxFirstCrashRecovery kills the control plane immediately after SubmitTask in a
// few rounds and proves the Outbox/Reminder path never duplicates execution.
func TestPendingOutboxFirstCrashRecovery(t *testing.T) {
	t.Skip(pendingSkip("TestPendingOutboxFirstCrashRecovery"))
	backend, dir := ensureStack(t)
	composeFile := composeutil.File(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	for round := 0; round < 3; round++ {
		taskID := fmt.Sprintf("%s-%d", newChaosKey("task-outbox"), round)
		mustSubmitChaosTask(t, ctx, taskID, 1, map[string]any{"sleep_ms": 30000})
		killChaosService(t, ctx, backend, dir, composeFile, "cp-node")
		startChaosService(t, ctx, backend, dir, composeFile, "cp-node")
		waitChaosCPHealthy(t, ctx)

		snap, err := chaosTaskSnapshot(ctx, taskID)
		if errors.Is(err, errChaosTaskNotFound) {
			continue
		}
		if err != nil {
			t.Fatalf("round %d: get task after crash: %v", round, err)
		}
		if attempt := taskInt(snap, "attempt"); attempt > 1 {
			t.Fatalf("round %d: attempt=%d after first-crash recovery, want <= 1", round, attempt)
		}
		payload, err := fetchChaosWorkers(ctx)
		if err != nil {
			t.Fatalf("round %d: workers view: %v", round, err)
		}
		if count := countChaosLeasesForTask(payload, taskID); count > 1 {
			t.Fatalf("round %d: %d leases for one task, want <= 1", round, count)
		}
		cancelChaosTask(ctx, taskID)
	}
}

// TestPendingOutboxSurvivesRedisFlash drains a task Outbox across a toxi_redis flash and proves
// exactly-once terminal delivery.
func TestPendingOutboxSurvivesRedisFlash(t *testing.T) {
	t.Skip(pendingSkip("TestPendingOutboxSurvivesRedisFlash"))
	_, _ = ensureStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	toxi := composeutil.NewToxiproxyClient(envOr("SOFA_CHAOS_TOXIPROXY_API", composeutil.DefaultToxiproxyAPI))
	if err := toxi.WaitReady(ctx); err != nil {
		t.Fatalf("toxiproxy ready: %v", err)
	}
	defer func() {
		resetCtx, resetCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer resetCancel()
		_ = toxi.Reset(resetCtx)
	}()
	settleChaosCluster(t, ctx)

	taskID := newChaosKey("task-redis-flash")
	t.Cleanup(func() { cancelChaosTask(context.Background(), taskID) })
	mustSubmitChaosTask(t, ctx, taskID, 1, map[string]any{"sleep_ms": 20000})
	waitChaosTaskStatus(t, ctx, taskID, "RUNNING")

	if err := toxi.SetEnabled(ctx, "toxi_redis", false); err != nil {
		t.Fatalf("disable toxi_redis: %v", err)
	}
	if err := sleepContext(ctx, 2*time.Second); err != nil {
		t.Fatalf("redis flash: %v", err)
	}
	if err := toxi.SetEnabled(ctx, "toxi_redis", true); err != nil {
		t.Fatalf("enable toxi_redis: %v", err)
	}

	terminal := waitChaosTaskStatus(t, ctx, taskID, "SUCCEEDED")
	generation := taskInt(terminal, "generation")
	if status, body, err := ackChaosTerminal(ctx, taskID, generation); err != nil || status < 200 || status >= 300 {
		t.Fatalf("AckTaskTerminal after flash: status=%d err=%v body=%s", status, err, body)
	}
	payload, err := fetchChaosWorkers(ctx)
	if err != nil {
		t.Fatalf("workers view: %v", err)
	}
	if count := countChaosLeasesForTask(payload, taskID); count > 1 {
		t.Fatalf("%d leases for one task after redis flash, want <= 1", count)
	}
}

// TestPendingDecisionDoubleKeyResume proves the two-key resume fence.
func TestPendingDecisionDoubleKeyResume(t *testing.T) {
	t.Skip(pendingSkip("TestPendingDecisionDoubleKeyResume"))
	_, _ = ensureStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)

	taskID := newChaosKey("task-decision")
	t.Cleanup(func() { cancelChaosTask(context.Background(), taskID) })
	mustSubmitChaosTask(t, ctx, taskID, 1, map[string]any{"require_human": true})

	waiting := waitChaosTaskStatus(t, ctx, taskID, "WAITING_HUMAN")
	decisionID := taskString(waiting, "pending_decision_id")
	applied := taskInt(waiting, "applied_control_version")
	attempt := taskInt(waiting, "attempt")
	if decisionID == "" {
		t.Fatalf("WAITING_HUMAN snapshot has no pending decision id: %v", waiting)
	}

	if status, body, _ := resumeChaosTask(ctx, taskID, applied+1, "wrong-"+decisionID); status < 400 {
		t.Fatalf("resume with a wrong DecisionID accepted: status=%d body=%s", status, body)
	}
	if status, body, _ := resumeChaosTask(ctx, taskID, applied, decisionID); status < 400 {
		t.Fatalf("resume with a non-increasing ControlVersion accepted: status=%d body=%s", status, body)
	}
	still := waitChaosTaskCondition(t, ctx, taskID, func(snap map[string]any) (bool, string) {
		status := taskString(snap, "status")
		ok := status == "WAITING_HUMAN" || status == "DECISION_ANSWERED"
		return ok, fmt.Sprintf("status=%q", status)
	})
	if got := taskInt(still, "attempt"); got != attempt {
		t.Fatalf("rejected resume changed attempt %d -> %d", attempt, got)
	}

	if status, body, _ := resumeChaosTask(ctx, taskID, applied+1, decisionID); status < 200 || status >= 300 {
		t.Fatalf("exact two-key resume rejected: status=%d body=%s", status, body)
	}
	queued := waitChaosTaskStatus(t, ctx, taskID, "QUEUED")
	if got := taskInt(queued, "attempt"); got != attempt+1 {
		t.Fatalf("queued attempt = %d, want %d", got, attempt+1)
	}
}
