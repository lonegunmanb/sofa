package server

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker"
)

const (
	evacuationInitialBackoff = time.Second
	evacuationMaxBackoff     = 30 * time.Second
)

var (
	errEvacuationStopping = errors.New("nib server: evacuation coordinator is stopping")
	errEvacuationPausing  = errors.New("nib server: evacuation task release still confirming")
)

// EvacuationCoordinatorConfig wires the stateless worker shutdown coordinator.
type EvacuationCoordinatorConfig struct {
	Registry          ShutdownRegistryClient
	Tasks             TaskClient
	Workers           WorkerInvoker
	Dispatcher        *Dispatcher
	WorkerEventsTopic string
	Clock             func() time.Time
}

// EvacuationCoordinator handles nib.worker.shutdown events. The request path
// taints the draining worker and returns ACK immediately while per-task
// goroutines perform the cooperative pause handoff; the completion path is
// stateless and recovers solely from the event's ActiveTasks snapshot plus any
// in-memory refs observed by this process.
type EvacuationCoordinator struct {
	registry   ShutdownRegistryClient
	tasks      TaskClient
	workers    WorkerInvoker
	dispatcher *Dispatcher
	hub        *WSHub
	clock      func() time.Time
	topic      string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	inFlight map[string]struct{}
	refs     map[string]map[string]registry.ShutdownTaskRef
}

// NewEvacuationCoordinator builds a coordinator with its own cancellable
// background context. Call stop to cancel in-flight work.
func NewEvacuationCoordinator(cfg EvacuationCoordinatorConfig) *EvacuationCoordinator {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	ctx, cancel := context.WithCancel(context.Background())
	var hub *WSHub
	if cfg.Dispatcher != nil {
		hub = cfg.Dispatcher.Hub
	}
	topic := strings.TrimSpace(cfg.WorkerEventsTopic)
	if topic == "" {
		topic = registry.DefaultWorkerEventsTopic
	}
	return &EvacuationCoordinator{
		registry:   cfg.Registry,
		tasks:      cfg.Tasks,
		workers:    cfg.Workers,
		dispatcher: cfg.Dispatcher,
		hub:        hub,
		clock:      clock,
		topic:      topic,
		ctx:        ctx,
		cancel:     cancel,
		inFlight:   make(map[string]struct{}),
		refs:       make(map[string]map[string]registry.ShutdownTaskRef),
	}
}

func (c *EvacuationCoordinator) now() time.Time {
	if c != nil && c.clock != nil {
		return c.clock().UTC()
	}
	return time.Now().UTC()
}

// stop cancels in-flight evacuations and waits for their goroutines to exit.
func (c *EvacuationCoordinator) stop(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.cancel()
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// HandleShutdownEvent processes one decoded nib.worker.shutdown event and
// returns the Dapr retry decision.
func (c *EvacuationCoordinator) HandleShutdownEvent(ctx context.Context, event registry.WorkerShutdownEvent) (bool, error) {
	if c == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if c.isClosed() {
		return true, errEvacuationStopping
	}
	var (
		retry bool
		err   error
	)
	switch event.Kind {
	case registry.WorkerEventShutdownRequested:
		retry, err = c.handleShutdownRequested(ctx, event)
	case registry.WorkerEventShutdownCompleted:
		retry, err = c.handleShutdownCompleted(ctx, event)
	default:
		return false, nil
	}
	if !retry && err == nil && strings.TrimSpace(event.ProcessID) != "" {
		if c.hub != nil {
			c.hub.PublishShutdownEvent(c.topic, event)
		}
	}
	return retry, err
}

func (c *EvacuationCoordinator) handleShutdownRequested(ctx context.Context, event registry.WorkerShutdownEvent) (bool, error) {
	processID := strings.TrimSpace(event.ProcessID)
	if processID == "" {
		return false, nil
	}
	tainted, err := c.markShuttingDown(ctx, processID)
	if err != nil {
		return true, err
	}
	if !tainted {
		return false, nil
	}
	view, err := c.registry.ListProcesses(ctx, &registry.ListProcessesReq{})
	if err != nil {
		return true, err
	}
	refs, appID := mergeShutdownRequestRefs(event, view)
	if len(refs) == 0 {
		return false, nil
	}
	if !c.startEvacuations(processID, appID, refs) {
		return true, errEvacuationStopping
	}
	return false, nil
}

func (c *EvacuationCoordinator) markShuttingDown(ctx context.Context, processID string) (bool, error) {
	_, err := c.registry.UpdateTaints(ctx, &registry.UpdateTaintsReq{
		ProcessID:                processID,
		Mode:                     registry.TaintUpdateModeAdd,
		Add:                      []string{registry.TaintShuttingDown},
		AllowSystemTaintMutation: true,
	})
	if err == nil {
		return true, nil
	}
	if isDefinitiveWorkerAbsentErr(err) {
		return false, nil
	}
	return false, err
}

func isDefinitiveWorkerAbsentErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, registry.ErrWorkerNotFound) || errors.Is(err, registry.ErrWorkerDead) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "worker not found") || strings.Contains(lower, "worker is dead")
}

