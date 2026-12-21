package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/worker"
)

const (
	defaultDispatcherInterval = 200 * time.Millisecond
	defaultLaunchTimeout      = 60 * time.Second
)

var (
	errDispatcherNoTasks    = errors.New("nib server: dispatcher task client is nil")
	errDispatcherNoRegistry = errors.New("nib server: dispatcher registry client is nil")
	errPendingClaimRejected = errors.New("nib server: dispatcher ClearPendingClaim rejected")
)

// pendingClaimRejectedError keeps the operator-facing ClearPendingClaim
// diagnostic text while still matching the authoritative-rejection sentinel.
type pendingClaimRejectedError struct {
	reason string
}

func (e pendingClaimRejectedError) Error() string {
	return "nib server: dispatcher ClearPendingClaim " + e.reason
}

func (e pendingClaimRejectedError) Unwrap() error {
	return errPendingClaimRejected
}

// Dispatcher drives placement for queued tasks: it claims a worker slot,
// binds the lease to the task attempt, starts execution, and compensates a
// rejected bind or failed dispatch by releasing the claim.
type Dispatcher struct {
	Tasks         TaskClient
	Registry      RegistryClient
	Workers       WorkerInvoker
	Hub           *WSHub
	Clock         func() time.Time
	Interval      time.Duration
	LaunchTimeout time.Duration

	mu      sync.Mutex
	tracked map[string]*trackedTask
	stepMu  sync.Mutex
}

type trackedTask struct {
	taskID           string
	generation       uint64
	claimSeq         uint64
	attempt          uint64
	leaseKey         string
	issuedAt         time.Time
	pending          bool
	nextEligible     time.Time
	launchingLeaseID string
	launchingSince   time.Time
}

func (d *Dispatcher) clock() time.Time {
	if d != nil && d.Clock != nil {
		return d.Clock().UTC()
	}
	return time.Now().UTC()
}

func (d *Dispatcher) interval() time.Duration {
	if d != nil && d.Interval > 0 {
		return d.Interval
	}
	return defaultDispatcherInterval
}

func (d *Dispatcher) launchTimeout() time.Duration {
	if d != nil && d.LaunchTimeout > 0 {
		return d.LaunchTimeout
	}
	return defaultLaunchTimeout
}

// TrackTask registers a task id for placement. Repeated calls with the same
// generation are idempotent; a new generation resets the claim sequence.
func (d *Dispatcher) TrackTask(taskID string, generation uint64) {
	if d == nil {
		return
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tracked == nil {
		d.tracked = make(map[string]*trackedTask)
	}
	existing, ok := d.tracked[taskID]
	if !ok {
		d.tracked[taskID] = &trackedTask{
			taskID:     taskID,
			generation: generation,
			claimSeq:   1,
		}
		return
	}
	if existing.generation == generation {
		return
	}
	existing.generation = generation
	existing.claimSeq = 1
	existing.attempt = 0
	existing.leaseKey = ""
	existing.issuedAt = time.Time{}
	existing.pending = false
	existing.nextEligible = time.Time{}
}

// Run polls tracked tasks until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) {
	if d == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ticker := time.NewTicker(d.interval())
	defer ticker.Stop()
	_ = d.Step(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = d.Step(ctx)
		}
	}
}

