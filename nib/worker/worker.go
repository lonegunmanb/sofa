package worker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/devicehealth"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/gen/workerstate"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

// NewTaskWorker validates options and builds a worker with an empty active set.
func (w *TaskWorker) warnf(format string, args ...any) {
	if w != nil && w.opts.Warnf != nil {
		w.opts.Warnf(format, args...)
	}
}

func NewTaskWorker(opts Options) (*TaskWorker, error) {
	if opts.Registry == nil {
		return nil, ErrNoRegistryClient
	}
	if opts.Tasks == nil {
		return nil, ErrNoTaskClient
	}
	taints, processID, appID, err := normalizeWorkerOptions(&opts)
	if err != nil {
		return nil, err
	}
	if opts.VersionedExecutors != nil {
		versioned := opts.VersionedExecutors
		killer := opts.EmergencyHarnessKiller
		if killer == nil {
			killer = harnessruntime.EmergencyKillActiveHarnessProcesses
		}
		opts.EmergencyHarnessKiller = func(ctx context.Context) int {
			killed := killer(ctx)
			versioned.EmergencyTerminateContext(ctx)
			return killed
		}
	}
	opts.HostHelperResolver = composeHostHelperResolver(opts)
	llmProxy, err := newLLMProxyManager(opts.SecretResolver, opts.LLMProxy)
	if err != nil {
		return nil, err
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	epochCtx, epochCancel := context.WithCancel(runCtx)
	sm, err := workerstate.NewMachine(processID, opts.Capacity.MaxConcurrency, opts.LedgerLimit)
	if err != nil {
		epochCancel()
		cancelRun()
		return nil, err
	}
	return &TaskWorker{
		opts:         opts,
		processID:    processID,
		appID:        appID,
		taints:       taints,
		executors:    opts.Executors,
		active:       make(map[string]*activeTask),
		stateMachine: sm,
		epochCtx:     epochCtx,
		epochCancel:  epochCancel,
		heartbeat:    opts.HeartbeatInterval,
		runCtx:       runCtx,
		cancelRun:    cancelRun,
		stopCh:       make(chan struct{}),
		drainedCh:    make(chan struct{}),
		llmProxy:     llmProxy,
		devices:      devicehealth.Clone(opts.Capacity.Devices),
		registered:   make(chan struct{}),
	}, nil
}

func normalizeWorkerOptions(opts *Options) ([]string, string, string, error) {
	if opts.TaskEventSink == nil {
		if sink, ok := opts.Tasks.(TaskEventSink); ok {
			opts.TaskEventSink = sink
		}
	}
	if opts.Executors == nil {
		opts.Executors = executor.NewBuiltinExecutor()
	}
	if opts.SecretResolver == nil {
		opts.SecretResolver = secrets.NewHostResolver(secrets.HostResolverOptions{})
	}
	if err := opts.SandboxPolicy.Validate(); err != nil {
		return nil, "", "", err
	}
	opts.SandboxPolicy = opts.SandboxPolicy.Clone()
	legacyPrefixes, err := normalizeBlobLegacyReadPrefixes(opts.BlobLegacyReadPrefixes)
	if err != nil {
		return nil, "", "", err
	}
	opts.BlobLegacyReadPrefixes = legacyPrefixes
	opts.BlobHTTPClient = normalizeBlobHTTPClient(opts.BlobHTTPClient)
	taints, err := model.NormalizeTaints(opts.Taints)
	if err != nil {
		return nil, "", "", err
	}
	processID := strings.TrimSpace(opts.ProcessID)
	if processID == "" {
		processID = uuid.NewString()
	}
	appID := strings.TrimSpace(opts.AppID)
	if appID == "" {
		appID = "nib-worker-" + processID
	}
	if opts.Capacity.MaxConcurrency <= 0 {
		opts.Capacity.MaxConcurrency = registry.DefaultWorkerMaxConcurrency
	}
	if opts.VersionedExecutors != nil && opts.VersionedExecutors.HasAllowedExecutorSources() {
		if limit := opts.VersionedExecutors.MaxPooledExecutors(); limit > 0 && opts.Capacity.MaxConcurrency > limit {
			opts.Capacity.MaxConcurrency = limit
		}
	}
	opts.Capacity.Attributes = cloneMap(opts.Capacity.Attributes)
	opts.HostHelpers = cloneHostHelperRegistrations(opts.HostHelpers)
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = registry.DefaultHeartbeatInterval
	}
	if opts.Clock == nil {
		opts.Clock = func() time.Time { return time.Now().UTC() }
	}
	if opts.DeviceHealthInterval <= 0 {
		opts.DeviceHealthInterval = DefaultDeviceHealthInterval
	}
	return taints, processID, appID, nil
}

