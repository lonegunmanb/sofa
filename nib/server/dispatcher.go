package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/worker"
)

const evacuationIntentPrefix = "server/evacuation-intent/"

const (
	defaultDispatcherInterval = 200 * time.Millisecond
	defaultLaunchTimeout      = 60 * time.Second
	maxPendingRetryDelay      = time.Second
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
	BlobStore     blob.Store
	Hub           *WSHub
	Clock         func() time.Time
	Interval      time.Duration
	LaunchTimeout time.Duration

	mu      sync.Mutex
	tracked map[string]*trackedTask
	stepMu  sync.Mutex
	wake    chan struct{}
	nextSeq uint64

	signalSeq        uint64
	rehydratePending bool
	rehydrateAttempt int
	rehydrateRetryAt time.Time
}

type trackedTask struct {
	taskID            string
	generation        uint64
	seq               uint64
	holdsLease        bool
	promoteSeq        uint64
	claimSeq          uint64
	attempt           uint64
	leaseKey          string
	issuedAt          time.Time
	pending           bool
	nextEligible      time.Time
	launchingLeaseID  string
	launchingSince    time.Time
	confirmStart      bool
	evacuationResumed bool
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

// evacuationIntent is the durable dispatch-intent marker written by the
// evacuation coordinator for one exact replacement attempt. Matching on all
// three keys prevents an explicit resume from inheriting evacuation fencing.
type evacuationIntent struct {
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt"`
}

func evacuationIntentKey(taskID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(taskID)))
	return evacuationIntentPrefix + hex.EncodeToString(sum[:]) + ".json"
}

// RecordEvacuationIntent durably marks an automatic evacuation replacement
// attempt before shutdown completion is acknowledged. It is a no-op when no
// blob store is configured; the in-memory TrackResumedTask marker still applies.
func (d *Dispatcher) RecordEvacuationIntent(ctx context.Context, taskID string, generation, attempt uint64) error {
	if d == nil || d.BlobStore == nil {
		return nil
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return errors.New("nib server: evacuation intent task id is empty")
	}
	payload, err := json.Marshal(evacuationIntent{TaskID: taskID, Generation: generation, Attempt: attempt})
	if err != nil {
		return fmt.Errorf("nib server: encode evacuation intent: %w", err)
	}
	if _, err := d.BlobStore.Put(ctx, evacuationIntentKey(taskID), bytes.NewReader(payload), ""); err != nil {
		return fmt.Errorf("nib server: persist evacuation intent: %w", err)
	}
	return nil
}

// HasEvacuationIntent reports whether the exact task, generation, and attempt
// carries a durable automatic evacuation dispatch intent.
func (d *Dispatcher) HasEvacuationIntent(ctx context.Context, taskID string, generation, attempt uint64) (bool, error) {
	if d == nil || d.BlobStore == nil {
		return false, nil
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || generation == 0 || attempt == 0 {
		return false, nil
	}
	rc, _, err := d.BlobStore.Get(ctx, evacuationIntentKey(taskID), "")
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("nib server: load evacuation intent: %w", err)
	}
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(io.LimitReader(rc, 4096))
	if err != nil {
		return false, fmt.Errorf("nib server: read evacuation intent: %w", err)
	}
	var intent evacuationIntent
	if err := json.Unmarshal(raw, &intent); err != nil {
		return false, fmt.Errorf("nib server: decode evacuation intent: %w", err)
	}
	return intent.TaskID == taskID && intent.Generation == generation && intent.Attempt == attempt, nil
}