// Step runs one placement pass over all tracked tasks.
func (d *Dispatcher) Step(ctx context.Context) error {
	if d == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if d.Tasks == nil {
		return errDispatcherNoTasks
	}
	if d.Registry == nil {
		return errDispatcherNoRegistry
	}
	d.stepMu.Lock()
	defer d.stepMu.Unlock()
	var errs []error
	for _, taskID := range d.trackedIDs() {
		if err := d.stepTask(ctx, taskID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (d *Dispatcher) trackedIDs() []string {
	d.mu.Lock()
	ids := make([]string, 0, len(d.tracked))
	for id := range d.tracked {
		ids = append(ids, id)
	}
	d.mu.Unlock()
	sort.Strings(ids)
	return ids
}

func (d *Dispatcher) stepTask(ctx context.Context, taskID string) error {
	snap, ok := d.dueSnapshot(taskID)
	if !ok {
		return nil
	}
	taskResp, err := d.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: snap.generation})
	if err != nil {
		d.deferTask(taskID, d.interval())
		return fmt.Errorf("nib server: dispatcher GetTask %q: %w", taskID, err)
	}
	if !d.isDispatchable(taskID, snap.generation, taskResp) {
		if taskResp != nil && taskResp.Generation != 0 && snap.generation != 0 && taskResp.Generation != snap.generation {
			return nil
		}
		return d.maybeRecoverStuckLaunch(ctx, taskID, taskResp)
	}
	d.clearLaunching(taskID)
	snap = d.beginClaim(taskID, taskResp.Attempt, taskResp.PendingClaimKey)
	claimReq := buildClaimRequest(snap, taskResp)
	// The claim key is recorded on TaskActor BEFORE ClaimSlot so the task owns
	// the durable release obligation across every registry outcome, including a
	// lost ClaimSlot reply or a pause/cancel racing the admission.
	if err := d.ensurePendingClaimRecorded(ctx, snap, claimReq); err != nil {
		d.deferTask(taskID, d.interval())
		return err
	}
	claimResp, err := d.Registry.ClaimSlot(ctx, claimReq)
	if err != nil {
		d.deferTask(taskID, d.interval())
		return fmt.Errorf("nib server: dispatcher ClaimSlot %q: %w", taskID, err)
	}
	return d.handleClaim(ctx, snap, taskResp, claimReq, claimResp)
}

func (d *Dispatcher) isDispatchable(taskID string, generation uint64, resp *task.GetTaskResp) bool {
	if resp != nil && resp.Generation != 0 && generation != 0 && resp.Generation != generation {
		d.dropTask(taskID, generation)
		return false
	}
	if resp == nil || !resp.Found {
		d.deferTask(taskID, d.interval())
		return false
	}
	if resp.Status.IsTerminal() {
		d.dropTask(taskID, generation)
		return false
	}
	if resp.Status != model.TaskStatusQueued || strings.TrimSpace(resp.Spec.Executor) == "" {
		d.deferTask(taskID, d.interval())
		return false
	}
	return true
}

func buildClaimRequest(snap trackedTask, resp *task.GetTaskResp) *registry.ClaimSlotReq {
	spec := resp.Spec
	req := &registry.ClaimSlotReq{
		LeaseKey:           snap.leaseKey,
		OwnerActorType:     task.ActorType,
		OwnerActorID:       snap.taskID,
		RequiredArch:       spec.Resources.Architecture,
		RequireHostSandbox: spec.Resources.HostOnly,
		Executor:           spec.Executor,
		IssuedAt:           snap.issuedAt,
		OwnerNamespace:     spec.Owner.Namespace,
		OwnerKind:          spec.Owner.Kind,
		RunID:              spec.Owner.ID,
		NodeAddr:           spec.Owner.SubID,
		MilliCPU:           spec.Resources.MilliCPU,
		MemoryBytes:        nonNegativeUint64(spec.Resources.MemoryBytes),
		Tolerations:        append([]string(nil), spec.Resources.Tolerations...),
		TaskKind:           registry.TaskKindWorker,
	}
	if spec.Resources.GPUCount > 0 {
		req.RequestedDevices = []sched.RequestedDevice{{Name: "gpu", Count: spec.Resources.GPUCount}}
	}
	req.Affinities = taskAffinities(spec.Resources.Affinities)
	return req
}

func nonNegativeUint64(value int64) uint64 {
	if value <= 0 {
		return 0
	}
	return uint64(value)
}

func taskAffinities(in []model.Affinity) []sched.Affinity {
	var out []sched.Affinity
	for _, affinity := range in {
		if affinity.Weight == 0 {
			continue
		}
		operand := "="
		if strings.TrimSpace(affinity.Value) == "" {
			operand = "is_set"
		}
		out = append(out, sched.Affinity{
			Constraint: sched.Constraint{LTarget: affinity.Attribute, Operand: operand, RTarget: affinity.Value},
			Weight:     affinity.Weight,
		})
	}
	return out
}

func (d *Dispatcher) handleClaim(
	ctx context.Context,
	snap trackedTask,
	taskResp *task.GetTaskResp,
	claimReq *registry.ClaimSlotReq,
	claimResp *registry.ClaimSlotResp,
) error {
	if claimResp == nil {
		// Ambiguous reply: keep the task-owned durable pending key and retry.
		d.deferTask(snap.taskID, d.interval())
		return nil
	}
	if claimResp.Granted {
		return d.dispatchGranted(ctx, snap, taskResp, claimReq, claimResp)
	}
	if claimResp.Pending {
		// The task already recorded the claim key before ClaimSlot; pause or
		// cancel now owns a durable release obligation for it.
		delay := claimResp.RetryAfter
		if delay <= 0 {
			delay = d.interval()
		}
		d.deferTask(snap.taskID, delay)
		return nil
	}
	if claimResp.Superseded && claimVerdictMatchesOwner(claimReq, claimResp) {
		return d.retireSupersededTask(ctx, snap, claimReq.LeaseKey)
	}
	return d.finishPendingClaimClear(ctx, snap, claimReq.LeaseKey)
}

// claimVerdictMatchesOwner verifies an authoritative supersession verdict belongs
// to the complete owner identity (Namespace, Kind, ID, SubID) this task claimed
// on behalf of. A verdict for any sibling scope must never retire this task.
func claimVerdictMatchesOwner(req *registry.ClaimSlotReq, resp *registry.ClaimSlotResp) bool {
	if req == nil || resp == nil {
		return false
	}
	return resp.OwnerNamespace == req.OwnerNamespace &&
		resp.OwnerKind == req.OwnerKind &&
		resp.RunID == req.RunID &&
		resp.NodeAddr == req.NodeAddr
}

// retireSupersededTask drops a tracked task that the registry authoritatively
// superseded with a newer generation for the same owner. The task-owned durable
// pending key is cleared first; a transport error keeps the same key tracked so
// cleanup is retried, while an authoritative clear rejection means another
// lease/pause already owns the key and tracking can be dropped immediately.
func (d *Dispatcher) retireSupersededTask(ctx context.Context, snap trackedTask, leaseKey string) error {
	if err := d.clearPendingClaim(ctx, snap, leaseKey); err != nil {
		if errors.Is(err, errPendingClaimRejected) {
			d.dropTask(snap.taskID, snap.generation)
			return err
		}
		d.deferTask(snap.taskID, d.interval())
		return err
	}
	d.dropTask(snap.taskID, snap.generation)
	return nil
}

// ensurePendingClaimRecorded stores the claim key on TaskActor before any
// ClaimSlot call. A transport error or rejection leaves the dispatcher on the
// same key without touching the registry, so no admission can be orphaned.
func (d *Dispatcher) ensurePendingClaimRecorded(ctx context.Context, snap trackedTask, claimReq *registry.ClaimSlotReq) error {
	resp, err := d.Tasks.RecordPendingClaim(ctx, &task.RecordPendingClaimReq{
		TaskID:     snap.taskID,
		Generation: snap.generation,
		LeaseKey:   claimReq.LeaseKey,
	})
	if err != nil {
		return fmt.Errorf("nib server: dispatcher RecordPendingClaim %q: %w", snap.taskID, err)
	}
	if resp == nil || !resp.Accepted {
		reason := "RecordPendingClaim rejected"
		if resp != nil && resp.Reason != "" {
			reason = resp.Reason
		}
		return errors.New("nib server: dispatcher RecordPendingClaim " + reason)
	}
	return nil
}

// clearPendingClaim drops a task-owned pending key after a definitive
// non-pending ClaimSlot verdict. Any rejection means pause/cancel or another
// lease already owns the obligation, so the dispatcher only defers on transport
// errors and never revives an unowned key.
func (d *Dispatcher) clearPendingClaim(ctx context.Context, snap trackedTask, leaseKey string) error {
	resp, err := d.Tasks.ClearPendingClaim(ctx, &task.ClearPendingClaimReq{
		TaskID:     snap.taskID,
		Generation: snap.generation,
		LeaseKey:   leaseKey,
	})
	if err != nil {
		return fmt.Errorf("nib server: dispatcher ClearPendingClaim %q: %w", snap.taskID, err)
	}
	if resp == nil || !resp.Accepted {
		reason := "ClearPendingClaim rejected"
		if resp != nil && resp.Reason != "" {
			reason = resp.Reason
		}
		return pendingClaimRejectedError{reason: reason}
	}
	return nil
}

func (d *Dispatcher) finishPendingClaimClear(ctx context.Context, snap trackedTask, leaseKey string) error {
	if err := d.clearPendingClaim(ctx, snap, leaseKey); err != nil {
		if errors.Is(err, errPendingClaimRejected) {
			d.rotateClaim(snap.taskID, d.interval())
			return err
		}
		d.deferTask(snap.taskID, d.interval())
		return err
	}
	d.rotateClaim(snap.taskID, d.interval())
	return nil
}

func (d *Dispatcher) dispatchGranted(
	ctx context.Context,
	snap trackedTask,
	taskResp *task.GetTaskResp,
	claimReq *registry.ClaimSlotReq,
	claimResp *registry.ClaimSlotResp,
) error {
	bindResp, bindErr := d.Tasks.BindLease(ctx, &task.BindLeaseReq{
		TaskID:     snap.taskID,
		Generation: snap.generation,
		Attempt:    taskResp.Attempt,
		LeaseID:    claimResp.LeaseID,
		LeaseKey:   claimReq.LeaseKey,
		ProcessID:  claimResp.ProcessID,
		AppID:      claimResp.AppID,
	})
	if bindErr != nil {
		// Ambiguous bind outcome: the task may have committed LAUNCHING with the
		// lease or still hold the durable pending key. Keep the same key so the
		// next tick observes the task and never orphans the registry claim.
		d.deferTask(snap.taskID, d.interval())
		return describeBindFailure(bindErr, nil)
	}
	if bindResp == nil || !bindResp.Accepted {
		// Release the registry lease BEFORE clearing the task-owned pending key:
		// if the release fails, the task keeps its durable release obligation so
		// a pause/cancel racing this failure still converges.
		releaseErr := d.releaseLease(ctx, claimResp.LeaseID, claimReq.LeaseKey)
		if releaseErr != nil {
			d.deferTask(snap.taskID, d.interval())
			return errors.Join(describeBindFailure(nil, bindResp), releaseErr)
		}
		if clearErr := d.finishPendingClaimClear(ctx, snap, claimReq.LeaseKey); clearErr != nil {
			return errors.Join(describeBindFailure(nil, bindResp), clearErr)
		}
		return describeBindFailure(nil, bindResp)
	}
	startReq := buildStartTaskReq(snap, taskResp, claimReq, claimResp, bindResp.Attempt)
	startResp, startErr := d.startTask(ctx, claimResp.AppID, startReq)
	if startErr != nil || startResp == nil || !startResp.Accepted {
		failure := describeStartFailure(startErr, startResp)
		suspectErr := d.reportSuspect(ctx, claimResp.ProcessID, failure)
		rollbackErr := d.rollbackLaunch(ctx, snap.taskID, claimResp.LeaseID, claimReq.LeaseKey, claimResp.ProcessID, claimResp.AppID, "start_task failed: "+failure)
		releaseErr := d.releaseLease(ctx, claimResp.LeaseID, claimReq.LeaseKey)
		d.rotateClaim(snap.taskID, d.interval())
		return errors.Join(describeStartError(startErr, failure), suspectErr, rollbackErr, releaseErr)
	}
	d.rotateClaim(snap.taskID, 0)
	d.publishDispatched(snap, taskResp, claimResp, claimReq.LeaseKey, bindResp.Attempt)
	return nil
}

func (d *Dispatcher) maybeRecoverStuckLaunch(ctx context.Context, taskID string, resp *task.GetTaskResp) error {
	if resp == nil || !resp.Found || resp.Status != model.TaskStatusLaunching {
		d.clearLaunching(taskID)
		return nil
	}
	leaseID := strings.TrimSpace(resp.LeaseID)
	leaseKey := strings.TrimSpace(resp.LeaseKey)
	if leaseID == "" && leaseKey == "" {
		return nil
	}
	if !d.launchTimedOut(taskID, leaseID) {
		return nil
	}
	reason := fmt.Sprintf("launch timeout exceeded (%s) without StartExecution", d.launchTimeout())
	rollbackErr := d.rollbackLaunch(ctx, taskID, leaseID, leaseKey, resp.ProcessID, resp.AppID, reason)
	releaseErr := d.releaseLease(ctx, leaseID, leaseKey)
	d.clearLaunching(taskID)
	d.rotateClaim(taskID, d.interval())
	return errors.Join(rollbackErr, releaseErr)
}

func (d *Dispatcher) rollbackLaunch(
	ctx context.Context,
	taskID, leaseID, leaseKey, processID, appID, reason string,
) error {
	if d.Tasks == nil {
		return nil
	}
	_, err := d.Tasks.WorkerDead(ctx, taskID, &task.WorkerDeadReq{
		LeaseID:   leaseID,
		LeaseKey:  leaseKey,
		ProcessID: processID,
		AppID:     appID,
		Reason:    reason,
	})
	if err != nil {
		return fmt.Errorf("nib server: dispatcher WorkerDead: %w", err)
	}
	return nil
}

func buildStartTaskReq(
	snap trackedTask,
	taskResp *task.GetTaskResp,
	claimReq *registry.ClaimSlotReq,
	claimResp *registry.ClaimSlotResp,
	attempt uint64,
) *worker.StartTaskReq {
	return &worker.StartTaskReq{
		TaskID:            snap.taskID,
		Spec:              taskResp.Spec,
		Generation:        snap.generation,
		Attempt:           attempt,
		LeaseID:           claimResp.LeaseID,
		LeaseKey:          claimReq.LeaseKey,
		ProcessID:         claimResp.ProcessID,
		CheckpointSeq:     taskResp.CheckpointSeq,
		CheckpointDigest:  taskResp.CheckpointDigest,
		CheckpointBlobKey: taskResp.CheckpointBlobKey,
		DecisionAnswer:    append(json.RawMessage(nil), taskResp.DecisionAnswer...),
	}
}

func (d *Dispatcher) startTask(ctx context.Context, appID string, req *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	if d.Workers == nil {
		return nil, errors.New("nib server: dispatcher worker invoker is nil")
	}
	return d.Workers.StartTask(ctx, appID, req)
}

func (d *Dispatcher) releaseLease(ctx context.Context, leaseID, leaseKey string) error {
	_, err := d.Registry.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: leaseID, LeaseKey: leaseKey})
	if err != nil {
		return fmt.Errorf("nib server: dispatcher ReleaseSlot: %w", err)
	}
	return nil
}

