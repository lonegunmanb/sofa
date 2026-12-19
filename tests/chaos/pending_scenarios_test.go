//go:build chaos

package chaos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/tests/chaos/composeutil"
)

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

func chaosTaskSnapshot(ctx context.Context, taskID string) (*tasktypes.GetTaskResp, error) {
	status, raw, err := daprActorPost(ctx, chaosTaskActorType, taskID, "GetTask", tasktypes.GetTaskReq{TaskID: taskID})
	if err != nil {
		return nil, err
	}
	resp, err := decodeChaosTaskResp(status, raw, taskID)
	if err != nil {
		return nil, err
	}
	if !resp.Found {
		return nil, fmt.Errorf("task %s lost: %w", taskID, errChaosTaskNotFound)
	}
	return resp, nil
}

// postChaosTaskSubmit drives the public task submission contract
// (POST /api/v1/tasks). The server forwards the typed SubmitTaskReq to the
// TaskActor and tracks the accepted task with its Dispatcher, which is what
// makes the task observable on a worker.
func postChaosTaskSubmit(ctx context.Context, req tasktypes.SubmitTaskReq) (int, []byte, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return 0, nil, fmt.Errorf("encode SubmitTaskReq: %w", err)
	}
	endpoint := strings.TrimRight(chaosCPAPI(), "/") + "/api/v1/tasks"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("build SubmitTask request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+envOr("SOFA_CHAOS_API_TOKEN", "chaos-api-token"))
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return 0, nil, fmt.Errorf("POST /api/v1/tasks: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if readErr != nil {
		return resp.StatusCode, nil, fmt.Errorf("read SubmitTask response: %w", readErr)
	}
	return resp.StatusCode, raw, nil
}

func decodeChaosSubmitVerdict(
	status int,
	raw []byte,
	wantID string,
	wantGeneration uint64,
) (tasktypes.SubmitTaskResp, error) {
	if status < 200 || status >= 300 {
		return tasktypes.SubmitTaskResp{}, fmt.Errorf(
			"SubmitTask %s: status %d: %s", wantID, status, strings.TrimSpace(string(raw)))
	}
	var resp tasktypes.SubmitTaskResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return tasktypes.SubmitTaskResp{}, fmt.Errorf("SubmitTask %s: decode: %w", wantID, err)
	}
	if err := validateChaosSubmitVerdict(resp, wantID, wantGeneration); err != nil {
		return resp, err
	}
	return resp, nil
}

func mustSubmitChaosTask(
	t *testing.T,
	ctx context.Context,
	owner model.OwnerRef,
	generation uint64,
	totalSteps, stepDelayMS int,
) tasktypes.SubmitTaskReq {
	t.Helper()
	req, err := newChaosSubmitTaskReq(owner, generation, totalSteps, stepDelayMS, time.Now())
	if err != nil {
		t.Fatalf("build SubmitTaskReq: %v", err)
	}
	status, raw, err := postChaosTaskSubmit(ctx, req)
	if err != nil {
		t.Fatalf("SubmitTask %s: %v", req.Spec.TaskID, err)
	}
	resp, err := decodeChaosSubmitVerdict(status, raw, req.Spec.TaskID, generation)
	if err != nil {
		t.Fatalf("SubmitTask %s: %v", req.Spec.TaskID, err)
	}
	if err := requireChaosTaskQueued(resp); err != nil {
		t.Fatalf("SubmitTask %s: %v", req.Spec.TaskID, err)
	}
	snap, err := chaosTaskSnapshot(ctx, req.Spec.TaskID)
	if err != nil {
		t.Fatalf("GetTask %s after accepted submit: %v", req.Spec.TaskID, err)
	}
	if !snap.Found || snap.Generation != generation || snap.Spec.Executor != req.Spec.Executor {
		t.Fatalf("TaskActor did not persist accepted submit %s: %+v", req.Spec.TaskID, snap)
	}
	return req
}