// ClearEvacuationIntent removes any durable evacuation marker for a task, so an
// explicit resume cannot retain stale automatic-evacuation provenance. The
// marker is keyed by exact attempt, so even a failed cleanup cannot fence a
// newly committed explicit attempt.
func (d *Dispatcher) ClearEvacuationIntent(ctx context.Context, taskID string) {
	if d == nil || d.BlobStore == nil {
		return
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	_ = d.BlobStore.Delete(ctx, evacuationIntentKey(taskID))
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
	d.trackLocked(taskID, generation)
	d.mu.Unlock()
	d.Wake()
}

// TrackResumedTask registers a queued evacuation attempt recovered from a
// completion replay. The dispatcher confirms the worker's StartExecution
// transition before reporting the step complete so replay callers observe the
// admitted attempt as RUNNING.
func (d *Dispatcher) TrackResumedTask(taskID string, generation uint64) {
	if d == nil {
		return
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	d.mu.Lock()
	changed := d.trackLocked(taskID, generation)
	if tracked, ok := d.tracked[taskID]; ok && (generation == 0 || tracked.generation == generation) {
		if !tracked.confirmStart {
			tracked.confirmStart = true
			changed = true
		}
		if !tracked.evacuationResumed {
			tracked.evacuationResumed = true
			changed = true
		}
	}
	d.mu.Unlock()
	if changed {
		d.Wake()
	}
}

func (d *Dispatcher) trackLocked(taskID string, generation uint64) bool {
	if d.tracked == nil {
		d.tracked = make(map[string]*trackedTask)
	}
	existing, ok := d.tracked[taskID]
	if ok {
		if existing.generation == generation {
			return false
		}
		existing.generation = generation
		existing.claimSeq = 1
		existing.attempt = 0
		existing.leaseKey = ""
		existing.issuedAt = time.Time{}
		existing.pending = false
		existing.nextEligible = time.Time{}
		existing.holdsLease = false
		existing.promoteSeq = 0
		existing.launchingLeaseID = ""
		existing.launchingSince = time.Time{}
		existing.confirmStart = false
		existing.evacuationResumed = false
		return true
	}
	d.nextSeq++
	seq := d.nextSeq
	d.tracked[taskID] = &trackedTask{taskID: taskID, generation: generation, claimSeq: 1, seq: seq}
	d.signalSeq++
	d.promoteOlderPendingLocked(seq)
	return true
}

// promoteOlderPendingLocked clears retry deferrals and records a reconsideration
// signal on older queued claims so a newly submitted task can never jump ahead
// of a waiting task and an in-flight Pending reply cannot re-defer the older task.
func (d *Dispatcher) promoteOlderPendingLocked(seq uint64) {
	for _, tracked := range d.tracked {
		if tracked.seq < seq && tracked.pending {
			tracked.promoteSeq++
			tracked.nextEligible = time.Time{}
		}
	}
}

// noteLeaseReleaseLocked records that capacity was returned to the registry.
// Every pending task (including one whose ClaimSlot reply is still in flight)
// becomes immediately eligible and older tasks are retried first.
func (d *Dispatcher) noteLeaseReleaseLocked() {
	d.signalSeq++
	for _, tracked := range d.tracked {
		if tracked.pending {
			tracked.promoteSeq++
			tracked.nextEligible = time.Time{}
		}
	}
}

func (d *Dispatcher) claimPromotedSince(taskID string, captured uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	tracked, ok := d.tracked[taskID]
	return ok && tracked.promoteSeq != captured
}

func (d *Dispatcher) clearEligibility(taskID string) {
	d.mu.Lock()
	if tracked, ok := d.tracked[taskID]; ok {
		tracked.nextEligible = time.Time{}
	}
	d.mu.Unlock()
}

// EnsureQueuedDurable records an accepted queued task in the durable registry
// discovery source before the server acknowledges submission. It records the
// task's pending claim key and performs one ClaimSlot call so a restart before
// the first dispatcher pass still discovers the task via the registry's
// PendingQueue or Leases. It never binds or starts the task; the regular
// dispatcher pass performs that step.
func (d *Dispatcher) EnsureQueuedDurable(ctx context.Context, taskID string, generation uint64) error {
	if d == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	d.stepMu.Lock()
	defer d.stepMu.Unlock()
	d.TrackTask(taskID, generation)
	if d.Tasks == nil || d.Registry == nil {
		return nil
	}
	resp, err := d.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: generation}) //nolint:tmgocheck // stepMu intentionally serializes dispatcher admission turns
	if err != nil {
		return fmt.Errorf("nib server: dispatcher preclaim GetTask %q: %w", taskID, err)
	}
	if resp == nil || !resp.Found {
		return nil
	}
	if resp.Status != model.TaskStatusQueued && resp.Status != model.TaskStatusClaiming {
		return nil
	}
	if strings.TrimSpace(resp.Spec.Executor) == "" {
		return nil
	}
	if err := d.preclaimOlderQueuedTasks(ctx, taskID); err != nil {
		return err
	}
	return d.preclaimAcceptedTask(ctx, taskID, resp)
}

// preclaimOlderQueuedTasks gives already accepted older tasks their registry
// admission attempt before a newly submitted task can take the same free slot.
func (d *Dispatcher) preclaimOlderQueuedTasks(ctx context.Context, newerTaskID string) error {
	newerSeq, ok := d.taskSeq(newerTaskID)
	if !ok {
		return nil
	}
	for _, olderID := range d.trackedIDs() {
		seq, ok := d.taskSeq(olderID)
		if !ok || seq >= newerSeq {
			break
		}
		if d.holdsLease(olderID) {
			continue
		}
		snap, due := d.dueSnapshot(olderID)
		if !due {
			continue
		}
		resp, err := d.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: olderID, Generation: snap.generation})
		if err != nil {
			d.deferTask(newerTaskID, d.interval())
			return fmt.Errorf("nib server: dispatcher older preclaim GetTask %q: %w", olderID, err)
		}
		if resp == nil || !resp.Found {
			continue
		}
		if resp.Status != model.TaskStatusQueued && resp.Status != model.TaskStatusClaiming {
			continue
		}
		if strings.TrimSpace(resp.Spec.Executor) == "" {
			continue
		}
		if err := d.preclaimAcceptedTask(ctx, olderID, resp); err != nil {
			d.deferTask(newerTaskID, d.interval())
			return err
		}
	}
	return nil
}

func (d *Dispatcher) taskSeq(taskID string) (uint64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	tracked, ok := d.tracked[taskID]
	if !ok {
		return 0, false
	}
	return tracked.seq, true
}