func (d *Dispatcher) reportSuspect(ctx context.Context, processID, reason string) error {
	_, err := d.Registry.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: processID, Reason: reason})
	if err != nil {
		return fmt.Errorf("nib server: dispatcher ReportSuspect: %w", err)
	}
	return nil
}

func describeBindFailure(err error, resp *task.BindLeaseResp) error {
	if err != nil {
		return fmt.Errorf("nib server: dispatcher BindLease: %w", err)
	}
	reason := "lease bind rejected"
	if resp != nil && resp.Reason != "" {
		reason = resp.Reason
	}
	return errors.New("nib server: dispatcher BindLease: " + reason)
}

func describeStartFailure(err error, resp *worker.StartTaskResp) string {
	if err != nil {
		return err.Error()
	}
	if resp != nil && resp.Reason != "" {
		return resp.Reason
	}
	return "worker rejected start_task"
}

func describeStartError(err error, reason string) error {
	if err != nil {
		return fmt.Errorf("nib server: dispatcher StartTask: %w", err)
	}
	return errors.New("nib server: dispatcher StartTask: " + reason)
}

func (d *Dispatcher) publishDispatched(
	snap trackedTask,
	taskResp *task.GetTaskResp,
	claimResp *registry.ClaimSlotResp,
	leaseKey string,
	attempt uint64,
) {
	if d.Hub == nil {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"task_id":    snap.taskID,
		"generation": snap.generation,
		"attempt":    attempt,
		"process_id": claimResp.ProcessID,
		"app_id":     claimResp.AppID,
		"lease_id":   claimResp.LeaseID,
		"lease_key":  leaseKey,
	})
	if err != nil {
		return
	}
	d.Hub.Publish(WSEvent{
		Topic:     TopicTaskEvents,
		Type:      "task_dispatched",
		RunID:     taskResp.Spec.Owner.ID,
		Timestamp: d.clock(),
		Payload:   payload,
	})
}

