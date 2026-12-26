// Package relay transports cross-actor outbox envelopes and wake signals without
// holding the sending actor's Dapr turn lock.
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/protocol"
)

const (
	// DefaultPubSubName is the Dapr pubsub component that carries relay topics.
	DefaultPubSubName = "sofa-pubsub"
	// DefaultInMemoryWorkers is the in-process relay worker pool size. It is large
	// enough that one slow target cannot head-of-line block unrelated actors.
	DefaultInMemoryWorkers = 16

	inMemoryQueueCapacity = 1024
	defaultInboxCapacity  = 4096
	deletedRunStatus      = "DELETED"
	// wakeMaxRunsPerSlot bounds one busy period to the initial run plus exactly
	// one coalesced rerun; later arrivals continue on a fresh slot.
	wakeMaxRunsPerSlot = 2
)

var (
	// ErrBusClosed is returned when publishing through a closed InMemoryBus.
	ErrBusClosed = errors.New("relay: bus is closed")
	// ErrNilInvoker is returned when no ActorInvoker was configured.
	ErrNilInvoker = errors.New("relay: actor invoker is required")
	// ErrPublishTimeout is returned when local queue admission exceeds the bound.
	ErrPublishTimeout = errors.New("relay: publish timed out")
)

// Publisher is injected into sending actors. Implementations MUST bound latency and
// never block the caller on target execution.
type Publisher interface {
	PublishOutbox(ctx context.Context, env protocol.OutboxEnvelope) error
	PublishWake(ctx context.Context, wake protocol.WakeEnvelope) error
}

// RelayPublisher is the design-document alias for Publisher.
type RelayPublisher = Publisher

// ActorInvoker abstracts Dapr InvokeActor and in-memory actor routing.
type ActorInvoker interface {
	InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error)
}

// VerdictClassifier translates a raw target response plus the invoke error into a
// protocol.AckVerdict.
type VerdictClassifier func(
	boundary protocol.HandoffBoundary,
	rawResp []byte,
	invokeErr error,
) protocol.AckVerdict

// OutboxDispatcher delivers one outbox envelope and settles the sender when the
// verdict is terminal.
type OutboxDispatcher interface {
	DispatchOutbox(ctx context.Context, env protocol.OutboxEnvelope) (retry bool, err error)
}

// LocalOutboxDispatcher is the design-document alias for OutboxDispatcher.
type LocalOutboxDispatcher = OutboxDispatcher

// WakeHandler runs one coalesced wake turn on a target actor.
type WakeHandler interface {
	HandleWake(ctx context.Context, wake protocol.WakeEnvelope) (retry bool, err error)
}

// RetryWaitFunc waits for d or until ctx is done. Tests inject a fake clock.
type RetryWaitFunc func(ctx context.Context, d time.Duration) error

// EventPublisher is the Dapr client subset the relay publishes through.
type EventPublisher interface {
	PublishEvent(
		ctx context.Context,
		pubsubName, topic string,
		data any,
		opts ...daprclient.PublishEventOption,
	) error
}

var terminalErrorCodes = map[string]struct{}{
	"NOT_FOUND":                 {},
	"STALE_EPOCH":               {},
	"INVALID_INPUT":             {},
	"INVALID_DECISION":          {},
	"PROTECTED_SOURCE_BRANCH":   {},
	"BRANCH_OWNERSHIP_CONFLICT": {},
	"INVALID_BASE_SHA":          {},
}

type genericAckProbe struct {
	Accepted     *bool  `json:"accepted"`
	OK           *bool  `json:"ok"`
	Handled      *bool  `json:"handled"`
	Duplicate    bool   `json:"duplicate"`
	StaleEpoch   bool   `json:"stale_epoch"`
	IgnoredStale bool   `json:"ignored_stale"`
	RunStatus    string `json:"run_status"`
	ErrorCode    string `json:"error_code"`
}