func composeHostHelperResolver(opts Options) HostHelperResolver {
	versioned := opts.VersionedHostHelpers
	static := opts.HostHelperResolver
	if versioned == nil {
		if resolver, ok := static.(*VersionedHostHelperResolver); ok {
			versioned = resolver
			static = nil
		}
	}
	if static == nil && len(opts.HostHelpers) > 0 {
		static = StaticHostHelperResolver(opts.HostHelpers)
	}
	if versioned == nil && static == nil {
		return nil
	}
	return &routingHostHelperResolver{
		versioned: versioned,
		static:    static,
	}
}

// closeStateMachine releases the in-memory state machine. It MUST be called
// strictly outside w.mu because Machine.Close waits for in-flight turns.
func (w *TaskWorker) closeStateMachine() {
	w.closeSMOnce.Do(func() {
		if w.stateMachine != nil {
			w.stateMachine.Close()
		}
	})
}

const (
	executorCloseTimeout = 10 * time.Second
	// DefaultDeviceHealthInterval is the default host GPU re-probe cadence.
	DefaultDeviceHealthInterval = 30 * time.Second
	// DefaultDeviceProbeTimeout bounds one GPU health probe.
	DefaultDeviceProbeTimeout = 10 * time.Second
)

func cloneMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// ProcessID returns the current fencing identity.
func (w *TaskWorker) ProcessID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.processID
}

// AppID returns the stable Dapr application identity.
func (w *TaskWorker) AppID() string {
	return w.appID
}

// SupportedExecutors returns the live executors proven by in-process
// registration or successful plugin handshakes.
func (w *TaskWorker) SupportedExecutors() []string {
	return w.executors.SupportedExecutors()
}

// SupportedSchemas returns the schemas advertised by the current executors.
func (w *TaskWorker) SupportedSchemas() []executor.ExecutorSchema {
	if w == nil || w.executors == nil {
		return nil
	}
	provider, ok := w.executors.(executor.SchemaProvider)
	if !ok || provider == nil {
		return nil
	}
	return executor.CloneExecutorSchemas(provider.ExecutorSchemas())
}

// ActiveTasks returns the number of currently running tasks.
func (w *TaskWorker) ActiveTasks() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.active)
}

// Taints returns a copy of the current taint set.
func (w *TaskWorker) Taints() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.taints...)
}

// HeartbeatInterval returns the active heartbeat cadence.
func (w *TaskWorker) HeartbeatInterval() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.heartbeat
}

// RegisterOnce registers this worker with ProcessRegistryActor.
func (w *TaskWorker) RegisterOnce(ctx context.Context) (*registry.RegisterProcessResp, error) {
	return w.registerProcess(ctx, false)
}

// registerProcess performs one registry registration. When requireNotDraining
// is true, the admission decision is serialized with BeginGracefulShutdown
// under w.mu so no rotated identity can register after drain has begun.
// Registry I/O always runs strictly outside w.mu.
func (w *TaskWorker) registerProcess(ctx context.Context, requireNotDraining bool) (*registry.RegisterProcessResp, error) {
	w.mu.Lock()
	if requireNotDraining && w.draining {
		w.mu.Unlock()
		return nil, nil
	}
	w.registrationInFlight++
	req := w.registerRequestLocked()
	advertised := append([]string(nil), req.SupportedExecutors...)
	w.mu.Unlock()

	resp, err := w.opts.Registry.RegisterProcess(ctx, req)

	w.mu.Lock()
	if err != nil {
		w.finishRegistrationLocked()
		w.mu.Unlock()
		return nil, err
	}
	w.advertisedExecutors = advertised
	if resp != nil && resp.HeartbeatIntervalMs > 0 {
		w.heartbeat = time.Duration(resp.HeartbeatIntervalMs) * time.Millisecond
	}
	select {
	case <-w.registered:
	default:
		close(w.registered)
	}
	w.finishRegistrationLocked()
	w.mu.Unlock()
	w.syncSchemasBestEffort(ctx)
	return resp, nil
}

const schemaSyncTimeout = 5 * time.Second