func (d *Dispatcher) dueSnapshot(taskID string) (trackedTask, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	task, ok := d.tracked[taskID]
	if !ok {
		return trackedTask{}, false
	}
	if !task.nextEligible.IsZero() && d.clock().Before(task.nextEligible) {
		return trackedTask{}, false
	}
	return *task, true
}

func (d *Dispatcher) beginClaim(taskID string, attempt uint64, existingKey string) trackedTask {
	d.mu.Lock()
	defer d.mu.Unlock()
	tracked, ok := d.tracked[taskID]
	if !ok {
		return trackedTask{taskID: taskID}
	}
	if existingKey != "" && existingKey != tracked.leaseKey {
		// Adopt the key the task still owns durably (for example after a
		// dispatcher restart) so the registry claim and the task key never drift.
		tracked.pending = true
		tracked.leaseKey = existingKey
		tracked.attempt = attempt
		tracked.issuedAt = d.clock()
		return *tracked
	}
	if !tracked.pending || tracked.leaseKey == "" || tracked.attempt != attempt {
		tracked.pending = true
		tracked.attempt = attempt
		tracked.leaseKey = fmt.Sprintf("%s|g%d|a%d|c%d", tracked.taskID, tracked.generation, attempt, tracked.claimSeq)
		tracked.issuedAt = d.clock()
	}
	return *tracked
}