// preclaimAcceptedTask records the pending claim and performs one ClaimSlot
// call so a restart before the first dispatcher pass can discover the task.
// It never binds or starts the task; the regular pass performs that step.
func (d *Dispatcher) preclaimAcceptedTask(ctx context.Context, taskID string, resp *task.GetTaskResp) error {
	if d.holdsLease(taskID) {
		probe := &leaseProbe{d: d, ctx: ctx}
		confirmed, releaseErr := d.confirmLeaseRelease(probe, taskID)
		if releaseErr != nil {
			d.deferTask(taskID, d.interval())
			return fmt.Errorf("nib server: dispatcher preclaim lease check %q: %w", taskID, releaseErr)
		}
		if !confirmed {
			// The previous attempt still owns a live registry lease; the regular
			// dispatcher pass waits for that lease to be released first.
			d.deferTask(taskID, d.interval())
			return nil
		}
	}
	snap := d.beginClaim(taskID, resp.Attempt, resp.PendingClaimKey)
	claimReq := buildClaimRequest(snap, resp)
	if err := d.ensurePendingClaimRecorded(ctx, snap, claimReq); err != nil {
		d.deferTask(taskID, d.interval())
		return err
	}
	claimResp, err := d.Registry.ClaimSlot(ctx, claimReq)
	if err != nil {
		d.deferTask(taskID, d.interval())
		return fmt.Errorf("nib server: dispatcher preclaim ClaimSlot %q: %w", taskID, err)
	}
	if claimResp == nil {
		d.deferTask(taskID, d.interval())
		return errors.New("nib server: dispatcher preclaim returned no ClaimSlot response")
	}
	switch {
	case claimResp.Granted:
		// The grant is a durable unbound claim discovered via the registry
		// Lease scan after restart; the regular pass replays ClaimSlot and
		// binds/starts it, so it is not yet an observed active lease.
		return nil
	case claimResp.Pending:
		delay := claimResp.RetryAfter
		if delay <= 0 {
			delay = d.interval()
		}
		if delay > maxPendingRetryDelay {
			delay = maxPendingRetryDelay
		}
		d.deferTask(taskID, delay)
		return nil
	case claimResp.Superseded && claimVerdictMatchesOwner(claimReq, claimResp):
		return d.retireSupersededTask(ctx, snap, claimReq.LeaseKey)
	default:
		retained, clearErr := d.handleRejectedClaim(ctx, snap, claimReq.LeaseKey)
		if retained {
			// A preclaimed registry lease is still live. Keep the task's pending
			// key so the next pass can bind it once the policy rejection clears.
			return nil
		}
		reason := claimResp.Reason
		if reason == "" {
			reason = "claim rejected"
		}
		return errors.Join(errors.New("nib server: dispatcher preclaim rejected: "+reason), clearErr)
	}
}

// Wake nudges the dispatcher run loop to evaluate tracked tasks immediately.
func (d *Dispatcher) Wake() {
	if d == nil {
		return
	}
	ch := d.wakeChannel()
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (d *Dispatcher) wakeChannel() chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.wake == nil {
		d.wake = make(chan struct{}, 1)
	}
	return d.wake
}

// Rehydrate re-tracks persisted queued tasks and active lease owners discovered
// in the registry. A failed read schedules a bounded-backoff retry instead of
// permanently orphaning persisted work for this dispatcher incarnation.
func (d *Dispatcher) Rehydrate(ctx context.Context) {
	if d == nil || d.Tasks == nil || d.Registry == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	resp, err := d.Registry.ListProcesses(ctx, &registry.ListProcessesReq{})
	if err != nil || resp == nil {
		d.noteRehydrateFailure()
		return
	}
	failed := false
	seen := make(map[string]struct{}, len(resp.PendingQueue)+len(resp.Leases))
	for _, claim := range resp.PendingQueue {
		taskID := strings.TrimSpace(claim.OwnerActorID)
		if taskID == "" || (claim.OwnerActorType != "" && claim.OwnerActorType != task.ActorType) {
			continue
		}
		if _, dup := seen[taskID]; dup {
			continue
		}
		seen[taskID] = struct{}{}
		if err := d.rehydrateTask(ctx, taskID, false); err != nil {
			failed = true
		}
	}
	// Tracking active lease owners lets a restarted dispatcher observe slot
	// releases (completion, pause, cancel, or expiry) and wake waiting queued
	// tasks immediately instead of only waiting for the retry deadline.
	for _, lease := range resp.Leases {
		taskID := strings.TrimSpace(lease.OwnerActorID)
		if taskID == "" || (lease.OwnerActorType != "" && lease.OwnerActorType != task.ActorType) {
			continue
		}
		if _, dup := seen[taskID]; dup {
			continue
		}
		seen[taskID] = struct{}{}
		if err := d.rehydrateTask(ctx, taskID, true); err != nil {
			failed = true
		}
	}
	if failed {
		d.noteRehydrateFailure()
		return
	}
	d.mu.Lock()
	d.rehydratePending = false
	d.rehydrateAttempt = 0
	d.rehydrateRetryAt = time.Time{}
	d.mu.Unlock()
}

func (d *Dispatcher) noteRehydrateFailure() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rehydratePending = true
	d.rehydrateAttempt++
	delay := d.interval()
	if delay <= 0 {
		delay = time.Millisecond
	}
	for i := 1; i < d.rehydrateAttempt && delay < maxPendingRetryDelay; i++ {
		delay *= 2
	}
	if delay > maxPendingRetryDelay {
		delay = maxPendingRetryDelay
	}
	d.rehydrateRetryAt = d.clock().Add(delay)
}