// DefaultClassifyVerdict classifies every known target response. Stale/deleted
// outcomes and deterministic terminal error codes are evaluated first, so a poison
// pill is acknowledged and dropped instead of being re-delivered forever.
func DefaultClassifyVerdict(
	boundary protocol.HandoffBoundary,
	rawResp []byte,
	invokeErr error,
) protocol.AckVerdict {
	if invokeErr != nil {
		if isUnhostedActorError(invokeErr) {
			return protocol.AckStaleOrDeleted
		}
		return protocol.AckRetryableError
	}

	var probe genericAckProbe
	if err := json.Unmarshal(rawResp, &probe); err != nil {
		return protocol.AckRetryableError
	}

	if probe.StaleEpoch || probe.IgnoredStale || probe.RunStatus == deletedRunStatus {
		return protocol.AckStaleOrDeleted
	}
	if _, terminal := terminalErrorCodes[probe.ErrorCode]; terminal {
		return protocol.AckStaleOrDeleted
	}
	if probe.Duplicate {
		return protocol.AckDuplicateNoOp
	}
	if probe.Accepted != nil && *probe.Accepted {
		return protocol.AckAccepted
	}
	if probe.OK != nil && *probe.OK {
		return protocol.AckAccepted
	}
	if boundary == protocol.BoundaryRegistryToOwner && probe.Handled != nil {
		// OnWorkerDead is settled whether or not the node still owns the lease.
		return protocol.AckAccepted
	}
	return protocol.AckRetryableError
}

type wakeState struct {
	running bool
	rerun   bool
	runs    int
	reason  string
}

// RelayBus is the transport-agnostic core shared by the Dapr and in-memory buses.
// It owns the bus lifecycle context that all wake attempts derive from.
type RelayBus struct {
	invoker   ActorInvoker
	classify  VerdictClassifier
	retryWait RetryWaitFunc

	baseCtx context.Context
	cancel  context.CancelFunc

	mu    sync.Mutex
	wakes map[string]*wakeState

	// afterWakeSettleCheck is an unexported test seam invoked during settlement,
	// after the rerun check and before the slot is released, so tests can drive
	// the completion window deterministically. Production code never sets it.
	afterWakeSettleCheck func()
}

// RelayBusOption configures the transport-agnostic relay core.
type RelayBusOption func(*RelayBus)

// WithClassifier overrides the deterministic verdict classifier.
func WithClassifier(classifier VerdictClassifier) RelayBusOption {
	return func(bus *RelayBus) {
		if classifier != nil {
			bus.classify = classifier
		}
	}
}

// WithRetryWait overrides the retry-period wait (tests inject a fake clock).
func WithRetryWait(wait RetryWaitFunc) RelayBusOption {
	return func(bus *RelayBus) {
		if wait != nil {
			bus.retryWait = wait
		}
	}
}

// NewRelayBus builds a relay core bound to invoker.
func NewRelayBus(invoker ActorInvoker, opts ...RelayBusOption) (*RelayBus, error) {
	if invoker == nil {
		return nil, ErrNilInvoker
	}

	baseCtx, cancel := context.WithCancel(context.Background())
	bus := &RelayBus{
		invoker:   invoker,
		classify:  DefaultClassifyVerdict,
		retryWait: sleepContext,
		baseCtx:   baseCtx,
		cancel:    cancel,
		wakes:     make(map[string]*wakeState),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(bus)
		}
	}
	return bus, nil
}

// Shutdown stops all future wake reruns. In-flight invocations finish with their
// own 30s budget.
func (b *RelayBus) Shutdown() {
	if b == nil || b.cancel == nil {
		return
	}
	b.cancel()
}

// DispatchOutbox delivers one envelope and settles the sender outbox through the
// sender's AckOutbox method when the verdict table authorizes clearing the item.
// A retryable failure reports retry=true after honoring DefaultOutboxRetryPeriod.
func (b *RelayBus) DispatchOutbox(
	ctx context.Context,
	env protocol.OutboxEnvelope,
) (bool, error) {
	return b.dispatchOutbox(ctx, env, true)
}

func isNonDaprActorTarget(targetActorType string) bool {
	return strings.Contains(targetActorType, ".")
}