func (d *Dispatcher) deferTask(taskID string, delay time.Duration) {
	if delay <= 0 {
		delay = d.interval()
	}
	d.mu.Lock()
	if tracked, ok := d.tracked[taskID]; ok {
		tracked.nextEligible = d.clock().Add(delay)
	}
	d.mu.Unlock()
}

func (d *Dispatcher) rotateClaim(taskID string, delay time.Duration) {
	d.mu.Lock()
	if tracked, ok := d.tracked[taskID]; ok {
		tracked.claimSeq++
		tracked.attempt = 0
		tracked.pending = false
		tracked.leaseKey = ""
		tracked.issuedAt = time.Time{}
		if delay > 0 {
			tracked.nextEligible = d.clock().Add(delay)
		} else {
			tracked.nextEligible = time.Time{}
		}
	}
	d.mu.Unlock()
}

func (d *Dispatcher) dropTask(taskID string, generation uint64) {
	d.mu.Lock()
	if tracked, ok := d.tracked[taskID]; ok && tracked.generation == generation {
		delete(d.tracked, taskID)
	}
	d.mu.Unlock()
}

func (d *Dispatcher) launchTimedOut(taskID, leaseID string) bool {
	now := d.clock()
	d.mu.Lock()
	defer d.mu.Unlock()
	tracked, ok := d.tracked[taskID]
	if !ok {
		return false
	}
	if tracked.launchingLeaseID != leaseID || tracked.launchingSince.IsZero() {
		tracked.launchingLeaseID = leaseID
		tracked.launchingSince = now
		return false
	}
	return now.Sub(tracked.launchingSince) >= d.launchTimeout()
}

func (d *Dispatcher) clearLaunching(taskID string) {
	d.mu.Lock()
	if tracked, ok := d.tracked[taskID]; ok {
		tracked.launchingLeaseID = ""
		tracked.launchingSince = time.Time{}
	}
	d.mu.Unlock()
}