type processLeaseIndex struct {
	leases     []registry.SlotLease
	byLeaseID  map[string]registry.SlotLease
	byLeaseKey map[string]registry.SlotLease
	byTaskID   map[string]registry.SlotLease
	appID      string
}

func mergeShutdownRequestRefs(event registry.WorkerShutdownEvent, view *registry.ListProcessesResp) ([]registry.ShutdownTaskRef, string) {
	appID := strings.TrimSpace(event.AppID)
	if view == nil {
		return nil, appID
	}
	idx := indexProcessLeases(view, strings.TrimSpace(event.ProcessID), appID)
	if len(idx.leases) == 0 {
		return nil, idx.appID
	}
	refs := make([]registry.ShutdownTaskRef, 0, len(idx.leases))
	seen := make(map[string]struct{}, len(idx.leases))
	refs = appendEventLeaseRefs(refs, seen, event.ActiveTasks, idx)
	refs = appendLeaseOwnerRefs(refs, seen, idx.leases)
	return refs, idx.appID
}

func indexProcessLeases(view *registry.ListProcessesResp, processID, appID string) processLeaseIndex {
	idx := processLeaseIndex{
		byLeaseID:  make(map[string]registry.SlotLease),
		byLeaseKey: make(map[string]registry.SlotLease),
		byTaskID:   make(map[string]registry.SlotLease),
		appID:      appID,
	}
	for _, lease := range view.Leases {
		if strings.TrimSpace(lease.ProcessID) != processID {
			continue
		}
		idx.leases = append(idx.leases, lease)
		if lease.LeaseID != "" {
			idx.byLeaseID[lease.LeaseID] = lease
		}
		if lease.LeaseKey != "" {
			idx.byLeaseKey[lease.LeaseKey] = lease
		}
		if lease.OwnerActorID != "" {
			idx.byTaskID[lease.OwnerActorID] = lease
		}
		if idx.appID == "" {
			idx.appID = strings.TrimSpace(lease.AppID)
		}
	}
	return idx
}

func appendEventLeaseRefs(refs []registry.ShutdownTaskRef, seen map[string]struct{}, active []registry.ShutdownTaskRef, idx processLeaseIndex) []registry.ShutdownTaskRef {
	for _, ref := range active {
		lease, ok := matchLeaseForRef(ref, idx)
		if !ok {
			continue
		}
		taskID := strings.TrimSpace(ref.TaskID)
		if taskID == "" {
			taskID = strings.TrimSpace(lease.OwnerActorID)
		}
		if taskID == "" {
			continue
		}
		ref.TaskID = taskID
		if ref.LeaseID == "" {
			ref.LeaseID = lease.LeaseID
		}
		if ref.LeaseKey == "" {
			ref.LeaseKey = lease.LeaseKey
		}
		if _, dup := seen[taskID]; dup {
			continue
		}
		seen[taskID] = struct{}{}
		refs = append(refs, ref)
	}
	return refs
}

func appendLeaseOwnerRefs(refs []registry.ShutdownTaskRef, seen map[string]struct{}, leases []registry.SlotLease) []registry.ShutdownTaskRef {
	for _, lease := range leases {
		if lease.OwnerActorType != "" && lease.OwnerActorType != task.ActorType {
			continue
		}
		taskID := strings.TrimSpace(lease.OwnerActorID)
		if taskID == "" {
			continue
		}
		if _, dup := seen[taskID]; dup {
			continue
		}
		seen[taskID] = struct{}{}
		refs = append(refs, registry.ShutdownTaskRef{
			TaskID: taskID, LeaseID: lease.LeaseID, LeaseKey: lease.LeaseKey,
		})
	}
	return refs
}

