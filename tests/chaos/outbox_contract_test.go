package chaos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const chaosTaskActorType = "TaskActor"

var errChaosTaskNotFound = errors.New("chaos task not found")

// newChaosTaskOwner builds the deterministic owner used by the Outbox chaos
// scenarios. SubID pins the generation so a new generation never aliases the
// previous task identity.
func newChaosTaskOwner(runKey string, generation uint64) model.OwnerRef {
	return model.OwnerRef{
		Namespace: "chaos",
		Kind:      "ChaosRun",
		ID:        runKey,
		SubID:     fmt.Sprintf("g%d", generation),
	}
}

// newChaosSubmitTaskReq builds the production SubmitTaskReq contract: a valid
// model.TaskSpec with a deterministic TaskID, the registered nib.demo.v1
// executor, and a bounded IssuedAt/SubmitDeadline window.
func newChaosSubmitTaskReq(
	owner model.OwnerRef,
	generation uint64,
	totalSteps, stepDelayMS int,
	now time.Time,
) (tasktypes.SubmitTaskReq, error) {
	payload, err := json.Marshal(checkpointfailover.Payload{
		TotalSteps:  totalSteps,
		StepDelayMS: stepDelayMS,
	})
	if err != nil {
		return tasktypes.SubmitTaskReq{}, fmt.Errorf("encode %s payload: %w", checkpointfailover.DemoExecutorName, err)
	}
	return tasktypes.SubmitTaskReq{
		Spec: model.TaskSpec{
			TaskID:     model.TaskID(owner, generation),
			Owner:      owner,
			Executor:   checkpointfailover.DemoExecutorName,
			Generation: generation,
			Resources:  model.ResourceRequest{MilliCPU: 10, MemoryBytes: 1 << 20},
			Payload:    payload,
		},
		IssuedAt:       now.UTC().Add(-time.Minute),
		SubmitDeadline: now.UTC().Add(4 * time.Minute),
	}, nil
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

func validateChaosSubmitVerdict(
	resp tasktypes.SubmitTaskResp,
	wantID string,
	wantGeneration uint64,
) error {
	if !resp.Accepted {
		return fmt.Errorf("SubmitTask %s rejected: %s", wantID, nonEmptyReason(resp.Reason))
	}
	if resp.TaskID != wantID || resp.Generation != wantGeneration {
		return fmt.Errorf(
			"SubmitTask %s: accepted identity task_id=%q generation=%d", wantID, resp.TaskID, resp.Generation)
	}
	return nil
}

func requireChaosTaskQueued(resp tasktypes.SubmitTaskResp) error {
	if resp.Status != model.TaskStatusQueued {
		return fmt.Errorf("SubmitTask %s: accepted status=%q, want %q", resp.TaskID, resp.Status, model.TaskStatusQueued)
	}
	return nil
}

func nonEmptyReason(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return "no rejection reason returned"
	}
	return reason
}

func decodeChaosTaskResp(status int, raw []byte, taskID string) (*tasktypes.GetTaskResp, error) {
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("GetTask %s: actor not served: %w", taskID, errChaosTaskNotFound)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("GetTask %s: status %d: %s", taskID, status, strings.TrimSpace(string(raw)))
	}
	var resp tasktypes.GetTaskResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("GetTask %s: decode: %w", taskID, err)
	}
	return &resp, nil
}

// requireChaosTaskRecovered makes a missing task a hard failure. A crash
// scenario must never accept zero recovered tasks merely because Dapr answered
// 404 or GetTask returned found=false.
func requireChaosTaskRecovered(
	ctx context.Context,
	taskID string,
	fetch func(context.Context, string) (*tasktypes.GetTaskResp, error),
) (*tasktypes.GetTaskResp, error) {
	snap, err := fetch(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("recovered task %s is missing after fault: %w", taskID, err)
	}
	if snap == nil || !snap.Found {
		return nil, fmt.Errorf("recovered task %s is lost after fault: %w", taskID, errChaosTaskNotFound)
	}
	return snap, nil
}