func (d *Dispatcher) retryRehydrateIfDue(ctx context.Context) {
	d.mu.Lock()
	due := d.rehydratePending && !d.clock().Before(d.rehydrateRetryAt)
	d.mu.Unlock()
	if due {
		d.Rehydrate(ctx)
	}
}

func (d *Dispatcher) rehydrateTask(ctx context.Context, taskID string, fromLease bool) error {
	resp, err := d.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID})
	if err != nil {
		return fmt.Errorf("nib server: rehydrate GetTask %q: %w", taskID, err)
	}
	if resp == nil || !resp.Found {
		return nil
	}
	switch resp.Status {
	case model.TaskStatusQueued, model.TaskStatusClaiming:
		// A QUEUED task found in the lease list holds an unbound pending grant:
		// the dispatcher must replay ClaimSlot and bind/start it, not wait for
		// the lease to be released.
		d.TrackTask(taskID, resp.Generation)
	case model.TaskStatusLaunching, model.TaskStatusRunning:
		d.ensureTrackedHeld(taskID, resp.Generation)
	default:
		if fromLease {
			d.ensureTrackedHeld(taskID, resp.Generation)
		}
	}
	return nil
}

func (d *Dispatcher) ensureTrackedHeld(taskID string, generation uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tracked == nil {
		d.tracked = make(map[string]*trackedTask)
	}
	tracked, ok := d.tracked[taskID]
	if !ok {
		d.nextSeq++
		d.tracked[taskID] = &trackedTask{
			taskID:     taskID,
			generation: generation,
			seq:        d.nextSeq,
			holdsLease: true,
		}
		return
	}
	if tracked.generation != generation && generation != 0 {
		tracked.generation = generation
	}
	tracked.holdsLease = true
}

// Run polls tracked tasks until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) {
	if d == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	wake := d.wakeChannel()
	d.Rehydrate(ctx)
	ticker := time.NewTicker(d.interval())
	defer ticker.Stop()
	_ = d.Step(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = d.Step(ctx)
		case <-wake:
			_ = d.Step(ctx)
		}
	}
}

// Step runs one placement pass over all tracked tasks and, while intake or
// release signals keep arriving, reconsiders pending tasks oldest-first.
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
	d.retryRehydrateIfDue(ctx)
	var errs []error
	const maxDispatchRounds = 3
	for round := 0; round < maxDispatchRounds; round++ {
		probe := &leaseProbe{d: d, ctx: ctx}
		released, passErrs := d.stepPass(ctx, probe, d.trackedIDs())
		errs = append(errs, passErrs...)
		if !released {
			break
		}
	}
	return errors.Join(errs...)
}

func (d *Dispatcher) stepPass(ctx context.Context, probe *leaseProbe, ids []string) (bool, []error) {
	var errs []error
	released := false
	for _, taskID := range ids {
		signalBefore := d.signalSnapshot()
		taskReleased, err := d.stepTask(ctx, probe, taskID)
		if taskReleased {
			released = true
		}
		if err != nil {
			errs = append(errs, err)
		}
		if d.signalSnapshot() != signalBefore {
			// Intake or a confirmed release arrived while this task's claim was
			// in flight. Restart from the oldest task before letting newer work
			// consume the newly available capacity.
			released = true
			break
		}
	}
	return released, errs
}

func (d *Dispatcher) signalSnapshot() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.signalSeq
}

func (d *Dispatcher) trackedIDs() []string {
	d.mu.Lock()
	type entry struct {
		id  string
		seq uint64
	}
	entries := make([]entry, 0, len(d.tracked))
	for id, tracked := range d.tracked {
		entries = append(entries, entry{id: id, seq: tracked.seq})
	}
	d.mu.Unlock()
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].seq != entries[j].seq {
			return entries[i].seq < entries[j].seq
		}
		return entries[i].id < entries[j].id
	})
	ids := make([]string, len(entries))
	for i, item := range entries {
		ids[i] = item.id
	}
	return ids
}

// leaseProbe lazily snapshots the registry's live leases once per dispatcher
// pass so release wakeups are driven by observed lease removal rather than by
// an early terminal/PAUSING status transition.
type leaseProbe struct {
	d      *Dispatcher
	ctx    context.Context
	loaded bool
	err    error
	held   map[string]struct{}
}

func (p *leaseProbe) isHeld(taskID string) (bool, error) {
	if !p.loaded {
		p.loaded = true
		resp, err := p.d.Registry.ListProcesses(p.ctx, &registry.ListProcessesReq{})
		if err != nil {
			p.err = fmt.Errorf("nib server: observe leases: %w", err)
			return false, p.err
		}
		if resp == nil {
			p.err = errors.New("nib server: observe leases: nil ListProcesses response")
			return false, p.err
		}
		p.held = make(map[string]struct{}, len(resp.Leases))
		for _, lease := range resp.Leases {
			id := strings.TrimSpace(lease.OwnerActorID)
			if id == "" || (lease.OwnerActorType != "" && lease.OwnerActorType != task.ActorType) {
				continue
			}
			p.held[id] = struct{}{}
		}
	}
	if p.err != nil {
		return false, p.err
	}
	_, ok := p.held[taskID]
	return ok, nil
}