// resubmitChaosTask replays the same deterministic SubmitTaskReq. Replaying
// must be accepted as an idempotent duplicate so a crashed caller can safely
// re-register the task with a fresh Dispatcher without rerunning execution.
func resubmitChaosTask(ctx context.Context, req tasktypes.SubmitTaskReq) (tasktypes.SubmitTaskResp, error) {
	status, raw, err := postChaosTaskSubmit(ctx, req)
	if err != nil {
		return tasktypes.SubmitTaskResp{}, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return tasktypes.SubmitTaskResp{}, fmt.Errorf(
			"resubmit %s: status %d: %s", req.Spec.TaskID, status, strings.TrimSpace(string(raw)))
	}
	var resp tasktypes.SubmitTaskResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return tasktypes.SubmitTaskResp{}, fmt.Errorf("resubmit %s: decode: %w", req.Spec.TaskID, err)
	}
	if err := validateChaosSubmitVerdict(resp, req.Spec.TaskID, req.Spec.Generation); err != nil {
		return resp, err
	}
	return resp, nil
}

func registerChaosTaskCleanup(t *testing.T, taskID string, generation uint64) {
	t.Helper()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cancelChaosTask(cleanupCtx, taskID, generation)
	})
}

func cancelChaosTask(ctx context.Context, taskID string, generation uint64) {
	snap, err := chaosTaskSnapshot(ctx, taskID)
	if err != nil || snap.Status.IsTerminal() {
		return
	}
	_, _, _ = daprActorPost(ctx, chaosTaskActorType, taskID, "CancelTask", tasktypes.CancelTaskReq{
		TaskID: taskID, Generation: generation, ControlVersion: snap.ControlVersion + 1,
		Reason: "chaos test cleanup",
	})
}