func isUnhostedActorError(err error) bool {
	if err == nil {
		return false
	}
	if status.Code(err) == codes.Unimplemented {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "ERR_ACTOR_INSTANCE_MISSING") ||
		strings.Contains(msg, "did not find address for actor") ||
		(strings.Contains(msg, "actor type") && strings.Contains(msg, "not registered"))
}

func (b *RelayBus) dispatchOutbox(
	ctx context.Context,
	env protocol.OutboxEnvelope,
	honorRetry bool,
) (bool, error) {
	if b == nil || b.invoker == nil {
		return false, ErrNilInvoker
	}
	if !validOutboxEnvelope(env) {
		slog.Warn("relay: dropping invalid outbox envelope",
			"message_id", env.MessageID,
			"boundary", env.Boundary,
			"sender_actor_type", env.SenderActorType,
			"sender_actor_id", env.SenderActorID,
			"target_actor_type", env.TargetActorType,
			"target_actor_id", env.TargetActorID,
			"target_method", env.TargetMethod,
		)
		return false, nil
	}

	verdict := b.invokeOutboxTarget(ctx, env)
	directive := protocol.LookupOutboxTransition(
		env.Boundary,
		protocol.OutboxPendingAck,
		verdict,
	)
	if directive.ClearOutboxItem && env.SenderActorType != "" && env.SenderActorID != "" {
		if err := b.settleOutbox(ctx, env, verdict); err != nil {
			slog.Warn("relay: failed to settle outbox",
				"message_id", env.MessageID,
				"sender_actor_type", env.SenderActorType,
				"sender_actor_id", env.SenderActorID,
				"verdict", verdict,
				"err", err,
			)
		}
	}

	if verdict != protocol.AckRetryableError || !honorRetry {
		return false, nil
	}
	// Pace transient retries instead of spinning; the sender reminder owns cadence.
	_ = b.retryWait(context.WithoutCancel(ctx), protocol.DefaultOutboxRetryPeriod)
	return true, nil
}

func (b *RelayBus) invokeOutboxTarget(ctx context.Context, env protocol.OutboxEnvelope) protocol.AckVerdict {
	if isNonDaprActorTarget(env.TargetActorType) {
		slog.Warn("relay: settling outbox targeting non-Dapr actor type",
			"message_id", env.MessageID,
			"boundary", env.Boundary,
			"sender_actor_type", env.SenderActorType,
			"sender_actor_id", env.SenderActorID,
			"target_actor_type", env.TargetActorType,
			"target_actor_id", env.TargetActorID,
			"target_method", env.TargetMethod,
		)
		return protocol.AckStaleOrDeleted
	}
	// Target intake methods are pure reducers: a fast, caller-detached 5s bound.
	stepCtx, cancel := protocol.NewStepContext(
		context.WithoutCancel(ctx),
		protocol.DefaultFastActorRPCTimeout,
	)
	defer cancel()
	rawResp, invokeErr := b.invoker.InvokeActor(
		stepCtx,
		env.TargetActorType,
		env.TargetActorID,
		env.TargetMethod,
		env.Payload,
	)
	verdict := b.classify(env.Boundary, rawResp, invokeErr)
	if invokeErr != nil {
		slog.Warn("relay: outbox target invoke failed",
			"message_id", env.MessageID,
			"boundary", env.Boundary,
			"target_actor_type", env.TargetActorType,
			"target_actor_id", env.TargetActorID,
			"target_method", env.TargetMethod,
			"verdict", verdict,
			"err", invokeErr,
		)
	} else if verdict == protocol.AckRetryableError {
		slog.Warn("relay: outbox target returned retryable verdict",
			"message_id", env.MessageID,
			"boundary", env.Boundary,
			"target_actor_type", env.TargetActorType,
			"target_actor_id", env.TargetActorID,
			"target_method", env.TargetMethod,
			"verdict", verdict,
		)
	}
	return verdict
}