func doChaosActorPost(
	ctx context.Context,
	baseURL, actorID, method string,
	payload any,
) (int, []byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, fmt.Errorf("encode %s request: %w", method, err)
	}
	endpoint := strings.TrimRight(baseURL, "/") +
		"/v1.0/actors/" + url.PathEscape(chaosTaskActorType) + "/" + url.PathEscape(actorID) +
		"/method/" + url.PathEscape(method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("build %s request: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("actor %s/%s %s: %w", chaosTaskActorType, actorID, method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if readErr != nil {
		return resp.StatusCode, nil, fmt.Errorf("read %s response: %w", method, readErr)
	}
	return resp.StatusCode, raw, nil
}

func postChaosActorJSON(
	ctx context.Context,
	baseURL, actorID, method string,
	payload any,
	out any,
) (int, error) {
	status, raw, err := doChaosActorPost(ctx, baseURL, actorID, method, payload)
	if err != nil {
		return status, err
	}
	if out != nil && len(raw) > 0 && status >= 200 && status < 300 {
		if err := json.Unmarshal(raw, out); err != nil {
			return status, fmt.Errorf("decode %s response: %w (%s)", method, err, strings.TrimSpace(string(raw)))
		}
	}
	return status, nil
}

func fetchChaosTaskSnapshot(
	ctx context.Context,
	endpoint *chaosActorEndpoint,
	taskID string,
) (*tasktypes.GetTaskResp, error) {
	status, raw, err := doChaosActorPost(ctx, endpoint.url(), taskID, "GetTask", tasktypes.GetTaskReq{TaskID: taskID})
	if err != nil {
		return nil, err
	}
	return decodeChaosTaskResp(status, raw, taskID)
}

type chaosActorEndpoint struct {
	mu     sync.Mutex
	actor  *gentask.TaskActor
	server *httptest.Server
}

func newChaosActorEndpoint(t *testing.T, actor *gentask.TaskActor) *chaosActorEndpoint {
	t.Helper()
	endpoint := &chaosActorEndpoint{actor: actor}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1.0/actors/TaskActor/{id}/method/{method}", endpoint.handle)
	endpoint.server = httptest.NewServer(mux)
	t.Cleanup(endpoint.server.Close)
	return endpoint
}

func (e *chaosActorEndpoint) url() string { return e.server.URL }

func (e *chaosActorEndpoint) setActor(actor *gentask.TaskActor) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.actor = actor
}

func (e *chaosActorEndpoint) currentActor() *gentask.TaskActor {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.actor
}

func (e *chaosActorEndpoint) handle(w http.ResponseWriter, r *http.Request) {
	actor := e.currentActor()
	if actor == nil || actor.ID() != r.PathValue("id") {
		http.Error(w, "actor not found", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resp, err := invokeChaosTaskActor(r.Context(), actor, r.PathValue("method"), body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func invokeChaosTaskActor(ctx context.Context, actor *gentask.TaskActor, method string, body []byte) (any, error) {
	switch method {
	case "SubmitTask":
		var req tasktypes.SubmitTaskReq
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
		return actor.SubmitTask(ctx, &req)
	case "GetTask":
		var req tasktypes.GetTaskReq
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				return nil, err
			}
		}
		return actor.GetTask(ctx, &req)
	case "BindLease":
		var req tasktypes.BindLeaseReq
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
		return actor.BindLease(ctx, &req)
	case "CompleteTask":
		var req tasktypes.CompleteTaskReq
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
		return actor.CompleteTask(ctx, &req)
	case "RetryQueues":
		var req tasktypes.RetryQueuesReq
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				return nil, err
			}
		}
		return actor.RetryQueues(ctx, &req)
	case "AckTaskTerminal":
		var req tasktypes.AckTaskTerminalReq
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
		return actor.AckTaskTerminal(ctx, &req)
	default:
		return nil, fmt.Errorf("unknown TaskActor method %q", method)
	}
}

type chaosClosedReleaser struct{}

func (chaosClosedReleaser) ReleaseClaim(
	_ context.Context,
	_ tasktypes.ReleaseClaimReq,
) (tasktypes.ReleaseClaimResp, error) {
	return tasktypes.ReleaseClaimResp{Closed: true}, nil
}