func (w *TaskWorker) syncSchemasBestEffort(ctx context.Context) {
	if w == nil || w.opts.SchemaSyncer == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	w.schemaSyncMu.Lock()
	w.schemaSyncPending = ctx
	if w.schemaSyncRunning {
		w.schemaSyncMu.Unlock()
		return
	}
	w.schemaSyncRunning = true
	w.schemaSyncMu.Unlock()
	go w.runSchemaSync()
}

func (w *TaskWorker) runSchemaSync() {
	for {
		w.schemaSyncMu.Lock()
		ctx := w.schemaSyncPending
		w.schemaSyncPending = nil
		if ctx == nil {
			w.schemaSyncRunning = false
			w.schemaSyncMu.Unlock()
			return
		}
		w.schemaSyncMu.Unlock()
		w.syncSchemasOnce(ctx)
	}
}

func (w *TaskWorker) syncSchemasOnce(ctx context.Context) {
	schemas := w.SupportedSchemas()
	if len(schemas) == 0 {
		return
	}
	syncCtx, cancel := context.WithTimeout(ctx, schemaSyncTimeout)
	defer cancel()
	if err := w.opts.SchemaSyncer.SyncSchemas(syncCtx, schemas); err != nil {
		w.warnf("sync executor schemas: %v", err)
	}
}

// finishRegistrationLocked decrements the admitted registration count and
// wakes any drain waiter once the last in-flight registration completes.
// Callers MUST hold w.mu.
func (w *TaskWorker) finishRegistrationLocked() {
	if w.registrationInFlight > 0 {
		w.registrationInFlight--
	}
	if w.registrationInFlight == 0 && w.registrationIdle != nil {
		close(w.registrationIdle)
		w.registrationIdle = nil
	}
}

// registrationIdleLocked returns a channel that closes when every currently
// admitted registration completes, or nil when none is in flight. Callers
// MUST hold w.mu.
func (w *TaskWorker) registrationIdleLocked() <-chan struct{} {
	if w.registrationInFlight == 0 {
		return nil
	}
	if w.registrationIdle == nil {
		w.registrationIdle = make(chan struct{})
	}
	return w.registrationIdle
}

// Ready is closed once this worker has successfully registered at least once.
func (w *TaskWorker) Ready() <-chan struct{} {
	if w == nil {
		return nil
	}
	return w.registered
}

func (w *TaskWorker) registerRequestLocked() *registry.RegisterProcessReq {
	return &registry.RegisterProcessReq{
		ProcessID:              w.processID,
		AppID:                  w.appID,
		MaxConcurrency:         w.opts.Capacity.MaxConcurrency,
		Arch:                   w.opts.Capacity.Arch,
		TotalMilliCPU:          w.opts.Capacity.TotalMilliCPU,
		AllocatableMilliCPU:    w.opts.Capacity.AllocatableMilliCPU,
		TotalMemoryBytes:       w.opts.Capacity.TotalMemoryBytes,
		AllocatableMemoryBytes: w.opts.Capacity.AllocatableMemoryBytes,
		Attributes:             cloneMap(w.opts.Capacity.Attributes),
		Devices:                devicehealth.Clone(w.devices),
		AllowHostSandbox:       w.opts.Capacity.AllowHostSandbox,
		SupportedExecutors:     w.executors.SupportedExecutors(),
		AllowedExecutorSources: append([]string(nil), w.opts.AllowedExecutorSources...),
		Taints:                 append([]string(nil), w.taints...),
	}
}

// Start registers the worker and runs its heartbeat loop until ctx is cancelled.
func (w *TaskWorker) Start(ctx context.Context) error {
	if _, err := w.RegisterOnce(ctx); err != nil {
		w.markStopping()
		w.closeExecutors()
		w.closeStateMachine()
		return err
	}
	loopCtx, loopCancel := context.WithCancel(ctx)
	var healthDone chan struct{}
	if w.opts.DeviceProbe != nil {
		healthDone = make(chan struct{})
		go func() {
			defer close(healthDone)
			w.deviceHealthLoop(loopCtx)
		}()
	}
	defer func() {
		loopCancel()
		if healthDone != nil {
			<-healthDone
		}
	}()
	for {
		timer := time.NewTimer(w.HeartbeatInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			w.stopActive()
			w.closeLLMProxy()
			w.closeExecutors()
			w.closeStateMachine()
			return nil
		case <-w.stopCh:
			timer.Stop()
			w.stopActive()
			w.closeLLMProxy()
			w.closeExecutors()
			w.closeStateMachine()
			return nil
		case <-timer.C:
			if err := w.heartbeatOnce(ctx); err != nil {
				continue
			}
		}
	}
}