func (b *RelayBus) settleOutbox(
	ctx context.Context,
	env protocol.OutboxEnvelope,
	verdict protocol.AckVerdict,
) error {
	body, err := json.Marshal(protocol.AckOutboxReq{MessageID: env.MessageID, Verdict: verdict})
	if err != nil {
		return fmt.Errorf("relay: encode ack outbox: %w", err)
	}

	ackCtx, cancel := protocol.NewStepContext(
		context.WithoutCancel(ctx),
		protocol.DefaultFastActorRPCTimeout,
	)
	defer cancel()
	if _, err := b.invoker.InvokeActor(
		ackCtx,
		env.SenderActorType,
		env.SenderActorID,
		"AckOutbox",
		body,
	); err != nil {
		return fmt.Errorf("relay: settle outbox %q: %w", env.MessageID, err)
	}
	return nil
}

// HandleWake runs one coalesced wake turn. Concurrent calls for the same target
// return immediately and collapse into at most one rerun of the in-flight run.
func (b *RelayBus) HandleWake(
	ctx context.Context,
	wake protocol.WakeEnvelope,
) (bool, error) {
	if b == nil || b.invoker == nil {
		return false, ErrNilInvoker
	}
	if !validWakeEnvelope(wake) {
		return false, nil
	}

	body, err := json.Marshal(wake)
	if err != nil {
		return false, nil //nolint:nilerr // malformed wake envelopes are dropped deliberately
	}

	key := wakeKey(wake)
	state := b.acquireWake(key, wake.Reason)
	if state == nil {
		return false, nil
	}

	for {
		// The wake outlives message delivery, so it never derives from ctx.
		callCtx, cancel := context.WithTimeout(b.baseCtx, protocol.DefaultStepRPCTimeout)
		_, _ = b.invoker.InvokeActor(
			callCtx,
			wake.TargetActorType,
			wake.TargetActorID,
			wake.TargetMethod,
			body,
		)
		cancel()

		next := b.settleWake(key, state)
		if next == nil {
			return false, nil
		}
		state = next
	}
}

// acquireWake elects the single runner for key. A caller that arrives while a run
// is in flight requests exactly one rerun and returns nil.
func (b *RelayBus) acquireWake(key, reason string) *wakeState {
	b.mu.Lock()
	defer b.mu.Unlock()

	if state, ok := b.wakes[key]; ok && state.running {
		state.rerun = true
		if reason != "" {
			state.reason = reason
		}
		return nil
	}
	state := &wakeState{running: true, reason: reason}
	b.wakes[key] = state
	return state
}

// settleWake completes one attempt and returns the state that owns the next
// attempt, or nil when the slot was released. A busy period runs the target at
// most wakeMaxRunsPerSlot times (initial run plus one permitted rerun); a wake
// that arrives during the rerun is handed off to a brand-new slot under the same
// mutex, so the busy period stays bounded without ever dropping a wake.
func (b *RelayBus) settleWake(key string, state *wakeState) *wakeState {
	var consumed bool
	func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		state.runs++
		consumed = state.rerun && b.baseCtx.Err() == nil && state.runs < wakeMaxRunsPerSlot
		if consumed {
			state.rerun = false
		}
	}()
	if consumed {
		return state
	}

	if hook := b.afterWakeSettleCheck; hook != nil {
		hook()
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if !state.rerun || b.baseCtx.Err() != nil {
		b.releaseWakeLocked(key, state)
		return nil
	}
	state.rerun = false
	if state.runs < wakeMaxRunsPerSlot {
		return state
	}

	// Budget exhausted: transfer the pending wake to a fresh single-flight cycle.
	b.releaseWakeLocked(key, state)
	next := &wakeState{running: true, reason: state.reason}
	b.wakes[key] = next
	return next
}

// releaseWakeLocked frees the slot, guarding against erasing a newer cycle.
func (b *RelayBus) releaseWakeLocked(key string, state *wakeState) {
	if b.wakes[key] == state {
		delete(b.wakes, key)
	}
}

// DaprRelayBus publishes relay envelopes to Dapr PubSub and exposes the matching
// common.TopicEventHandler entry points.
type DaprRelayBus struct {
	*RelayBus

	pubsub         string
	clientProvider func() EventPublisher
	inbox          *deliveryInbox
	outbox         *outboxInbox
}