type chaosOutboxRecorder struct {
	mu       sync.Mutex
	failures int
	attempts []protocol.OutboxEnvelope
	accepted []protocol.OutboxEnvelope
}

func (r *chaosOutboxRecorder) deliver(_ context.Context, env protocol.OutboxEnvelope) protocol.AckVerdict {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attempts = append(r.attempts, env)
	if r.failures > 0 {
		r.failures--
		return protocol.AckRetryableError
	}
	r.accepted = append(r.accepted, env)
	return protocol.AckAccepted
}

func (r *chaosOutboxRecorder) snapshot() ([]protocol.OutboxEnvelope, []protocol.OutboxEnvelope) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]protocol.OutboxEnvelope(nil), r.attempts...),
		append([]protocol.OutboxEnvelope(nil), r.accepted...)
}

func newChaosTestTaskActor(
	taskID string,
	sm *actorrt.MemStateManager,
	sched actorrt.ReminderScheduler,
	fallback actorrt.FallbackHandler,
) *gentask.TaskActor {
	actor := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: sched,
		Releaser:          chaosClosedReleaser{},
		Fallback:          fallback,
		Clock:             func() time.Time { return time.Now().UTC() },
	})
	actor.SetID(taskID)
	actor.SetStateManager(sm)
	return actor
}

func TestOutboxContractRejectsLegacyFlatPayloadAndAcceptsTypedSubmission(t *testing.T) {
	ctx := context.Background()
	owner := newChaosTaskOwner("outbox-contract", 1)
	req, err := newChaosSubmitTaskReq(owner, 1, 4, 10, time.Now())
	if err != nil {
		t.Fatalf("build SubmitTaskReq: %v", err)
	}
	taskID := req.Spec.TaskID
	if taskID != model.TaskID(owner, 1) {
		t.Fatalf("task id = %q, want deterministic %q", taskID, model.TaskID(owner, 1))
	}
	registry := executor.NewBuiltinExecutor()
	if err := registry.Register(checkpointfailover.DemoExecutorName, checkpointfailover.NewDemoExecutor()); err != nil {
		t.Fatalf("register %s: %v", checkpointfailover.DemoExecutorName, err)
	}
	if _, ok := registry.Lookup(req.Spec.Executor); !ok {
		t.Fatalf("executor %q is not registered; supported=%v", req.Spec.Executor, registry.SupportedExecutors())
	}
	var payload checkpointfailover.Payload
	if err := json.Unmarshal(req.Spec.Payload, &payload); err != nil {
		t.Fatalf("decode demo payload: %v", err)
	}
	if payload.TotalSteps != 4 || payload.StepDelayMS != 10 {
		t.Fatalf("payload = %+v, want total_steps=4 step_delay_ms=10", payload)
	}

	h := actorrt.NewMemHarness()
	actor := newChaosTestTaskActor(taskID, h.StateManager(), h.ReminderScheduler(), actorrt.FallbackHandler{})
	endpoint := newChaosActorEndpoint(t, actor)

	legacy := map[string]any{
		"task_id":    taskID,
		"generation": 1,
		"owner":      map[string]any{"actor_type": "ChaosRun", "actor_id": "chaos-run-195"},
		"executor":   "chaos.probe.v1",
		"payload":    map[string]any{"sleep_ms": 10},
	}
	var legacyResp tasktypes.SubmitTaskResp
	status, err := postChaosActorJSON(ctx, endpoint.url(), taskID, "SubmitTask", legacy, &legacyResp)
	if err != nil {
		t.Fatalf("legacy SubmitTask: %v", err)
	}
	if status != http.StatusOK || legacyResp.Accepted || strings.TrimSpace(legacyResp.Reason) == "" {
		t.Fatalf("legacy flat payload must be rejected: status=%d resp=%+v", status, legacyResp)
	}
	var missing tasktypes.GetTaskResp
	status, err = postChaosActorJSON(ctx, endpoint.url(), taskID, "GetTask",
		tasktypes.GetTaskReq{TaskID: taskID}, &missing)
	if err != nil || status != http.StatusOK || missing.Found {
		t.Fatalf("rejected legacy payload must not persist a task: status=%d err=%v resp=%+v", status, err, missing)
	}

	var accepted tasktypes.SubmitTaskResp
	status, err = postChaosActorJSON(ctx, endpoint.url(), taskID, "SubmitTask", req, &accepted)
	if err != nil {
		t.Fatalf("typed SubmitTask: %v", err)
	}
	if err := validateChaosSubmitVerdict(accepted, taskID, 1); err != nil {
		t.Fatalf("typed SubmitTask contract (status %d): %v", status, err)
	}
	if err := requireChaosTaskQueued(accepted); err != nil {
		t.Fatalf("typed SubmitTask status: %v", err)
	}
	var snapshot tasktypes.GetTaskResp
	status, err = postChaosActorJSON(ctx, endpoint.url(), taskID, "GetTask",
		tasktypes.GetTaskReq{TaskID: taskID}, &snapshot)
	if err != nil || status != http.StatusOK || !snapshot.Found {
		t.Fatalf("GetTask after typed submit: status=%d err=%v snapshot=%+v", status, err, snapshot)
	}
	if snapshot.Spec.Executor != checkpointfailover.DemoExecutorName || snapshot.Spec.TaskID != taskID {
		t.Fatalf("stored spec = %+v, want executor %s task %s", snapshot.Spec, checkpointfailover.DemoExecutorName, taskID)
	}
}

