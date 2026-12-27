package registry

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	daprclient "github.com/dapr/go-sdk/client"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	registrydomain "github.com/lonegunmanb/sofa/nib/actor/registry/domain"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
)

// registryEffects carries the transient boundaries of one actor instance: the
// probe handoff, the dead-notice notifier, the reminder scheduler and the relay
// publisher. Every method runs OUTSIDE the turn mutex, and none of them can
// mutate persisted state directly.
type registryEffects struct {
	actor          *ProcessRegistryActor
	clientProvider func() daprclient.Client

	prober            regtypes.Prober
	deadNotifier      regtypes.DeadNotifier
	reminderScheduler regtypes.ReminderScheduler
	relayPublisher    relay.Publisher
	probeDispatcher   func([]regtypes.ProbeTargetSnapshot)

	// eventPublisher publishes the best-effort worker lifecycle events of this
	// instance. A nil publisher keeps every event local: the drain and taint
	// bookkeeping is still durable, only the notification is dropped.
	eventPublisher  regtypes.WorkerEventPublisher
	eventPubSubName string
	eventTopic      string

	clock func() time.Time
	nowFn func() time.Time

	heartbeatInterval time.Duration
	suspectTimeout    time.Duration
	probeInterval     time.Duration
	deadThreshold     int
	pingTimeout       time.Duration
	reminderName      string
	schedulerAlg      wontonsched.ScoringStrategy

	baseContext func() context.Context

	reminderMu      sync.Mutex
	reminderEnsured bool

	// eventMu guards the events a committed turn staged for publication. The turn
	// itself only appends here; the actual publish happens in AfterCommit, after
	// the turn mutex is released, so a slow bus can never block placement.
	eventMu       sync.Mutex
	pendingEvents []regtypes.WorkerLifecycleEvent
}

// IsActorEffects marks the type as the transient boundary of the actor.
func (e *registryEffects) IsActorEffects() {}

func (e *registryEffects) ctx() context.Context {
	if e == nil {
		return context.Background()
	}
	if e.baseContext != nil {
		if ctx := e.baseContext(); ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

// now returns the scheduler clock, preferring the explicit Now hook for
// deterministic tests.
func (e *registryEffects) now() time.Time {
	if e == nil {
		return time.Time{}
	}
	if e.nowFn != nil {
		return e.nowFn()
	}
	if e.clock != nil {
		return e.clock()
	}
	return time.Now().UTC()
}

func (e *registryEffects) actorID() string {
	if e == nil || e.actor == nil {
		return ""
	}
	return e.actor.ID()
}

// SchedulerAlg exposes the normalized placement strategy.
func (e *registryEffects) SchedulerAlg() wontonsched.ScoringStrategy {
	if e == nil {
		return regtypes.DefaultSchedulerAlg
	}
	return registrydomain.NormalizeSchedulerAlg(e.schedulerAlg)
}

// ensureReminder arms the periodic probe reminder exactly once per actor
// instance. A sidecar rejection is swallowed: the next activation retries.
func (e *registryEffects) ensureReminder(ctx context.Context, a *ProcessRegistryActor) {
	if e == nil || e.reminderScheduler == nil || a == nil {
		return
	}
	actorID := a.ID()
	if actorID == "" {
		return
	}
	e.reminderMu.Lock()
	already := e.reminderEnsured
	e.reminderEnsured = true
	e.reminderMu.Unlock()
	if already {
		return
	}
	period := e.livenessReminderInterval()
	if ctx == nil {
		ctx = e.ctx()
	}
	if err := e.reminderScheduler.EnsureProbeReminder(ctx, ActorType, actorID, e.reminderName, period, period); err != nil {
		// Re-arm on the next activation: an unarmed reminder only delays the
		// sweep, it never corrupts state.
		e.reminderMu.Lock()
		e.reminderEnsured = false
		e.reminderMu.Unlock()
	}
}

// dispatchProbes hands the SUSPECT snapshot collected by the sweep to the
// configured boundary. The async dispatcher owns its own pings; the legacy
// synchronous Prober is pinged here and its outcomes are fenced back through
// ReportProbeResults, exactly like the pre-codegen actor.
func (e *registryEffects) dispatchProbes(ctx context.Context, a *ProcessRegistryActor) {
	if e == nil || a == nil {
		return
	}
	if ctx == nil {
		ctx = e.ctx()
	}
	_, dom, err := a.snapshot(ctx)
	if err != nil {
		return
	}
	targets := dom.ProbeTargets
	if len(targets) == 0 {
		return
	}
	sorted := cloneProbeTargets(targets)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ProcessID < sorted[j].ProcessID })

	if e.probeDispatcher != nil {
		// Called after the sweep turn released the turn mutex so the network ping
		// never holds the cluster-wide singleton lock.
		e.probeDispatcher(sorted)
		return
	}
	if e.prober == nil {
		return
	}
	results := make([]regtypes.ProbeResultItem, 0, len(sorted))
	for _, target := range sorted {
		pingCtx, cancel := context.WithTimeout(ctx, e.pingTimeout)
		pingErr := e.prober.Ping(pingCtx, target.AppID, target.ProcessID)
		cancel()
		item := regtypes.ProbeResultItem{
			ProcessID:           target.ProcessID,
			ProbeNonce:          target.ProbeNonce,
			SnapshotHeartbeated: target.SnapshotHeartbeated,
			Healthy:             pingErr == nil,
		}
		if pingErr != nil {
			item.ErrorMessage = pingErr.Error()
		}
		results = append(results, item)
	}
	_, _ = a.ReportProbeResults(ctx, &regtypes.ReportProbeResultsReq{Results: results})
}