// Stop cancels the worker and aborts all in-flight tasks without completing them.
func (w *TaskWorker) Stop() {
	w.stopOnce.Do(func() {
		w.markStopping()
		w.cancelRun()
		close(w.stopCh)
		w.stopActive()
		w.closeLLMProxy()
		w.closeExecutors()
		w.closeStateMachine()
	})
}

const (
	shutdownPublishInitialBackoff = 50 * time.Millisecond
	shutdownPublishMaxBackoff     = 2 * time.Second
)

// notifyDrainedLocked closes drainedCh once the worker is draining and every
// active task has exited. Callers MUST hold w.mu.
func (w *TaskWorker) notifyDrainedLocked() {
	if !w.draining || len(w.active) > 0 || w.drainedCh == nil {
		return
	}
	w.drainedOnce.Do(func() { close(w.drainedCh) })
}

// activeTaskRefsLocked snapshots active tasks for shutdown lifecycle events.
// Callers MUST hold w.mu.
func (w *TaskWorker) activeTaskRefsLocked() []registry.ShutdownTaskRef {
	if len(w.active) == 0 {
		return nil
	}
	refs := make([]registry.ShutdownTaskRef, 0, len(w.active))
	for _, act := range w.active {
		if act == nil {
			continue
		}
		refs = append(refs, registry.ShutdownTaskRef{
			TaskID:     act.assign.TaskID,
			Generation: act.assign.Generation,
			Attempt:    act.assign.Attempt,
			LeaseID:    act.assign.LeaseID,
			LeaseKey:   act.assign.LeaseKey,
		})
	}
	if len(refs) == 0 {
		return nil
	}
	slices.SortFunc(refs, func(a, b registry.ShutdownTaskRef) int {
		if a.TaskID != b.TaskID {
			if a.TaskID < b.TaskID {
				return -1
			}
			return 1
		}
		if a.LeaseID < b.LeaseID {
			return -1
		}
		if a.LeaseID > b.LeaseID {
			return 1
		}
		return 0
	})
	return refs
}

func (w *TaskWorker) shutdownTimestamp() time.Time {
	if w.opts.Clock != nil {
		return w.opts.Clock()
	}
	return time.Now().UTC()
}

func (w *TaskWorker) isDraining() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.draining
}

// BeginGracefulShutdown transitions the worker into draining, publishes
// worker.shutdown_requested with the active task snapshot, waits until every
// active task has drained or forceCtx is cancelled, and publishes
// worker.shutdown_completed with the same snapshot. w.mu is never held across
// PubSub I/O or waits.
func (w *TaskWorker) BeginGracefulShutdown(forceCtx context.Context) error {
	if forceCtx == nil {
		forceCtx = context.Background()
	}
	w.mu.Lock()
	if w.stateMachine == nil {
		w.mu.Unlock()
		return errors.New("nib worker: state machine is closed")
	}
	if w.drainedCh == nil {
		w.drainedCh = make(chan struct{})
	}
	if _, err := w.stateMachine.OnBeginShutdown(context.Background(), &domain.BeginShutdownReq{}); err != nil { //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
		w.mu.Unlock()
		return err
	}
	w.draining = true
	processID := w.processID
	appID := w.appID
	refs := w.activeTaskRefsLocked()
	w.notifyDrainedLocked()
	drained := w.drainedCh
	regIdle := w.registrationIdleLocked()
	w.mu.Unlock()

	// Drain admission is serialized with registration admission; finish any
	// registration admitted before drain before publishing shutdown events.
	if regIdle != nil {
		select {
		case <-regIdle:
		case <-forceCtx.Done():
			return forceCtx.Err()
		}
	}

	requested := registry.WorkerShutdownEvent{
		EventID:     uuid.NewString(),
		Kind:        registry.WorkerEventShutdownRequested,
		ProcessID:   processID,
		AppID:       appID,
		ActiveTasks: refs,
		Timestamp:   w.shutdownTimestamp(),
	}
	if err := w.publishShutdownWithRetry(forceCtx, requested); err != nil {
		return err
	}
	select {
	case <-drained:
	case <-forceCtx.Done():
		return forceCtx.Err()
	}
	completed := registry.WorkerShutdownEvent{
		EventID:     uuid.NewString(),
		Kind:        registry.WorkerEventShutdownCompleted,
		ProcessID:   processID,
		AppID:       appID,
		ActiveTasks: refs,
		Timestamp:   w.shutdownTimestamp(),
	}
	return w.publishShutdownWithRetry(forceCtx, completed)
}