func TestChaosOutboxFirstSaveCrashRecoveryDeliversExactlyOnce(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	recorder := &chaosOutboxRecorder{}
	fallback := actorrt.FallbackHandler{DeliverOutbox: recorder.deliver}
	owner := newChaosTaskOwner("crash-recovery", 1)
	req, err := newChaosSubmitTaskReq(owner, 1, 2, 0, time.Now())
	if err != nil {
		t.Fatalf("build SubmitTaskReq: %v", err)
	}
	taskID := req.Spec.TaskID
	actor := newChaosTestTaskActor(taskID, h.StateManager(), h.ReminderScheduler(), fallback)
	endpoint := newChaosActorEndpoint(t, actor)
	submitAndCompleteChaosTask(t, ctx, endpoint, owner, 1, recorder, 1)

	revivedSM := h.StateManager().SimulateDeactivate()
	revived := newChaosTestTaskActor(taskID, revivedSM, h.ReminderScheduler(), fallback)
	endpoint.setActor(revived)
	recovered, err := requireChaosTaskRecovered(ctx, taskID, func(ctx context.Context, id string) (*tasktypes.GetTaskResp, error) {
		return fetchChaosTaskSnapshot(ctx, endpoint, id)
	})
	if err != nil {
		t.Fatalf("crash recovery: %v", err)
	}
	if recovered.Status != model.TaskStatusSucceeded || recovered.Attempt != 1 || recovered.Terminal == nil {
		t.Fatalf("recovered task = %+v, want SUCCEEDED attempt=1 with terminal receipt", recovered)
	}

	handled, err := revived.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
	if err != nil || !handled {
		t.Fatalf("dispatch retry reminder: handled=%v err=%v", handled, err)
	}
	assertChaosOutboxSettled(t, ctx, revivedSM, taskID, recorder, 2)
	if _, ok := h.ReminderScheduler().ReminderFor(gentask.ActorType, taskID, tasktypes.RetryReminderName); ok {
		t.Fatalf("retry reminder must unregister once the outbox is empty")
	}
	attemptsBefore, acceptedBefore := recorder.snapshot()
	if len(attemptsBefore) != 2 || len(acceptedBefore) != 1 {
		t.Fatalf("deliveries = %d attempts, %d accepted, want 2 and 1", len(attemptsBefore), len(acceptedBefore))
	}
	if attemptsBefore[0].MessageID != attemptsBefore[1].MessageID || attemptsBefore[0].TargetMethod != "OnTaskTerminal" {
		t.Fatalf("retries must reuse the durable message id and target: %+v", attemptsBefore)
	}
	again, err := revived.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
	if err != nil || !again {
		t.Fatalf("second dispatch: handled=%v err=%v", again, err)
	}
	attemptsAfter, _ := recorder.snapshot()
	if len(attemptsAfter) != len(attemptsBefore) {
		t.Fatalf("settled outbox must not re-invoke the target: before=%d after=%d", len(attemptsBefore), len(attemptsAfter))
	}
}