func (d *Dispatcher) holdsLease(taskID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	tracked, ok := d.tracked[taskID]
	return ok && tracked.holdsLease
}

// confirmLeaseRelease clears the held-lease marker only after the registry
// confirms the lease is gone, and records the release wake signal.
func (d *Dispatcher) confirmLeaseRelease(probe *leaseProbe, taskID string) (bool, error) {
	if !d.holdsLease(taskID) {
		return false, nil
	}
	held, err := probe.isHeld(taskID)
	if err != nil {
		return false, err
	}
	if held {
		return false, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	tracked, ok := d.tracked[taskID]
	if !ok || !tracked.holdsLease {
		return false, nil
	}
	tracked.holdsLease = false
	d.noteLeaseReleaseLocked()
	return true, nil
}

func (d *Dispatcher) markLeaseHeld(taskID string, held bool) {
	d.mu.Lock()
	if tracked, ok := d.tracked[taskID]; ok {
		tracked.holdsLease = held
	}
	d.mu.Unlock()
}

func (d *Dispatcher) releaseConfirmed(taskID string) {
	d.mu.Lock()
	if tracked, ok := d.tracked[taskID]; ok {
		tracked.holdsLease = false
	}
	d.noteLeaseReleaseLocked()
	d.mu.Unlock()
}

func (d *Dispatcher) stepTask(ctx context.Context, probe *leaseProbe, taskID string) (bool, error) {
	snap, ok := d.dueSnapshot(taskID)
	if !ok {
		return false, nil
	}
	taskResp, err := d.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: snap.generation})
	if err != nil {
		d.deferTask(taskID, d.interval())
		return false, fmt.Errorf("nib server: dispatcher GetTask %q: %w", taskID, err)
	}
	dispatchable, released, dispatchErr := d.isDispatchable(ctx, probe, taskID, snap.generation, taskResp)
	if dispatchErr != nil {
		d.deferTask(taskID, d.interval())
		return released, dispatchErr
	}
	if !dispatchable {
		if taskResp != nil && taskResp.Generation != 0 && snap.generation != 0 && taskResp.Generation != snap.generation {
			return released, nil
		}
		recovered, recoverErr := d.maybeRecoverStuckLaunch(ctx, taskID, taskResp)
		return released || recovered, recoverErr
	}
	d.clearLaunching(taskID)
	snap = d.beginClaim(taskID, taskResp.Attempt, taskResp.PendingClaimKey)
	claimReq := buildClaimRequest(snap, taskResp)
	// The claim key is recorded on TaskActor BEFORE ClaimSlot so the task owns
	// the durable release obligation across every registry outcome, including a
	// lost ClaimSlot reply or a pause/cancel racing the admission.
	if err := d.ensurePendingClaimRecorded(ctx, snap, claimReq); err != nil {
		d.deferTask(taskID, d.interval())
		return released, err
	}
	claimResp, err := d.Registry.ClaimSlot(ctx, claimReq)
	if err != nil {
		d.deferTask(taskID, d.interval())
		return released, fmt.Errorf("nib server: dispatcher ClaimSlot %q: %w", taskID, err)
	}
	releasedByClaim, claimErr := d.handleClaim(ctx, snap, taskResp, claimReq, claimResp)
	return released || releasedByClaim, claimErr
}

func (d *Dispatcher) isDispatchable(ctx context.Context, probe *leaseProbe, taskID string, generation uint64, resp *task.GetTaskResp) (bool, bool, error) {
	if resp != nil && resp.Generation != 0 && generation != 0 && resp.Generation != generation {
		d.dropTask(taskID, generation)
		return false, false, nil
	}
	if resp == nil || !resp.Found {
		d.deferTask(taskID, d.interval())
		return false, false, nil
	}
	if resp.Status.IsTerminal() {
		return d.finishHeldTask(probe, taskID, generation, resp)
	}
	if resp.Status == model.TaskStatusLaunching || resp.Status == model.TaskStatusRunning {
		d.deferTask(taskID, d.interval())
		return false, false, nil
	}
	if resp.Status != model.TaskStatusQueued && resp.Status != model.TaskStatusClaiming {
		if !d.holdsLease(taskID) {
			d.deferTask(taskID, d.interval())
			return false, false, nil
		}
		confirmed, err := d.confirmLeaseRelease(probe, taskID)
		if err != nil {
			d.deferTask(taskID, d.interval())
			return false, false, err
		}
		d.deferTask(taskID, d.interval())
		return false, confirmed, nil
	}
	released := false
	if d.holdsLease(taskID) {
		confirmed, err := d.confirmLeaseRelease(probe, taskID)
		if err != nil {
			d.deferTask(taskID, d.interval())
			return false, false, err
		}
		if !confirmed {
			// The attempt still owns its registry lease while a release retry
			// is pending; do not admit a second lease for the same task.
			d.deferTask(taskID, d.interval())
			return false, false, nil
		}
		released = true
	}
	if strings.TrimSpace(resp.Spec.Executor) == "" {
		d.deferTask(taskID, d.interval())
		return false, released, nil
	}
	evacuationAttempt := d.isEvacuationResumed(taskID, generation)
	if !evacuationAttempt {
		durable, err := d.HasEvacuationIntent(ctx, taskID, resp.Generation, resp.Attempt)
		if err != nil {
			d.deferTask(taskID, d.interval())
			return false, released, err
		}
		evacuationAttempt = durable
	}
	if evacuationAttempt {
		blocked, err := d.autoResumeBlocked(ctx)
		if err != nil {
			d.deferTask(taskID, d.interval())
			return false, released, err
		}
		if blocked {
			d.deferTask(taskID, d.interval())
			return false, released, nil
		}
	}
	return true, released, nil
}