// deliveryInbox is a bounded FIFO set of recently seen CloudEvent delivery keys.
// It makes Dapr Pub/Sub redelivery (including Redis Streams) a safe no-op without
// retaining unbounded memory.
type deliveryInbox struct {
	mu       sync.Mutex
	capacity int
	seen     map[string]struct{}
	order    []string
	next     int
}

const maxInboxCapacity = 1 << 20

func newDeliveryInbox(capacity int) *deliveryInbox {
	if capacity <= 0 {
		capacity = defaultInboxCapacity
	}
	capacity = min(capacity, maxInboxCapacity)
	return &deliveryInbox{
		capacity: capacity,
		seen:     make(map[string]struct{}, capacity),
		order:    make([]string, 0, capacity),
	}
}

// markSeen records key and reports whether it was newly seen. Empty keys are
// never deduplicated. Once capacity is reached the oldest key is evicted.
func (i *deliveryInbox) markSeen(key string) bool {
	if i == nil || key == "" {
		return true
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, exists := i.seen[key]; exists {
		return false
	}
	if len(i.order) < i.capacity {
		i.order = append(i.order, key)
	} else {
		delete(i.seen, i.order[i.next])
		i.order[i.next] = key
		i.next = (i.next + 1) % i.capacity
	}
	i.seen[key] = struct{}{}
	return true
}

// NewDaprRelayBus builds a Dapr-backed relay bus. A nil clientProvider keeps
// direct-mode operation as a best-effort no-op publish.
func NewDaprRelayBus(
	clientProvider func() EventPublisher,
	invoker ActorInvoker,
	opts ...RelayBusOption,
) (*DaprRelayBus, error) {
	core, err := NewRelayBus(invoker, opts...)
	if err != nil {
		return nil, err
	}
	return &DaprRelayBus{
		RelayBus:       core,
		pubsub:         DefaultPubSubName,
		clientProvider: clientProvider,
		inbox:          newDeliveryInbox(defaultInboxCapacity),
		outbox:         newOutboxInbox(defaultInboxCapacity),
	}, nil
}

// PublishOutbox publishes env to TopicActorBus within DefaultRelayPublishTimeout.
func (b *DaprRelayBus) PublishOutbox(ctx context.Context, env protocol.OutboxEnvelope) error {
	return b.publish(ctx, protocol.TopicActorBus, env)
}

// PublishWake publishes wake to TopicActorWake within DefaultRelayPublishTimeout.
func (b *DaprRelayBus) PublishWake(ctx context.Context, wake protocol.WakeEnvelope) error {
	return b.publish(ctx, protocol.TopicActorWake, wake)
}

func (b *DaprRelayBus) publish(ctx context.Context, topic string, data any) error {
	if b == nil || b.clientProvider == nil {
		return nil
	}
	client := b.clientProvider()
	if client == nil {
		return nil
	}

	// Publishing inside a hot turn must not inherit the turn's cancellation.
	pubCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		protocol.DefaultRelayPublishTimeout,
	)
	defer cancel()
	return client.PublishEvent(pubCtx, b.pubsub, topic, data)
}

// HandleOutboxEvent consumes TopicActorBus. It always acknowledges to Dapr: the
// sender's outbox reminder owns deterministic retry pacing, so retrying here
// would turn pubsub.in-memory redelivery into a busy loop.
func (b *DaprRelayBus) HandleOutboxEvent(
	ctx context.Context,
	event *common.TopicEvent,
) (bool, error) {
	if b == nil || event == nil {
		return false, nil
	}

	var env protocol.OutboxEnvelope
	if err := event.Struct(&env); err != nil {
		slog.Warn("relay: failed to decode outbox event",
			"event_id", event.ID,
			"topic", event.Topic,
			"err", err,
		)
		return false, nil // malformed outbox deliveries are dropped deliberately
	}
	b.deliverOutboxEvent(ctx, env)
	return false, nil
}