func submitAndCompleteChaosTask(
	t *testing.T,
	ctx context.Context,
	endpoint *chaosActorEndpoint,
	owner model.OwnerRef,
	generation uint64,
	recorder *chaosOutboxRecorder,
	failures int,
) {
	t.Helper()
	recorder.mu.Lock()
	recorder.failures = failures
	recorder.mu.Unlock()
	taskID := model.TaskID(owner, generation)
	req, err := newChaosSubmitTaskReq(owner, generation, 2, 0, time.Now())
	if err != nil {
		t.Fatalf("build SubmitTaskReq: %v", err)
	}
	var submitResp tasktypes.SubmitTaskResp
	status, err := postChaosActorJSON(ctx, endpoint.url(), taskID, "SubmitTask", req, &submitResp)
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	if err := validateChaosSubmitVerdict(submitResp, taskID, generation); err != nil {
		t.Fatalf("SubmitTask contract (status %d): %v", status, err)
	}
	var bindResp tasktypes.BindLeaseResp
	status, err = postChaosActorJSON(ctx, endpoint.url(), taskID, "BindLease", tasktypes.BindLeaseReq{
		TaskID: taskID, Generation: generation, Attempt: 1,
		LeaseID: fmt.Sprintf("lease-%s", taskID[:8]), LeaseKey: fmt.Sprintf("chaos/%d/a1", generation),
		ProcessID: "proc-1", AppID: "worker-1",
	}, &bindResp)
	if err != nil || status != http.StatusOK || !bindResp.Accepted || bindResp.Attempt != 1 {
		t.Fatalf("BindLease: status=%d err=%v resp=%+v", status, err, bindResp)
	}
	var completeResp tasktypes.CompleteTaskResp
	status, err = postChaosActorJSON(ctx, endpoint.url(), taskID, "CompleteTask", tasktypes.CompleteTaskReq{
		TaskID: taskID, Generation: generation, Attempt: 1,
		LeaseID: fmt.Sprintf("lease-%s", taskID[:8]), Status: model.TaskStatusSucceeded,
		OutcomeDigest: "sha-207", FinishedAt: time.Now().UTC(),
	}, &completeResp)
	if err != nil || status != http.StatusOK || !completeResp.Accepted || !completeResp.Terminal {
		t.Fatalf("CompleteTask: status=%d err=%v resp=%+v", status, err, completeResp)
	}
}

func assertChaosOutboxSettled(
	t *testing.T,
	ctx context.Context,
	sm *actorrt.MemStateManager,
	taskID string,
	recorder *chaosOutboxRecorder,
	wantAttempts int,
) {
	t.Helper()
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	if err != nil {
		t.Fatalf("load terminal envelope: %v", err)
	}
	if env.Domain.Terminal == nil || env.Domain.Terminal.Status != model.TaskStatusSucceeded {
		t.Fatalf("terminal receipt = %+v, want SUCCEEDED", env.Domain.Terminal)
	}
	if len(env.Outbox) != 0 {
		t.Fatalf("outbox still has %d rows after recovery", len(env.Outbox))
	}
	if env.Domain.Task == nil || env.Domain.Task.Attempt != 1 {
		t.Fatalf("task attempt = %+v, want 1", env.Domain.Task)
	}
	attempts, accepted := recorder.snapshot()
	if len(attempts) != wantAttempts || len(accepted) != 1 {
		t.Fatalf("deliveries = %d attempts, %d accepted, want %d and 1", len(attempts), len(accepted), wantAttempts)
	}
	if attempts[len(attempts)-1].CorrelationID != fmt.Sprintf("%s/terminal/%d", taskID, 1) {
		t.Fatalf("terminal correlation id = %q", attempts[len(attempts)-1].CorrelationID)
	}
}