func (w *TaskWorker) publishShutdownWithRetry(forceCtx context.Context, event registry.WorkerShutdownEvent) error {
	if w.opts.ShutdownPublisher == nil {
		return nil
	}
	backoff := shutdownPublishInitialBackoff
	for {
		pubCtx, cancel := context.WithCancel(forceCtx)
		err := w.opts.ShutdownPublisher.PublishShutdownEvent(pubCtx, event)
		cancel()
		if err == nil {
			return nil
		}
		if forceCtx.Err() != nil {
			return forceCtx.Err()
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-forceCtx.Done():
			timer.Stop()
			return forceCtx.Err()
		}
		backoff = min(backoff*2, shutdownPublishMaxBackoff)
	}
}

func (w *TaskWorker) heartbeatOnce(ctx context.Context) error {
	resp, err := w.opts.Registry.Heartbeat(ctx, &registry.HeartbeatReq{
		ProcessID:   w.ProcessID(),
		ActiveTasks: w.ActiveTasks(),
		Devices:     w.snapshotDevices(),
	})
	if err != nil {
		return err
	}
	if err := w.applyHeartbeatResponse(ctx, resp); err != nil {
		return err
	}
	if !w.executorSetChanged() {
		return nil
	}
	_, err = w.registerProcess(ctx, true)
	return err
}

func (w *TaskWorker) applyHeartbeatResponse(ctx context.Context, resp *registry.HeartbeatResp) error {
	if resp == nil {
		return nil
	}
	if resp.EmergencyStop {
		w.mu.Lock()
		alreadyActive := w.estopActive
		freshGeneration := resp.EmergencyStopGeneration > w.estopGeneration
		if resp.EmergencyStopGeneration > w.estopGeneration {
			w.estopGeneration = resp.EmergencyStopGeneration
		}
		w.estopActive = true
		w.mu.Unlock()
		if !alreadyActive || freshGeneration {
			w.EmergencyStop(ctx, EmergencyStopReq{
				Reason:     resp.EmergencyStopReason,
				Generation: resp.EmergencyStopGeneration,
			})
		}
	} else {
		w.mu.Lock()
		// A heartbeat produced before a newer E-Stop command must never clear the fence; only a
		// resume generation at or after the observed E-Stop generation clears it.
		if resp.EmergencyStopGeneration >= w.estopGeneration {
			w.estopActive = false
			w.estopGeneration = resp.EmergencyStopGeneration
			w.estopAck = emergencyStopAckCache{}
		}
		w.mu.Unlock()
	}
	if resp.FenceRequired || resp.Status == registry.StatusDead {
		return w.selfFence(ctx, resp.Taints, resp.TaintsKnown)
	}
	if resp.TaintsKnown {
		w.mu.Lock()
		w.taints = append([]string(nil), resp.Taints...)
		w.mu.Unlock()
	}
	return nil
}

func (w *TaskWorker) executorSetChanged() bool {
	current := w.executors.SupportedExecutors()
	w.mu.Lock()
	defer w.mu.Unlock()
	return !slices.Equal(current, w.advertisedExecutors)
}

func (w *TaskWorker) closeExecutors() {
	w.closeExecOnce.Do(func() {
		if w.opts.VersionedExecutors != nil {
			w.opts.VersionedExecutors.CloseAll()
		}
		closer, ok := w.executors.(executor.ExecutorCloser)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), executorCloseTimeout)
		defer cancel()
		_ = closer.Close(ctx)
	})
}

func (w *TaskWorker) selfFence(ctx context.Context, authoritativeTaints []string, known bool) error {
	newID := uuid.NewString()
	w.mu.Lock()
	resp, err := w.stateMachine.OnSelfFenceRotate(context.Background(), &domain.SelfFenceRotateReq{NewProcessID: newID}) //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
	if err != nil || resp == nil || resp.Outcome != domain.RotateApplied {
		w.mu.Unlock()
		return err
	}
	oldID := w.processID
	w.processID = newID
	oldEpochCancel := w.epochCancel
	w.epochCtx, w.epochCancel = context.WithCancel(w.runCtx)
	snaps := make([]handleStopSnapshot, 0, len(w.active))
	for _, act := range w.active {
		act.fenced = true
		snaps = append(snaps, handleStopSnapshot{
			act:       act,
			proxy:     act.proxy,
			reserving: act.phase == domain.PhaseReserving,
		})
	}
	clear(w.active)
	w.notifyDrainedLocked()
	if known {
		w.taints = append([]string(nil), authoritativeTaints...)
	}
	w.mu.Unlock()

	// Everything below runs strictly outside w.mu using local snapshots only.
	if oldEpochCancel != nil {
		oldEpochCancel()
	}
	for _, snap := range snaps {
		if snap.proxy != nil {
			_ = snap.proxy.Revoke()
		}
		snap.act.cancel()
		snap.act.cancelInteracts()
		if snap.reserving {
			snap.act.closeDone()
		}
	}
	if w.opts.OnProcessIDChanged != nil {
		w.opts.OnProcessIDChanged(oldID, newID)
	}
	// Serialize the registration decision with drain admission under w.mu: a
	// drain that began during cleanup or the identity-change callback wins and
	// suppresses registering the rotated identity.
	_, err = w.registerProcess(ctx, true)
	return err
}