func (b *DaprRelayBus) deliverOutboxEvent(ctx context.Context, env protocol.OutboxEnvelope) {
	if b == nil {
		return
	}
	if !validOutboxEnvelope(env) {
		slog.Warn("relay: dropping invalid outbox event",
			"message_id", env.MessageID,
			"boundary", env.Boundary,
			"sender_actor_type", env.SenderActorType,
			"sender_actor_id", env.SenderActorID,
			"target_actor_type", env.TargetActorType,
			"target_actor_id", env.TargetActorID,
			"target_method", env.TargetMethod,
		)
		return
	}
	key := outboxInboxKey(env)
	claim := b.outbox.claim(key)
	switch claim.decision {
	case outboxInboxSettleOnly:
		b.retryOutboxSettlement(ctx, key, env, claim.verdict)
	case outboxInboxDispatch:
		b.dispatchOutboxWithSettlement(ctx, key, env)
	}
}

func (b *DaprRelayBus) dispatchOutboxWithSettlement(
	ctx context.Context,
	key string,
	env protocol.OutboxEnvelope,
) {
	verdict := b.invokeOutboxTarget(ctx, env)
	directive := protocol.LookupOutboxTransition(
		env.Boundary,
		protocol.OutboxPendingAck,
		verdict,
	)
	if !directive.ClearOutboxItem {
		b.outbox.release(key)
		return
	}
	if env.SenderActorType == "" || env.SenderActorID == "" {
		b.outbox.markSettled(key)
		return
	}
	if err := b.settleOutbox(ctx, env, verdict); err != nil {
		slog.Warn("relay: failed to settle outbox",
			"message_id", env.MessageID,
			"sender_actor_type", env.SenderActorType,
			"sender_actor_id", env.SenderActorID,
			"verdict", verdict,
			"err", err,
		)
		b.outbox.markAccepted(key, verdict)
		return
	}
	b.outbox.markSettled(key)
}

func (b *DaprRelayBus) retryOutboxSettlement(
	ctx context.Context,
	key string,
	env protocol.OutboxEnvelope,
	verdict protocol.AckVerdict,
) {
	if err := b.settleOutbox(ctx, env, verdict); err != nil {
		slog.Warn("relay: failed to retry outbox settlement",
			"message_id", env.MessageID,
			"sender_actor_type", env.SenderActorType,
			"sender_actor_id", env.SenderActorID,
			"verdict", verdict,
			"err", err,
		)
		b.outbox.markAccepted(key, verdict)
		return
	}
	b.outbox.markSettled(key)
}

// HandleWakeEvent consumes TopicActorWake.
func (b *DaprRelayBus) HandleWakeEvent(
	ctx context.Context,
	event *common.TopicEvent,
) (bool, error) {
	if b == nil || event == nil {
		return false, nil
	}

	var wake protocol.WakeEnvelope
	if err := event.Struct(&wake); err != nil {
		slog.Warn("relay: failed to decode wake event",
			"event_id", event.ID,
			"topic", event.Topic,
			"err", err,
		)
		return false, nil // malformed wake deliveries are dropped deliberately
	}
	if !b.inbox.markSeen(wakeInboxKey(event)) {
		return false, nil
	}
	_, _ = b.HandleWake(ctx, wake)
	return false, nil
}

func outboxInboxKey(env protocol.OutboxEnvelope) string {
	msgID := strings.TrimSpace(env.MessageID)
	if msgID == "" {
		return ""
	}
	return strings.TrimSpace(env.SenderActorType) + "\x00" +
		strings.TrimSpace(env.SenderActorID) + "\x00" + msgID
}

func wakeInboxKey(event *common.TopicEvent) string {
	if id := strings.TrimSpace(event.ID); id != "" {
		return "wake:" + id
	}
	return ""
}

var (
	_ Publisher                = (*DaprRelayBus)(nil)
	_ WakeHandler              = (*RelayBus)(nil)
	_ common.TopicEventHandler = (*DaprRelayBus)(nil).HandleOutboxEvent
)

type inMemoryJob struct {
	outbox *protocol.OutboxEnvelope
	wake   *protocol.WakeEnvelope
}

type inMemoryConfig struct {
	workers        int
	publishTimeout time.Duration
}