func matchLeaseForRef(ref registry.ShutdownTaskRef, idx processLeaseIndex) (registry.SlotLease, bool) {
	if ref.LeaseID != "" {
		lease, ok := idx.byLeaseID[ref.LeaseID]
		return lease, ok
	}
	if ref.LeaseKey != "" {
		lease, ok := idx.byLeaseKey[ref.LeaseKey]
		return lease, ok
	}
	if ref.TaskID != "" {
		lease, ok := idx.byTaskID[ref.TaskID]
		return lease, ok
	}
	return registry.SlotLease{}, false
}

func (c *EvacuationCoordinator) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *EvacuationCoordinator) startEvacuations(processID, appID string, refs []registry.ShutdownTaskRef) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	stored := c.refs[processID]
	if stored == nil {
		stored = make(map[string]registry.ShutdownTaskRef)
		c.refs[processID] = stored
	}
	for _, ref := range refs {
		taskID := strings.TrimSpace(ref.TaskID)
		if taskID == "" {
			continue
		}
		ref.TaskID = taskID
		if existing, ok := stored[taskID]; !ok || ref.Generation >= existing.Generation {
			stored[taskID] = ref
		}
		key := evacuationTaskKey(processID, taskID)
		if _, running := c.inFlight[key]; running {
			continue
		}
		c.inFlight[key] = struct{}{}
		c.wg.Add(1)
		go c.evacuateTask(processID, appID, ref)
	}
	return true
}

func evacuationTaskKey(processID, taskID string) string {
	return processID + "\x00" + taskID
}

func (c *EvacuationCoordinator) evacuateTask(processID, appID string, ref registry.ShutdownTaskRef) {
	defer c.wg.Done()
	ctx := c.ctx
	resolved, ok := c.resolveRef(ctx, processID, ref)
	if !ok {
		return
	}
	if !c.pauseWorkerUntilHandoff(ctx, processID, appID, resolved) {
		return
	}
	c.pauseTaskActor(ctx, processID, resolved)
}

func (c *EvacuationCoordinator) resolveRef(ctx context.Context, processID string, ref registry.ShutdownTaskRef) (registry.ShutdownTaskRef, bool) {
	if ref.Generation != 0 {
		return ref, true
	}
	backoff := evacuationInitialBackoff
	for {
		if ctx.Err() != nil {
			return ref, false
		}
		resp, err := c.tasks.GetTask(ctx, &task.GetTaskReq{TaskID: ref.TaskID})
		if err == nil {
			if resp == nil || !resp.Found || resp.ProcessID != processID {
				return ref, false
			}
			ref.Generation = resp.Generation
			ref.Attempt = resp.Attempt
			if ref.LeaseID == "" {
				ref.LeaseID = resp.LeaseID
			}
			if ref.LeaseKey == "" {
				ref.LeaseKey = resp.LeaseKey
			}
			return ref, true
		}
		if !c.waitBackoff(ctx, &backoff) {
			return ref, false
		}
	}
}

func (c *EvacuationCoordinator) pauseWorkerUntilHandoff(ctx context.Context, processID, appID string, ref registry.ShutdownTaskRef) bool {
	backoff := evacuationInitialBackoff
	for {
		if ctx.Err() != nil {
			return false
		}
		active, err := c.processExists(ctx, processID)
		if err != nil {
			if !c.waitBackoff(ctx, &backoff) {
				return false
			}
			continue
		}
		if !active {
			return false
		}
		resp, err := c.workers.PauseTask(ctx, appID, &worker.ControlTaskReq{
			TaskID:     ref.TaskID,
			Generation: ref.Generation,
			Attempt:    ref.Attempt,
			LeaseID:    ref.LeaseID,
			ProcessID:  processID,
			Reason:     "worker graceful shutdown evacuation",
		})
		if err == nil && resp != nil && (!resp.Found || resp.Accepted) {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if !c.waitBackoff(ctx, &backoff) {
			return false
		}
	}
}

func (c *EvacuationCoordinator) processExists(ctx context.Context, processID string) (bool, error) {
	view, err := c.registry.ListProcesses(ctx, &registry.ListProcessesReq{})
	if err != nil {
		return false, err
	}
	if view == nil {
		return false, nil
	}
	for _, proc := range view.Processes {
		if strings.TrimSpace(proc.ProcessID) != processID {
			continue
		}
		return proc.Status != registry.StatusDead, nil
	}
	return false, nil
}

func (c *EvacuationCoordinator) pauseTaskActor(ctx context.Context, processID string, ref registry.ShutdownTaskRef) {
	backoff := evacuationInitialBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		resp, err := c.tasks.PauseTask(ctx, &task.PauseTaskReq{
			TaskID:            ref.TaskID,
			Generation:        ref.Generation,
			Source:            task.PauseSourceEvacuation,
			ExpectedProcessID: processID,
			Reason:            "worker graceful shutdown evacuation",
		})
		if err == nil {
			_ = resp
			return
		}
		if ctx.Err() != nil {
			return
		}
		if !c.waitBackoff(ctx, &backoff) {
			return
		}
	}
}