func (w *TaskWorker) markStopping() {
	w.mu.Lock()
	w.stopping = true
	w.mu.Unlock()
}

// stopActive marks every in-flight task aborted before settling its running
// workerstate entry, so both Start and Stop shutdown paths retain the
// interrupted 409 pause handoff rather than letting an accepted checkpoint
// settle as successful.
func (w *TaskWorker) stopActive() {
	w.mu.Lock()
	w.stopping = true
	snaps := make([]handleStopSnapshot, 0, len(w.active))
	for _, act := range w.active {
		act.aborted = true
		if w.stateMachine != nil {
			_, _ = w.stateMachine.OnRequestAbort(context.Background(), &domain.ControlReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
				ProcessID:  act.assign.ProcessID,
				LeaseID:    act.assign.LeaseID,
				TaskID:     act.assign.TaskID,
				Generation: act.assign.Generation,
				Attempt:    act.assign.Attempt,
			})
		}
		// RESERVING entries are released through OnRollbackReserve by their
		// launch path; only RUNNING entries are settled here (generated
		// OnSettleActive adjusts the slot/ActiveCount maps for phase 2 only).
		if w.stateMachine != nil && act.phase == domain.PhaseRunning {
			_, _ = w.stateMachine.OnSettleActive(context.Background(), &domain.SettleActiveReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
				ProcessID:          act.assign.ProcessID,
				Key:                act.key,
				MarkFenced:         act.fenced,
				SuppressCompletion: true,
			})
		}
		snaps = append(snaps, handleStopSnapshot{
			act:       act,
			proxy:     act.proxy,
			reserving: act.phase == domain.PhaseReserving,
		})
	}
	w.mu.Unlock()
	for _, snap := range snaps {
		if snap.proxy != nil {
			_ = snap.proxy.Revoke()
		}
		snap.act.cancel()
		snap.act.cancelInteracts()
		if snap.reserving {
			snap.act.closeDone()
		}
	}
}

// snapshotDevices returns a deep copy of the latest GPU inventory so callers
// can never mutate or race the cache.
func (w *TaskWorker) snapshotDevices() []sched.NodeDeviceGroup {
	w.mu.Lock()
	defer w.mu.Unlock()
	return devicehealth.Clone(w.devices)
}

func (w *TaskWorker) setDevices(devices []sched.NodeDeviceGroup) {
	w.mu.Lock()
	w.devices = devicehealth.Clone(devices)
	w.mu.Unlock()
}

func (w *TaskWorker) deviceHealthLoop(ctx context.Context) {
	ticker := time.NewTicker(w.opts.DeviceHealthInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stopCh:
			return
		case <-ticker.C:
			w.refreshDeviceHealth(ctx)
		}
	}
}

func (w *TaskWorker) refreshDeviceHealth(ctx context.Context) {
	probe := w.opts.DeviceProbe
	if probe == nil {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, DefaultDeviceProbeTimeout)
	defer cancel()
	reported, err := probe(probeCtx)
	if err != nil {
		if len(reported) == 0 {
			return
		}
		w.setDevices(overlayDeviceHealth(w.snapshotDevices(), reported))
		if w.opts.Warnf != nil {
			w.opts.Warnf("GPU health probe degraded, applying the devices it could report: %v", err)
		}
		return
	}
	w.setDevices(reported)
}

func overlayDeviceHealth(cached, reported []sched.NodeDeviceGroup) []sched.NodeDeviceGroup {
	if len(cached) == 0 {
		return devicehealth.Clone(reported)
	}
	return devicehealth.OverlayHealth(cached, reported)
}