// transformOutgoing fills the head of the outbox from the durable dead notice it
// names, so a retried row always carries the authoritative payload while the
// row the producer persisted stays byte-identical.
func (e *registryEffects) transformOutgoing(_ RegistryCtrl, dom RegistryDomain, env protocol.OutboxEnvelope) protocol.OutboxEnvelope {
	if env.Boundary != protocol.BoundaryRegistryToOwner {
		return env
	}
	if len(env.Payload) > 0 {
		return env
	}
	notice, ok := dom.DeadNotice(env.CorrelationID)
	if !ok {
		return env
	}
	raw, err := json.Marshal(notice.Notice)
	if err != nil {
		return env
	}
	env.Payload = raw
	if env.SenderActorType == "" || env.SenderActorType == noneValue {
		env.SenderActorType = ActorType
	}
	if env.SenderActorID == "" || env.SenderActorID == noneValue {
		env.SenderActorID = e.actorID()
	}
	if env.TargetActorType == "" || env.TargetActorType == noneValue {
		env.TargetActorType = notice.OwnerActorType
	}
	if env.TargetActorID == "" || env.TargetActorID == noneValue {
		env.TargetActorID = notice.OwnerActorID
	}
	if env.TargetMethod == "" {
		env.TargetMethod = "OnWorkerDead"
	}
	return env
}