func pollChaosTask(
	ctx context.Context,
	taskID string,
	accept func(*tasktypes.GetTaskResp) (bool, string),
) (*tasktypes.GetTaskResp, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	last := "no observation yet"
	for {
		snap, err := chaosTaskSnapshot(ctx, taskID)
		if err == nil {
			ok, why := accept(snap)
			if ok {
				return snap, nil
			}
			last = why
		} else {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("task %s never satisfied condition: %s: %w", taskID, last, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitChaosTaskCondition(
	t *testing.T,
	ctx context.Context,
	taskID string,
	accept func(*tasktypes.GetTaskResp) (bool, string),
) *tasktypes.GetTaskResp {
	t.Helper()
	snap, err := pollChaosTask(ctx, taskID, accept)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return snap
}

func waitChaosTaskRecovered(t *testing.T, ctx context.Context, taskID string) *tasktypes.GetTaskResp {
	t.Helper()
	recoverCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	snap, err := pollChaosTask(recoverCtx, taskID, func(*tasktypes.GetTaskResp) (bool, string) {
		return true, ""
	})
	if err != nil {
		t.Fatalf("task %s lost after control-plane restart (recovery is mandatory): %v", taskID, err)
	}
	return snap
}

func waitChaosTaskStatus(t *testing.T, ctx context.Context, taskID string, want model.TaskStatus) *tasktypes.GetTaskResp {
	t.Helper()
	return waitChaosTaskCondition(t, ctx, taskID, func(snap *tasktypes.GetTaskResp) (bool, string) {
		return snap.Status == want, fmt.Sprintf("status=%q", snap.Status)
	})
}

func waitChaosTaskAttemptAtLeast(t *testing.T, ctx context.Context, taskID string, want uint64) *tasktypes.GetTaskResp {
	t.Helper()
	return waitChaosTaskCondition(t, ctx, taskID, func(snap *tasktypes.GetTaskResp) (bool, string) {
		return snap.Attempt >= want, fmt.Sprintf("attempt=%d", snap.Attempt)
	})
}

func waitChaosTaskProgress(t *testing.T, ctx context.Context, taskID string) *tasktypes.GetTaskResp {
	t.Helper()
	return waitChaosTaskCondition(t, ctx, taskID, func(snap *tasktypes.GetTaskResp) (bool, string) {
		switch {
		case snap.Status == model.TaskStatusRunning || snap.Status == model.TaskStatusLaunching:
			return true, ""
		case snap.Status.IsTerminal():
			return true, ""
		default:
			return false, fmt.Sprintf("status=%q attempt=%d", snap.Status, snap.Attempt)
		}
	})
}

func reportChaosCheckpoint(
	ctx context.Context,
	taskID string,
	generation, attempt uint64,
	leaseID string,
	seq uint64,
) (int, []byte, error) {
	return daprActorPost(ctx, chaosTaskActorType, taskID, "Checkpoint", tasktypes.CheckpointReq{
		TaskID: taskID, Generation: generation, Attempt: attempt, LeaseID: leaseID,
		CheckpointSeq: seq, OutcomeDigest: fmt.Sprintf("chaos-late-%d", seq), SavedAt: time.Now().UTC(),
	})
}

func reportChaosTerminal(
	ctx context.Context,
	taskID string,
	generation, attempt uint64,
	leaseID string,
	status model.TaskStatus,
) (int, []byte, error) {
	return daprActorPost(ctx, chaosTaskActorType, taskID, "CompleteTask", tasktypes.CompleteTaskReq{
		TaskID: taskID, Generation: generation, Attempt: attempt, LeaseID: leaseID,
		Status: status, OutcomeDigest: "chaos-terminal", FinishedAt: time.Now().UTC(),
	})
}

func ackChaosTerminal(ctx context.Context, taskID string, generation uint64, ackedAt time.Time) (int, []byte, error) {
	return daprActorPost(ctx, chaosTaskActorType, taskID, "AckTaskTerminal", tasktypes.AckTaskTerminalReq{
		TaskID: taskID, Generation: generation, AckedAt: ackedAt,
	})
}

func mustAckChaosTerminal(t *testing.T, ctx context.Context, taskID string, generation uint64) tasktypes.AckTaskTerminalResp {
	t.Helper()
	status, body, err := ackChaosTerminal(ctx, taskID, generation, time.Now().UTC())
	if err != nil {
		t.Fatalf("AckTaskTerminal %s: %v", taskID, err)
	}
	if status < 200 || status >= 300 {
		t.Fatalf("AckTaskTerminal %s: status=%d body=%s", taskID, status, body)
	}
	var resp tasktypes.AckTaskTerminalResp
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("AckTaskTerminal %s: decode: %v (%s)", taskID, err, body)
	}
	if !resp.Accepted {
		t.Fatalf("AckTaskTerminal %s rejected: %s", taskID, resp.Reason)
	}
	return resp
}

func resumeChaosTask(
	ctx context.Context,
	taskID string,
	generation, controlVersion uint64,
	decisionID string,
) (int, []byte, error) {
	return daprActorPost(ctx, chaosTaskActorType, taskID, "ResumeTask", tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: generation, ControlVersion: controlVersion,
		DecisionID: decisionID, ResumedAt: time.Now().UTC(),
	})
}

func waitHumanChaosTask(
	t *testing.T,
	ctx context.Context,
	taskID string,
	generation uint64,
	decisionID string,
) tasktypes.WaitHumanResp {
	t.Helper()
	status, raw, err := daprActorPost(ctx, chaosTaskActorType, taskID, "WaitHuman", tasktypes.WaitHumanReq{
		TaskID: taskID, Generation: generation, DecisionID: decisionID,
	})
	if err != nil {
		t.Fatalf("WaitHuman %s: %v", taskID, err)
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		t.Fatalf("WaitHuman %s: status=%d body=%s", taskID, status, raw)
	}
	var resp tasktypes.WaitHumanResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("WaitHuman %s: decode: %v (%s)", taskID, err, raw)
	}
	if !resp.Accepted {
		t.Fatalf("WaitHuman %s rejected: %s", taskID, resp.Reason)
	}
	return resp
}

// requireRejectedCheckpoint accepts either an HTTP error or the generated
// actor's typed Accepted=false verdict for a stale fenced checkpoint.
func requireRejectedCheckpoint(t *testing.T, taskID string, status int, body []byte) {
	t.Helper()
	if status >= http.StatusBadRequest {
		return
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		t.Fatalf("stale checkpoint %s: unexpected status %d: %s", taskID, status, body)
	}
	var resp tasktypes.CheckpointResp
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("stale checkpoint %s: decode: %v (%s)", taskID, err, body)
	}
	if resp.Accepted {
		t.Fatalf("stale checkpoint %s accepted: %s", taskID, body)
	}
	if strings.TrimSpace(resp.Reason) == "" {
		t.Fatalf("stale checkpoint %s rejected without a fence reason: %s", taskID, body)
	}
}

// requireRejectedTerminal verifies a stale (Generation, Attempt, LeaseID)
// CompleteTask cannot produce an adopted terminal receipt.
func requireRejectedTerminal(t *testing.T, taskID string, status int, body []byte) {
	t.Helper()
	if status >= http.StatusBadRequest {
		return
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		t.Fatalf("stale terminal %s: unexpected status %d: %s", taskID, status, body)
	}
	var resp tasktypes.CompleteTaskResp
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("stale terminal %s: decode: %v (%s)", taskID, err, body)
	}
	if resp.Accepted || resp.Terminal {
		t.Fatalf("stale terminal %s accepted: %s", taskID, body)
	}
	if strings.TrimSpace(resp.Reason) == "" {
		t.Fatalf("stale terminal %s rejected without a fence reason: %s", taskID, body)
	}
}