func (c *EvacuationCoordinator) waitBackoff(ctx context.Context, backoff *time.Duration) bool {
	timer := time.NewTimer(*backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
	}
	next := *backoff * 2
	if next > evacuationMaxBackoff {
		next = evacuationMaxBackoff
	}
	*backoff = next
	return true
}

func (c *EvacuationCoordinator) handleShutdownCompleted(ctx context.Context, event registry.WorkerShutdownEvent) (bool, error) {
	processID := strings.TrimSpace(event.ProcessID)
	if processID == "" {
		return false, nil
	}
	archiveResp, err := c.registry.ArchiveShutdownWorker(ctx, &registry.ArchiveShutdownWorkerReq{ProcessID: processID})
	if err != nil {
		return true, err
	}
	if archiveResp != nil && archiveResp.Reason == registry.ArchiveRejectedActiveSlots {
		// An acknowledged shutdown request may have been accepted by a previous
		// server instance whose in-flight pause handoff never finished. Rebuild
		// the pending handoff from durable state and drive evacuation pause.
		if err := c.recoverPendingHandoff(ctx, processID, event.ActiveTasks); err != nil {
			return true, err
		}
		archiveResp, err = c.registry.ArchiveShutdownWorker(ctx, &registry.ArchiveShutdownWorkerReq{ProcessID: processID})
		if err != nil {
			return true, err
		}
	}
	if archiveResp != nil && (archiveResp.Reason == registry.ArchiveRejectedActiveSlots ||
		archiveResp.Reason == registry.ArchiveRejectedNotShuttingDown) {
		return true, nil
	}
	blocked, err := c.autoResumeBlocked(ctx)
	if err != nil {
		return true, err
	}
	if blocked {
		c.clearProcess(processID)
		return false, nil
	}
	refs := c.collectCompletionRefs(processID, event.ActiveTasks)
	blocked, err = c.resumeEvacuatedTasks(ctx, processID, refs)
	if err != nil {
		return true, err
	}
	if blocked {
		c.clearProcess(processID)
		return false, nil
	}
	c.clearProcess(processID)
	return false, nil
}

func (c *EvacuationCoordinator) autoResumeBlocked(ctx context.Context) (bool, error) {
	latches, err := c.registry.GetAutoResumeBlocked(ctx, &registry.GetAutoResumeBlockedReq{})
	if err != nil {
		return false, err
	}
	return latches != nil && (latches.Blocked || latches.EmergencyStop), nil
}

func (c *EvacuationCoordinator) recoverPendingHandoff(ctx context.Context, processID string, activeTasks []registry.ShutdownTaskRef) error {
	refs := c.collectCompletionRefs(processID, activeTasks)
	view, err := c.registry.ListProcesses(ctx, &registry.ListProcessesReq{})
	if err != nil {
		return err
	}
	durableRefs, _ := mergeShutdownRequestRefs(registry.WorkerShutdownEvent{
		ProcessID:   processID,
		ActiveTasks: activeTasks,
	}, view)
	refs = mergeTaskRefs(refs, durableRefs)
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.pauseRecoveredTask(ctx, processID, ref); err != nil {
			return err
		}
	}
	return nil
}