// deliverOutbox is the in-process loopback used when no relay publisher is
// configured. It runs outside the turn mutex, so it never holds up another turn
// while the owner actor answers.
func (e *registryEffects) deliverOutbox(ctx context.Context, env protocol.OutboxEnvelope) protocol.AckVerdict {
	if e == nil || e.deadNotifier == nil || len(env.Payload) == 0 {
		return protocol.AckRetryableError
	}
	var notice regtypes.WorkerDeadNotification
	if err := json.Unmarshal(env.Payload, &notice); err != nil {
		return protocol.AckRetryableError
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	err := e.deadNotifier.NotifyWorkerDead(stepCtx, env.TargetActorType, env.TargetActorID, notice)
	cancel()
	if err != nil {
		return protocol.AckRetryableError
	}
	return protocol.AckAccepted
}

// stageWorkerEvents appends the lifecycle events of the turn that is currently
// committing. It runs under the turn mutex, so the order of the staged events is
// exactly the order the domain produced them.
func (e *registryEffects) stageWorkerEvents(events []regtypes.WorkerLifecycleEvent) {
	if e == nil || len(events) == 0 {
		return
	}
	e.eventMu.Lock()
	defer e.eventMu.Unlock()
	e.pendingEvents = append(e.pendingEvents, events...)
}

// takeWorkerEvents atomically claims the staged events, so a hook that runs
// twice for the same commit can never republish a payload.
func (e *registryEffects) takeWorkerEvents() []regtypes.WorkerLifecycleEvent {
	if e == nil {
		return nil
	}
	e.eventMu.Lock()
	defer e.eventMu.Unlock()
	events := e.pendingEvents
	e.pendingEvents = nil
	return events
}

// publishWorkerEvents is the post-commit hook of this actor: it drains the staged
// events and hands each one to the publisher. It runs outside the turn mutex and
// a publisher error is intentionally swallowed, because the turn it describes is
// already durable and a lifecycle notification is never worth a rollback.
func (e *registryEffects) publishWorkerEvents(ctx context.Context) {
	if e == nil {
		return
	}
	events := e.takeWorkerEvents()
	if len(events) == 0 {
		return
	}
	publisher := e.eventPublisher
	if publisher == nil {
		return
	}
	if ctx == nil {
		ctx = e.ctx()
	}
	for _, event := range events {
		_ = publisher.PublishWorkerEvent(ctx, e.workerEventsPubSubName(), e.workerEventsTopic(), event)
	}
}

// workerEventsPubSubName is the Dapr pubsub component the lifecycle events are
// published to.
func (e *registryEffects) workerEventsPubSubName() string {
	if e == nil || e.eventPubSubName == "" {
		return daprhost.PubSubComponentName
	}
	return e.eventPubSubName
}

// workerEventsTopic is the topic of the lifecycle event stream.
func (e *registryEffects) workerEventsTopic() string {
	if e == nil || e.eventTopic == "" {
		return regtypes.DefaultWorkerEventsTopic
	}
	return e.eventTopic
}

// cloneProbeTargets deep-copies the SUSPECT snapshot handed out of the turn.
func cloneProbeTargets(in []regtypes.ProbeTargetSnapshot) []regtypes.ProbeTargetSnapshot {
	out := make([]regtypes.ProbeTargetSnapshot, len(in))
	copy(out, in)
	return out
}

// ---------------------------------------------------------------------------
// Dapr adapters
// ---------------------------------------------------------------------------

// daprProber pings a worker's "ping" endpoint through Service Invocation.
type daprProber struct {
	clientProvider func() daprclient.Client
}

func (p *daprProber) Ping(ctx context.Context, appID, processID string) error {
	c := p.clientProvider()
	if c == nil {
		return errors.New("registry: dapr client unavailable for probe")
	}
	payload, err := json.Marshal(regtypes.PingRequest{ProcessID: processID})
	if err != nil {
		return err
	}
	// Worker processes expose "ping" on their Dapr app endpoint; the process id is
	// carried both in the path and in the body so a worker can self-identify.
	out, err := c.InvokeMethodWithContent(ctx, appID, "ping", "POST", &daprclient.DataContent{Data: payload, ContentType: "application/json"})
	if err != nil {
		return err
	}
	var resp regtypes.PingResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return err
	}
	if !resp.OK || resp.ProcessID != processID {
		return errors.New("registry: ping mismatch from " + appID)
	}
	return nil
}

// daprDeadNotifier delivers an OnWorkerDead notice to the owning actor.
type daprDeadNotifier struct {
	clientProvider func() daprclient.Client
}