func TestChaosOutboxSurvivesRedisFlashWithoutDuplicateDelivery(t *testing.T) {
	ctx := context.Background()
	h := actorrt.NewMemHarness()
	recorder := &chaosOutboxRecorder{}
	fallback := actorrt.FallbackHandler{DeliverOutbox: recorder.deliver}
	owner := newChaosTaskOwner("redis-flash", 1)
	req, err := newChaosSubmitTaskReq(owner, 1, 2, 0, time.Now())
	if err != nil {
		t.Fatalf("build SubmitTaskReq: %v", err)
	}
	taskID := req.Spec.TaskID
	actor := newChaosTestTaskActor(taskID, h.StateManager(), h.ReminderScheduler(), fallback)
	endpoint := newChaosActorEndpoint(t, actor)
	submitAndCompleteChaosTask(t, ctx, endpoint, owner, 1, recorder, 3)

	for attempt := 1; attempt <= 2; attempt++ {
		handled, dispatchErr := actor.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
		if dispatchErr != nil || !handled {
			t.Fatalf("flash retry %d: handled=%v err=%v", attempt, handled, dispatchErr)
		}
		env, loadErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, h.StateManager())
		if loadErr != nil {
			t.Fatalf("load envelope during flash %d: %v", attempt, loadErr)
		}
		if len(env.Outbox) != 1 {
			t.Fatalf("flash retry %d: outbox rows = %d, want 1", attempt, len(env.Outbox))
		}
		if _, ok := h.ReminderScheduler().ReminderFor(gentask.ActorType, taskID, tasktypes.RetryReminderName); !ok {
			t.Fatalf("flash retry %d: reminder must stay armed while the outbox is pending", attempt)
		}
	}
	handled, err := actor.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
	if err != nil || !handled {
		t.Fatalf("post-flash retry: handled=%v err=%v", handled, err)
	}
	assertChaosOutboxSettled(t, ctx, h.StateManager(), taskID, recorder, 4)
	if _, ok := h.ReminderScheduler().ReminderFor(gentask.ActorType, taskID, tasktypes.RetryReminderName); ok {
		t.Fatalf("retry reminder must unregister after the outbox drains")
	}
}

func TestChaosRecoveryRejectsLostTask(t *testing.T) {
	ctx := context.Background()
	owner := newChaosTaskOwner("lost-task", 1)
	req, err := newChaosSubmitTaskReq(owner, 1, 1, 0, time.Now())
	if err != nil {
		t.Fatalf("build SubmitTaskReq: %v", err)
	}
	taskID := req.Spec.TaskID
	h := actorrt.NewMemHarness()
	actor := newChaosTestTaskActor(taskID, h.StateManager(), h.ReminderScheduler(), actorrt.FallbackHandler{})
	if _, err := actor.SubmitTask(ctx, &req); err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}

	lostSM := actorrt.NewMemStateManager()
	lost := newChaosTestTaskActor(taskID, lostSM, h.ReminderScheduler(), actorrt.FallbackHandler{})
	_, err = requireChaosTaskRecovered(ctx, taskID, func(ctx context.Context, id string) (*tasktypes.GetTaskResp, error) {
		return lost.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: id})
	})
	if !errors.Is(err, errChaosTaskNotFound) {
		t.Fatalf("lost task error = %v, want errChaosTaskNotFound", err)
	}

	endpoint := newChaosActorEndpoint(t, lost)
	snapshot, err := fetchChaosTaskSnapshot(ctx, endpoint, taskID)
	if err != nil {
		t.Fatalf("GetTask lost task: %v", err)
	}
	if snapshot.Found {
		t.Fatalf("lost task unexpectedly found: %+v", snapshot)
	}
	if _, recoverErr := requireChaosTaskRecovered(ctx, taskID, func(context.Context, string) (*tasktypes.GetTaskResp, error) {
		return snapshot, nil
	}); !errors.Is(recoverErr, errChaosTaskNotFound) {
		t.Fatalf("requireChaosTaskRecovered(Found=false) = %v, want errChaosTaskNotFound", recoverErr)
	}
}