func requireRejectedResume(t *testing.T, taskID string, status int, body []byte, label string) {
	t.Helper()
	if status >= http.StatusBadRequest {
		return
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		t.Fatalf("%s for %s: unexpected status %d: %s", label, taskID, status, body)
	}
	var resp tasktypes.ResumeTaskResp
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("%s for %s: decode: %v (%s)", label, taskID, err, body)
	}
	if resp.Accepted {
		t.Fatalf("%s for %s accepted: %s", label, taskID, body)
	}
	if strings.TrimSpace(resp.Reason) == "" {
		t.Fatalf("%s for %s rejected without a reason: %s", label, taskID, body)
	}
}

func requireChaosTaskActorStack(t *testing.T, ctx context.Context) {
	t.Helper()
	probeID := newChaosKey("task-probe")
	status, raw, err := daprActorPost(ctx, chaosTaskActorType, probeID, "GetTask", tasktypes.GetTaskReq{TaskID: probeID})
	if err != nil {
		t.Fatalf("TaskActor preflight: %v", err)
	}
	if status == http.StatusNotFound {
		t.Fatalf("chaos stack does not serve TaskActor (GetTask returned 404); the legacy sofa server does not register nib TaskActor")
	}
	if status < 200 || status >= 300 {
		t.Fatalf("TaskActor preflight: status %d: %s", status, strings.TrimSpace(string(raw)))
	}
	var probe tasktypes.GetTaskResp
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatalf("TaskActor preflight decode: %v", err)
	}
	if probe.Found {
		t.Fatalf("TaskActor preflight probe %q unexpectedly exists", probeID)
	}
	workers, err := fetchChaosExecutorWorkers(ctx)
	if err != nil {
		t.Fatalf("executor preflight: %v", err)
	}
	if !chaosWorkersAdvertise(workers, checkpointfailover.DemoExecutorName) {
		t.Fatalf("chaos stack has no HEALTHY worker advertising %s; got %+v",
			checkpointfailover.DemoExecutorName, workers)
	}
}

type chaosExecutorWorker struct {
	AppID              string   `json:"app_id"`
	Status             string   `json:"status"`
	SupportedExecutors []string `json:"supported_executors"`
}