func mergeTaskRefs(groups ...[]registry.ShutdownTaskRef) []registry.ShutdownTaskRef {
	merged := make(map[string]registry.ShutdownTaskRef)
	for _, group := range groups {
		for _, ref := range group {
			taskID := strings.TrimSpace(ref.TaskID)
			if taskID == "" {
				continue
			}
			ref.TaskID = taskID
			existing, ok := merged[taskID]
			if !ok || ref.Generation > existing.Generation {
				if ok {
					ref = mergeTaskRefFields(ref, existing)
				}
				merged[taskID] = ref
				continue
			}
			merged[taskID] = mergeTaskRefFields(existing, ref)
		}
	}
	refs := make([]registry.ShutdownTaskRef, 0, len(merged))
	for _, ref := range merged {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].TaskID < refs[j].TaskID })
	return refs
}

func mergeTaskRefFields(primary, secondary registry.ShutdownTaskRef) registry.ShutdownTaskRef {
	if primary.Generation == 0 {
		primary.Generation = secondary.Generation
	}
	if primary.Attempt == 0 {
		primary.Attempt = secondary.Attempt
	}
	if primary.LeaseID == "" {
		primary.LeaseID = secondary.LeaseID
	}
	if primary.LeaseKey == "" {
		primary.LeaseKey = secondary.LeaseKey
	}
	return primary
}

func (c *EvacuationCoordinator) pauseRecoveredTask(ctx context.Context, processID string, ref registry.ShutdownTaskRef) error {
	resp, err := c.tasks.GetTask(ctx, &task.GetTaskReq{TaskID: ref.TaskID, Generation: ref.Generation})
	if err != nil {
		return err
	}
	if resp == nil || !resp.Found {
		return nil
	}
	if ref.Generation != 0 && resp.Generation != ref.Generation {
		return nil
	}
	if resp.Status.IsTerminal() {
		return nil
	}
	if strings.TrimSpace(resp.ProcessID) != processID {
		return nil
	}
	if resp.ManualPaused || resp.EstopGeneration > 0 {
		return nil
	}
	if resp.PauseSource != "" && resp.PauseSource != task.PauseSourceEvacuation {
		return nil
	}
	switch resp.Status {
	case model.TaskStatusLaunching, model.TaskStatusRunning:
	case model.TaskStatusPausing:
		if resp.PauseSource != task.PauseSourceEvacuation {
			return nil
		}
	default:
		return nil
	}
	_, err = c.tasks.PauseTask(ctx, &task.PauseTaskReq{
		TaskID:            ref.TaskID,
		Generation:        resp.Generation,
		Source:            task.PauseSourceEvacuation,
		ExpectedProcessID: processID,
		Reason:            "worker graceful shutdown evacuation recovery",
	})
	return err
}

func (c *EvacuationCoordinator) collectCompletionRefs(processID string, activeTasks []registry.ShutdownTaskRef) []registry.ShutdownTaskRef {
	c.mu.Lock()
	stored := c.refs[processID]
	merged := make(map[string]registry.ShutdownTaskRef, len(stored)+len(activeTasks))
	for taskID, ref := range stored {
		merged[taskID] = ref
	}
	c.mu.Unlock()
	for _, ref := range activeTasks {
		taskID := strings.TrimSpace(ref.TaskID)
		if taskID == "" {
			continue
		}
		ref.TaskID = taskID
		if existing, ok := merged[taskID]; !ok || ref.Generation >= existing.Generation {
			merged[taskID] = ref
		}
	}
	refs := make([]registry.ShutdownTaskRef, 0, len(merged))
	for _, ref := range merged {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].TaskID < refs[j].TaskID })
	return refs
}

func (c *EvacuationCoordinator) resumeEvacuatedTasks(ctx context.Context, processID string, refs []registry.ShutdownTaskRef) (bool, error) {
	pending := false
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		resp, err := c.tasks.GetTask(ctx, &task.GetTaskReq{TaskID: ref.TaskID, Generation: ref.Generation})
		if err != nil {
			return false, err
		}
		if isQueuedResumedEvacuation(resp, ref) {
			blocked, err := c.admitQueuedEvacuation(ctx, ref, resp)
			if err != nil || blocked {
				return blocked, err
			}
			continue
		}
		generation, disposition := classifyEvacuationTask(resp, processID, ref.Generation)
		switch disposition {
		case evacuationTaskSkip:
			continue
		case evacuationTaskRetry:
			pending = true
			continue
		}
		// Re-check the operator pause latch after the task lookup so a latch
		// committed between the initial completion admission check and resume
		// fences replacement dispatch.
		blocked, err := c.autoResumeBlocked(ctx)
		if err != nil {
			return false, err
		}
		if blocked {
			return true, nil
		}
		resumed, err := c.tasks.ResumeTask(ctx, &task.ResumeTaskReq{
			TaskID:              ref.TaskID,
			Generation:          generation,
			Source:              task.PauseSourceEvacuation,
			EvacuationProcessID: processID,
			ResumedAt:           c.now(),
		})
		if err != nil {
			return false, err
		}
		if resumed == nil || !resumed.Accepted {
			continue
		}
		if err := c.trackEvacuationResume(ctx, ref.TaskID, generation, resp.Attempt+1); err != nil {
			return false, err
		}
	}
	if pending {
		return false, errEvacuationPausing
	}
	return false, nil
}