// InMemoryBusOption configures the in-process relay bus.
type InMemoryBusOption func(*inMemoryConfig)

// WithWorkers overrides the worker pool size (tests may shrink it).
func WithWorkers(workers int) InMemoryBusOption {
	return func(cfg *inMemoryConfig) {
		if workers > 0 {
			cfg.workers = workers
		}
	}
}

// WithPublishTimeout overrides the queue-admission bound (tests shorten it).
func WithPublishTimeout(timeout time.Duration) InMemoryBusOption {
	return func(cfg *inMemoryConfig) {
		if timeout > 0 {
			cfg.publishTimeout = timeout
		}
	}
}

// InMemoryBus is the local/test transport. A worker pool drains queued outbox and
// wake jobs so one slow target cannot head-of-line block unrelated actors.
type InMemoryBus struct {
	*RelayBus

	queue          chan inMemoryJob
	stop           chan struct{}
	quit           chan struct{}
	closeOnce      sync.Once
	closed         atomic.Bool
	publishTimeout time.Duration

	pendingMu sync.Mutex
	pending   int
	cond      *sync.Cond

	wg sync.WaitGroup
}

// NewInMemoryBus builds a local relay bus. A nil invoker is an error, never a panic.
func NewInMemoryBus(invoker ActorInvoker, opts ...InMemoryBusOption) (*InMemoryBus, error) {
	cfg := inMemoryConfig{
		workers:        DefaultInMemoryWorkers,
		publishTimeout: protocol.DefaultRelayPublishTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	core, err := NewRelayBus(invoker)
	if err != nil {
		return nil, err
	}

	bus := &InMemoryBus{
		RelayBus:       core,
		queue:          make(chan inMemoryJob, inMemoryQueueCapacity),
		stop:           make(chan struct{}),
		quit:           make(chan struct{}),
		publishTimeout: cfg.publishTimeout,
	}
	bus.cond = sync.NewCond(&bus.pendingMu)

	bus.wg.Add(cfg.workers)
	for range cfg.workers {
		go bus.run()
	}
	return bus, nil
}

// PublishOutbox enqueues one outbox delivery.
func (b *InMemoryBus) PublishOutbox(ctx context.Context, env protocol.OutboxEnvelope) error {
	return b.enqueue(ctx, inMemoryJob{outbox: &env})
}

// PublishWake enqueues one wake delivery.
func (b *InMemoryBus) PublishWake(ctx context.Context, wake protocol.WakeEnvelope) error {
	return b.enqueue(ctx, inMemoryJob{wake: &wake})
}

func (b *InMemoryBus) enqueue(ctx context.Context, job inMemoryJob) error {
	if b == nil {
		return ErrBusClosed
	}

	// Admission is detached from the caller: a hot turn may already be cancelled
	// while the envelope still has to be delivered, and it must never block the
	// turn beyond the publish bound.
	admissionCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		b.publishTimeout,
	)
	defer cancel()

	b.pendingMu.Lock()
	if b.closed.Load() {
		b.pendingMu.Unlock()
		return ErrBusClosed
	}
	b.pending++
	b.pendingMu.Unlock()

	select {
	case b.queue <- job:
		return nil
	case <-b.stop:
		b.jobDone()
		return ErrBusClosed
	case <-admissionCtx.Done():
		b.jobDone()
		return ErrPublishTimeout
	}
}

func (b *InMemoryBus) run() {
	defer b.wg.Done()

	for {
		select {
		case job := <-b.queue:
			b.execute(job)
		case <-b.quit:
			return
		}
	}
}

func (b *InMemoryBus) execute(job inMemoryJob) {
	defer b.jobDone()

	ctx := context.Background()
	switch {
	case job.outbox != nil:
		_, _ = b.dispatchOutbox(ctx, *job.outbox, true)
	case job.wake != nil:
		_, _ = b.HandleWake(ctx, *job.wake)
	}
}

func (b *InMemoryBus) jobDone() {
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()

	b.pending--
	if b.pending <= 0 {
		b.cond.Broadcast()
	}
}