func (n *daprDeadNotifier) NotifyWorkerDead(ctx context.Context, ownerActorType, ownerActorID string, notice regtypes.WorkerDeadNotification) error {
	c := n.clientProvider()
	if c == nil {
		return errors.New("registry: dapr client unavailable for OnWorkerDead")
	}
	if ownerActorType == "" || ownerActorID == "" {
		return nil
	}
	data, err := json.Marshal(notice)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	asyncCtx := context.WithoutCancel(ctx)
	// OnWorkerDead calls back into ProcessRegistryActor.ClaimSlot and Dapr
	// reentrancy is off, so the invocation must not run on the caller's turn.
	go func() {
		for attempt := 0; attempt < 5; attempt++ {
			callCtx, cancel := context.WithTimeout(asyncCtx, 15*time.Second)
			_, callErr := c.InvokeActor(callCtx, &daprclient.InvokeActorRequest{
				ActorType: ownerActorType,
				ActorID:   ownerActorID,
				Method:    "OnWorkerDead",
				Data:      data,
			})
			cancel()
			if callErr == nil {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
	return nil
}

// daprReminderScheduler registers the durable probe reminder.
type daprReminderScheduler struct {
	clientProvider func() daprclient.Client
}

func (s *daprReminderScheduler) EnsureProbeReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	c := s.clientProvider()
	if c == nil {
		return errors.New("registry: dapr client unavailable for reminder registration")
	}
	return c.RegisterActorReminder(ctx, &daprclient.RegisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
		DueTime:   dueTime.String(),
		Period:    period.String(),
	})
}

// RegistryLogic is the hand-written decision boundary of the generated actor.
// Every mutation delegates the real bookkeeping to the pure domain package and
// then maps the domain verdict onto the generated outcome enum, which is what
// makes the TLA+ model and production share one semantics.
type RegistryLogic struct {
	policy            RegistryPolicy
	now               func() int64
	heartbeatInterval time.Duration
	// effects is the transient boundary of the actor instance this logic serves.
	// A specification without effects generates no `fx` field on the actor
	// struct, so the hand-written logic is where per-instance boundaries live.
	effects *registryEffects
}

// NewRegistryLogicWithOptions returns logic with an injected policy and clock so
// tests stay deterministic.
func NewRegistryLogicWithOptions(pol RegistryPolicy, now func() int64) *RegistryLogic {
	if now == nil {
		now = func() int64 { return time.Now().UnixNano() }
	}
	return &RegistryLogic{
		policy:            pol.Normalized(),
		now:               now,
		heartbeatInterval: regtypes.DefaultHeartbeatInterval,
	}
}

// SetHeartbeatInterval advertises the negotiated heartbeat cadence back to every
// registering worker. Non-positive values keep the legacy default.
func (l *RegistryLogic) SetHeartbeatInterval(d time.Duration) {
	if l == nil {
		return
	}
	if d > 0 {
		l.heartbeatInterval = d
		return
	}
	l.heartbeatInterval = regtypes.DefaultHeartbeatInterval
}

func (l *RegistryLogic) clock() time.Time {
	if l == nil || l.now == nil {
		return time.Time{}
	}
	return time.Unix(0, l.now())
}

// projectWorkerBatch completes the single-worker model projection for batch
// sweeps and probe reports, including simultaneous crashes and archives.
// Registration can also supply initial taints without an UpdateTaints turn.
func projectWorkerBatch(_ context.Context, env *actorrt.PersistedEnvelope[RegistryCtrl, RegistryDomain]) error {
	ctrl, dom := &env.Control, &env.Domain
	// Generated turns already own a clone of each control map. Update those
	// maps in place and rebuild both ordered sets once if membership changed.
	changed := false
	for pid := range ctrl.WorkerStatus {
		if _, present := dom.Processes[pid]; !present {
			delete(ctrl.WorkerStatus, pid)
			delete(ctrl.WorkerSlots, pid)
			delete(ctrl.WorkerMaxSlots, pid)
			delete(ctrl.WorkerTainted, pid)
			delete(ctrl.WorkerShuttingDown, pid)
			changed = true
		}
	}
	for pid := range ctrl.ProbeNonce {
		if _, present := dom.Processes[pid]; !present {
			delete(ctrl.ProbeNonce, pid)
		}
	}
	for pid, proc := range dom.Processes {
		projectWorkerTaints(ctrl, pid, proc)
		if ctrl.WorkerStatus[pid] != string(proc.Status) {
			if ctrl.WorkerStatus == nil {
				ctrl.WorkerStatus = make(map[string]string, len(dom.Processes))
			}
			ctrl.WorkerStatus[pid] = string(proc.Status)
			changed = true
		}
		if ctrl.WorkerSlots[pid] != proc.ActiveSlots {
			if ctrl.WorkerSlots == nil {
				ctrl.WorkerSlots = make(map[string]int)
			}
			ctrl.WorkerSlots[pid] = proc.ActiveSlots
		}
	}
	if changed {
		rebuildWorkerSets(ctrl)
	}
	for key, pid := range ctrl.ClaimWorker {
		if dom.Processes[pid].Status == regtypes.StatusDead {
			delete(ctrl.ClaimWorker, key)
			delete(ctrl.ClaimHeld, key)
		}
	}
	return nil
}

func rebuildWorkerSets(ctrl *RegistryCtrl) {
	ctrl.ReadyWorkers = ctrl.ReadyWorkers[:0]
	ctrl.SuspectWorkers = ctrl.SuspectWorkers[:0]
	for pid, status := range ctrl.WorkerStatus {
		switch regtypes.ProcessStatus(status) {
		case regtypes.StatusHealthy:
			ctrl.ReadyWorkers = append(ctrl.ReadyWorkers, pid)
		case regtypes.StatusSuspect:
			ctrl.SuspectWorkers = append(ctrl.SuspectWorkers, pid)
		}
	}
	slices.Sort(ctrl.ReadyWorkers)
	slices.Sort(ctrl.SuspectWorkers)
}

func projectWorkerTaints(ctrl *RegistryCtrl, pid string, proc regtypes.ProcessRecord) {
	if len(proc.Taints) != 0 {
		if ctrl.WorkerTainted == nil {
			ctrl.WorkerTainted = make(map[string]bool)
		}
		ctrl.WorkerTainted[pid] = true
	} else {
		delete(ctrl.WorkerTainted, pid)
	}
	if proc.Status != regtypes.StatusDead && slices.Contains(proc.Taints, regtypes.TaintShuttingDown) {
		if ctrl.WorkerShuttingDown == nil {
			ctrl.WorkerShuttingDown = make(map[string]bool)
		}
		ctrl.WorkerShuttingDown[pid] = true
	} else {
		delete(ctrl.WorkerShuttingDown, pid)
	}
}