func (c *EvacuationCoordinator) admitQueuedEvacuation(
	ctx context.Context,
	ref registry.ShutdownTaskRef,
	resp *task.GetTaskResp,
) (bool, error) {
	blocked, err := c.autoResumeBlocked(ctx)
	if err != nil {
		return false, err
	}
	if blocked {
		return true, nil
	}
	if c.dispatcher == nil {
		return false, nil
	}
	if err := c.dispatcher.RecordEvacuationIntent(ctx, ref.TaskID, resp.Generation, resp.Attempt); err != nil {
		return false, err
	}
	c.dispatcher.TrackResumedTask(ref.TaskID, resp.Generation)
	return false, nil
}

func (c *EvacuationCoordinator) trackEvacuationResume(
	ctx context.Context,
	taskID string,
	generation, attempt uint64,
) error {
	if c.dispatcher == nil {
		return nil
	}
	if err := c.dispatcher.RecordEvacuationIntent(ctx, taskID, generation, attempt); err != nil {
		return err
	}
	c.dispatcher.TrackResumedTask(taskID, generation)
	return nil
}

// isQueuedResumedEvacuation recognizes a TaskActor whose evacuation ResumeTask
// committed but whose RPC reply was lost, leaving the task QUEUED at the
// expected next attempt. Completion replay can then idempotently register the
// queued attempt with the dispatcher without resuming unrelated work.
func isQueuedResumedEvacuation(resp *task.GetTaskResp, ref registry.ShutdownTaskRef) bool {
	if resp == nil || !resp.Found {
		return false
	}
	if resp.Status != model.TaskStatusQueued {
		return false
	}
	if resp.Generation == 0 || resp.Generation != ref.Generation {
		return false
	}
	if resp.Attempt == 0 {
		return false
	}
	if ref.Attempt != 0 && resp.Attempt != ref.Attempt+1 {
		return false
	}
	if resp.PauseSource != "" || resp.EvacuationProcessID != "" {
		return false
	}
	if resp.ManualPaused || resp.EstopGeneration > 0 {
		return false
	}
	if resp.LeaseID != "" || resp.LeaseKey != "" {
		return false
	}
	return strings.TrimSpace(resp.ProcessID) == ""
}

type evacuationTaskDisposition int

const (
	evacuationTaskSkip evacuationTaskDisposition = iota
	evacuationTaskResume
	evacuationTaskRetry
)

func classifyEvacuationTask(resp *task.GetTaskResp, processID string, expectedGeneration uint64) (uint64, evacuationTaskDisposition) {
	if resp == nil || !resp.Found {
		return 0, evacuationTaskSkip
	}
	if expectedGeneration != 0 && resp.Generation != expectedGeneration {
		return 0, evacuationTaskSkip
	}
	if resp.ManualPaused || resp.EstopGeneration > 0 {
		return 0, evacuationTaskSkip
	}
	if resp.PauseSource != task.PauseSourceEvacuation || resp.EvacuationProcessID != processID {
		return 0, evacuationTaskSkip
	}
	switch resp.Status {
	case model.TaskStatusPaused:
		return resp.Generation, evacuationTaskResume
	case model.TaskStatusPausing:
		return resp.Generation, evacuationTaskRetry
	default:
		return 0, evacuationTaskSkip
	}
}

func (c *EvacuationCoordinator) clearProcess(processID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.refs, processID)
	prefix := processID + "\x00"
	for key := range c.inFlight {
		if strings.HasPrefix(key, prefix) {
			delete(c.inFlight, key)
		}
	}
}