// isEvacuationResumed reports whether the tracked task is an evacuation-origin
// attempt. Only those replacement attempts are fenced by the auto-resume latch;
// ordinary fresh tasks remain governed by EmergencyStop and scheduler limits.
func (d *Dispatcher) isEvacuationResumed(taskID string, generation uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	tracked, ok := d.tracked[taskID]
	if !ok || !tracked.evacuationResumed {
		return false
	}
	return generation == 0 || tracked.generation == generation
}

// autoResumeBlocked reads the operator pause latch so replacement dispatch is
// fenced even if the latch commits after evacuation resume admission.
func (d *Dispatcher) autoResumeBlocked(ctx context.Context) (bool, error) {
	if d == nil || d.Registry == nil {
		return false, nil
	}
	blocker, ok := d.Registry.(interface {
		GetAutoResumeBlocked(context.Context, *registry.GetAutoResumeBlockedReq) (*registry.GetAutoResumeBlockedResp, error)
	})
	if !ok {
		return false, nil
	}
	resp, err := blocker.GetAutoResumeBlocked(ctx, &registry.GetAutoResumeBlockedReq{})
	if err != nil {
		return false, err
	}
	return resp != nil && (resp.Blocked || resp.EmergencyStop), nil
}

func (d *Dispatcher) finishHeldTask(probe *leaseProbe, taskID string, generation uint64, resp *task.GetTaskResp) (bool, bool, error) {
	if d.holdsLease(taskID) {
		confirmed, err := d.confirmLeaseRelease(probe, taskID)
		if err != nil {
			d.deferTask(taskID, d.interval())
			return false, false, err
		}
		if !confirmed {
			// Terminal status can be published before TaskActor's durable
			// post-commit ReleaseSlot succeeds; retain observation state so the
			// later registry lease removal still wakes deferred tasks.
			d.deferTask(taskID, d.interval())
			return false, false, nil
		}
		d.dropTask(taskID, generation)
		return false, true, nil
	}
	d.dropTask(taskID, generation)
	return false, false, nil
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
		TaskKind:           "task",
	}
	if spec.ExecutorRef != nil {
		req.ExecutorSource = spec.ExecutorRef.Source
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
) (bool, error) {
	if claimResp == nil {
		// Ambiguous reply: keep the task-owned durable pending key and retry.
		d.deferTask(snap.taskID, d.interval())
		return false, nil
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
		if delay > maxPendingRetryDelay {
			delay = maxPendingRetryDelay
		}
		if d.claimPromotedSince(snap.taskID, snap.promoteSeq) {
			// A new submission or confirmed slot release arrived while this
			// ClaimSlot reply was in flight. The Pending verdict can predate
			// that signal, so keep the older task immediately eligible instead
			// of burying it behind the newer work.
			d.clearEligibility(snap.taskID)
			return false, nil
		}
		d.deferTask(snap.taskID, delay)
		return false, nil
	}
	if claimResp.Superseded && claimVerdictMatchesOwner(claimReq, claimResp) {
		return false, d.retireSupersededTask(ctx, snap, claimReq.LeaseKey)
	}
	_, err := d.handleRejectedClaim(ctx, snap, claimReq.LeaseKey)
	return false, err
}

// handleRejectedClaim retains the task's pending claim key when a temporary
// policy rejection arrives while its previously granted registry lease still
// exists. Clearing the key would permanently strand that unbound slot.
func (d *Dispatcher) handleRejectedClaim(ctx context.Context, snap trackedTask, leaseKey string) (bool, error) {
	registered, err := d.taskLeaseRegistered(ctx, snap.taskID)
	if err != nil {
		d.deferTask(snap.taskID, d.interval())
		return false, err
	}
	if registered {
		d.deferTask(snap.taskID, d.interval())
		return true, nil
	}
	return false, d.finishPendingClaimClear(ctx, snap, leaseKey)
}

func (d *Dispatcher) taskLeaseRegistered(ctx context.Context, taskID string) (bool, error) {
	resp, err := d.Registry.ListProcesses(ctx, &registry.ListProcessesReq{})
	if err != nil {
		return false, fmt.Errorf("nib server: dispatcher claim rejection lease check %q: %w", taskID, err)
	}
	if resp == nil {
		return false, errors.New("nib server: dispatcher claim rejection lease check returned nil")
	}
	for _, lease := range resp.Leases {
		if strings.TrimSpace(lease.OwnerActorID) != taskID {
			continue
		}
		if lease.OwnerActorType != "" && lease.OwnerActorType != task.ActorType {
			continue
		}
		return true, nil
	}
	return false, nil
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
) (bool, error) {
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
		return false, describeBindFailure(bindErr, nil)
	}
	if bindResp == nil || !bindResp.Accepted {
		return d.handleBindRejection(ctx, snap, claimReq, claimResp, bindResp)
	}
	startReq := buildStartTaskReq(snap, taskResp, claimReq, claimResp, bindResp.Attempt)
	startResp, startErr := d.startTask(ctx, claimResp.AppID, startReq)
	if startErr != nil || startResp == nil || !startResp.Accepted {
		return d.handleStartFailure(ctx, snap, claimReq, claimResp, startErr, startResp)
	}
	d.rotateClaim(snap.taskID, 0)
	d.markLeaseHeld(snap.taskID, true)
	d.publishDispatched(snap, taskResp, claimResp, claimReq.LeaseKey, bindResp.Attempt)
	if d.consumeStartConfirmation(snap.taskID, snap.generation) {
		d.awaitStartConfirmation(ctx, snap.taskID, snap.generation)
	}
	return false, nil
}