// Pending reports the number of queued or executing jobs.
func (b *InMemoryBus) Pending() int {
	if b == nil {
		return 0
	}
	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	return b.pending
}

// WaitIdle blocks until every queued job has been executed. No sleep-polling.
func (b *InMemoryBus) WaitIdle(ctx context.Context) error {
	if b == nil {
		return ErrBusClosed
	}

	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			b.pendingMu.Lock()
			b.cond.Broadcast()
			b.pendingMu.Unlock()
		case <-stopWatch:
		}
	}()

	b.pendingMu.Lock()
	defer b.pendingMu.Unlock()
	for b.pending > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.cond.Wait()
	}
	return nil
}

// Close drains queued jobs, stops the worker pool, and releases the lifecycle
// context. Publishing after Close returns ErrBusClosed.
func (b *InMemoryBus) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		// Publishing the closed flag under pendingMu makes the "closed" check and
		// the pending increment atomic with respect to Close, so no producer can
		// enqueue work after the drain below has observed pending == 0.
		b.pendingMu.Lock()
		b.closed.Store(true)
		b.pendingMu.Unlock()

		// Unblock every admission blocked on a full queue.
		close(b.stop)

		b.pendingMu.Lock()
		for b.pending > 0 {
			b.cond.Wait()
		}
		b.pendingMu.Unlock()

		close(b.quit)
		b.Shutdown()
		b.wg.Wait()
	})
}

type turnLock struct {
	sem  chan struct{}
	refs int
}

type turnLockedInvoker struct {
	inner ActorInvoker
	mu    sync.Mutex
	turns map[string]*turnLock
}

// NewTurnLockedInvoker wraps inner with non-reentrant per-actor serialization,
// reproducing the Dapr turn lock in unit tests. Re-entering the same actor from
// inside its own handler is not supported (it would deadlock, exactly like Dapr).
func NewTurnLockedInvoker(inner ActorInvoker) ActorInvoker {
	return &turnLockedInvoker{
		inner: inner,
		turns: make(map[string]*turnLock),
	}
}

func (i *turnLockedInvoker) InvokeActor(
	ctx context.Context,
	actorType, actorID, method string,
	payload []byte,
) ([]byte, error) {
	if i.inner == nil {
		return nil, ErrNilInvoker
	}

	key := actorType + "\x00" + actorID
	lock := i.acquireTurn(key)

	select {
	case lock.sem <- struct{}{}:
	case <-ctx.Done():
		i.releaseTurn(key, lock)
		return nil, ctx.Err()
	}

	defer func() {
		<-lock.sem
		i.releaseTurn(key, lock)
	}()
	return i.inner.InvokeActor(ctx, actorType, actorID, method, payload)
}

func (i *turnLockedInvoker) acquireTurn(key string) *turnLock {
	i.mu.Lock()
	defer i.mu.Unlock()

	lock, ok := i.turns[key]
	if !ok {
		lock = &turnLock{sem: make(chan struct{}, 1)}
		i.turns[key] = lock
	}
	lock.refs++
	return lock
}

func (i *turnLockedInvoker) releaseTurn(key string, lock *turnLock) {
	i.mu.Lock()
	defer i.mu.Unlock()

	lock.refs--
	if lock.refs <= 0 {
		// No holder and no waiter remain, so the entry can never be orphaned.
		delete(i.turns, key)
	}
}

func validOutboxEnvelope(env protocol.OutboxEnvelope) bool {
	return strings.TrimSpace(env.MessageID) != "" &&
		strings.TrimSpace(env.TargetActorType) != "" &&
		strings.TrimSpace(env.TargetActorID) != "" &&
		strings.TrimSpace(env.TargetMethod) != ""
}

func validWakeEnvelope(wake protocol.WakeEnvelope) bool {
	return strings.TrimSpace(wake.TargetActorType) != "" &&
		strings.TrimSpace(wake.TargetActorID) != "" &&
		strings.TrimSpace(wake.TargetMethod) != ""
}

func wakeKey(wake protocol.WakeEnvelope) string {
	return wake.TargetActorType + "\x00" + wake.TargetActorID + "\x00" + wake.TargetMethod
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