func fetchChaosExecutorWorkers(ctx context.Context) ([]chaosExecutorWorker, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(chaosCPAPI(), "/")+"/api/v1/workers", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+envOr("SOFA_CHAOS_API_TOKEN", "chaos-api-token"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("workers API status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var payload struct {
		Workers []chaosExecutorWorker `json:"workers"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return payload.Workers, nil
}

func chaosWorkersAdvertise(workers []chaosExecutorWorker, executorName string) bool {
	for _, worker := range workers {
		if worker.Status != "HEALTHY" {
			continue
		}
		for _, name := range worker.SupportedExecutors {
			if name == executorName {
				return true
			}
		}
	}
	return false
}

func chaosWorkerHoldingTask(t *testing.T, ctx context.Context, taskID string) string {
	t.Helper()
	payload, err := fetchChaosWorkers(ctx)
	if err != nil {
		t.Fatalf("workers view for lease lookup: %v", err)
	}
	victim := ""
	for _, worker := range payload.Workers {
		for _, lease := range worker.ActiveLeases {
			if !strings.Contains(lease.LeaseKey, taskID) {
				continue
			}
			if victim != "" && victim != worker.AppID {
				t.Fatalf("task %s holds leases on both %s and %s", taskID, victim, worker.AppID)
			}
			victim = worker.AppID
		}
	}
	if victim == "" {
		t.Fatalf("no worker holds a lease for task %s", taskID)
	}
	return victim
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
	requireChaosTaskActorStack(t, ctx)

	owner := newChaosTaskOwner(newChaosKey("run-stale"), 1)
	req := mustSubmitChaosTask(t, ctx, owner, 1, 60, 500)
	taskID := req.Spec.TaskID
	registerChaosTaskCleanup(t, taskID, 1)

	running := waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusRunning)
	generation := running.Generation
	attempt := running.Attempt
	leaseID := running.LeaseID
	if leaseID == "" {
		t.Fatalf("running snapshot lacks lease identity: %+v", running)
	}
	victim := chaosWorkerHoldingTask(t, ctx, taskID)

	killChaosService(t, ctx, backend, dir, composeFile, victim)
	takeover := waitChaosTaskAttemptAtLeast(t, ctx, taskID, attempt+1)
	if takeover.Status != model.TaskStatusRunning && takeover.Status != model.TaskStatusLaunching {
		t.Fatalf("takeover status = %q, want RUNNING/LAUNCHING", takeover.Status)
	}

	status, body, err := reportChaosCheckpoint(ctx, taskID, generation, attempt, leaseID, 9001)
	if err != nil {
		t.Fatalf("stale checkpoint request: %v", err)
	}
	requireRejectedCheckpoint(t, taskID, status, body)
	after, err := chaosTaskSnapshot(ctx, taskID)
	if err != nil {
		t.Fatalf("snapshot after stale checkpoint: %v", err)
	}
	if after.CheckpointSeq >= 9001 {
		t.Fatalf("stale checkpoint advanced checkpoint_seq to %d", after.CheckpointSeq)
	}
	if after.Status == model.TaskStatusSucceeded {
		t.Fatalf("stale checkpoint settled the task: %+v", after)
	}

	status, body, err = reportChaosTerminal(ctx, taskID, generation, attempt, leaseID, model.TaskStatusSucceeded)
	if err != nil {
		t.Fatalf("stale terminal request: %v", err)
	}
	requireRejectedTerminal(t, taskID, status, body)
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
	requireChaosTaskActorStack(t, ctx)

	owner := newChaosTaskOwner(newChaosKey("run-ack"), 1)
	req := mustSubmitChaosTask(t, ctx, owner, 1, 1, 0)
	taskID := req.Spec.TaskID
	registerChaosTaskCleanup(t, taskID, 1)

	terminal := waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusSucceeded)
	generation := terminal.Generation
	if terminal.Terminal == nil {
		t.Fatalf("succeeded task has no terminal receipt: %+v", terminal)
	}
	finishedAt := terminal.Terminal.FinishedAt
	attempt := terminal.Attempt

	restartChaosService(t, ctx, backend, dir, composeFile, "cp-node")
	waitChaosCPHealthy(t, ctx)

	restored := waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusSucceeded)
	if restored.Generation != generation || restored.Terminal == nil {
		t.Fatalf("terminal receipt did not survive crash: %+v", restored)
	}
	if !restored.Terminal.FinishedAt.Equal(finishedAt) {
		t.Fatalf("terminal finished_at changed across crash: %s -> %s", finishedAt, restored.Terminal.FinishedAt)
	}

	first := mustAckChaosTerminal(t, ctx, taskID, generation)
	if first.Deduped {
		t.Fatalf("first AckTaskTerminal reported deduped: %+v", first)
	}
	second := mustAckChaosTerminal(t, ctx, taskID, generation)
	if !second.Accepted || !second.Deduped {
		t.Fatalf("second AckTaskTerminal must be an accepted dedupe: %+v", second)
	}

	resubmitted, err := resubmitChaosTask(ctx, req)
	if err != nil {
		t.Fatalf("idempotent resubmit after terminal ACK: %v", err)
	}
	if resubmitted.TaskID != taskID || resubmitted.Generation != generation ||
		resubmitted.Status != model.TaskStatusSucceeded {
		t.Fatalf("resubmit verdict = %+v, want accepted SUCCEEDED duplicate", resubmitted)
	}
	after := waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusSucceeded)
	if after.Attempt != attempt || after.Terminal == nil {
		t.Fatalf("resubmit reran a terminal task: attempt before=%d after=%d terminal=%+v",
			attempt, after.Attempt, after.Terminal)
	}
	if !after.Terminal.FinishedAt.Equal(finishedAt) {
		t.Fatalf("resubmit replaced the terminal receipt: %s -> %s", finishedAt, after.Terminal.FinishedAt)
	}
	if after.Terminal.AckedAt == nil {
		t.Fatalf("acked terminal lost acked_at: %+v", after.Terminal)
	}
	payload, err := fetchChaosWorkers(ctx)
	if err != nil {
		t.Fatalf("workers view: %v", err)
	}
	if count := countChaosLeasesForTask(payload, taskID); count > 1 {
		t.Fatalf("%d leases for an acked terminal task, want <= 1", count)
	}
}

// TestPendingOutboxFirstCrashRecovery kills the control plane immediately after SubmitTask in a
// few rounds and proves the Outbox/Reminder path never duplicates execution.
func TestPendingOutboxFirstCrashRecovery(t *testing.T) {
	backend, dir := ensureStack(t)
	composeFile := composeutil.File(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	settleChaosCluster(t, ctx)
	requireChaosTaskActorStack(t, ctx)

	for round := 0; round < 3; round++ {
		owner := newChaosTaskOwner(fmt.Sprintf("%s-%d", newChaosKey("run-outbox"), round), 1)
		req := mustSubmitChaosTask(t, ctx, owner, 1, 1, 0)
		taskID := req.Spec.TaskID
		registerChaosTaskCleanup(t, taskID, 1)

		killChaosService(t, ctx, backend, dir, composeFile, "cp-node")
		startChaosService(t, ctx, backend, dir, composeFile, "cp-node")
		waitChaosCPHealthy(t, ctx)

		recovered := waitChaosTaskRecovered(t, ctx, taskID)
		if !recovered.Found || recovered.Generation != 1 ||
			recovered.Spec.Executor != req.Spec.Executor {
			t.Fatalf("round %d: recovered task identity mismatch: %+v", round, recovered)
		}
		if recovered.Attempt > 1 {
			t.Fatalf("round %d: attempt=%d after first-crash recovery, want <= 1", round, recovered.Attempt)
		}
		payload, err := fetchChaosWorkers(ctx)
		if err != nil {
			t.Fatalf("round %d: workers view: %v", round, err)
		}
		if count := countChaosLeasesForTask(payload, taskID); count > 1 {
			t.Fatalf("round %d: %d leases for one task, want <= 1", round, count)
		}

		if recovered.Status != model.TaskStatusSucceeded {
			resubmitted, resubmitErr := resubmitChaosTask(ctx, req)
			if resubmitErr != nil {
				t.Fatalf("round %d: idempotent resubmit after crash: %v", round, resubmitErr)
			}
			if resubmitted.TaskID != taskID || resubmitted.Generation != 1 {
				t.Fatalf("round %d: resubmit identity mismatch: %+v", round, resubmitted)
			}
			terminal := waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusSucceeded)
			if terminal.Terminal == nil || terminal.Terminal.Status != model.TaskStatusSucceeded {
				t.Fatalf("round %d: recovered task did not deliver a terminal receipt: %+v", round, terminal)
			}
		} else if recovered.Terminal == nil {
			t.Fatalf("round %d: SUCCEEDED recovered task lacks terminal receipt: %+v", round, recovered)
		}
		payload, err = fetchChaosWorkers(ctx)
		if err != nil {
			t.Fatalf("round %d: post-delivery workers view: %v", round, err)
		}
		if count := countChaosLeasesForTask(payload, taskID); count > 1 {
			t.Fatalf("round %d: %d leases after delivery, want <= 1", round, count)
		}
		cancelChaosTask(ctx, taskID, 1)
	}
}

// TestPendingOutboxSurvivesRedisFlash drains a task Outbox across a toxi_redis flash and proves
// exactly-once terminal delivery.
func TestPendingOutboxSurvivesRedisFlash(t *testing.T) {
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
	requireChaosTaskActorStack(t, ctx)

	// Step 1 checkpoints the task into RUNNING, then the worker sleeps
	// StepDelayMS before step 2. A 2s Redis flash fits inside that window so
	// the next checkpoint and terminal settlement cross the recovered Redis.
	owner := newChaosTaskOwner(newChaosKey("run-redis-flash"), 1)
	req := mustSubmitChaosTask(t, ctx, owner, 1, 2, 5000)
	taskID := req.Spec.TaskID
	registerChaosTaskCleanup(t, taskID, 1)
	waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusRunning)

	if err := toxi.SetEnabled(ctx, "toxi_redis", false); err != nil {
		t.Fatalf("disable toxi_redis: %v", err)
	}
	if err := sleepContext(ctx, 2*time.Second); err != nil {
		t.Fatalf("redis flash: %v", err)
	}
	if err := toxi.SetEnabled(ctx, "toxi_redis", true); err != nil {
		t.Fatalf("enable toxi_redis: %v", err)
	}

	terminal := waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusSucceeded)
	if terminal.Terminal == nil || terminal.Terminal.Status != model.TaskStatusSucceeded {
		t.Fatalf("redis flash terminal receipt = %+v, want SUCCEEDED", terminal.Terminal)
	}
	generation := terminal.Generation
	finishedAt := terminal.Terminal.FinishedAt
	attempt := terminal.Attempt

	first := mustAckChaosTerminal(t, ctx, taskID, generation)
	if first.Deduped {
		t.Fatalf("first AckTaskTerminal after flash reported deduped: %+v", first)
	}
	second := mustAckChaosTerminal(t, ctx, taskID, generation)
	if !second.Accepted || !second.Deduped {
		t.Fatalf("second AckTaskTerminal after flash must dedupe: %+v", second)
	}
	acked, err := chaosTaskSnapshot(ctx, taskID)
	if err != nil {
		t.Fatalf("snapshot after AckTaskTerminal: %v", err)
	}
	if acked.Terminal == nil || acked.Terminal.AckedAt == nil {
		t.Fatalf("terminal ACK was not persisted after redis flash: %+v", acked.Terminal)
	}
	if acked.Attempt != attempt || !acked.Terminal.FinishedAt.Equal(finishedAt) {
		t.Fatalf("terminal task was rerun after redis flash: %+v", acked)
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
	requireChaosTaskActorStack(t, ctx)

	owner := newChaosTaskOwner(newChaosKey("run-decision"), 1)
	req := mustSubmitChaosTask(t, ctx, owner, 1, 60, 500)
	taskID := req.Spec.TaskID
	registerChaosTaskCleanup(t, taskID, 1)
	waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusRunning)

	decisionID := newChaosKey("decision")
	waitHumanChaosTask(t, ctx, taskID, 1, decisionID)
	waiting := waitChaosTaskStatus(t, ctx, taskID, model.TaskStatusWaitingHuman)
	applied := waiting.ControlVersion
	attempt := waiting.Attempt
	if waiting.PendingDecisionID != decisionID {
		t.Fatalf("WAITING_HUMAN pending decision = %q, want %q", waiting.PendingDecisionID, decisionID)
	}

	if status, body, err := resumeChaosTask(ctx, taskID, 1, applied+1, "wrong-"+decisionID); err != nil {
		t.Fatalf("resume with wrong DecisionID: %v", err)
	} else {
		requireRejectedResume(t, taskID, status, body, "wrong DecisionID")
	}
	if status, body, err := resumeChaosTask(ctx, taskID, 1, applied, decisionID); err != nil {
		t.Fatalf("resume with stale ControlVersion: %v", err)
	} else {
		requireRejectedResume(t, taskID, status, body, "stale ControlVersion")
	}
	still := waitChaosTaskCondition(t, ctx, taskID, func(snap *tasktypes.GetTaskResp) (bool, string) {
		ok := snap.Status == model.TaskStatusWaitingHuman || snap.Status == model.TaskStatusDecisionAnswered
		return ok, fmt.Sprintf("status=%q", snap.Status)
	})
	if still.Attempt != attempt {
		t.Fatalf("rejected resume changed attempt %d -> %d", attempt, still.Attempt)
	}

	status, body, err := resumeChaosTask(ctx, taskID, 1, applied+1, decisionID)
	if err != nil {
		t.Fatalf("exact two-key resume: %v", err)
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		t.Fatalf("exact two-key resume rejected: status=%d body=%s", status, body)
	}
	var resumed tasktypes.ResumeTaskResp
	if err := json.Unmarshal(body, &resumed); err != nil {
		t.Fatalf("exact two-key resume decode: %v (%s)", err, body)
	}
	if !resumed.Accepted || resumed.Status != model.TaskStatusQueued {
		t.Fatalf("exact two-key resume verdict = %+v, want accepted QUEUED", resumed)
	}
	requeued := waitChaosTaskCondition(t, ctx, taskID, func(snap *tasktypes.GetTaskResp) (bool, string) {
		if snap.Attempt != attempt+1 {
			return false, fmt.Sprintf("attempt=%d", snap.Attempt)
		}
		switch snap.Status {
		case model.TaskStatusQueued, model.TaskStatusClaiming, model.TaskStatusLaunching, model.TaskStatusRunning, model.TaskStatusSucceeded:
			return true, ""
		default:
			return false, fmt.Sprintf("status=%q", snap.Status)
		}
	})
	if requeued.Attempt != attempt+1 {
		t.Fatalf("resumed attempt = %d, want %d", requeued.Attempt, attempt+1)
	}
}