const (
	startConfirmationTimeout = 2 * time.Second
	startConfirmationPoll    = 2 * time.Millisecond
)

func (d *Dispatcher) consumeStartConfirmation(taskID string, generation uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	tracked, ok := d.tracked[taskID]
	if !ok || !tracked.confirmStart {
		return false
	}
	if generation != 0 && tracked.generation != generation {
		return false
	}
	tracked.confirmStart = false
	return true
}

func (d *Dispatcher) awaitStartConfirmation(ctx context.Context, taskID string, generation uint64) {
	probeCtx, cancel := context.WithTimeout(ctx, startConfirmationTimeout)
	defer cancel()
	ticker := time.NewTicker(startConfirmationPoll)
	defer ticker.Stop()
	for {
		resp, err := d.Tasks.GetTask(probeCtx, &task.GetTaskReq{TaskID: taskID, Generation: generation})
		if err != nil || resp == nil || !resp.Found || resp.Status != model.TaskStatusLaunching {
			return
		}
		select {
		case <-probeCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

// handleBindRejection distinguishes a duplicate dispatcher replaying an
// already-adopted RUNNING/LAUNCHING lease from a genuinely unowned grant. A
// losing dispatcher must never release a lease that another dispatcher already
// bound and started.
func (d *Dispatcher) handleBindRejection(
	ctx context.Context,
	snap trackedTask,
	claimReq *registry.ClaimSlotReq,
	claimResp *registry.ClaimSlotResp,
	bindResp *task.BindLeaseResp,
) (bool, error) {
	disposition, err := d.classifyBindRejection(ctx, snap, claimReq, claimResp)
	if err != nil {
		d.deferTask(snap.taskID, d.interval())
		return false, errors.Join(describeBindFailure(nil, bindResp), err)
	}
	if disposition == bindRejectedAdopted {
		d.adoptExistingLease(snap.taskID)
		return false, nil
	}
	// Release the registry lease BEFORE clearing the task-owned pending key:
	// if the release fails, the task keeps its durable release obligation so a
	// pause/cancel racing this failure still converges.
	if disposition == bindRejectedUnknown {
		d.deferTask(snap.taskID, d.interval())
		return false, describeBindFailure(nil, bindResp)
	}
	releaseErr := d.releaseLease(ctx, claimResp.LeaseID, claimReq.LeaseKey)
	if releaseErr != nil {
		d.markLeaseHeld(snap.taskID, true)
		d.deferTask(snap.taskID, d.interval())
		return false, errors.Join(describeBindFailure(nil, bindResp), releaseErr)
	}
	d.releaseConfirmed(snap.taskID)
	if clearErr := d.finishPendingClaimClear(ctx, snap, claimReq.LeaseKey); clearErr != nil {
		return true, errors.Join(describeBindFailure(nil, bindResp), clearErr)
	}
	return true, describeBindFailure(nil, bindResp)
}

type bindRejectionDisposition int

const (
	bindRejectedUnknown bindRejectionDisposition = iota
	bindRejectedUnowned
	bindRejectedAdopted
)

func (d *Dispatcher) classifyBindRejection(
	ctx context.Context,
	snap trackedTask,
	claimReq *registry.ClaimSlotReq,
	claimResp *registry.ClaimSlotResp,
) (bindRejectionDisposition, error) {
	resp, err := d.Tasks.GetTask(ctx, &task.GetTaskReq{TaskID: snap.taskID, Generation: snap.generation})
	if err != nil {
		return bindRejectedUnknown, fmt.Errorf("nib server: dispatcher bind ownership GetTask: %w", err)
	}
	if claimReq == nil || strings.TrimSpace(claimReq.LeaseKey) == "" {
		return bindRejectedUnknown, errors.New("nib server: dispatcher bind ownership has no claim key")
	}
	if resp == nil || !resp.Found {
		return bindRejectedUnowned, nil
	}
	sameLease := resp.LeaseKey == claimReq.LeaseKey &&
		(resp.LeaseID == "" || claimResp.LeaseID == "" || resp.LeaseID == claimResp.LeaseID)
	if sameLease && (resp.Status == model.TaskStatusLaunching || resp.Status == model.TaskStatusRunning) {
		return bindRejectedAdopted, nil
	}
	return bindRejectedUnowned, nil
}

func (d *Dispatcher) adoptExistingLease(taskID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	tracked, ok := d.tracked[taskID]
	if !ok {
		return
	}
	tracked.pending = false
	tracked.holdsLease = true
	tracked.launchingLeaseID = ""
	tracked.launchingSince = time.Time{}
	tracked.nextEligible = d.clock().Add(d.interval())
}

func (d *Dispatcher) handleStartFailure(
	ctx context.Context,
	snap trackedTask,
	claimReq *registry.ClaimSlotReq,
	claimResp *registry.ClaimSlotResp,
	startErr error,
	startResp *worker.StartTaskResp,
) (bool, error) {
	failure := describeStartFailure(startErr, startResp)
	// A draining worker that rejects a launch with 503 WORKER_DRAINING is
	// expected to refuse dispatch; marking it SUSPECT would prematurely
	// quarantine a healthy worker mid-evacuation. Still roll back and rotate.
	var suspectErr error
	if !isWorkerDrainingFailure(startErr) {
		suspectErr = d.reportSuspect(ctx, claimResp.ProcessID, failure)
	}
	rollbackErr := d.rollbackLaunch(ctx, snap.taskID, claimResp.LeaseID, claimReq.LeaseKey, claimResp.ProcessID, claimResp.AppID, "start_task failed: "+failure)
	releaseErr := d.releaseLease(ctx, claimResp.LeaseID, claimReq.LeaseKey)
	d.rotateClaim(snap.taskID, d.interval())
	if releaseErr != nil {
		// TaskActor retains a durable PendingRelease and retries it; retain the
		// lease observation so the later registry lease removal still wakes
		// deferred queued tasks.
		d.markLeaseHeld(snap.taskID, true)
		return false, errors.Join(describeStartError(startErr, failure), suspectErr, rollbackErr, releaseErr)
	}
	d.releaseConfirmed(snap.taskID)
	return true, errors.Join(describeStartError(startErr, failure), suspectErr, rollbackErr)
}

func (d *Dispatcher) maybeRecoverStuckLaunch(ctx context.Context, taskID string, resp *task.GetTaskResp) (bool, error) {
	if resp == nil || !resp.Found || resp.Status != model.TaskStatusLaunching {
		d.clearLaunching(taskID)
		return false, nil
	}
	leaseID := strings.TrimSpace(resp.LeaseID)
	leaseKey := strings.TrimSpace(resp.LeaseKey)
	if leaseID == "" && leaseKey == "" {
		return false, nil
	}
	if !d.launchTimedOut(taskID, leaseID) {
		return false, nil
	}
	reason := fmt.Sprintf("launch timeout exceeded (%s) without StartExecution", d.launchTimeout())
	rollbackErr := d.rollbackLaunch(ctx, taskID, leaseID, leaseKey, resp.ProcessID, resp.AppID, reason)
	releaseErr := d.releaseLease(ctx, leaseID, leaseKey)
	d.clearLaunching(taskID)
	d.rotateClaim(taskID, d.interval())
	if releaseErr != nil {
		d.markLeaseHeld(taskID, true)
		return false, errors.Join(rollbackErr, releaseErr)
	}
	d.releaseConfirmed(taskID)
	return true, rollbackErr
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
		AllocatedDevices:  append([]model.AllocatedDevice(nil), claimResp.AllocatedDevices...),
		LastAttemptReason: taskResp.LastAttemptReason,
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

// isWorkerDrainingFailure recognizes only an HTTP 503 rejection whose JSON
// body code is exactly WORKER_DRAINING, read from Dapr's truncated ErrorInfo
// metadata. Substring matches against status text or message fields never count.
func isWorkerDrainingFailure(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	for _, detail := range st.Details() {
		info, ok := detail.(*errdetails.ErrorInfo)
		if !ok || info.Metadata["http.code"] != "503" {
			continue
		}
		if errorBodyCodeIs(info.Metadata["http.error_message"], "WORKER_DRAINING") {
			return true
		}
	}
	return false
}

func errorBodyCodeIs(body, code string) bool {
	var parsed struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err == nil {
		return parsed.Code == code
	}
	// Dapr truncates error_message to 63 bytes, so the body may end mid-value.
	// Walk only top-level fields instead of matching a bare code fragment.
	dec := json.NewDecoder(strings.NewReader(body))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := keyTok.(string)
		if !ok {
			return false
		}
		var value any
		if err := dec.Decode(&value); err != nil {
			return false
		}
		if key == "code" {
			valueStr, ok := value.(string)
			return ok && valueStr == code
		}
	}
	return false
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
	namespace, runID := "", ""
	if taskResp != nil {
		namespace = taskResp.Spec.Owner.Namespace
		runID = taskResp.Spec.Owner.ID
	}
	d.Hub.publishTenant(WSEvent{
		Namespace: namespace,
		Topic:     TopicTaskEvents,
		Type:      "task_dispatched",
		RunID:     runID,
		Timestamp: d.clock(),
		Payload:   payload,
	}, namespace)
}

func (d *Dispatcher) dueSnapshot(taskID string) (trackedTask, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	task, ok := d.tracked[taskID]
	if !ok {
		return trackedTask{}, false
	}
	if task.holdsLease {
		// Lease-holding tasks stay observable so a release that lands between
		// passes (including after an interim PAUSING/terminal status) wakes
		// deferred queued tasks on the very next pass instead of waiting for a
		// retry deadline.
		return *task, true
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
