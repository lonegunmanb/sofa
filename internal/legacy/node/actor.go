package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/session"
)

const nodeStateKey = "node_actor_v1"

type registeredBranchEntry struct {
	RepoURL string `json:"repo_url"`
	Branch  string `json:"branch"`
	BaseSHA string `json:"base_sha"`
	Epoch   uint64 `json:"epoch"`
}

// maxPreviousBaselineCheckpoints bounds the read-only previous-baseline history kept on a node.
const maxPreviousBaselineCheckpoints = 5

type persistedNodeState struct {
	RunID        string     `json:"run_id,omitempty"`
	NodeAddr     string     `json:"node_addr,omitempty"`
	CurrentEpoch uint64     `json:"current_epoch"`
	Status       NodeStatus `json:"status"`
	ManualPaused bool       `json:"manual_paused,omitempty"`
	// PausePending records that a cooperative pause request reached a RUNNING node which has not
	// handed in yet. It deliberately does not set ManualPaused, so a pausing session keeps its
	// lease, checkpoint and blob-URL rights until the worker reports nibexecutor.StatusPaused.
	PausePending bool   `json:"pause_pending,omitempty"`
	LeaseID      string `json:"lease_id,omitempty"`
	LeaseKey     string `json:"lease_key,omitempty"`
	// ClaimSeq distinguishes successive acquisitions of the same run/node/epoch. A
	// release always retires its ClaimKey; an explicit StartNode rejection therefore
	// retries with ClaimSeq+1 instead of replaying the tombstoned key.
	ClaimSeq uint64 `json:"claim_seq,omitempty"`
	// ClaimIssuedForKey and ClaimIssuedAt bind the registry's immutable first
	// issuance to one acquisition key. They are persisted before ClaimSlot
	// leaves the actor, so a dropped RPC, actor restart, or reminder retry of the
	// same key reuses the original deadline instead of extending it.
	ClaimIssuedForKey string    `json:"claim_issued_for_key,omitempty"`
	ClaimIssuedAt     time.Time `json:"claim_issued_at,omitempty"`
	WorkerProcessID   string    `json:"worker_process_id,omitempty"`
	WorkerAppID       string    `json:"worker_app_id,omitempty"`
	// LastRerunSequence is the monotonic RunActor reset sequence already applied. It makes a
	// response-losing retry idempotent without changing the legacy zero-sequence reset behavior.
	LastRerunSequence uint64 `json:"last_rerun_sequence,omitempty"`
	// PendingRerunCleanup preserves the external worker/slot effects of a sequenced reset until
	// the reset turn finishes them. A replay can finish the cleanup without advancing the epoch.
	PendingRerunCleanup *pendingRerunCleanup `json:"pending_rerun_cleanup,omitempty"`
	// AllocatedDevices records the device IDs the registry scheduler granted for the active
	// lease, so the dispatch payload and post-mortem state agree on what was assigned.
	AllocatedDevices []string      `json:"allocated_devices,omitempty"`
	Dispatch         *DispatchSpec `json:"dispatch,omitempty"`
	// MigrationStartSHA is the deterministic baseline-migration start R1 bound for
	// MigrationStartEpoch. The binding is first-writer-wins and only valid for that exact epoch, so a
	// later epoch is unbound without an explicit reset. Empty means no migration start is bound.
	MigrationStartSHA   string                        `json:"migration_start_sha,omitempty"`
	MigrationStartEpoch uint64                        `json:"migration_start_epoch,omitempty"`
	NextCheckpointSeq   uint64                        `json:"next_checkpoint_seq"`
	Checkpoints         []checkpoint.CheckpointRecord `json:"checkpoints,omitempty"`
	// PreviousBaselineCheckpoints preserves the completion checkpoints of the baseline a rework
	// replaced. They are never resumed automatically; the worker may inspect them read-only through
	// the previous-epoch reference. The slice is bounded so repeated reworks cannot grow node state
	// without limit.
	PreviousBaselineCheckpoints  []checkpoint.CheckpointRecord    `json:"previous_baseline_checkpoints,omitempty"`
	RegisteredCheckpointBranches map[string]registeredBranchEntry `json:"registered_checkpoint_branches,omitempty"`
	RegisteredWorkBranches       map[string]registeredBranchEntry `json:"registered_work_branches,omitempty"`
	PendingInterjections         []session.HumanInterjection      `json:"pending_interjections,omitempty"`
	InterjectionLog              []InterjectionRecord             `json:"interjection_log,omitempty"`
	QCLedgerSnapshot             []byte                           `json:"qc_ledger_snapshot,omitempty"`
	DecisionCards                []DecisionCard                   `json:"decision_cards,omitempty"`
	Outcome                      *nibexecutor.NodeOutcome         `json:"outcome,omitempty"`
	LastError                    string                           `json:"last_error,omitempty"`
	PendingEventAcks             []NodeEventNotification          `json:"pending_event_acks,omitempty"`
	// PendingBranchRegs is the durable, FIFO branch-registration outbox of slice 108b. A row is
	// appended and persisted inside the registration turn and only removed once the RunActor has
	// accepted it, so a crash can never lose a branch the node already created.
	PendingBranchRegs          []RegisterManagedBranchReq  `json:"pending_branch_regs,omitempty"`
	AfterSteps                 []AfterStepRecord           `json:"after_steps,omitempty"`
	NextTimelineSeq            uint64                      `json:"next_timeline_seq,omitempty"`
	Conversation               []session.ConversationEntry `json:"conversation,omitempty"`
	PendingUnrepliedHumanCount int                         `json:"pending_unreplied_human_count,omitempty"`
	ReusedFrom                 *ReusedNodeOrigin           `json:"reused_from,omitempty"`
	// PendingReleaseKeys keeps registry claim keys whose release kept failing, so a cancelled
	// queued node is retried on the next sweep instead of silently holding capacity to TTL.
	PendingReleaseKeys []string `json:"pending_release_keys,omitempty"`
	// PendingArbitrationDirective is the human duo_review ruling that must reach the next epoch.
	// It is cleared on a new human pause, any terminal status, rerun and rework, and survives
	// OnWorkerDead so a crashed retry replays the same human decision.
	PendingArbitrationDirective *nibexecutor.ArbitrationResumeDirective `json:"pending_arbitration_directive,omitempty"`
	// ArbitrationCompleted records that the single duo_review arbitration already ran for this node.
	ArbitrationCompleted bool `json:"arbitration_completed,omitempty"`
}

type pendingRerunCleanup struct {
	Sequence       uint64                  `json:"sequence"`
	NeedAbort      bool                    `json:"need_abort,omitempty"`
	AbortAppID     string                  `json:"abort_app_id,omitempty"`
	AbortRequest   daemon.AbortNodeRequest `json:"abort_request,omitempty"`
	ReleaseLeaseID string                  `json:"release_lease,omitempty"`
	ReleaseKey     string                  `json:"release_key,omitempty"`
}

func defaultNodeState(actorID string) persistedNodeState {
	runID, nodeAddr, _ := DecodeNodeActorID(actorID)
	return persistedNodeState{
		RunID:                        runID,
		NodeAddr:                     nodeAddr,
		CurrentEpoch:                 1,
		Status:                       StatusPending,
		NextCheckpointSeq:            1,
		RegisteredCheckpointBranches: make(map[string]registeredBranchEntry),
		RegisteredWorkBranches:       make(map[string]registeredBranchEntry),
	}
}

func (s *persistedNodeState) ensureDefaults(actorID string) {
	if s.CurrentEpoch == 0 {
		s.CurrentEpoch = 1
	}
	if s.Status == "" {
		s.Status = StatusPending
	}
	if next := highestCheckpointSeq(s) + 1; s.NextCheckpointSeq < next {
		s.NextCheckpointSeq = next
	}
	if s.RunID == "" || s.NodeAddr == "" {
		if runID, nodeAddr, err := DecodeNodeActorID(actorID); err == nil {
			if s.RunID == "" {
				s.RunID = runID
			}
			if s.NodeAddr == "" {
				s.NodeAddr = nodeAddr
			}
		}
	}
	if s.RegisteredCheckpointBranches == nil {
		s.RegisteredCheckpointBranches = make(map[string]registeredBranchEntry)
	}
	if s.RegisteredWorkBranches == nil {
		s.RegisteredWorkBranches = make(map[string]registeredBranchEntry)
	}
	// A legacy state file predates TimelineSeq, so the next position must be repaired from the
	// highest persisted value instead of restarting at 1 and re-using a sequence number.
	if highest := highestTimelineSeq(s); s.NextTimelineSeq <= highest {
		s.NextTimelineSeq = highest + 1
	}
}

// highestTimelineSeq returns the largest TimelineSeq already persisted in checkpoints or the
// board conversation.
func highestTimelineSeq(s *persistedNodeState) uint64 {
	var highest uint64
	for _, records := range [][]checkpoint.CheckpointRecord{s.Checkpoints, s.PreviousBaselineCheckpoints} {
		for i := range records {
			if records[i].TimelineSeq > highest {
				highest = records[i].TimelineSeq
			}
		}
	}
	for i := range s.Conversation {
		if s.Conversation[i].TimelineSeq > highest {
			highest = s.Conversation[i].TimelineSeq
		}
	}
	return highest
}

// highestCheckpointSeq returns the largest checkpoint Seq persisted in either the current or the
// previous-baseline slice, so a rework can never reuse an object-store key.
func highestCheckpointSeq(s *persistedNodeState) uint64 {
	var highest uint64
	for _, records := range [][]checkpoint.CheckpointRecord{s.Checkpoints, s.PreviousBaselineCheckpoints} {
		for i := range records {
			if records[i].Seq > highest {
				highest = records[i].Seq
			}
		}
	}
	return highest
}

// appendPreviousBaselineCheckpointsLocked appends moved records, deduplicates by Seq, keeps the
// slice in ascending Seq order and trims the oldest entries beyond the bounded history.
func appendPreviousBaselineCheckpointsLocked(state *persistedNodeState, moved []checkpoint.CheckpointRecord) {
	if len(moved) == 0 {
		return
	}
	merged := make([]checkpoint.CheckpointRecord, 0, len(state.PreviousBaselineCheckpoints)+len(moved))
	merged = append(merged, state.PreviousBaselineCheckpoints...)
	merged = append(merged, moved...)
	seen := make(map[uint64]struct{}, len(merged))
	deduped := merged[:0]
	for i := range merged {
		if _, ok := seen[merged[i].Seq]; ok {
			continue
		}
		seen[merged[i].Seq] = struct{}{}
		deduped = append(deduped, merged[i].Clone())
	}
	slices.SortFunc(deduped, func(a, b checkpoint.CheckpointRecord) int {
		return int(a.Seq) - int(b.Seq)
	})
	if len(deduped) > maxPreviousBaselineCheckpoints {
		deduped = deduped[len(deduped)-maxPreviousBaselineCheckpoints:]
	}
	state.PreviousBaselineCheckpoints = deduped
}

// clearMigrationBindingLocked drops the epoch-scoped migration start. Epoch scoping already makes
// an old binding invisible, but clearing it on rework/reset keeps the persisted document honest and
// guarantees a rerun can never resurrect a superseded R1.
func clearMigrationBindingLocked(state *persistedNodeState) {
	state.MigrationStartSHA = ""
	state.MigrationStartEpoch = 0
}

func (s persistedNodeState) clone() persistedNodeState {
	out := s
	out.Dispatch = cloneDispatchSpec(s.Dispatch)
	out.Checkpoints = cloneCheckpointRecords(s.Checkpoints)
	out.PreviousBaselineCheckpoints = cloneCheckpointRecords(s.PreviousBaselineCheckpoints)
	out.RegisteredCheckpointBranches = maps.Clone(s.RegisteredCheckpointBranches)
	out.RegisteredWorkBranches = maps.Clone(s.RegisteredWorkBranches)
	out.PendingInterjections = slices.Clone(s.PendingInterjections)
	out.InterjectionLog = cloneInterjectionLog(s.InterjectionLog)
	out.QCLedgerSnapshot = append([]byte(nil), s.QCLedgerSnapshot...)
	out.DecisionCards = cloneDecisionCards(s.DecisionCards)
	out.Outcome = cloneNodeOutcome(s.Outcome)
	out.PendingEventAcks = cloneNodeEventNotifications(s.PendingEventAcks)
	out.PendingBranchRegs = slices.Clone(s.PendingBranchRegs)
	out.ReusedFrom = cloneReusedNodeOrigin(s.ReusedFrom)
	out.PendingArbitrationDirective = cloneArbitrationDirective(s.PendingArbitrationDirective)
	return out
}

func cloneReusedNodeOrigin(in *ReusedNodeOrigin) *ReusedNodeOrigin {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

// Options configures a NodeActor's external boundaries, clocks, and retry cadence.
type Options struct {
	ClientProvider    func() daprclient.Client
	ConfigResolver    ConfigResolver
	SlotManager       SlotManager
	WorkerDispatcher  WorkerDispatcher
	RunNotifier       RunNotifier
	ReminderScheduler ReminderScheduler
	BlobStore         blob.Store
	Clock             func() time.Time
	SlotRetryInterval time.Duration
	ReminderName      string
	// RelayPublisher enables the asynchronous outbox/wake path (slice 108). It is the ONLY switch:
	// leaving it nil keeps the synchronous legacy and Dapr reminder paths untouched.
	RelayPublisher relay.Publisher
	// Hooks is the sofa-side validation seam (slice 187). Nil falls back to a no-op.
	Hooks NodeHooks
	// Domain is the sofa-side domain seam (slice 187). Nil falls back to a no-op.
	Domain NodeDomain
}

// NodeActor is the authoritative Dapr Actor state machine for a single static or dynamic_worker node.
type NodeActor struct {
	actor.ServerImplBaseCtx

	mu                sync.Mutex
	clientProvider    func() daprclient.Client
	configResolver    ConfigResolver
	slotManager       SlotManager
	workerDispatcher  WorkerDispatcher
	runNotifier       RunNotifier
	reminderScheduler ReminderScheduler
	blobStore         blob.Store
	clock             func() time.Time
	slotRetryInterval time.Duration
	reminderName      string
	relayPublisher    relay.Publisher
	hooks             NodeHooks
	domain            NodeDomain
}

// NewNodeActor constructs a NodeActor with defaults and optional test/Dapr boundary overrides.
func NewNodeActor(opts Options) *NodeActor {
	interval := opts.SlotRetryInterval
	if interval <= 0 {
		interval = DefaultSlotRetryInterval
	}
	remName := strings.TrimSpace(opts.ReminderName)
	if remName == "" {
		remName = DefaultSlotRetryReminderName
	}
	clock := opts.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}

	a := &NodeActor{
		clientProvider:    opts.ClientProvider,
		configResolver:    opts.ConfigResolver,
		slotManager:       opts.SlotManager,
		workerDispatcher:  opts.WorkerDispatcher,
		runNotifier:       opts.RunNotifier,
		reminderScheduler: opts.ReminderScheduler,
		blobStore:         opts.BlobStore,
		clock:             clock,
		slotRetryInterval: interval,
		reminderName:      remName,
		relayPublisher:    opts.RelayPublisher,
		hooks:             opts.Hooks,
		domain:            opts.Domain,
	}
	if a.hooks == nil {
		a.hooks = NoopNodeHooks{}
	}
	if a.domain == nil {
		a.domain = NoopNodeDomain{}
	}
	if opts.ClientProvider != nil {
		if a.configResolver == nil {
			a.configResolver = &daprConfigResolver{clientProvider: opts.ClientProvider}
		}
		if a.slotManager == nil {
			a.slotManager = &daprSlotManager{clientProvider: opts.ClientProvider}
		}
		if a.workerDispatcher == nil {
			a.workerDispatcher = &daprWorkerDispatcher{clientProvider: opts.ClientProvider}
		}
		if a.runNotifier == nil {
			a.runNotifier = &daprRunNotifier{clientProvider: opts.ClientProvider}
		}
		if a.reminderScheduler == nil {
			a.reminderScheduler = &daprReminderScheduler{clientProvider: opts.ClientProvider}
		}
	}
	return a
}

func (a *NodeActor) ensureEventAckReminder(ctx context.Context, dueTime time.Duration) {
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	if remSched == nil || actorID == "" {
		return
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	_ = remSched.RegisterSlotRetryReminder(
		stepCtx,
		ActorType,
		actorID,
		DefaultEventAckReminderName,
		dueTime,
		protocol.DefaultOutboxRetryPeriod,
	)
}

func (a *NodeActor) unregisterEventAckReminder(ctx context.Context) {
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	if remSched == nil || actorID == "" {
		return
	}
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	_ = remSched.UnregisterSlotRetryReminder(stepCtx, ActorType, actorID, DefaultEventAckReminderName)
}

// deliverPendingNodeEvents hands the outbox head to the transport. With a relay publisher the
// publish is a non-blocking hand-off; without one it keeps the legacy synchronous delivery and the
// Dapr reminder-only path untouched.
func (a *NodeActor) deliverPendingNodeEvents(ctx context.Context) {
	if a.relayPublisher != nil {
		a.publishPendingNodeEventsAsync(ctx)
		return
	}
	if a.clientProvider != nil {
		a.mu.Lock()
		state, err := a.loadStateLocked(ctx)
		hasPending := err == nil && (!isNodeOutboxEmpty(&state))
		a.mu.Unlock()
		if hasPending {
			a.ensureEventAckReminder(ctx, protocol.DefaultRelayWakeDelay)
		}
		return
	}
	a.flushPendingNodeEventAcks(ctx)
}

// publishPendingNodeEventsAsync republishes the current outbox head exactly once and returns
// immediately. The ack-driven AckOutbox relay advances the head, so a single worker turn can never
// spin through the whole outbox.
func (a *NodeActor) publishPendingNodeEventsAsync(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	pub := a.relayPublisher
	if pub == nil {
		return
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		// A transient read failure says nothing about the durable outbox, and this reminder is the
		// only thing that republishes a pending head in async mode. Keep it armed so the row is
		// retried instead of being stranded behind a silent disarm.
		a.mu.Unlock()
		return
	}
	if isNodeOutboxEmpty(&state) {
		// Only a successful read of an actually empty outbox may retire the retry.
		a.mu.Unlock()
		a.unregisterEventAckReminder(ctx)
		return
	}
	// Head of line: a branch registration must reach the RunActor before the node event that
	// describes the state it produced, otherwise the event could be reduced against a ledger that
	// does not know the branch yet.
	var (
		envelope protocol.OutboxEnvelope
		built    bool
	)
	senderID := a.effectiveActorID()
	if len(state.PendingBranchRegs) > 0 {
		envelope, built = branchOutboxEnvelope(state.PendingBranchRegs[0], senderID, a.clock())
	} else {
		envelope, built = nodeEventOutboxEnvelope(cloneNodeEventNotification(state.PendingEventAcks[0]), senderID)
	}
	a.mu.Unlock()
	if !built {
		return
	}

	a.ensureEventAckReminder(ctx, protocol.DefaultOutboxRetryPeriod)
	_ = pub.PublishOutbox(ctx, envelope)
}

// branchOutboxEnvelope builds the RelayBus envelope of one durable branch registration.
func branchOutboxEnvelope(req RegisterManagedBranchReq, senderID string, createdAt time.Time) (protocol.OutboxEnvelope, bool) {
	payload, err := json.Marshal(req)
	if err != nil {
		return protocol.OutboxEnvelope{}, false
	}
	if senderID == "" {
		senderID, _ = EncodeNodeActorID(req.RunID, req.NodeAddr)
	}
	return protocol.OutboxEnvelope{
		MessageID:       BranchOutboxMessageID(req),
		Boundary:        protocol.BoundaryNodeToRun,
		SenderActorType: ActorType,
		SenderActorID:   senderID,
		TargetActorType: "RunActor",
		TargetActorID:   req.RunID,
		TargetMethod:    "RegisterManagedBranch",
		Payload:         payload,
		CreatedAt:       createdAt,
	}, true
}

// nodeEventOutboxEnvelope builds the RelayBus envelope of one durable node state event.
func nodeEventOutboxEnvelope(head NodeEventNotification, senderID string) (protocol.OutboxEnvelope, bool) {
	payload, err := json.Marshal(head)
	if err != nil {
		return protocol.OutboxEnvelope{}, false
	}
	if senderID == "" {
		senderID, _ = EncodeNodeActorID(head.RunID, head.NodeAddr)
	}
	return protocol.OutboxEnvelope{
		MessageID:       NodeOutboxMessageID(head),
		Boundary:        protocol.BoundaryNodeToRun,
		SenderActorType: ActorType,
		SenderActorID:   senderID,
		TargetActorType: "RunActor",
		TargetActorID:   head.RunID,
		TargetMethod:    "OnNodeEvent",
		Payload:         payload,
		CreatedAt:       head.OccurredAt,
	}, true
}

func (a *NodeActor) flushPendingNodeEventAcks(ctx context.Context) {
	for {
		a.mu.Lock()
		state, err := a.loadStateLocked(ctx)
		if err != nil {
			a.mu.Unlock()
			return
		}
		if isNodeOutboxEmpty(&state) {
			a.mu.Unlock()
			a.unregisterEventAckReminder(ctx)
			return
		}
		branchHead, eventHead := pendingNodeOutboxHead(&state)
		notifier := a.runNotifier
		a.mu.Unlock()
		if notifier == nil {
			return
		}

		msgID, verdict, _ := a.deliverNodeOutboxHead(ctx, notifier, branchHead, eventHead)
		directive := protocol.LookupOutboxTransition(protocol.BoundaryNodeToRun, protocol.OutboxPendingAck, verdict)

		a.mu.Lock()
		state, err = a.loadStateLocked(ctx)
		if err != nil {
			a.mu.Unlock()
			return
		}
		changed := false
		if directive.ClearOutboxItem {
			changed = removePendingBranchRegByID(&state, msgID)
			if !changed {
				changed = removePendingEventAckByID(&state, msgID)
			}
		}
		if changed {
			_ = a.saveStateLocked(ctx, state)
		}
		empty := isNodeOutboxEmpty(&state)
		a.mu.Unlock()

		if empty {
			a.unregisterEventAckReminder(ctx)
			return
		}
		if directive.EnsureRetryTimer {
			a.ensureEventAckReminder(ctx, protocol.DefaultOutboxRetryPeriod)
			return
		}
	}
}

func pendingNodeOutboxHead(state *persistedNodeState) (*RegisterManagedBranchReq, NodeEventNotification) {
	if len(state.PendingBranchRegs) > 0 {
		req := state.PendingBranchRegs[0]
		return &req, NodeEventNotification{}
	}
	return nil, cloneNodeEventNotification(state.PendingEventAcks[0])
}

// deliverNodeOutboxHead sends exactly one head item to the run notifier and normalizes the
// branch-registration verdict, which has no wire-level ack of its own.
func (a *NodeActor) deliverNodeOutboxHead(
	ctx context.Context,
	notifier RunNotifier,
	branchHead *RegisterManagedBranchReq,
	eventHead NodeEventNotification,
) (string, protocol.AckVerdict, bool) {
	var (
		msgID     string
		verdict   protocol.AckVerdict
		delivered bool
	)
	stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
	defer cancel()
	if branchHead != nil {
		msgID = BranchOutboxMessageID(*branchHead)
		// This flush only runs off-turn (reminder tick or a turn that is not holding the lock),
		// so the historical notifier call is safe here even without a relay publisher.
		delivered = notifier.RegisterManagedBranch(stepCtx, *branchHead) == nil
		verdict = protocol.AckAccepted
		if !delivered {
			verdict = protocol.AckRetryableError
		}
		return msgID, verdict, delivered
	}
	msgID = NodeOutboxMessageID(eventHead)
	verdict = notifier.NotifyNodeEvent(stepCtx, eventHead)
	return msgID, verdict, true
}

// AckOutbox settles one delivered OutboxEnvelope on this actor and relays the next head, so the
// outbox advances only under the sender's own turn lock and never busy-loops the transport.
func (a *NodeActor) AckOutbox(ctx context.Context, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: ack outbox request is nil")
	}

	directive := protocol.LookupOutboxTransition(protocol.BoundaryNodeToRun, protocol.OutboxPendingAck, req.Verdict)

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !directive.ClearOutboxItem {
		// A retryable verdict keeps the row exactly where it is: the reminder owns the retry cadence.
		empty := isNodeOutboxEmpty(&state)
		a.mu.Unlock()
		return &protocol.AckOutboxResp{Cleared: false, Empty: empty}, nil
	}
	msgID := strings.TrimSpace(req.MessageID)
	changed := removePendingBranchRegByID(&state, msgID)
	if !changed {
		changed = removePendingEventAckByID(&state, msgID)
	}
	if changed {
		if err := a.saveStateLocked(ctx, state); err != nil {
			a.mu.Unlock()
			return nil, err
		}
	}
	empty := isNodeOutboxEmpty(&state)
	a.mu.Unlock()

	if empty {
		if directive.UnregisterTimer {
			a.unregisterEventAckReminder(ctx)
		}
	} else if changed {
		a.publishPendingNodeEventsAsync(ctx)
	}
	return &protocol.AckOutboxResp{Cleared: changed, Empty: empty}, nil
}

// TryDispatch is the asynchronous wake target for a QUEUED_SLOT epoch: it dispatches only when the
// node is still eligible, so a coalesced or late wake can never resurrect a paused/finished node.
func (a *NodeActor) TryDispatch(ctx context.Context, _ *TryDispatchReq) (*TryDispatchResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	eligible := state.Status == StatusQueuedSlot && !state.ManualPaused && state.Dispatch != nil
	targetEpoch := state.CurrentEpoch
	a.mu.Unlock()
	if !eligible {
		return &TryDispatchResp{Dispatched: false}, nil
	}

	if _, dispErr := a.dispatchCurrentEpoch(ctx, targetEpoch, true); dispErr != nil {
		return &TryDispatchResp{Dispatched: true}, dispErr
	}
	return &TryDispatchResp{Dispatched: true}, nil
}

// wakeTryDispatchAsync schedules the QUEUED_SLOT retry reminder and publishes at most one dispatch
// wake after the caller has released its own turn lock. It never dispatches inline.
func (a *NodeActor) wakeTryDispatchAsync(ctx context.Context, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	actorID := a.effectiveActorID()

	if remSched := a.reminderScheduler; remSched != nil && actorID != "" {
		stepCtx, cancel := protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)
		_ = remSched.RegisterSlotRetryReminder(
			stepCtx,
			ActorType,
			actorID,
			a.reminderName,
			a.slotRetryInterval,
			a.slotRetryInterval,
		)
		cancel()
	}

	pub := a.relayPublisher
	if pub == nil || actorID == "" {
		return
	}
	_ = pub.PublishWake(ctx, protocol.WakeEnvelope{
		TargetActorType: ActorType,
		TargetActorID:   actorID,
		TargetMethod:    "TryDispatch",
		Reason:          reason,
	})
}

// Type implements actor.ServerContext.
func (a *NodeActor) Type() string {
	return ActorType
}

// SetStateManager binds state persistence to daprhost.NewActorStateManager when clientProvider
// supplies a Dapr client, while preserving direct StateManagerContext injection in unit tests.
func (a *NodeActor) SetStateManager(sm actor.StateManagerContext) {
	if a.clientProvider != nil {
		if c := a.clientProvider(); c != nil {
			if bound := daprhost.NewActorStateManager(a.Type(), a.ID(), c); bound != nil {
				a.ServerImplBaseCtx.SetStateManager(bound)
				return
			}
		}
	}
	a.ServerImplBaseCtx.SetStateManager(sm)
}

// StartOrResume persists the node's DispatchSpec, resolves credentials, and initiates non-blocking slot dispatch.
func (a *NodeActor) StartOrResume(ctx context.Context, req *StartOrResumeReq) (*StartOrResumeResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: start_or_resume request is nil")
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	if req.RunID != "" {
		state.RunID = strings.TrimSpace(req.RunID)
	}
	if req.NodeAddr != "" {
		state.NodeAddr = strings.TrimSpace(req.NodeAddr)
	}
	if strings.TrimSpace(state.RunID) == "" || strings.TrimSpace(state.NodeAddr) == "" {
		a.mu.Unlock()
		return nil, errors.New("node: run_id and node_addr are required")
	}

	if state.Status == StatusRunning && !req.ForceResume && !state.ManualPaused {
		resp := &StartOrResumeResp{
			Accepted:        true,
			Epoch:           state.CurrentEpoch,
			Status:          state.Status,
			LeaseID:         state.LeaseID,
			WorkerProcessID: state.WorkerProcessID,
			WorkerAppID:     state.WorkerAppID,
		}
		a.mu.Unlock()
		return resp, nil
	}

	state.Dispatch = a.mergeDispatchSpec(state.Dispatch, state.RunID, state.NodeAddr, req)
	if strings.TrimSpace(state.Dispatch.RepoURL) == "" {
		a.mu.Unlock()
		return nil, errors.New("node: repo_url is required")
	}

	if state.ManualPaused || state.Status == StatusWaitingHuman || state.Status == StatusPaused || state.Status == StatusFailed || (req.ForceResume && state.Status == StatusRunning) {
		state.CurrentEpoch++
		prunePendingIntermediateEventsBelowEpoch(&state, state.CurrentEpoch)
		clearLeaseLocked(&state)
	}
	state.ManualPaused = false
	state.PausePending = false
	state.LastError = ""
	state.Status = StatusQueuedSlot
	targetEpoch := state.CurrentEpoch
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	if a.relayPublisher != nil {
		// Async mode: hand the dispatch to a wake so the caller returns without claiming a slot.
		a.deliverPendingNodeEvents(ctx)
		a.wakeTryDispatchAsync(ctx, "start_or_resume")
		return &StartOrResumeResp{
			Accepted: true,
			Epoch:    targetEpoch,
			Status:   StatusQueuedSlot,
		}, nil
	}

	return a.dispatchCurrentEpoch(ctx, targetEpoch, false)
}

// ReminderCall handles persistent QUEUED_SLOT and RunActor acknowledgement retry ticks.
func (a *NodeActor) ReminderCall(reminderName string, _ []byte, _ string, _ string) {
	ctx := context.Background()
	if reminderName == DefaultEventAckReminderName {
		if a.relayPublisher != nil {
			// Async mode republishes the head and lets the acknowledgement advance the outbox.
			a.publishPendingNodeEventsAsync(ctx)
			return
		}
		a.flushPendingNodeEventAcks(ctx)
		return
	}
	// The retained-release sweep runs before the slot reminder guard and before every paused/
	// non-queued hold below: it must work for a node that cancelled its attempt and will never
	// schedule another one, which is exactly when no other code path would retry the release.
	if reminderName == DefaultClaimReleaseRetryReminderName {
		a.sweepPendingReleases(ctx)
		return
	}
	if reminderName != "" && reminderName != a.reminderName {
		return
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return
	}
	if state.Status != StatusQueuedSlot || state.ManualPaused || state.Dispatch == nil {
		remSched := a.reminderScheduler
		actorID := a.effectiveActorID()
		remName := a.reminderName
		a.mu.Unlock()
		if remSched != nil && actorID != "" {
			_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, remName)
		}
		return
	}
	targetEpoch := state.CurrentEpoch
	a.mu.Unlock()

	_, _ = a.dispatchCurrentEpoch(ctx, targetEpoch, true)
}

// OnWorkerDead handles ProcessRegistryActor DEAD notifications, advancing epoch and taking over on a healthy worker.
func (a *NodeActor) OnWorkerDead(ctx context.Context, notice *registry.WorkerDeadNotification) (*OnWorkerDeadResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if notice == nil {
		return nil, errors.New("node: worker dead notification is nil")
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	matchesLease := (notice.LeaseID != "" && notice.LeaseID == state.LeaseID) ||
		(notice.LeaseID == "" && notice.ProcessID != "" && notice.ProcessID == state.WorkerProcessID)
	if state.Status != StatusRunning || state.ManualPaused || !matchesLease {
		resp := &OnWorkerDeadResp{
			Handled: false,
			Epoch:   state.CurrentEpoch,
			Status:  state.Status,
		}
		a.mu.Unlock()
		return resp, nil
	}

	// A cooperative pause that has not handed in yet must never be requeued: the worker may come
	// back or die, and either way the human asked for the node to stop, so settle it as PAUSED.
	if state.PausePending {
		resp, releaseLease, releaseKey, err := a.markWorkerDeadPausedLocked(ctx, &state, notice)
		if err != nil {
			a.mu.Unlock()
			return nil, err
		}
		slotMgr := a.slotManager
		a.mu.Unlock()

		a.releaseSlotClaim(ctx, slotMgr, releaseLease, releaseKey)
		a.deliverPendingNodeEvents(ctx)
		return resp, nil
	}

	newEpoch, err := a.requeueWorkerDeadLocked(ctx, &state, notice)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	a.deliverPendingNodeEvents(ctx)

	if a.relayPublisher != nil {
		// The registry outbox settles on this single response, so the requeue must never surface a
		// dispatch error here: the wake and its slot-retry reminder own the retry.
		a.wakeTryDispatchAsync(ctx, "worker_dead")
		return &OnWorkerDeadResp{
			Handled: true,
			Epoch:   newEpoch,
			Status:  StatusQueuedSlot,
		}, nil
	}

	dispResp, dispErr := a.dispatchCurrentEpoch(ctx, newEpoch, true)
	if dispErr != nil {
		return &OnWorkerDeadResp{
			Handled: true,
			Epoch:   newEpoch,
			Status:  StatusQueuedSlot,
		}, dispErr
	}
	return &OnWorkerDeadResp{
		Handled: true,
		Epoch:   dispResp.Epoch,
		Status:  dispResp.Status,
	}, nil
}

func (a *NodeActor) markWorkerDeadPausedLocked(
	ctx context.Context,
	state *persistedNodeState,
	notice *registry.WorkerDeadNotification,
) (*OnWorkerDeadResp, string, string, error) {
	releaseLease := state.LeaseID
	releaseKey := state.LeaseKey
	state.CurrentEpoch++
	prunePendingIntermediateEventsBelowEpoch(state, state.CurrentEpoch)
	clearLeaseLocked(state)
	state.Status = StatusPaused
	state.ManualPaused = true
	state.PausePending = false
	if reason := strings.TrimSpace(notice.Reason); reason != "" {
		state.LastError = "worker dead: " + reason
	}
	newEpoch := state.CurrentEpoch
	a.upsertPendingEventAck(state, NodeEventNotification{
		RunID:        state.RunID,
		NodeAddr:     state.NodeAddr,
		Epoch:        newEpoch,
		Status:       StatusPaused,
		ErrorMessage: state.LastError,
		OccurredAt:   a.clock(),
	})
	if err := a.saveStateLocked(ctx, *state); err != nil {
		return nil, "", "", err
	}
	return &OnWorkerDeadResp{
		Handled: true,
		Epoch:   newEpoch,
		Status:  StatusPaused,
	}, releaseLease, releaseKey, nil
}

func (a *NodeActor) requeueWorkerDeadLocked(
	ctx context.Context,
	state *persistedNodeState,
	notice *registry.WorkerDeadNotification,
) (uint64, error) {
	state.CurrentEpoch++
	prunePendingIntermediateEventsBelowEpoch(state, state.CurrentEpoch)
	clearLeaseLocked(state)
	state.ManualPaused = false
	state.PausePending = false
	state.Status = StatusQueuedSlot
	state.LastError = "worker dead: " + strings.TrimSpace(notice.Reason)
	newEpoch := state.CurrentEpoch
	now := a.clock()
	a.upsertPendingEventAck(state, NodeEventNotification{
		RunID:        state.RunID,
		NodeAddr:     state.NodeAddr,
		Epoch:        newEpoch,
		Status:       StatusQueuedSlot,
		ErrorMessage: state.LastError,
		OccurredAt:   now,
	})
	if err := a.saveStateLocked(ctx, *state); err != nil {
		return 0, err
	}
	return newEpoch, nil
}

// pauseNodeEffects captures the out-of-turn work a pause turn must perform after it commits.
type pauseNodeEffects struct {
	needAbort    bool
	abortAppID   string
	abortReq     daemon.AbortNodeRequest
	releaseLease string
	releaseKey   string
	stopReminder bool
	notifyEvent  *NodeEventNotification
	sendPauseRPC bool
	pauseAppID   string
	pauseReq     daemon.PauseNodeRequest
	pending      bool
}

// PauseNode applies cooperative pause semantics. A forced pause increments the epoch and aborts
// any active worker immediately; a cooperative pause asks a RUNNING worker to hand in its work and
// leaves the node RUNNING until the worker reports nibexecutor.StatusPaused.
func (a *NodeActor) PauseNode(ctx context.Context, req *PauseNodeReq) (*PauseNodeResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: pause request is nil")
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	state.ManualPaused = true
	if isTerminalStatus(state.Status) {
		state.PausePending = false
		resp := &PauseNodeResp{
			Paused:             true,
			Epoch:              state.CurrentEpoch,
			Status:             state.Status,
			RegisteredBranches: a.collectRegisteredBranchesLocked(&state),
		}
		if err := a.saveStateLocked(ctx, state); err != nil {
			a.mu.Unlock()
			return nil, err
		}
		a.mu.Unlock()
		return resp, nil
	}

	var effects pauseNodeEffects
	if req.Force {
		effects = a.applyForcedPauseLocked(&state, req)
	} else {
		effects = a.applyCooperativePauseLocked(&state)
	}

	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	resp := &PauseNodeResp{
		Paused:             !effects.pending,
		Epoch:              state.CurrentEpoch,
		Status:             state.Status,
		AbortedWorker:      effects.needAbort,
		PausePending:       effects.pending,
		RegisteredBranches: a.collectRegisteredBranchesLocked(&state),
	}
	dispatcher := a.workerDispatcher
	slotMgr := a.slotManager
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	remName := a.reminderName
	a.mu.Unlock()

	if effects.stopReminder && remSched != nil && actorID != "" {
		_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, remName)
	}
	if effects.needAbort && dispatcher != nil {
		_, _ = dispatcher.AbortNode(ctx, effects.abortAppID, effects.abortReq)
	}
	if effects.releaseLease != "" || effects.releaseKey != "" {
		a.releaseSlotClaim(ctx, slotMgr, effects.releaseLease, effects.releaseKey)
	}
	if effects.notifyEvent != nil {
		a.deliverPendingNodeEvents(ctx)
	}
	// Best effort, exactly like AbortNode: the RunActor reconcile loop resends the request if this
	// RPC is lost, and an error here must never fail a pause the state machine already recorded.
	if effects.sendPauseRPC && dispatcher != nil {
		_, _ = dispatcher.PauseNode(ctx, effects.pauseAppID, effects.pauseReq)
	}

	return resp, nil
}

func (a *NodeActor) applyForcedPauseLocked(state *persistedNodeState, req *PauseNodeReq) pauseNodeEffects {
	var effects pauseNodeEffects
	if state.Status == StatusRunning || state.Status == StatusQueuedSlot {
		prevEpoch := state.CurrentEpoch
		if state.Status == StatusRunning && state.WorkerAppID != "" {
			effects.needAbort = true
			effects.abortAppID = state.WorkerAppID
			effects.abortReq = daemon.AbortNodeRequest{
				RunID:    state.RunID,
				NodeAddr: state.NodeAddr,
				Epoch:    prevEpoch,
			}
		}
		effects.releaseLease = state.LeaseID
		effects.releaseKey = state.LeaseKey
		effects.stopReminder = true
		state.CurrentEpoch++
		clearLeaseLocked(state)
	}
	state.Status = StatusPaused
	state.PausePending = false
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		state.LastError = reason
	}
	effects.notifyEvent = &NodeEventNotification{
		RunID:        state.RunID,
		NodeAddr:     state.NodeAddr,
		Epoch:        state.CurrentEpoch,
		Status:       state.Status,
		ErrorMessage: state.LastError,
		OccurredAt:   a.clock(),
	}
	prunePendingIntermediateEventsBelowEpoch(state, state.CurrentEpoch)
	a.upsertPendingEventAck(state, *effects.notifyEvent)
	return effects
}

func (a *NodeActor) applyCooperativePauseLocked(state *persistedNodeState) pauseNodeEffects {
	var effects pauseNodeEffects
	switch state.Status {
	case StatusRunning:
		// Cooperative pause: keep RUNNING and the lease so the session can still checkpoint and
		// upload logs while it unwinds. ManualPaused must stay false (design D7), otherwise every
		// lease-fenced RPC would be rejected before the worker can hand in.
		state.ManualPaused = false
		state.PausePending = true
		effects.pending = true
		if state.WorkerAppID != "" {
			effects.sendPauseRPC = true
			effects.pauseAppID = state.WorkerAppID
			effects.pauseReq = daemon.PauseNodeRequest{
				RunID:    state.RunID,
				NodeAddr: state.NodeAddr,
				Epoch:    state.CurrentEpoch,
			}
		}
	case StatusQueuedSlot, StatusPending:
		// planned pause: halt queued or pending work.
		effects.stopReminder = state.Status == StatusQueuedSlot
		if state.LeaseID == "" && state.LeaseKey != "" {
			// A queued attempt owns a registry pending claim, not a lease: cancel the claim so
			// a paused node cannot keep a head-of-line reservation alive.
			effects.releaseKey = state.LeaseKey
			state.LeaseKey = ""
		}
		state.Status = StatusPaused
		state.PausePending = false
	default:
		// WAITING_HUMAN / FAILED / ARMED / PAUSED: flag only, so the RunActor never auto-wakes it.
		state.PausePending = false
	}
	return effects
}

// applyReworkBaselineLocked reconciles the requested base pair with the persisted dispatch snapshot.
// A ref-only move (same non-empty BaseSHA) preserves checkpoints and only rewinds the QC ledger's
// one-shot arbitration flags; a real base change wipes checkpoints, the QC snapshot and the cached
// base anchor. It returns whether anything changed and whether the baseline really moved, so the
// idempotent ExpectedEpoch branch can persist explicit ClearCheckpoints without advancing state.
func applyReworkBaselineLocked(state *persistedNodeState, req *AdvanceForReworkReq, domain NodeDomain) (changed, baseChanged bool) {
	if state.Dispatch == nil {
		state.Dispatch = &DispatchSpec{
			RunID:    state.RunID,
			NodeAddr: state.NodeAddr,
		}
	}
	dispatch := state.Dispatch
	reqSHA := strings.TrimSpace(req.BaseSHA)
	reqSource := strings.TrimSpace(req.BasedSource)
	dispatchSHA := strings.TrimSpace(dispatch.BaseSHA)
	dispatchSource := strings.TrimSpace(dispatch.BasedSource)

	if dispatchSHA != "" && (reqSHA == "" || reqSHA == dispatchSHA) {
		// The pinned commit did not move. A managed merge branch may still replace the upstream ref
		// name, but the worker's prior code and staged artifacts stay valid.
		if reqSource != "" && reqSource != dispatchSource {
			dispatch.BasedSource = reqSource
			changed = true
		}
	} else if reqSHA != "" || (dispatchSHA == "" && reqSource != "" && reqSource != dispatchSource) {
		baseChanged = true
		changed = true
		if reqSHA != "" {
			dispatch.BaseSHA = reqSHA
		}
		if reqSource != "" {
			dispatch.BasedSource = reqSource
		}
		// The anchor serves the previous base; a new base or an unpinned ref change must not keep it.
		dispatch.BaseAnchorRef = ""
	}

	if req.ClearCheckpoints {
		if len(state.Checkpoints) > 0 || len(state.PreviousBaselineCheckpoints) > 0 || len(state.QCLedgerSnapshot) > 0 {
			changed = true
		}
		state.Checkpoints = nil
		state.PreviousBaselineCheckpoints = nil
		state.QCLedgerSnapshot = nil
	} else if baseChanged {
		if len(state.Checkpoints) > 0 || len(state.QCLedgerSnapshot) > 0 {
			changed = true
		}
		appendPreviousBaselineCheckpointsLocked(state, state.Checkpoints)
		state.Checkpoints = nil
		state.QCLedgerSnapshot = nil
	} else if len(state.QCLedgerSnapshot) > 0 {
		cleared, err := domain.ResetLedgerState(state.QCLedgerSnapshot)
		if err == nil {
			if !bytes.Equal(cleared, state.QCLedgerSnapshot) {
				state.QCLedgerSnapshot = cleared
				changed = true
			}
		}
		// Corrupt snapshots stay byte-identical. Re-validating them is the worker's fail-closed
		// boundary, not an AdvanceForRework RPC error.
	}
	return changed, baseChanged
}

// abortReleaseEffects captures the worker and slot resources a fencing turn must release after
// the state mutation commits and the actor mutex is dropped.
type abortReleaseEffects struct {
	needAbort    bool
	abortAppID   string
	abortReq     daemon.AbortNodeRequest
	releaseLease string
	releaseKey   string
}

func (a *NodeActor) captureAbortReleaseLocked(state *persistedNodeState) abortReleaseEffects {
	var effects abortReleaseEffects
	if state.Status == StatusRunning && state.WorkerAppID != "" {
		effects.needAbort = true
		effects.abortAppID = state.WorkerAppID
		effects.abortReq = daemon.AbortNodeRequest{
			RunID:    state.RunID,
			NodeAddr: state.NodeAddr,
			Epoch:    state.CurrentEpoch,
		}
	}
	effects.releaseLease = state.LeaseID
	effects.releaseKey = state.LeaseKey
	return effects
}

func (a *NodeActor) finishAbortRelease(ctx context.Context, effects abortReleaseEffects) error {
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	remName := a.reminderName
	if remSched != nil && actorID != "" {
		_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, remName)
	}
	dispatcher := a.workerDispatcher
	slotMgr := a.slotManager
	if effects.needAbort && dispatcher != nil {
		_, _ = dispatcher.AbortNode(ctx, effects.abortAppID, effects.abortReq)
	}
	if effects.releaseLease != "" || effects.releaseKey != "" {
		if !a.releaseSlotClaim(ctx, slotMgr, effects.releaseLease, effects.releaseKey) {
			return errors.New("node: lease release was not durably retained")
		}
	}
	return nil
}

// AdvanceForRework fences prior epochs, aborts any active worker, updates BaseSHA/BasedSource,
// clears pending publication/approval, and injects the rework reason as a high-priority interjection.
func (a *NodeActor) AdvanceForRework(ctx context.Context, req *AdvanceForReworkReq) (*AdvanceForReworkResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: advance for rework request is nil")
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	if req.ExpectedEpoch > 0 && state.CurrentEpoch >= req.ExpectedEpoch {
		changed := false
		if state.CurrentEpoch == req.ExpectedEpoch && state.Status == StatusPending {
			changed, _ = applyReworkBaselineLocked(&state, req, a.domain)
		}
		if changed {
			if err := a.saveStateLocked(ctx, state); err != nil {
				a.mu.Unlock()
				return nil, err
			}
		}
		resp := &AdvanceForReworkResp{
			Epoch:  state.CurrentEpoch,
			Status: state.Status,
		}
		a.mu.Unlock()
		return resp, nil
	}

	effects := a.captureAbortReleaseLocked(&state)
	state.CurrentEpoch++
	prunePendingIntermediateEventsBelowEpoch(&state, state.CurrentEpoch)
	clearMigrationBindingLocked(&state)
	clearLeaseLocked(&state)
	state.Status = StatusPending
	state.ManualPaused = false
	state.PausePending = false
	state.Outcome = nil
	state.LastError = ""
	now := a.clock()
	invalidatePendingCardsLocked(&state, now, "superseded by rework")
	state.PendingArbitrationDirective = nil
	state.ArbitrationCompleted = false

	_, _ = applyReworkBaselineLocked(&state, req, a.domain)
	a.appendReworkReasonLocked(&state, req.Reason, now)

	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	resp := &AdvanceForReworkResp{
		Epoch:         state.CurrentEpoch,
		Status:        state.Status,
		AbortedWorker: effects.needAbort,
	}
	a.mu.Unlock()
	_ = a.finishAbortRelease(ctx, effects)
	return resp, nil
}

func (a *NodeActor) appendReworkReasonLocked(state *persistedNodeState, reason string, now time.Time) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return
	}
	rec := appendInterjectionLocked(state, "", "[Rework Required] "+reason, session.InterjectionTargetWorker, false, session.CallerSource{}, now)
	// A rework instruction is host-originated, so it is recorded on the timeline for replay but
	// never counted as an unanswered human message. The entry carries the queue identity it
	// mirrors, exactly like EnqueueInterjection, so the bootstrap consumes the FIFO record
	// instead of rendering the same instruction a second time.
	a.appendConversationEntryWithIdentityLocked(state, session.ConversationKindHumanMessage, rec.Message, rec.ID, false, now)
}

// SeedReusedNode clones a reused upstream node's succeeded outcome into this pristine NodeActor.
// It is the control-plane half of a diverged Run: downstream nodes dispatch immediately while the
// reused upstream nodes stay on their parent Run's pinned commits.
func (a *NodeActor) SeedReusedNode(ctx context.Context, req *SeedReusedNodeReq) (*SeedReusedNodeResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: SeedReusedNode request is required")
	}
	actorRunID, actorNodeAddr, err := DecodeNodeActorID(a.effectiveActorID())
	if err != nil {
		return nil, fmt.Errorf("node: SeedReusedNode actor id: %w", err)
	}
	if req.RunID != actorRunID || req.NodeAddr != actorNodeAddr {
		return nil, fmt.Errorf("node: SeedReusedNode identity mismatch: request %q/%q, actor %q/%q",
			req.RunID, req.NodeAddr, actorRunID, actorNodeAddr)
	}
	if strings.TrimSpace(req.ReusedFrom.SourceRunID) == "" {
		return nil, errors.New("node: SeedReusedNode requires reused_from.source_run_id")
	}
	if err := a.hooks.ValidateStart(ctx, StartNodeRequest{
		RunID:     actorRunID,
		NodeAddr:  actorNodeAddr,
		CommitSHA: req.CommitSHA,
		BaseSHA:   req.BaseSHA,
	}); err != nil {
		return nil, err
	}
	resultJSON, err := normalizedSeedResultJSON(req.Result)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if state.ReusedFrom != nil {
		return &SeedReusedNodeResp{AlreadySeeded: true, Epoch: state.CurrentEpoch, Status: state.Status}, nil
	}
	// Seeding is an initialization-only phase: a node that already advanced past its first epoch
	// was reset for a rerun and must never be converted back into a reused SUCCEEDED snapshot by a
	// delayed retry of the original seed.
	if state.CurrentEpoch > 1 {
		return &SeedReusedNodeResp{Epoch: state.CurrentEpoch, Status: state.Status}, nil
	}
	if !isPristineNodeState(state) {
		return &SeedReusedNodeResp{Epoch: state.CurrentEpoch, Status: state.Status}, nil
	}

	if state.CurrentEpoch == 0 {
		state.CurrentEpoch = 1
	}
	state.RunID = actorRunID
	state.NodeAddr = actorNodeAddr
	workBranch, err := a.domain.OwnedRef(RefKindWork, actorRunID, actorNodeAddr, state.CurrentEpoch)
	if err != nil {
		return nil, err
	}
	state.Status = StatusSucceeded
	state.Outcome = &nibexecutor.NodeOutcome{
		Status:     nibexecutor.StatusSucceeded,
		WorkBranch: workBranch,
		CommitSHA:  strings.TrimSpace(req.CommitSHA),
		ResultJSON: resultJSON,
		Artifacts:  slices.Clone(req.Artifacts),
	}
	origin := req.ReusedFrom
	state.ReusedFrom = cloneReusedNodeOrigin(&origin)
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, err
	}
	return &SeedReusedNodeResp{Seeded: true, Epoch: state.CurrentEpoch, Status: state.Status}, nil
}

// isPristineNodeState reports whether a node never executed, so a clone seed may own it.
func isPristineNodeState(state persistedNodeState) bool {
	if state.Dispatch != nil || state.Outcome != nil || len(state.Checkpoints) > 0 {
		return false
	}
	if state.LeaseID != "" || state.LeaseKey != "" || state.WorkerAppID != "" || state.WorkerProcessID != "" {
		return false
	}
	return state.Status == "" || state.Status == StatusPending
}

// normalizedSeedResultJSON keeps already-JSON results intact and quotes plain text results.
func normalizedSeedResultJSON(result *string) (json.RawMessage, error) {
	if result == nil {
		return nil, nil
	}
	raw := strings.TrimSpace(*result)
	if raw == "" {
		return nil, nil
	}
	if json.Valid([]byte(raw)) {
		return json.RawMessage(raw), nil
	}
	quoted, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("node: encode reused node result: %w", err)
	}
	return json.RawMessage(quoted), nil
}

// ResetForRerun increments epoch, aborts any in-flight worker, and clears execution state for a fresh rerun.
func (a *NodeActor) ResetForRerun(ctx context.Context, req *ResetForRerunReq) (*ResetForRerunResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		req = &ResetForRerunReq{}
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if req.RerunSequence != 0 && req.RerunSequence <= state.LastRerunSequence {
		resp := &ResetForRerunResp{Epoch: state.CurrentEpoch, Status: state.Status}
		cleanup := clonePendingRerunCleanup(state.PendingRerunCleanup, req.RerunSequence)
		a.mu.Unlock()
		if cleanup != nil {
			if err := a.finishAbortRelease(ctx, cleanup.effects()); err != nil {
				return nil, err
			}
			if err := a.clearPendingRerunCleanup(ctx, cleanup.Sequence); err != nil {
				return nil, err
			}
		}
		return resp, nil
	}

	effects := a.captureAbortReleaseLocked(&state)
	persistCleanup := req.RerunSequence != 0 &&
		(effects.needAbort || effects.releaseLease != "" || effects.releaseKey != "")
	state.CurrentEpoch++
	if req.RerunSequence != 0 {
		state.LastRerunSequence = req.RerunSequence
		if persistCleanup {
			state.PendingRerunCleanup = newPendingRerunCleanup(req.RerunSequence, effects)
		}
	}
	prunePendingIntermediateEventsBelowEpoch(&state, state.CurrentEpoch)
	clearMigrationBindingLocked(&state)
	clearLeaseLocked(&state)
	state.Status = StatusPending
	state.ManualPaused = false
	state.PausePending = false
	state.Checkpoints = nil
	state.PreviousBaselineCheckpoints = nil
	state.QCLedgerSnapshot = nil
	state.Outcome = nil
	state.LastError = ""
	state.ReusedFrom = nil
	if req.ClearInterjections {
		state.PendingInterjections = nil
	}
	now := a.clock()
	invalidatePendingCardsLocked(&state, now, "reset for rerun")
	state.PendingArbitrationDirective = nil
	state.ArbitrationCompleted = false
	applyRerunBaselineLocked(&state, req)
	a.resetRerunConversationLocked(&state, req, now)

	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	resp := &ResetForRerunResp{
		Epoch:         state.CurrentEpoch,
		Status:        state.Status,
		AbortedWorker: effects.needAbort,
	}
	a.mu.Unlock()
	if err := a.finishAbortRelease(ctx, effects); err != nil {
		return nil, err
	}
	if persistCleanup {
		if err := a.clearPendingRerunCleanup(ctx, req.RerunSequence); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func newPendingRerunCleanup(sequence uint64, effects abortReleaseEffects) *pendingRerunCleanup {
	return &pendingRerunCleanup{
		Sequence:       sequence,
		NeedAbort:      effects.needAbort,
		AbortAppID:     effects.abortAppID,
		AbortRequest:   effects.abortReq,
		ReleaseLeaseID: effects.releaseLease,
		ReleaseKey:     effects.releaseKey,
	}
}

func clonePendingRerunCleanup(cleanup *pendingRerunCleanup, sequence uint64) *pendingRerunCleanup {
	if cleanup == nil || cleanup.Sequence != sequence {
		return nil
	}
	cp := *cleanup
	return &cp
}

func (p *pendingRerunCleanup) effects() abortReleaseEffects {
	return abortReleaseEffects{
		needAbort:    p.NeedAbort,
		abortAppID:   p.AbortAppID,
		abortReq:     p.AbortRequest,
		releaseLease: p.ReleaseLeaseID,
		releaseKey:   p.ReleaseKey,
	}
}

func (a *NodeActor) clearPendingRerunCleanup(ctx context.Context, sequence uint64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return err
	}
	if state.PendingRerunCleanup == nil || state.PendingRerunCleanup.Sequence != sequence {
		return nil
	}
	state.PendingRerunCleanup = nil
	return a.saveStateLocked(ctx, state)
}

func applyRerunBaselineLocked(state *persistedNodeState, req *ResetForRerunReq) {
	if state.Dispatch == nil {
		return
	}
	if req.ClearBaseSHA {
		state.Dispatch.BaseSHA = ""
		state.Dispatch.BasedSource = ""
	}
	if sha := strings.TrimSpace(req.BaseSHA); sha != "" {
		state.Dispatch.BaseSHA = sha
	}
	if src := strings.TrimSpace(req.BasedSource); src != "" {
		state.Dispatch.BasedSource = src
	}
}

// resetRerunConversationLocked preserves the append-only timeline while letting the operator
// archive the old conversation and pin a fresh human instruction for the rerun.
func (a *NodeActor) resetRerunConversationLocked(state *persistedNodeState, req *ResetForRerunReq, now time.Time) {
	reason := strings.TrimSpace(req.Reason)
	if req.ClearConversation {
		archiveConversationLocked(state)
		state.PendingInterjections = nil
		state.PendingUnrepliedHumanCount = 0
	} else {
		a.appendConversationEntryLocked(state, session.ConversationKindRerunDivider,
			"rerun: workspace reset to the base revision, earlier conversation retained", false, now)
	}
	if reason != "" {
		a.appendConversationEntryLocked(state, session.ConversationKindHumanMessage, reason, true, now)
	}
}

// ReportNodeOutcome enforces epoch fencing, releases slots, updates node status, and creates DecisionCards on WAITING_HUMAN.
func (a *NodeActor) ReportNodeOutcome(ctx context.Context, req *daemon.NodeOutcomeReport) (*ReportNodeOutcomeResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: outcome report is nil")
	}

	// Offload an expensive widget payload before touching the actor mutex: blob I/O must never
	// serialize every other node RPC, and a card must not persist the bytes once they are stored.
	// The offload is fenced first, so a report that is about to be rejected never writes a blob.
	widget := a.prepareDecisionWidget(ctx, req)

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	if req.Epoch != state.CurrentEpoch || staleOutcomeLease(state.LeaseID, req.LeaseID) {
		resp := staleOutcomeResponse(state)
		a.mu.Unlock()
		a.discardDecisionWidget(ctx, widget)
		return resp, nil
	}

	releaseLease := nonEmpty(req.LeaseID, state.LeaseID)
	releaseKey := nonEmpty(req.LeaseKey, state.LeaseKey)
	clearLeaseLocked(&state)

	if req.Aborted {
		resp := &ReportNodeOutcomeResp{
			Accepted:       false,
			IgnoredAborted: true,
			CurrentEpoch:   state.CurrentEpoch,
			Status:         state.Status,
		}
		return a.finishDiscardedOutcomeLocked(ctx, &state, widget, resp, releaseLease, releaseKey), nil
	}

	// A hand-in that arrives after the node already left RUNNING must never fall through to the
	// default branch (which would mark the node FAILED): the pause intent is already satisfied.
	if req.Outcome.Status == nibexecutor.StatusPaused && state.Status != StatusRunning {
		resp := &ReportNodeOutcomeResp{
			Accepted:     false,
			CurrentEpoch: state.CurrentEpoch,
			Status:       state.Status,
		}
		return a.finishDiscardedOutcomeLocked(ctx, &state, widget, resp, releaseLease, releaseKey), nil
	}

	now := a.clock()
	createdCard := a.applyOutcomeStatusLocked(&state, req, now, widget)
	notify := NodeEventNotification{
		RunID:        state.RunID,
		NodeAddr:     state.NodeAddr,
		Epoch:        state.CurrentEpoch,
		Status:       state.Status,
		Outcome:      cloneNodeOutcome(state.Outcome),
		DecisionCard: createdCard,
		ErrorMessage: state.LastError,
		OccurredAt:   now,
	}
	// A consumed directive must never leak into a later pause, terminal status or recovery; only an
	// OnWorkerDead retry keeps it so the crashed epoch replays the same human ruling. A cooperative
	// hand-in settles the same way a human pause does: the runner already persisted that it executed
	// the ruling, so replaying it on resume would rewind qcRound and supersede freshly opened issues.
	if state.Status == StatusWaitingHuman || state.Status == StatusFailed || state.Status == StatusPaused ||
		isTerminalStatus(state.Status) {
		state.PendingArbitrationDirective = nil
	}
	a.upsertPendingEventAck(&state, notify)
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	resp := &ReportNodeOutcomeResp{
		Accepted:     true,
		CurrentEpoch: state.CurrentEpoch,
		Status:       state.Status,
		DecisionCard: createdCard,
	}
	a.mu.Unlock()

	a.finishAcceptedOutcome(ctx, releaseLease, releaseKey)
	a.deliverPendingNodeEvents(ctx)
	return resp, nil
}

func staleOutcomeLease(stateLeaseID, reqLeaseID string) bool {
	return stateLeaseID != "" && reqLeaseID != "" && reqLeaseID != stateLeaseID
}

func staleOutcomeResponse(state persistedNodeState) *ReportNodeOutcomeResp {
	return &ReportNodeOutcomeResp{
		Accepted:     false,
		StaleEpoch:   true,
		CurrentEpoch: state.CurrentEpoch,
		Status:       state.Status,
	}
}

// finishDiscardedOutcomeLocked persists the cleared lease, releases the mutex and best-effort
// releases the slot for an outcome the state machine ignores.
func (a *NodeActor) finishDiscardedOutcomeLocked(
	ctx context.Context,
	state *persistedNodeState,
	widget *decisionWidgetUpload,
	resp *ReportNodeOutcomeResp,
	releaseLease, releaseKey string,
) *ReportNodeOutcomeResp {
	_ = a.saveStateLocked(ctx, *state)
	slotMgr := a.slotManager
	a.mu.Unlock()
	a.discardDecisionWidget(ctx, widget)
	if (releaseLease != "" || releaseKey != "") && slotMgr != nil {
		_, _ = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{
			LeaseID:  releaseLease,
			LeaseKey: releaseKey,
		})
	}
	return resp
}

func (a *NodeActor) finishAcceptedOutcome(ctx context.Context, releaseLease, releaseKey string) {
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	remName := a.reminderName
	if remSched != nil && actorID != "" {
		_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, remName)
	}
	if releaseLease != "" || releaseKey != "" {
		a.releaseSlotClaim(ctx, a.slotManager, releaseLease, releaseKey)
	}
}

func (a *NodeActor) applyOutcomeStatusLocked(
	state *persistedNodeState,
	req *daemon.NodeOutcomeReport,
	now time.Time,
	widget *decisionWidgetUpload,
) *DecisionCard {
	var createdCard *DecisionCard
	switch req.Outcome.Status {
	case nibexecutor.StatusSucceeded:
		state.Status = StatusSucceeded
		state.ManualPaused = false
		state.PausePending = false
		state.Outcome = cloneNodeOutcome(&req.Outcome)
		state.LastError = ""
		invalidatePendingCardsLocked(state, now, "node succeeded")

	case nibexecutor.StatusPaused:
		// A cooperative hand-in: the worker stopped of its own accord, so the epoch is kept and the
		// lease is released right below like any other completion.
		state.Status = StatusPaused
		state.ManualPaused = true
		state.PausePending = false
		state.LastError = ""

	case nibexecutor.StatusWaitingHuman:
		state.Status = StatusWaitingHuman
		state.PausePending = false
		state.Outcome = cloneNodeOutcome(&req.Outcome)
		state.LastError = ""
		invalidatePendingCardsLocked(state, now, "superseded by new human pause")

		card := buildDecisionCard(state.RunID, state.NodeAddr, state.CurrentEpoch, req.Outcome, now, widget)
		card.Snapshot = buildDecisionSnapshotLocked(state, card.Kind, "")
		if widget != nil && widget.err != nil {
			// A failed widget upload must never lose the decision; the inline bytes stay on the card
			// and the failure is surfaced on a field the WAITING_HUMAN branch just cleared, so it can
			// never mask a decision or failure diagnostic.
			state.LastError = fmt.Sprintf("decision widget upload failed: %v", widget.err)
		}
		state.DecisionCards = append(state.DecisionCards, card)
		a.appendDecisionRequestEntryLocked(state, card, now)
		copied := cloneDecisionCard(card)
		createdCard = &copied

	case nibexecutor.StatusFallbackTriggered:
		state.Status = StatusFallbackTriggered
		state.ManualPaused = false
		state.PausePending = false
		state.Outcome = cloneNodeOutcome(&req.Outcome)
		state.LastError = strings.TrimSpace(req.Outcome.FallbackReason)
		invalidatePendingCardsLocked(state, now, "fallback triggered")

	default:
		state.Status = StatusFailed
		state.PausePending = false
		state.Outcome = cloneNodeOutcome(&req.Outcome)
		state.LastError = nonEmpty(req.Outcome.FailureReason, req.ErrMessage)
	}
	return createdCard
}

// RaiseTrapDecision raises a `trap "human"` decision card and parks the node in WAITING_HUMAN.
// It is a zero-slot suspension: the epoch is untouched, the lease is left as-is and the worker is
// never re-dispatched. Re-raising the same card id while it is still PENDING is idempotent.
func (a *NodeActor) RaiseTrapDecision(ctx context.Context, req *RaiseTrapDecisionReq) (*RaiseTrapDecisionResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: raise trap decision request is nil")
	}
	cardID := strings.TrimSpace(req.CardID)
	if cardID == "" {
		return nil, fmt.Errorf("%w: card_id is required", ErrInvalidInput)
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("%w: prompt is required", ErrInvalidInput)
	}
	trapType := strings.TrimSpace(req.TrapType)
	if trapType != "human" {
		return nil, fmt.Errorf("%w: unsupported trap type %q for a human decision card", ErrInvalidInput, req.TrapType)
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	now := a.clock()
	for i := range state.DecisionCards {
		if state.DecisionCards[i].CardID == cardID && state.DecisionCards[i].Status == DecisionStatusPending {
			return &RaiseTrapDecisionResp{
				Accepted: true,
				Card:     cloneDecisionCard(state.DecisionCards[i]),
				Epoch:    state.CurrentEpoch,
				Status:   state.Status,
			}, nil
		}
	}

	commitSHA := strings.TrimSpace(req.CommitSHA)
	if commitSHA == "" && state.Outcome != nil {
		commitSHA = strings.TrimSpace(state.Outcome.CommitSHA)
	}
	artifactIDs := slices.Clone(req.ArtifactIDs)
	if len(artifactIDs) == 0 {
		for _, art := range req.Artifacts {
			artifactIDs = append(artifactIDs, art.ID)
		}
	}
	card := DecisionCard{
		CardID:      cardID,
		RunID:       state.RunID,
		NodeAddr:    state.NodeAddr,
		Epoch:       state.CurrentEpoch,
		Kind:        DecisionKindTrapHuman,
		Status:      DecisionStatusPending,
		Question:    prompt,
		Context:     strings.TrimSpace(req.Context),
		TrapType:    trapType,
		TrapName:    strings.TrimSpace(req.TrapName),
		CommitSHA:   commitSHA,
		Artifacts:   slices.Clone(req.Artifacts),
		ArtifactIDs: artifactIDs,
		TrapOptions: slices.Clone(req.TrapOptions),
		// A human trap is by definition a release gate; only the host may declare that category.
		Category:  session.DecisionCategoryReleaseGate,
		Snapshot:  buildDecisionSnapshotLocked(&state, DecisionKindTrapHuman, commitSHA),
		CreatedAt: now,
		UpdatedAt: now,
	}
	state.DecisionCards = append(state.DecisionCards, card)
	state.Status = StatusWaitingHuman
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, err
	}
	return &RaiseTrapDecisionResp{
		Accepted: true,
		Card:     cloneDecisionCard(card),
		Epoch:    state.CurrentEpoch,
		Status:   StatusWaitingHuman,
	}, nil
}

// SubmitDecision validates a pending DecisionCard (trap cards additionally enforce their bound
// (CommitSHA, ArtifactIDs) and trap_options.require_feedback), persists the human decision/interjection,
// and auto-resumes ONLY if the node and Run are not manually paused.
func (a *NodeActor) SubmitDecision(ctx context.Context, req *SubmitDecisionReq) (*SubmitDecisionResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: submit decision request is nil")
	}

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}

	cardIdx, err := findPendingDecisionCardIndex(state.DecisionCards, req.CardID)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	card := state.DecisionCards[cardIdx]
	now := a.clock()

	// The legacy top-level answer is free-form operator text and carries the same declared quota as
	// the structured notes: reject it before either branch persists or re-injects it.
	if answerText := strings.TrimSpace(req.AnswerText); len(answerText) > session.MaxDecisionAnswerTextBytes {
		a.mu.Unlock()
		return nil, fmt.Errorf("%w: answer_text exceeds %d bytes",
			ErrInvalidDecision, session.MaxDecisionAnswerTextBytes)
	}

	switch card.Kind {
	case DecisionKindTrapHuman:
		resp, err := a.completeTrapDecisionLocked(ctx, &state, cardIdx, card, req, now)
		if err != nil {
			a.mu.Unlock()
			return nil, err
		}
		a.mu.Unlock()
		a.deliverPendingNodeEvents(ctx)
		return resp, nil

	case DecisionKindArbitration:
		if err := a.applyArbitrationDecisionLocked(&state, cardIdx, &card, req, now); err != nil {
			a.mu.Unlock()
			return nil, err
		}

	case DecisionKindRequestDecision, DecisionKindPauseForHuman:
		if err := a.applyRequestDecisionLocked(&state, cardIdx, &card, req, now); err != nil {
			a.mu.Unlock()
			return nil, err
		}

	default:
		a.mu.Unlock()
		return nil, fmt.Errorf("%w: unsupported card kind %q", ErrInvalidDecision, card.Kind)
	}

	return a.finishDecisionLocked(ctx, &state, card, req, now)
}

func (a *NodeActor) completeTrapDecisionLocked(
	ctx context.Context,
	state *persistedNodeState,
	cardIdx int,
	card DecisionCard,
	req *SubmitDecisionReq,
	now time.Time,
) (*SubmitDecisionResp, error) {
	selected := strings.TrimSpace(req.SelectedOption)
	answer := strings.TrimSpace(req.AnswerText)
	option, ok := lookupTrapOption(card.TrapOptions, selected)
	if !ok {
		return nil, fmt.Errorf("%w: selected_option %q is not a declared trap option", ErrInvalidDecision, selected)
	}
	if option.RequireFeedback && answer == "" {
		return nil, fmt.Errorf("%w: %w: option %q requires feedback, answer_text is required",
			ErrInvalidInput, ErrInvalidDecision, selected)
	}
	card.SelectedOption = selected
	card.AnswerText = answer
	card.Status = DecisionStatusAnswered
	card.UpdatedAt = now
	card.AnsweredAt = &now
	state.DecisionCards[cardIdx] = card
	a.appendDecisionResponseEntryLocked(state, card, req.Source, now)
	if state.Status == StatusWaitingHuman {
		state.Status = StatusRunning
	}
	answeredTrap := cloneDecisionCard(card)
	// A trap answer never opens a new epoch, claims a slot, clears the lease, or re-runs the
	// worker: the RunActor owns the `after` chain and resumes it from the answer event.
	notify := NodeEventNotification{
		RunID:    state.RunID,
		NodeAddr: state.NodeAddr,
		Epoch:    state.CurrentEpoch,
		Status:   state.Status,
		TrapAnswer: &TrapAnswer{
			CardID:         card.CardID,
			TrapType:       card.TrapType,
			TrapName:       card.TrapName,
			SelectedOption: selected,
			AnswerText:     answer,
			Outcome:        selected,
			CommitSHA:      card.CommitSHA,
			ArtifactIDs:    slices.Clone(card.ArtifactIDs),
			Epoch:          state.CurrentEpoch,
			AnsweredAt:     now,
		},
		OccurredAt: now,
	}
	a.upsertPendingEventAck(state, notify)
	if err := a.saveStateLocked(ctx, *state); err != nil {
		return nil, err
	}
	return &SubmitDecisionResp{
		Accepted:    true,
		Card:        &answeredTrap,
		Epoch:       state.CurrentEpoch,
		Status:      state.Status,
		AutoResumed: false,
	}, nil
}

func (a *NodeActor) applyArbitrationDecisionLocked(
	state *persistedNodeState,
	cardIdx int,
	card *DecisionCard,
	req *SubmitDecisionReq,
	now time.Time,
) error {
	selected := strings.TrimSpace(req.SelectedOption)
	answer := strings.TrimSpace(req.AnswerText)
	directive, dirErr := buildArbitrationResumeDirective(*card, selected, answer)
	if dirErr != nil {
		return dirErr
	}
	card.SelectedOption = selected
	card.AnswerText = answer
	card.Status = DecisionStatusAnswered
	card.UpdatedAt = now
	card.AnsweredAt = &now
	state.DecisionCards[cardIdx] = *card
	a.appendDecisionResponseEntryLocked(state, *card, req.Source, now)
	// The ruling is durable before the epoch bump below, so a crash between persistence and
	// dispatch replays the same human decision instead of losing it.
	state.PendingArbitrationDirective = directive
	state.ArbitrationCompleted = true
	return nil
}

func (a *NodeActor) applyRequestDecisionLocked(
	state *persistedNodeState,
	cardIdx int,
	card *DecisionCard,
	req *SubmitDecisionReq,
	now time.Time,
) error {
	selected := strings.TrimSpace(req.SelectedOption)
	answer := strings.TrimSpace(req.AnswerText)
	if len(card.Questions) > 0 {
		answers, err := validateDecisionAnswers(card.Questions, req.Answers)
		if err != nil {
			return err
		}
		card.Answers = answers
		card.SelectedOption = selected
		card.AnswerText = answer
	} else {
		if selected == "" && answer == "" {
			return fmt.Errorf("%w: selected_option or answer_text is required", ErrInvalidDecision)
		}
		card.SelectedOption = selected
		card.AnswerText = answer
	}
	card.Status = DecisionStatusAnswered
	card.UpdatedAt = now
	card.AnsweredAt = &now
	state.DecisionCards[cardIdx] = *card
	a.appendDecisionResponseEntryLocked(state, *card, req.Source, now)

	msg := formatDecisionInterjection(*card)
	appendInterjectionLocked(state, decisionInterjectionID(card.CardID), msg, session.InterjectionTargetWorker, false, req.Source, now)
	confirmAwaitingInterjectionsLocked(state, now)
	return nil
}

func (a *NodeActor) finishDecisionLocked(
	ctx context.Context,
	state *persistedNodeState,
	card DecisionCard,
	req *SubmitDecisionReq,
	now time.Time,
) (*SubmitDecisionResp, error) {
	answeredCard := cloneDecisionCard(card)
	isManuallyPaused := req.RunPaused || state.Status == StatusPaused || (state.ManualPaused && state.Status != StatusWaitingHuman)
	if isManuallyPaused {
		return a.finishPausedDecisionLocked(ctx, state, &answeredCard, now)
	}
	return a.finishResumedDecisionLocked(ctx, state, &answeredCard, now)
}

func (a *NodeActor) finishPausedDecisionLocked(
	ctx context.Context,
	state *persistedNodeState,
	answeredCard *DecisionCard,
	now time.Time,
) (*SubmitDecisionResp, error) {
	notify := NodeEventNotification{
		RunID:        state.RunID,
		NodeAddr:     state.NodeAddr,
		Epoch:        state.CurrentEpoch,
		Status:       state.Status,
		DecisionCard: answeredCard,
		OccurredAt:   now,
	}
	a.upsertPendingEventAck(state, notify)
	if err := a.saveStateLocked(ctx, *state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	resp := &SubmitDecisionResp{
		Accepted:    true,
		Card:        answeredCard,
		Epoch:       state.CurrentEpoch,
		Status:      state.Status,
		AutoResumed: false,
	}
	a.mu.Unlock()
	a.deliverPendingNodeEvents(ctx)
	return resp, nil
}

func (a *NodeActor) finishResumedDecisionLocked(
	ctx context.Context,
	state *persistedNodeState,
	answeredCard *DecisionCard,
	now time.Time,
) (*SubmitDecisionResp, error) {
	state.CurrentEpoch++
	prunePendingIntermediateEventsBelowEpoch(state, state.CurrentEpoch)
	clearLeaseLocked(state)
	state.ManualPaused = false
	state.PausePending = false
	state.Status = StatusQueuedSlot
	newEpoch := state.CurrentEpoch
	notify := NodeEventNotification{
		RunID:        state.RunID,
		NodeAddr:     state.NodeAddr,
		Epoch:        newEpoch,
		Status:       StatusQueuedSlot,
		DecisionCard: answeredCard,
		OccurredAt:   now,
	}
	a.upsertPendingEventAck(state, notify)
	if err := a.saveStateLocked(ctx, *state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	a.deliverPendingNodeEvents(ctx)

	if a.relayPublisher != nil {
		a.wakeTryDispatchAsync(ctx, "submit_decision")
		return &SubmitDecisionResp{
			Accepted:    true,
			Card:        answeredCard,
			Epoch:       newEpoch,
			Status:      StatusQueuedSlot,
			AutoResumed: true,
		}, nil
	}

	dispResp, dispErr := a.dispatchCurrentEpoch(ctx, newEpoch, true)
	if dispErr != nil {
		return &SubmitDecisionResp{
			Accepted:    true,
			Card:        answeredCard,
			Epoch:       newEpoch,
			Status:      StatusQueuedSlot,
			AutoResumed: false,
		}, dispErr
	}
	return &SubmitDecisionResp{
		Accepted:    true,
		Card:        answeredCard,
		Epoch:       dispResp.Epoch,
		Status:      dispResp.Status,
		AutoResumed: true,
	}, nil
}

// GetState returns a deep copy of the NodeActor's authoritative persisted state.
func (a *NodeActor) GetState(ctx context.Context, _ *GetNodeStateReq) (*GetNodeStateResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	ckpts := cloneCheckpointRecords(state.Checkpoints)
	sort.Slice(ckpts, func(i, j int) bool { return ckpts[i].Seq > ckpts[j].Seq })
	workerSession, qcSession := a.domain.SessionSummaries(state.Dispatch)
	workerConfig := a.domain.WorkerConfigSummary(state.Dispatch)

	return &GetNodeStateResp{
		RunID:                      state.RunID,
		NodeAddr:                   state.NodeAddr,
		CurrentEpoch:               state.CurrentEpoch,
		Status:                     state.Status,
		ManualPaused:               state.ManualPaused,
		LeaseID:                    state.LeaseID,
		LeaseKey:                   state.LeaseKey,
		WorkerProcessID:            state.WorkerProcessID,
		WorkerAppID:                state.WorkerAppID,
		LastError:                  state.LastError,
		WorkerSession:              workerSession,
		QCSession:                  qcSession,
		WorkerConfig:               workerConfig,
		Checkpoints:                ckpts,
		PendingInterjections:       slices.Clone(state.PendingInterjections),
		InterjectionLog:            cloneInterjectionLog(state.InterjectionLog),
		DecisionCards:              cloneDecisionCards(state.DecisionCards),
		Outcome:                    cloneNodeOutcome(state.Outcome),
		AfterSteps:                 cloneAfterStepRecords(state.AfterSteps),
		Conversation:               slices.Clone(state.Conversation),
		PendingUnrepliedHumanCount: state.PendingUnrepliedHumanCount,
		ReusedFrom:                 cloneReusedNodeOrigin(state.ReusedFrom),
		RegisteredBranches:         a.collectRegisteredBranchesLocked(&state),
	}, nil
}

// RecordAfterSteps replaces the mirrored `after` chain of this NodeActor. It is a best-effort
// read-model write issued by the RunActor: no epoch fencing and no status state machine here.
func (a *NodeActor) RecordAfterSteps(ctx context.Context, req *RecordAfterStepsReq) (*RecordAfterStepsResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return &RecordAfterStepsResp{}, errors.New("node: RecordAfterSteps request is required")
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	state.AfterSteps = cloneAfterStepRecords(req.AfterSteps)
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, err
	}
	return &RecordAfterStepsResp{Recorded: len(state.AfterSteps), Status: state.Status}, nil
}

func cloneAfterStepRecords(in []AfterStepRecord) []AfterStepRecord {
	if len(in) == 0 {
		return nil
	}
	out := make([]AfterStepRecord, len(in))
	for i, rec := range in {
		out[i] = rec
		if len(rec.Output) > 0 {
			out[i].Output = slices.Clone(rec.Output)
		}
	}
	return out
}

// BindMigrationStart atomically binds the epoch's deterministic migration start R1 and registers
// the epoch checkpoint branch with BaseSHA=R1 in one persisted state update. The durable branch
// outbox row is enqueued in that same update, so a crash can never observe a bound start without
// the corresponding ledger registration.
//
// The operation is first-writer-wins: a retried binding for the same epoch returns the already
// persisted SHA without rewriting state or appending a second registration row.
func (a *NodeActor) BindMigrationStart(ctx context.Context, req *BindMigrationStartReq) (*BindMigrationStartResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: bind migration start request is nil")
	}
	if req.Epoch == 0 {
		return &BindMigrationStartResp{ErrorCode: errCodeInvalidInput, ErrorMessage: "epoch must be greater than 0"}, nil
	}
	repoURL := strings.TrimSpace(req.RepoURL)
	if repoURL == "" {
		return &BindMigrationStartResp{ErrorCode: errCodeInvalidInput, ErrorMessage: "repository url is required"}, nil
	}
	cleanBranch, err := a.domain.NormalizeRef(req.Branch)
	if err != nil {
		return &BindMigrationStartResp{ErrorCode: errCodeInvalidInput, ErrorMessage: err.Error()}, nil //nolint:nilerr // validation failures are encoded in the RPC response
	}
	if !a.domain.ValidRevision(req.BaseSHA) {
		return &BindMigrationStartResp{ErrorCode: errCodeInvalidBaseSHA, ErrorMessage: req.BaseSHA}, nil
	}
	baseSHA := strings.ToLower(req.BaseSHA)

	a.mu.Lock()
	resp, queueWasEmpty, err := a.bindMigrationStartLocked(ctx, req, repoURL, cleanBranch, baseSHA)
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// Only a newly queued head is published: republishing an in-flight head would duplicate a
	// delivery the ack path already owns.
	if queueWasEmpty && resp.OK {
		a.deliverPendingNodeEvents(ctx)
	}
	return resp, nil
}

// bindMigrationStartLocked is the single-turn critical section. Callers must hold a.mu.
func (a *NodeActor) bindMigrationStartLocked(ctx context.Context, req *BindMigrationStartReq, repoURL, cleanBranch, baseSHA string) (*BindMigrationStartResp, bool, error) {
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, false, err
	}
	if req.Epoch != state.CurrentEpoch {
		return &BindMigrationStartResp{
			OK:           false,
			StaleEpoch:   true,
			CurrentEpoch: state.CurrentEpoch,
			ErrorCode:    errCodeStaleEpoch,
			ErrorMessage: checkpoint.ErrStaleEpoch.Error(),
		}, false, nil
	}
	expectedBranch, err := a.domain.OwnedRef(RefKindCheckpoint, state.RunID, state.NodeAddr, req.Epoch)
	if err != nil {
		return &BindMigrationStartResp{ //nolint:nilerr // validation failures are encoded in the RPC response
			OK:           false,
			CurrentEpoch: state.CurrentEpoch,
			ErrorCode:    errCodeInvalidInput,
			ErrorMessage: err.Error(),
		}, false, nil
	}
	if cleanBranch != expectedBranch {
		return &BindMigrationStartResp{
			OK:           false,
			CurrentEpoch: state.CurrentEpoch,
			ErrorCode:    errCodeBranchOwnershipConflict,
			ErrorMessage: fmt.Sprintf("branch %q is not the managed checkpoint branch %q of node %q", cleanBranch, expectedBranch, state.NodeAddr),
		}, false, nil
	}
	// First writer wins: an already-bound epoch is an immutable read of the winner's SHA.
	if state.MigrationStartSHA != "" && state.MigrationStartEpoch == req.Epoch {
		return &BindMigrationStartResp{OK: true, CurrentEpoch: state.CurrentEpoch, BaseSHA: state.MigrationStartSHA}, false, nil
	}
	if fenced := a.validateLocalManagedBranch(ctx, state, repoURL, cleanBranch, baseSHA, RefKindCheckpoint, req.Epoch); fenced != nil {
		return &BindMigrationStartResp{
			OK:           false,
			StaleEpoch:   fenced.StaleEpoch,
			CurrentEpoch: fenced.CurrentEpoch,
			ErrorCode:    fenced.ErrorCode,
			ErrorMessage: fenced.ErrorMessage,
		}, false, nil
	}

	state.MigrationStartSHA = baseSHA
	state.MigrationStartEpoch = req.Epoch
	if err := a.recordRegisteredBranchLocked(&state, repoURL, cleanBranch, baseSHA, RefKindCheckpoint, req.Epoch); err != nil {
		return nil, false, err
	}
	queueWasEmpty := len(state.PendingBranchRegs) == 0
	appendPendingBranchReg(&state, RegisterManagedBranchReq{
		RunID:    state.RunID,
		NodeAddr: state.NodeAddr,
		Epoch:    req.Epoch,
		RepoURL:  repoURL,
		Branch:   cleanBranch,
		BaseSHA:  baseSHA,
		Kind:     RefKindCheckpoint,
	})
	a.stampRegisteredBranchSnapshot(&state)
	currentEpoch := state.CurrentEpoch
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, false, err
	}
	return &BindMigrationStartResp{OK: true, CurrentEpoch: currentEpoch, BaseSHA: baseSHA}, queueWasEmpty, nil
}

// GetMigrationStart returns the migration start bound to req.Epoch. A binding for a different epoch
// is invisible, which is what makes a new execution epoch start unbound without an explicit reset.
func (a *NodeActor) GetMigrationStart(ctx context.Context, req *GetMigrationStartReq) (*GetMigrationStartResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: get migration start request is nil")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if req.Epoch != state.CurrentEpoch {
		return &GetMigrationStartResp{
			OK:           false,
			StaleEpoch:   true,
			CurrentEpoch: state.CurrentEpoch,
			ErrorCode:    errCodeStaleEpoch,
			ErrorMessage: checkpoint.ErrStaleEpoch.Error(),
		}, nil
	}
	if state.MigrationStartSHA != "" && state.MigrationStartEpoch == req.Epoch {
		return &GetMigrationStartResp{OK: true, CurrentEpoch: state.CurrentEpoch, Bound: true, BaseSHA: state.MigrationStartSHA}, nil
	}
	return &GetMigrationStartResp{OK: true, CurrentEpoch: state.CurrentEpoch}, nil
}

// RegisterCheckpointBranch enforces epoch fencing and registers an e<epoch> checkpoint branch via RunNotifier before push.
func (a *NodeActor) RegisterCheckpointBranch(ctx context.Context, req *RegisterCheckpointBranchReq) (*EpochFencedResp, error) {
	return a.registerManagedBranch(ctx, req.Epoch, req.RepoURL, req.Branch, req.BaseSHA, RefKindCheckpoint)
}

// RegisterWorkBranch enforces epoch fencing and registers the node's final branch via RunNotifier
// before push. A `sofa/candidate/` ref is a per-epoch candidate publication; everything else keeps
// the historical shared work-branch kind.
func (a *NodeActor) RegisterWorkBranch(ctx context.Context, req *RegisterWorkBranchReq) (*EpochFencedResp, error) {
	kind := RefKindWork
	if a.domain.IsCandidateRef(req.Branch) {
		kind = RefKindCandidate
	}
	return a.registerManagedBranch(ctx, req.Epoch, req.RepoURL, req.Branch, req.BaseSHA, kind)
}

func (a *NodeActor) registerManagedBranch(ctx context.Context, reqEpoch uint64, repoURL, branch, baseSHA string, kind RefKind) (*EpochFencedResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	repoURL = strings.TrimSpace(repoURL)
	cleanBranch, resp := a.validateManagedBranchInputs(repoURL, branch, baseSHA)
	if resp != nil {
		return resp, nil
	}

	if a.asyncBranchOutbox() {
		return a.registerManagedBranchLocally(ctx, reqEpoch, repoURL, cleanBranch, baseSHA, kind)
	}

	runID, nodeAddr, notifier, resp, err := a.prepareInlineManagedBranchLocked(ctx, reqEpoch, repoURL, cleanBranch, baseSHA, kind)
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}

	if notifier != nil {
		if regErr := notifier.RegisterManagedBranch(ctx, RegisterManagedBranchReq{
			RunID:    runID,
			NodeAddr: nodeAddr,
			Epoch:    reqEpoch,
			RepoURL:  repoURL,
			Branch:   cleanBranch,
			BaseSHA:  baseSHA,
			Kind:     kind,
		}); regErr != nil {
			return a.mapDomainErrToResp(regErr), nil
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if reqEpoch != state.CurrentEpoch {
		return staleEpochResp(state.CurrentEpoch), nil
	}

	if err := a.recordRegisteredBranchLocked(&state, repoURL, cleanBranch, baseSHA, kind, reqEpoch); err != nil {
		return nil, err
	}
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, err
	}
	return &EpochFencedResp{OK: true, CurrentEpoch: state.CurrentEpoch}, nil
}

func (a *NodeActor) validateManagedBranchInputs(repoURL, branch, baseSHA string) (string, *EpochFencedResp) {
	if repoURL == "" {
		return "", errorResp(errCodeInvalidInput, "repository url is required")
	}
	cleanBranch, err := a.domain.NormalizeRef(branch)
	if err != nil {
		return "", errorResp(errCodeInvalidInput, err.Error())
	}
	if !a.domain.ValidRevision(baseSHA) {
		return "", errorResp(errCodeInvalidBaseSHA, baseSHA)
	}
	return cleanBranch, nil
}

func (a *NodeActor) prepareInlineManagedBranchLocked(
	ctx context.Context,
	reqEpoch uint64,
	repoURL, cleanBranch, baseSHA string,
	kind RefKind,
) (runID, nodeAddr string, notifier RunNotifier, resp *EpochFencedResp, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return "", "", nil, nil, err
	}
	if reqEpoch != state.CurrentEpoch {
		return "", "", nil, staleEpochResp(state.CurrentEpoch), nil
	}
	if resp := a.validateOwnedManagedBranchName(state.RunID, state.NodeAddr, cleanBranch, kind, reqEpoch); resp != nil {
		return "", "", nil, resp, nil
	}
	if resp := a.existingBranchRegistrationResp(state, cleanBranch, repoURL, baseSHA, kind, reqEpoch); resp != nil {
		return "", "", nil, resp, nil
	}
	return state.RunID, state.NodeAddr, a.runNotifier, nil, nil
}

// existingBranchRegistrationResp reports the stale-epoch or conflicting-base verdict for an
// already-registered branch, or nil when the caller may proceed.
func (a *NodeActor) existingBranchRegistrationResp(
	state persistedNodeState,
	cleanBranch, repoURL, baseSHA string,
	kind RefKind,
	reqEpoch uint64,
) *EpochFencedResp {
	branchMap := state.RegisteredWorkBranches
	if kind == RefKindCheckpoint {
		branchMap = state.RegisteredCheckpointBranches
	}
	key := a.branchRegistrationKey(repoURL, cleanBranch)
	existing, ok := branchMap[key]
	if !ok {
		return nil
	}
	if reqEpoch < existing.Epoch {
		return staleEpochResp(state.CurrentEpoch)
	}
	if existing.Epoch == reqEpoch && existing.BaseSHA != baseSHA {
		return errorResp(errCodeConflict, fmt.Sprintf("branch %q already registered at epoch %d with base_sha %s (got %s)",
			cleanBranch, reqEpoch, existing.BaseSHA, baseSHA))
	}
	return nil
}

// registerManagedBranchLocally is the slice-108b async mode: the registration is fenced, recorded and
// queued inside this turn and only published afterwards, so the node never blocks on the RunActor.
func (a *NodeActor) registerManagedBranchLocally(ctx context.Context, reqEpoch uint64, repoURL, cleanBranch, baseSHA string, kind RefKind) (*EpochFencedResp, error) {
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if resp := a.validateLocalManagedBranch(ctx, state, repoURL, cleanBranch, baseSHA, kind, reqEpoch); resp != nil {
		a.mu.Unlock()
		return resp, nil
	}

	branchMap := state.RegisteredWorkBranches
	if kind == RefKindCheckpoint {
		branchMap = state.RegisteredCheckpointBranches
	}
	if existing, ok := branchMap[a.branchRegistrationKey(repoURL, cleanBranch)]; ok {
		if reqEpoch < existing.Epoch {
			resp := staleEpochResp(state.CurrentEpoch)
			a.mu.Unlock()
			return resp, nil
		}
		if existing.Epoch == reqEpoch && existing.BaseSHA != baseSHA {
			a.mu.Unlock()
			return errorResp(errCodeConflict, fmt.Sprintf("branch %q already registered at epoch %d with base_sha %s (got %s)",
				cleanBranch, reqEpoch, existing.BaseSHA, baseSHA)), nil
		}
	}

	if err := a.recordRegisteredBranchLocked(&state, repoURL, cleanBranch, baseSHA, kind, reqEpoch); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	queueWasEmpty := len(state.PendingBranchRegs) == 0
	appendPendingBranchReg(&state, RegisterManagedBranchReq{
		RunID:    state.RunID,
		NodeAddr: state.NodeAddr,
		Epoch:    reqEpoch,
		RepoURL:  repoURL,
		Branch:   cleanBranch,
		BaseSHA:  baseSHA,
		Kind:     kind,
	})
	// The trailing node event carries the full branch snapshot, so refreshing it here is what lets
	// the RunActor converge without a per-registration RPC.
	a.stampRegisteredBranchSnapshot(&state)
	currentEpoch := state.CurrentEpoch
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	// Only a row that just became the head may be published: re-publishing an in-flight head would
	// duplicate a delivery the ack path already owns.
	if queueWasEmpty {
		a.deliverPendingNodeEvents(ctx)
	}
	return &EpochFencedResp{OK: true, CurrentEpoch: currentEpoch}, nil
}

// asyncBranchOutbox reports whether branch registrations travel through the durable node outbox
// instead of the historical inline RunActor RPC.
func (a *NodeActor) asyncBranchOutbox() bool {
	return a.relayPublisher != nil || a.clientProvider != nil
}

// validateOwnedManagedBranchName enforces the exact deterministic name of a node-owned work or
// candidate branch. It is shared by the inline and async registration paths so neither can accept a
// hand-built prefix or another node's ref.
func (a *NodeActor) validateOwnedManagedBranchName(runID, nodeAddr, cleanBranch string, kind RefKind, epoch uint64) *EpochFencedResp {
	var expected string
	switch kind {
	case RefKindWork:
		// A non-managed branch keeps the historical path: the Run notifier decides whether it is a
		// protected source or a plain ownership conflict, so the protected-source verdict is not
		// masked by the exact-name rule.
		if !strings.HasPrefix(cleanBranch, "sofa/work/") {
			return nil
		}
	case RefKindCandidate:
	default:
		return nil
	}
	owned, err := a.domain.OwnedRef(kind, runID, nodeAddr, epoch)
	if err != nil {
		return nil
	}
	expected = owned
	if cleanBranch != expected {
		return errorResp(errCodeBranchOwnershipConflict, fmt.Sprintf("branch %q is not the managed branch %q of node %q",
			cleanBranch, expected, nodeAddr))
	}
	return nil
}

// validateLocalManagedBranch applies the epoch fence, the protected-source/base-SHA fencing and the
// exact managed-branch ownership rule of the Run ledger inside the node's own turn. It returns nil
// when the registration is legal.
func (a *NodeActor) validateLocalManagedBranch(ctx context.Context, state persistedNodeState, repoURL, cleanBranch, baseSHA string, kind RefKind, reqEpoch uint64) *EpochFencedResp {
	if reqEpoch != state.CurrentEpoch {
		return staleEpochResp(state.CurrentEpoch)
	}
	expected, err := a.domain.OwnedRef(kind, state.RunID, state.NodeAddr, reqEpoch)
	if err != nil {
		return errorResp(errCodeInvalidInput, err.Error())
	}
	// The protected-source / base-SHA verdict is decided first: a protected source branch can never
	// carry a managed name, so classifying it as an ownership conflict would hide the real reason.
	var sources []SourceRef
	if state.Dispatch != nil {
		sources = state.Dispatch.ProtectedSources
	}
	if err := a.domain.ValidateRefRegistration(ctx, RefRegistration{
		RunID:            state.RunID,
		NodeAddr:         state.NodeAddr,
		Epoch:            reqEpoch,
		RepoURL:          repoURL,
		Name:             cleanBranch,
		Revision:         baseSHA,
		Kind:             kind,
		ProtectedSources: sources,
	}); err != nil {
		return a.mapDomainErrToResp(err)
	}
	if cleanBranch != expected {
		return errorResp(errCodeBranchOwnershipConflict, fmt.Sprintf("branch %q is not the managed branch %q of node %q",
			cleanBranch, expected, state.NodeAddr))
	}
	return nil
}

func (a *NodeActor) recordRegisteredBranchLocked(state *persistedNodeState, repoURL, cleanBranch, baseSHA string, kind RefKind, reqEpoch uint64) error {
	entry := registeredBranchEntry{
		RepoURL: repoURL,
		Branch:  cleanBranch,
		BaseSHA: baseSHA,
		Epoch:   reqEpoch,
	}
	if kind == RefKindCheckpoint {
		if state.RegisteredCheckpointBranches == nil {
			state.RegisteredCheckpointBranches = make(map[string]registeredBranchEntry)
		}
		state.RegisteredCheckpointBranches[a.branchRegistrationKey(repoURL, cleanBranch)] = entry
		return nil
	}
	if state.RegisteredWorkBranches == nil {
		state.RegisteredWorkBranches = make(map[string]registeredBranchEntry)
	}
	state.RegisteredWorkBranches[a.branchRegistrationKey(repoURL, cleanBranch)] = entry
	return nil
}

// BeginCheckpoint verifies req.Epoch == CurrentEpoch, allocates a monotonic Seq, and persists a StatusPending record.
func (a *NodeActor) BeginCheckpoint(ctx context.Context, req *BeginCheckpointReq) (*BeginCheckpointResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: begin checkpoint request is nil")
	}
	cleanBranch, err := a.domain.NormalizeRef(req.Branch)
	if err != nil {
		return &BeginCheckpointResp{ErrorCode: errCodeInvalidInput, ErrorMessage: err.Error()}, nil
	}
	if err := a.hooks.ValidateCheckpoint(ctx, req.Epoch, CheckpointRef{Revision: req.InitialSHA, WorkspaceRef: cleanBranch}); err != nil {
		return &BeginCheckpointResp{ErrorCode: errCodeInvalidBaseSHA, ErrorMessage: "initial_sha " + req.InitialSHA}, nil
	}
	if err := req.Diary.Validate(); err != nil {
		return &BeginCheckpointResp{ErrorCode: errCodeInvalidInput, ErrorMessage: err.Error()}, nil
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if req.Epoch != state.CurrentEpoch {
		return &BeginCheckpointResp{
			StaleEpoch:   true,
			CurrentEpoch: state.CurrentEpoch,
			ErrorCode:    errCodeStaleEpoch,
		}, nil
	}

	seq := state.NextCheckpointSeq
	state.NextCheckpointSeq++
	timelineSeq := a.nextTimelineSeqLocked(&state)
	state.Checkpoints = append(state.Checkpoints, checkpoint.CheckpointRecord{
		Seq:         seq,
		TimelineSeq: timelineSeq,
		Epoch:       req.Epoch,
		Branch:      cleanBranch,
		BaseSHA:     checkpointBranchBaseSHA(state.RegisteredCheckpointBranches, req.Epoch, cleanBranch),
		InitialSHA:  req.InitialSHA,
		Diary:       cloneDiaryInput(req.Diary),
		Status:      checkpoint.StatusPending,
	})
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, err
	}
	return &BeginCheckpointResp{Seq: seq, CurrentEpoch: state.CurrentEpoch}, nil
}

// AppendFinalSHA verifies req.Epoch == CurrentEpoch and appends a new Git commit SHA onto a pending checkpoint.
func (a *NodeActor) AppendFinalSHA(ctx context.Context, req *AppendFinalSHAReq) (*EpochFencedResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: append final sha request is nil")
	}
	if err := a.hooks.ValidatePublish(ctx, req.Epoch, PublishPayload{Epoch: req.Epoch, Ref: CheckpointRef{Revision: req.FinalSHA}}); err != nil {
		return errorResp(errCodeInvalidBaseSHA, "final_sha "+req.FinalSHA), nil
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if req.Epoch != state.CurrentEpoch {
		return staleEpochResp(state.CurrentEpoch), nil
	}
	idx := findCheckpointIndex(state.Checkpoints, req.Seq)
	if idx < 0 {
		return errorResp(errCodeNotFound, fmt.Sprintf("checkpoint seq %d not found", req.Seq)), nil
	}
	if state.Checkpoints[idx].Epoch != req.Epoch {
		return staleEpochResp(state.CurrentEpoch), nil
	}
	if state.Checkpoints[idx].Status != checkpoint.StatusPending {
		return errorResp(errCodeConflict, fmt.Sprintf("checkpoint seq %d has status %s, expected %s", req.Seq, state.Checkpoints[idx].Status, checkpoint.StatusPending)), nil
	}

	state.Checkpoints[idx].FinalSHA = req.FinalSHA
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, err
	}
	return &EpochFencedResp{OK: true, CurrentEpoch: state.CurrentEpoch}, nil
}

// CompleteCheckpoint verifies req.Epoch == CurrentEpoch, records ArtifactsSnapshot, and marks StatusComplete.
func (a *NodeActor) CompleteCheckpoint(ctx context.Context, req *CompleteCheckpointReq) (*EpochFencedResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: complete checkpoint request is nil")
	}
	if err := a.hooks.ValidatePublish(ctx, req.Epoch, PublishPayload{Epoch: req.Epoch, Ref: CheckpointRef{Revision: req.FinalSHA}}); err != nil {
		return errorResp(errCodeInvalidBaseSHA, "final_sha "+req.FinalSHA), nil
	}
	if req.ArtifactsSnapshot != nil {
		if err := blob.ValidateKey(req.ArtifactsSnapshot.Key); err != nil {
			return errorResp(errCodeBlobInvalidKey, err.Error()), nil
		}
		if !blob.IsValidSHA256Hex(req.ArtifactsSnapshot.SHA256) {
			return errorResp(errCodeBlobDigestMismatch, fmt.Sprintf("invalid snapshot sha256 %q", req.ArtifactsSnapshot.SHA256)), nil
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if req.Epoch != state.CurrentEpoch {
		return staleEpochResp(state.CurrentEpoch), nil
	}
	idx := findCheckpointIndex(state.Checkpoints, req.Seq)
	if idx < 0 {
		return errorResp(errCodeNotFound, fmt.Sprintf("checkpoint seq %d not found", req.Seq)), nil
	}
	if state.Checkpoints[idx].Epoch != req.Epoch {
		return staleEpochResp(state.CurrentEpoch), nil
	}
	if state.Checkpoints[idx].Status != checkpoint.StatusPending {
		return errorResp(errCodeConflict, fmt.Sprintf("checkpoint seq %d has status %s, expected %s", req.Seq, state.Checkpoints[idx].Status, checkpoint.StatusPending)), nil
	}
	if state.Checkpoints[idx].FinalSHA != "" && state.Checkpoints[idx].FinalSHA != req.FinalSHA {
		return errorResp(errCodeConflict, fmt.Sprintf("checkpoint seq %d final_sha mismatch: recorded %s, got %s", req.Seq, state.Checkpoints[idx].FinalSHA, req.FinalSHA)), nil
	}

	state.Checkpoints[idx].FinalSHA = req.FinalSHA
	state.Checkpoints[idx].ArtifactsSnapshot = cloneObjectMeta(req.ArtifactsSnapshot)
	state.Checkpoints[idx].Status = checkpoint.StatusComplete
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, err
	}
	return &EpochFencedResp{OK: true, CurrentEpoch: state.CurrentEpoch}, nil
}

// ListCheckpoints returns deep copies of all checkpoint records ordered newest-to-oldest (Seq descending).
func (a *NodeActor) ListCheckpoints(ctx context.Context, _ *ListCheckpointsReq) (*ListCheckpointsResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	out := cloneCheckpointRecords(state.Checkpoints)
	sort.Slice(out, func(i, j int) bool {
		return out[i].Seq > out[j].Seq
	})
	return &ListCheckpointsResp{Records: out}, nil
}

// drainInterjectionsLocked drains the pending FIFO queue for one session role and stamps the audit
// log entries it handed out. A `both` message stays queued until every target role has drained it, so
// the Worker and QC never steal each other's delivery. Callers must hold a.mu and persist the state.
func drainInterjectionsLocked(state *persistedNodeState, role string, now time.Time) []session.HumanInterjection {
	if len(state.PendingInterjections) == 0 {
		return nil
	}
	role = normalizeInterjectionRole(role)
	records := make(map[string]*InterjectionRecord, len(state.InterjectionLog))
	for i := range state.InterjectionLog {
		records[state.InterjectionLog[i].ID] = &state.InterjectionLog[i]
	}

	remaining := make([]session.HumanInterjection, 0, len(state.PendingInterjections))
	var drained []session.HumanInterjection
	for _, item := range state.PendingInterjections {
		rec := records[item.ID]
		target := item.Target
		if rec != nil && rec.Target != "" {
			target = rec.Target
		}
		if !session.InterjectionTargetIncludesRole(target, role) {
			remaining = append(remaining, item)
			continue
		}
		item.Target = target
		if rec != nil {
			if slices.Contains(rec.DeliveredTo, role) {
				// Defensive: a already-consumed item must never be re-delivered to the same role.
				if !interjectionFullyDelivered(rec) {
					remaining = append(remaining, item)
				}
				continue
			}
			rec.DeliveredTo = append(rec.DeliveredTo, role)
			markInterjectionDeliveryLocked(rec, now)
			drained = append(drained, item)
			if !interjectionFullyDelivered(rec) {
				remaining = append(remaining, item)
			}
			continue
		}
		// A record-less queue item predates delivery tracking: treat the drain as final.
		drained = append(drained, item)
	}
	state.PendingInterjections = remaining
	return drained
}

func normalizeInterjectionRole(role string) string {
	normalized, err := session.NormalizeInterjectionTarget(role)
	if err != nil {
		return session.InterjectionTargetWorker
	}
	return normalized
}

// markInterjectionDeliveryLocked derives the record status from its per-role delivery ledger.
func markInterjectionDeliveryLocked(rec *InterjectionRecord, now time.Time) {
	if rec.DrainedAt == nil {
		rec.DrainedAt = &now
	}
	switch {
	case !interjectionFullyDelivered(rec):
		rec.Status = InterjectionStatusPartiallyDrained
	case rec.WaitForConfirmation:
		rec.Status = InterjectionStatusAwaitingConfirmation
	default:
		rec.Status = InterjectionStatusDrained
	}
}

// interjectionFullyDelivered reports whether every role the target reaches has drained the record.
func interjectionFullyDelivered(rec *InterjectionRecord) bool {
	for _, role := range session.InterjectionDeliveryRoles(rec.Target) {
		if !slices.Contains(rec.DeliveredTo, role) {
			return false
		}
	}
	return true
}

// hasPendingInterjectionForRole reports whether an undrained item targets role.
func hasPendingInterjectionForRole(state *persistedNodeState, role string) bool {
	if len(state.PendingInterjections) == 0 {
		return false
	}
	role = normalizeInterjectionRole(role)
	records := make(map[string]InterjectionRecord, len(state.InterjectionLog))
	for _, rec := range state.InterjectionLog {
		records[rec.ID] = rec
	}
	for _, item := range state.PendingInterjections {
		target := item.Target
		if rec, ok := records[item.ID]; ok && rec.Target != "" {
			target = rec.Target
		}
		if !session.InterjectionTargetIncludesRole(target, role) {
			continue
		}
		if rec, ok := records[item.ID]; ok && slices.Contains(rec.DeliveredTo, role) {
			continue
		}
		return true
	}
	return false
}

// EnqueueInterjection appends a live human interjection to the FIFO queue and audit log, and picks
// the wake path mandated by the node status. Every state mutation happens inside one critical
// section, so a rejected wake leaves the state untouched.
func (a *NodeActor) EnqueueInterjection(ctx context.Context, req *EnqueueInterjectionReq) (*EnqueueInterjectionResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: enqueue interjection request is nil")
	}
	msg, target, workerTargeted, err := validateInterjectionRequest(req)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	now := a.clock()
	status := state.Status
	paused := req.RunPaused || state.ManualPaused || status == StatusPaused
	if err := guardInterjectionStatusLocked(&state, status); err != nil {
		a.mu.Unlock()
		return nil, err
	}

	rec := appendInterjectionLocked(&state, req.ID, msg, target, req.WaitForConfirmation, req.Source, now)
	// The human message belongs to the epoch the human wrote it in, so it is recorded before any
	// epoch bump of the resume path below. The entry is tagged with the queue identity so a later
	// bootstrap consumes the FIFO record instead of delivering the same message twice. A QC-only
	// message is not a Worker board message, so it never arms the Worker reply gate.
	if entry := a.appendConversationEntryWithIdentityLocked(&state, session.ConversationKindHumanMessage, msg, rec.ID, workerTargeted, now); entry != nil {
		entry.Target = target
	}

	wake, newEpoch := a.resolveInterjectionWakeLocked(&state, msg, workerTargeted, paused, now)

	resp := &EnqueueInterjectionResp{
		ID:                  rec.ID,
		Target:              rec.Target,
		WaitForConfirmation: rec.WaitForConfirmation,
		Status:              rec.Status,
		QueuedCount:         len(state.PendingInterjections),
		Epoch:               state.CurrentEpoch,
		AutoResumed:         wake,
	}
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	if wake {
		a.deliverPendingNodeEvents(ctx)
		if a.relayPublisher != nil {
			a.wakeTryDispatchAsync(ctx, "interjection_wake")
			return resp, nil
		}
		// Dispatch is best effort: the QUEUED_SLOT retry reminder re-drives it, and returning an
		// error here would make the caller retry a message that is already persisted.
		_, _ = a.dispatchCurrentEpoch(ctx, newEpoch, true)
	}
	return resp, nil
}

func validateInterjectionRequest(req *EnqueueInterjectionReq) (msg, target string, workerTargeted bool, err error) {
	msg = strings.TrimSpace(req.Message)
	if msg == "" {
		return "", "", false, errors.New("node: interjection message is required")
	}
	target, err = session.NormalizeInterjectionTarget(req.Target)
	if err != nil {
		return "", "", false, err
	}
	return msg, target, session.InterjectionTargetIncludesRole(target, session.InterjectionTargetWorker), nil
}

// guardInterjectionStatusLocked rejects a chat message that could re-open a terminal node or bypass
// a pending decision card.
func guardInterjectionStatusLocked(state *persistedNodeState, status NodeStatus) error {
	// 1. A terminal node can never be woken by chat and never records a message, regardless of the
	// pause flags: a pause may not re-open a finished node.
	if isTerminalStatus(status) {
		return fmt.Errorf("%w: node status %s cannot be woken by a board message", ErrInvalidState, status)
	}
	// 2. A pending trap card is the only legal way to resolve a human gate; chat must not bypass it.
	if status == StatusWaitingHuman {
		if card := pendingSubmitDecisionOnlyCardLocked(state); card != nil {
			return fmt.Errorf("%w: pending %s decision %q must be resolved with SubmitDecision",
				ErrInvalidDecision, card.Kind, card.CardID)
		}
	}
	return nil
}

// resolveInterjectionWakeLocked records the role-specific wake semantics without touching the
// commentably-recorded message. It reports whether the node must be dispatched and at which epoch.
func (a *NodeActor) resolveInterjectionWakeLocked(
	state *persistedNodeState,
	msg string,
	workerTargeted bool,
	paused bool,
	now time.Time,
) (bool, uint64) {
	switch {
	case paused:
		// Record-only: keep status, epoch and lease, and never dispatch.
		return false, 0
	case state.Status == StatusFailed:
		// Recovery mirrors OnWorkerDead: epoch++, pruned events, cleared lease, QUEUED_SLOT. The QC
		// ledger snapshot is deliberately retained so the resumed agent keeps its review history.
		return true, a.prepareHumanWakeLocked(state, now)
	case state.Status == StatusWaitingHuman:
		if !workerTargeted {
			// QC guidance can never answer a human gate: keep the node parked and deliver the message
			// on its next QC round instead of settling the card or opening a new epoch.
			return false, 0
		}
		// The chat reply settles the pending (non-trap) card itself, so the card can never be
		// answered twice: the human text becomes the recorded answer and the node resumes.
		answerPendingCardsWithMessageLocked(state, msg, now)
		return true, a.prepareHumanWakeLocked(state, now)
	default:
		// RUNNING keeps the existing mid-flight injection behaviour: the message waits in the FIFO
		// queue and is drained by the live session. PENDING/QUEUED_SLOT just queue it.
		return false, 0
	}
}

// prepareHumanWakeLocked advances the execution epoch and parks the node in QUEUED_SLOT. Callers
// must hold a.mu, must already have appended the human conversation entry, and must save the state
// before unlocking. It mirrors the SubmitDecision / OnWorkerDead resume path exactly.
func (a *NodeActor) prepareHumanWakeLocked(state *persistedNodeState, now time.Time) uint64 {
	state.CurrentEpoch++
	prunePendingIntermediateEventsBelowEpoch(state, state.CurrentEpoch)
	clearLeaseLocked(state)
	state.Status = StatusQueuedSlot
	state.ManualPaused = false
	state.PausePending = false
	state.Outcome = nil
	state.LastError = ""
	a.upsertPendingEventAck(state, NodeEventNotification{
		RunID:      state.RunID,
		NodeAddr:   state.NodeAddr,
		Epoch:      state.CurrentEpoch,
		Status:     StatusQueuedSlot,
		OccurredAt: now,
	})
	return state.CurrentEpoch
}

// PostBoardMessage records the agent reply posted through sofa_post_message under epoch fencing and
// settles the unreplied human counter. A stale epoch, a blank message or a terminal node mutates
// nothing, so a late reply can never corrupt a superseded epoch.
func (a *NodeActor) PostBoardMessage(ctx context.Context, req *PostBoardMessageReq) (*PostBoardMessageResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: post board message request is nil")
	}

	a.mu.Lock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if req.Epoch != state.CurrentEpoch {
		resp := &PostBoardMessageResp{
			StaleEpoch:   true,
			CurrentEpoch: state.CurrentEpoch,
			ErrorCode:    errCodeStaleEpoch,
			ErrorMessage: "stale execution epoch",
		}
		a.mu.Unlock()
		return resp, nil
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		resp := &PostBoardMessageResp{CurrentEpoch: state.CurrentEpoch, ErrorCode: errCodeInvalidInput, ErrorMessage: "text is required"}
		a.mu.Unlock()
		return resp, nil
	}
	if isTerminalStatus(state.Status) {
		resp := &PostBoardMessageResp{
			CurrentEpoch: state.CurrentEpoch,
			ErrorCode:    errCodeInvalidState,
			ErrorMessage: fmt.Sprintf("node status %s cannot accept a board message", state.Status),
		}
		a.mu.Unlock()
		return resp, nil
	}
	// A pending trap card is unanswerable by the agent: only SubmitDecision may clear the gate, so a
	// board reply here would settle the message behind a gate that is still open.
	if card := pendingSubmitDecisionOnlyCardLocked(&state); card != nil {
		resp := &PostBoardMessageResp{
			CurrentEpoch: state.CurrentEpoch,
			ErrorCode:    errCodeInvalidState,
			ErrorMessage: fmt.Sprintf("pending %s decision %q must be resolved with SubmitDecision", card.Kind, card.CardID),
		}
		a.mu.Unlock()
		return resp, nil
	}
	// This is the Agent replying on the node board (sofa_post_message), not a human message: the
	// reply lands as an agent_reply entry and settles every human message it answers. A crash after
	// this point is harmless because the timeline already shows the reply, so the next epoch never
	// has to force the agent to post again.
	now := a.clock()
	entry := a.appendConversationEntryLocked(&state, session.ConversationKindAgentReply, text, false, now)
	state.PendingUnrepliedHumanCount = 0

	resp := &PostBoardMessageResp{
		OK:           true,
		CurrentEpoch: state.CurrentEpoch,
		Seq:          entry.TimelineSeq,
		Reply:        text,
	}
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()
	return resp, nil
}

// ListConversation returns entries after the exclusive AfterSeq cursor in ascending timeline order.
// It is a read-only, epoch-agnostic projection of the append-only board conversation.
func (a *NodeActor) ListConversation(ctx context.Context, req *ListConversationReq) (*ListConversationResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var afterSeq uint64
	if req != nil {
		afterSeq = req.AfterSeq
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	entries := make([]session.ConversationEntry, 0, len(state.Conversation))
	for _, entry := range state.Conversation {
		if entry.TimelineSeq > afterSeq {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].TimelineSeq < entries[j].TimelineSeq })
	return &ListConversationResp{
		OK:                         true,
		Entries:                    entries,
		PendingUnrepliedHumanCount: state.PendingUnrepliedHumanCount,
		CurrentEpoch:               state.CurrentEpoch,
	}, nil
}

// BootstrapSessionContext returns checkpoints, board conversation and the still-pending human
// interjections in ONE atomic read, and drains the interjection queue it returns. A second call
// therefore can never deliver the same message again. A stale epoch returns a lossless fence and
// leaves the queue untouched.
func (a *NodeActor) BootstrapSessionContext(ctx context.Context, req *BootstrapSessionContextReq) (*BootstrapSessionContextResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: bootstrap session context request is nil")
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	// Draining the queue is a state mutation, so an unspecified epoch (0) is a fence failure here,
	// never a synonym for "the current epoch": no other mutating RPC accepts it either. The check is
	// explicit so the rule holds even if a state store ever reports a zero epoch.
	if req.Epoch == 0 || req.Epoch != state.CurrentEpoch {
		return &BootstrapSessionContextResp{
			StaleEpoch:   true,
			CurrentEpoch: state.CurrentEpoch,
		}, nil
	}

	checkpointsOut := cloneCheckpointRecords(state.Checkpoints)
	sort.Slice(checkpointsOut, func(i, j int) bool { return checkpointsOut[i].Seq < checkpointsOut[j].Seq })
	role := normalizeInterjectionRole(req.Role)
	conversationOut := session.FilterConversationForRole(slices.Clone(state.Conversation), role)
	sort.Slice(conversationOut, func(i, j int) bool { return conversationOut[i].TimelineSeq < conversationOut[j].TimelineSeq })
	pending := drainInterjectionsLocked(&state, role, a.clock())

	resp := &BootstrapSessionContextResp{
		OK:                    true,
		CurrentEpoch:          state.CurrentEpoch,
		Checkpoints:           checkpointsOut,
		Conversation:          conversationOut,
		UnrepliedHumanCount:   state.PendingUnrepliedHumanCount,
		RestoredCheckpointSeq: latestCompletedCheckpointSeq(&state),
		NextTimelineSeq:       state.NextTimelineSeq,
		PendingInterjections:  pending,
	}
	if len(pending) > 0 {
		if err := a.saveStateLocked(ctx, state); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// DrainInterjections atomically drains pending human interjections; when req.Epoch > 0, enforces epoch fencing.
func (a *NodeActor) DrainInterjections(ctx context.Context, req *DrainInterjectionsReq) (*DrainInterjectionsResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if req != nil && req.Epoch > 0 && req.Epoch != state.CurrentEpoch {
		return &DrainInterjectionsResp{
			StaleEpoch:   true,
			CurrentEpoch: state.CurrentEpoch,
		}, nil
	}
	if len(state.PendingInterjections) == 0 {
		return &DrainInterjectionsResp{CurrentEpoch: state.CurrentEpoch}, nil
	}

	drained := drainInterjectionsLocked(&state, req.Role, a.clock())
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, err
	}
	return &DrainInterjectionsResp{
		Items:        drained,
		CurrentEpoch: state.CurrentEpoch,
	}, nil
}

// HasPendingInterjections reports whether undrained interjections remain for the requested role.
func (a *NodeActor) HasPendingInterjections(ctx context.Context, req *HasPendingInterjectionsReq) (*HasPendingInterjectionsResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	role := ""
	if req != nil {
		role = req.Role
	}
	return &HasPendingInterjectionsResp{HasPending: hasPendingInterjectionForRole(&state, role)}, nil
}

// SaveQCLedgerSnapshot persists the cross-round QC ledger snapshot under strict epoch fencing.
func (a *NodeActor) SaveQCLedgerSnapshot(ctx context.Context, req *SaveQCLedgerSnapshotReq) (*EpochFencedResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		return nil, errors.New("node: save qc ledger snapshot request is nil")
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	if req.Epoch != state.CurrentEpoch {
		return staleEpochResp(state.CurrentEpoch), nil
	}
	state.QCLedgerSnapshot = append([]byte(nil), req.Snapshot...)
	if err := a.saveStateLocked(ctx, state); err != nil {
		return nil, err
	}
	return &EpochFencedResp{OK: true, CurrentEpoch: state.CurrentEpoch}, nil
}

// LoadQCLedgerSnapshot returns a defensive copy of the saved QC ledger snapshot.
func (a *NodeActor) LoadQCLedgerSnapshot(ctx context.Context, _ *LoadQCLedgerSnapshotReq) (*LoadQCLedgerSnapshotResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return nil, err
	}
	return &LoadQCLedgerSnapshotResp{Snapshot: append([]byte(nil), state.QCLedgerSnapshot...)}, nil
}

type dispatchPlan struct {
	spec     *DispatchSpec
	runID    string
	nodeAddr string
	claimSeq uint64
	// leaseKey is the acquisition key this dispatch must claim. It is normally
	// derived from run/node/epoch/ClaimSeq, but a QUEUED_SLOT node resumes the
	// key it already persisted so an upgrade never renames a live reservation.
	leaseKey      string
	issuedAt      time.Time
	actorID       string
	cfgResolver   ConfigResolver
	slotMgr       SlotManager
	dispatcher    WorkerDispatcher
	remSched      ReminderScheduler
	retryInterval time.Duration
	remName       string
}

func claimSeqOrFirst(seq uint64) uint64 {
	if seq == 0 {
		return 1
	}
	return seq
}

// queuedClaimKey returns the acquisition key of a persisted QUEUED_SLOT node
// when it names this exact run/node/epoch. Pre-Slice-202 nodes persisted the
// key without the /c<seq> suffix, so the key is matched by prefix instead of
// assuming the current format. Reusing it lets the upgraded node consume the
// pending claim and its drain reservation it already owns instead of creating
// a second, orphaned key the old reservation will block forever.
func queuedClaimKey(state persistedNodeState, runID, nodeAddr string, epoch uint64, fallbackSeq uint64) (string, uint64) {
	if state.Status != StatusQueuedSlot || state.LeaseKey == "" {
		return "", fallbackSeq
	}
	prefix := fmt.Sprintf("%s/%s/e%d", runID, nodeAddr, epoch)
	if state.LeaseKey == prefix {
		return state.LeaseKey, fallbackSeq
	}
	suffix, ok := strings.CutPrefix(state.LeaseKey, prefix+"/c")
	if !ok || suffix == "" {
		return "", fallbackSeq
	}
	seq, err := strconv.ParseUint(suffix, 10, 64)
	if err != nil || seq == 0 {
		return "", fallbackSeq
	}
	return state.LeaseKey, seq
}

// claimSeqForQueuedKey resolves the sequence the queued key encodes, falling
// back to the next sequence for a legacy key that predates the /c<seq> suffix.
func claimSeqForQueuedKey(state persistedNodeState, key string) uint64 {
	prefix := fmt.Sprintf("%s/%s/e%d/c", state.RunID, state.NodeAddr, state.CurrentEpoch)
	if suffix, ok := strings.CutPrefix(key, prefix); ok {
		if seq, err := strconv.ParseUint(suffix, 10, 64); err == nil && seq > 0 {
			return seq
		}
	}
	return claimSeqOrFirst(state.ClaimSeq)
}

func (a *NodeActor) dispatchCurrentEpoch(ctx context.Context, expectedEpoch uint64, notifyRun bool) (*StartOrResumeResp, error) {
	plan, resp, err := a.prepareDispatchPlan(ctx, expectedEpoch)
	if err != nil || resp != nil {
		return resp, err
	}
	// Retry claim releases that a previous cancellation could not confirm after the actor mutex is
	// released and before any credential/claim work, so a transient registry failure delays a
	// cancelled claim's release by one sweep instead of until the pending TTL.
	a.flushPendingReleases(ctx, plan.slotMgr)
	resolvedEnv, secretKeys, resp, err := a.resolveDispatchCredentials(ctx, plan, expectedEpoch, notifyRun)
	if err != nil || resp != nil {
		return resp, err
	}
	claimResp, resp, err := a.claimWorkerSlot(ctx, plan, expectedEpoch, notifyRun)
	if err != nil || resp != nil {
		return resp, err
	}
	state, resp, err := a.commitRunningClaim(ctx, plan, claimResp, expectedEpoch, notifyRun)
	if err != nil || resp != nil {
		return resp, err
	}
	return a.startDispatchedWorker(ctx, plan, state, claimResp, resolvedEnv, secretKeys, expectedEpoch, notifyRun)
}

func (a *NodeActor) prepareDispatchPlan(ctx context.Context, expectedEpoch uint64) (dispatchPlan, *StartOrResumeResp, error) {
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return dispatchPlan{}, nil, err
	}
	if state.CurrentEpoch == expectedEpoch && state.PausePending && !isTerminalStatus(state.Status) {
		// No daemon task exists yet for this attempt, so a pending cooperative pause is settled here
		// without an abort RPC and without touching the epoch.
		a.pauseNodeFromPendingLocked(&state)
		if saveErr := a.saveStateLocked(ctx, state); saveErr != nil {
			a.mu.Unlock()
			return dispatchPlan{}, nil, saveErr
		}
		resp := &StartOrResumeResp{
			Accepted:        false,
			Epoch:           state.CurrentEpoch,
			Status:          state.Status,
			LeaseID:         state.LeaseID,
			WorkerProcessID: state.WorkerProcessID,
			WorkerAppID:     state.WorkerAppID,
		}
		a.mu.Unlock()
		a.deliverPendingNodeEvents(ctx)
		return dispatchPlan{}, resp, nil
	}
	if state.CurrentEpoch != expectedEpoch || state.ManualPaused || state.Dispatch == nil || isTerminalStatus(state.Status) {
		resp := &StartOrResumeResp{
			Accepted:        false,
			Epoch:           state.CurrentEpoch,
			Status:          state.Status,
			LeaseID:         state.LeaseID,
			WorkerProcessID: state.WorkerProcessID,
			WorkerAppID:     state.WorkerAppID,
		}
		a.mu.Unlock()
		return dispatchPlan{}, resp, nil
	}
	claimSeq := claimSeqOrFirst(state.ClaimSeq)
	leaseKey, claimSeq := queuedClaimKey(state, state.RunID, state.NodeAddr, expectedEpoch, claimSeq)
	if leaseKey == "" {
		leaseKey = fmt.Sprintf("%s/%s/e%d/c%d", state.RunID, state.NodeAddr, expectedEpoch, claimSeq)
	}
	issuedAt, issueErr := a.claimIssuanceLocked(ctx, &state, leaseKey)
	if issueErr != nil {
		a.mu.Unlock()
		return dispatchPlan{}, nil, issueErr
	}
	plan := dispatchPlan{
		spec:          cloneDispatchSpec(state.Dispatch),
		runID:         state.RunID,
		nodeAddr:      state.NodeAddr,
		claimSeq:      claimSeq,
		leaseKey:      leaseKey,
		issuedAt:      issuedAt,
		actorID:       a.effectiveActorID(),
		cfgResolver:   a.configResolver,
		slotMgr:       a.slotManager,
		dispatcher:    a.workerDispatcher,
		remSched:      a.reminderScheduler,
		retryInterval: a.slotRetryInterval,
		remName:       a.reminderName,
	}
	a.mu.Unlock()
	return plan, nil, nil
}

// claimIssuanceLocked returns the immutable first IssuedAt of leaseKey. A brand
// new acquisition key is stamped and persisted before the ClaimSlot RPC leaves
// the actor, so a dropped request or an actor restart cannot mint a later
// deadline for the same key. The caller must hold a.mu.
func (a *NodeActor) claimIssuanceLocked(ctx context.Context, state *persistedNodeState, leaseKey string) (time.Time, error) {
	if state.ClaimIssuedForKey == leaseKey && !state.ClaimIssuedAt.IsZero() {
		return state.ClaimIssuedAt, nil
	}
	state.ClaimIssuedForKey = leaseKey
	state.ClaimIssuedAt = a.clock()
	if err := a.saveStateLocked(ctx, *state); err != nil {
		return time.Time{}, err
	}
	return state.ClaimIssuedAt, nil
}

// resolveDispatchCredentials resolves the minimal managed env + Git credentials outside the actor mutex.
func (a *NodeActor) resolveDispatchCredentials(
	ctx context.Context,
	plan dispatchPlan,
	expectedEpoch uint64,
	notifyRun bool,
) (map[string]string, []string, *StartOrResumeResp, error) {
	keys := collectRequiredKeys(plan.spec)
	if len(keys) == 0 {
		return nil, nil, nil, nil
	}
	if plan.cfgResolver == nil {
		resp, err := a.failDispatch(ctx, expectedEpoch, notifyRun, "node: config resolver unavailable for required keys")
		return nil, nil, resp, err
	}
	resResp, resErr := plan.cfgResolver.ResolveForNode(ctx, &config.ResolveForNodeReq{
		RunID:        plan.runID,
		Namespace:    plan.spec.Namespace,
		RunOverrides: maps.Clone(plan.spec.RunOverrides),
		Keys:         keys,
	})
	if resErr != nil {
		resp, err := a.failDispatch(ctx, expectedEpoch, notifyRun, fmt.Sprintf("resolve node credentials: %v", resErr))
		return nil, nil, resp, err
	}
	if resResp == nil || len(resResp.MissingKeys) > 0 {
		missing := []string(nil)
		if resResp != nil {
			missing = resResp.MissingKeys
		}
		resp, err := a.failDispatch(ctx, expectedEpoch, notifyRun,
			fmt.Sprintf("missing required managed env/secret keys: %s", strings.Join(missing, ", ")))
		return nil, nil, resp, err
	}
	return maps.Clone(resResp.Values), slices.Clone(resResp.SecretKeys), nil, nil
}

// claimWorkerSlot claims the least-load worker slot outside the actor mutex, or parks the node in
// QUEUED_SLOT when no worker fits.
func (a *NodeActor) claimWorkerSlot(
	ctx context.Context,
	plan dispatchPlan,
	expectedEpoch uint64,
	notifyRun bool,
) (*registry.ClaimSlotResp, *StartOrResumeResp, error) {
	if plan.slotMgr == nil {
		resp, err := a.failDispatch(ctx, expectedEpoch, notifyRun, "node: slot manager unavailable")
		return nil, resp, err
	}
	// plan.leaseKey is derived once in prepareDispatchPlan: a resumed QUEUED_SLOT
	// keeps the key it already persisted, so an upgrade never renames the claim
	// that owns the queue position and drain reservation.
	leaseKey := plan.leaseKey
	requireHostSandbox := a.domain.RequiresHostSandbox(plan.spec.Sandboxes, plan.spec.Worker)
	requiredArch := plan.spec.RequiredArch
	if requireHostSandbox {
		// A host sandbox runs directly on the worker machine, so the container platform arch is
		// meaningless: the worker's own GOOS/GOARCH is what serves it.
		requiredArch = ""
	}
	demand := a.domain.SandboxDemand(plan.spec.Sandboxes, plan.spec.Worker)
	claimResp, claimErr := plan.slotMgr.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:           leaseKey,
		OwnerActorType:     ActorType,
		OwnerActorID:       plan.actorID,
		IssuedAt:           plan.issuedAt,
		RequiredArch:       requiredArch,
		RequireHostSandbox: requireHostSandbox,
		RunID:              plan.runID,
		NodeAddr:           plan.nodeAddr,
		MilliCPU:           demand.MilliCPU,
		MemoryBytes:        demand.MemoryBytes,
		RequestedDevices:   demand.Devices,
		Constraints:        demand.Constraints,
		Affinities:         demand.Affinities,
		// Slice 146: the worker instance's dynamically evaluated tolerations ride the claim so a
		// tainted pool admits exactly the nodes that tolerate it.
		Tolerations: a.domain.Tolerations(plan.spec.Worker),
		TaskKind:    registry.TaskKindWorker,
	})
	if claimErr == nil && claimResp != nil && claimResp.Granted {
		return claimResp, nil, nil
	}
	reason := "no healthy worker with available capacity"
	if claimErr != nil {
		reason = claimErr.Error()
	} else if claimResp != nil && claimResp.Reason != "" {
		reason = claimResp.Reason
	}
	retryInterval := plan.retryInterval
	if claimResp != nil && claimResp.Pending && claimResp.RetryAfter > 0 {
		retryInterval = clampSlotRetry(claimResp.RetryAfter)
	}
	resp, err := a.enterQueuedSlot(ctx, expectedEpoch, reason, leaseKey, plan.slotMgr, plan.remSched, notifyRun, plan.actorID, plan.remName, retryInterval)
	return nil, resp, err
}

// commitRunningClaim persists RUNNING + lease info BEFORE StartNode so concurrent Outcome
// callbacks match. Any superseded attempt releases the freshly granted slot.
func (a *NodeActor) commitRunningClaim(
	ctx context.Context,
	plan dispatchPlan,
	claim *registry.ClaimSlotResp,
	expectedEpoch uint64,
	notifyRun bool,
) (persistedNodeState, *StartOrResumeResp, error) {
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		// The grant is already live under this deterministic key. Releasing it here would
		// tombstone the very key the persisted state still derives, so every retry would be
		// refused. Keep the lease: the next dispatch reuses it idempotently once the state
		// store recovers.
		a.scheduleSlotRetry(ctx, plan)
		return persistedNodeState{}, nil, err
	}
	if state.CurrentEpoch == expectedEpoch && state.PausePending && !isTerminalStatus(state.Status) {
		// The pause landed while the slot claim was in flight, so drop the freshly granted lease
		// instead of starting a worker the human already asked to stop.
		a.pauseNodeFromPendingLocked(&state)
		if saveErr := a.saveStateLocked(ctx, state); saveErr != nil {
			a.mu.Unlock()
			releaseClaimSlot(ctx, plan.slotMgr, claim)
			return persistedNodeState{}, nil, saveErr
		}
		resp := &StartOrResumeResp{
			Accepted: false,
			Epoch:    state.CurrentEpoch,
			Status:   state.Status,
		}
		a.mu.Unlock()
		releaseClaimSlot(ctx, plan.slotMgr, claim)
		a.deliverPendingNodeEvents(ctx)
		return persistedNodeState{}, resp, nil
	}
	if state.CurrentEpoch != expectedEpoch || state.ManualPaused || isTerminalStatus(state.Status) {
		resp := &StartOrResumeResp{
			Accepted: false,
			Epoch:    state.CurrentEpoch,
			Status:   state.Status,
		}
		a.mu.Unlock()
		releaseClaimSlot(ctx, plan.slotMgr, claim)
		return persistedNodeState{}, resp, nil
	}

	state.Status = StatusRunning
	state.LeaseID = claim.LeaseID
	state.LeaseKey = claim.LeaseKey
	state.ClaimSeq = plan.claimSeq
	state.WorkerProcessID = claim.ProcessID
	state.WorkerAppID = claim.AppID
	state.AllocatedDevices = slices.Clone(claim.DeviceIDs)
	state.LastError = ""
	// The rollback must restore the PREVIOUS durable event list: upsertPendingEventAck stages
	// a RUNNING notice for a worker StartNode never reached, and persisting that notice would
	// tell RunActor about a start that did not happen.
	prevAcks := cloneNodeEventNotifications(state.PendingEventAcks)
	if notifyRun {
		a.upsertPendingEventAck(&state, NodeEventNotification{
			RunID:      plan.runID,
			NodeAddr:   plan.nodeAddr,
			Epoch:      expectedEpoch,
			Status:     StatusRunning,
			OccurredAt: a.clock(),
		})
	}
	if err := a.saveStateLocked(ctx, state); err != nil {
		retireErr := a.rollbackRunningClaim(ctx, &state, plan, prevAcks, err)
		a.mu.Unlock()
		// Only close the granted key once the advanced ClaimSeq is durable. If the
		// retirement write also failed, keeping the lease live makes the next retry
		// idempotent instead of permanently fencing a key the persisted sequence
		// will keep deriving.
		if retireErr == nil {
			// Retain the release obligation durably: a transient registry error must not
			// strand the old lease while the replacement key takes over the worker.
			a.releaseSlotClaim(ctx, plan.slotMgr, claim.LeaseID, claim.LeaseKey)
		}
		a.scheduleSlotRetry(ctx, plan)
		if retireErr != nil {
			return persistedNodeState{}, nil, errors.Join(err, retireErr)
		}
		return persistedNodeState{}, nil, err
	}
	a.mu.Unlock()
	return state, nil, nil
}

// rollbackRunningClaim persists the retryable side of a failed RUNNING commit.
// The granted key is about to be tombstoned by the caller's release, so the
// durable state must advance ClaimSeq: otherwise the next reminder derives the
// same closed key, re-queues it and livelocks forever. It is called with a.mu
// held and leaves the node QUEUED_SLOT with no lease.
func (a *NodeActor) rollbackRunningClaim(ctx context.Context, state *persistedNodeState, plan dispatchPlan, prevAcks []NodeEventNotification, cause error) error {
	state.Status = StatusQueuedSlot
	state.ClaimSeq = plan.claimSeq + 1
	state.LastError = fmt.Sprintf("node: persist RUNNING: %v", cause)
	// Discard the staged RUNNING notification: the worker never started, so the rollback
	// snapshot must carry exactly the durable events the previous turn committed.
	state.PendingEventAcks = cloneNodeEventNotifications(prevAcks)
	clearLeaseLocked(state)
	return a.saveStateLocked(ctx, *state)
}

// scheduleSlotRetry arms the reminder that recovers a node whose slot grant
// could not be committed. A nil scheduler or anonymous actor is a no-op.
func (a *NodeActor) scheduleSlotRetry(ctx context.Context, plan dispatchPlan) {
	if plan.remSched == nil || plan.actorID == "" {
		return
	}
	_ = plan.remSched.RegisterSlotRetryReminder(ctx, ActorType, plan.actorID, plan.remName, plan.retryInterval, plan.retryInterval)
}

func (a *NodeActor) startDispatchedWorker(
	ctx context.Context,
	plan dispatchPlan,
	state persistedNodeState,
	claim *registry.ClaimSlotResp,
	resolvedEnv map[string]string,
	secretKeys []string,
	expectedEpoch uint64,
	notifyRun bool,
) (*StartOrResumeResp, error) {
	if plan.dispatcher == nil {
		releaseClaimSlot(ctx, plan.slotMgr, claim)
		return a.failDispatch(ctx, expectedEpoch, notifyRun, "node: worker dispatcher unavailable")
	}

	startReq, buildErr := a.buildDaemonStartNodeRequest(ctx, plan.spec, expectedEpoch, claim, resolvedEnv, secretKeys,
		a.presignedGetURLs(ctx, &state, plan.spec), state.PendingArbitrationDirective, state.ArbitrationCompleted, state.PreviousBaselineCheckpoints)
	var startResp daemon.StartNodeResponse
	startErr := buildErr
	if buildErr == nil {
		startResp, startErr = plan.dispatcher.StartNode(ctx, claim.AppID, startReq)
	}
	started := startErr == nil && startResp.Accepted
	if !started {
		errMsg := "worker rejected start_node"
		if startErr != nil {
			errMsg = startErr.Error()
		}
		// Even an explicit rejection closes the acquisition key. The fallback then advances
		// ClaimSeq, so the reminder-driven retry is a fresh request rather than a replay of
		// the tombstoned key.
		releaseClaimSlot(ctx, plan.slotMgr, claim)
		_, _ = plan.slotMgr.ReportSuspect(ctx, &registry.ReportSuspectReq{ProcessID: claim.ProcessID, Reason: errMsg})
		return a.handleStartNodeFailure(ctx, startFailure{
			expectedEpoch: expectedEpoch,
			claim:         claim,
			errMsg:        errMsg,
			unknownRPC:    startErr != nil,
			notifyRun:     notifyRun,
			slotMgr:       plan.slotMgr,
			remSched:      plan.remSched,
			dispatcher:    plan.dispatcher,
			actorID:       plan.actorID,
			remName:       plan.remName,
			retryInterval: plan.retryInterval,
		})
	}

	if plan.remSched != nil && plan.actorID != "" {
		_ = plan.remSched.UnregisterSlotRetryReminder(ctx, ActorType, plan.actorID, plan.remName)
	}
	if notifyRun {
		a.deliverPendingNodeEvents(ctx)
	}

	return &StartOrResumeResp{
		Accepted:        true,
		Epoch:           expectedEpoch,
		Status:          StatusRunning,
		LeaseID:         claim.LeaseID,
		WorkerProcessID: claim.ProcessID,
		WorkerAppID:     claim.AppID,
	}, nil
}

func releaseClaimSlot(ctx context.Context, slotMgr SlotManager, claim *registry.ClaimSlotResp) {
	if slotMgr == nil || claim == nil {
		return
	}
	_, _ = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{
		LeaseID:  claim.LeaseID,
		LeaseKey: claim.LeaseKey,
	})
}

// startFailure carries the already-released StartNode failure into the guarded fallback.
type startFailure struct {
	expectedEpoch uint64
	claim         *registry.ClaimSlotResp
	errMsg        string
	unknownRPC    bool
	notifyRun     bool
	slotMgr       SlotManager
	remSched      ReminderScheduler
	dispatcher    WorkerDispatcher
	actorID       string
	remName       string
	retryInterval time.Duration
}

// handleStartNodeFailure re-locks after StartNode fails and may only fall back when the exact
// execution attempt that issued the RPC still owns the node. The caller has already released the
// claim and reported the suspect process, so a mismatched persisted state must stay untouched.
func (a *NodeActor) handleStartNodeFailure(ctx context.Context, failure startFailure) (*StartOrResumeResp, error) {
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	claim := failure.claim
	if claim == nil {
		a.mu.Unlock()
		return &StartOrResumeResp{Accepted: false, Epoch: state.CurrentEpoch, Status: state.Status}, nil
	}
	if !startFailureOwnsState(state, failure, claim) {
		// A concurrent outcome, pause, reset, rework or newer dispatch already owns the node. Never
		// rewrite that newer state (and never schedule a retry for the superseded attempt).
		resp := &StartOrResumeResp{
			Accepted:        false,
			Epoch:           state.CurrentEpoch,
			Status:          state.Status,
			LeaseID:         state.LeaseID,
			WorkerProcessID: state.WorkerProcessID,
			WorkerAppID:     state.WorkerAppID,
		}
		a.mu.Unlock()
		return resp, nil
	}

	if state.PausePending && !isTerminalStatus(state.Status) {
		resp, err := a.pauseAfterStartFailureLocked(ctx, &state)
		if err != nil {
			a.mu.Unlock()
			return nil, err
		}
		a.mu.Unlock()
		a.deliverPendingNodeEvents(ctx)
		return resp, nil
	}

	resp, saveErr := a.fallbackAfterStartFailureLocked(ctx, &state, failure, claim)
	a.mu.Unlock()

	// An unknown RPC outcome may have left the old-epoch daemon alive. Abort is best effort and must
	// not be skipped just because the fallback state could not be persisted.
	if failure.unknownRPC && failure.dispatcher != nil {
		_, _ = failure.dispatcher.AbortNode(ctx, claim.AppID, daemon.AbortNodeRequest{
			RunID:    respEpochRunID(state),
			NodeAddr: respNodeAddr(state),
			Epoch:    failure.expectedEpoch,
		})
	}
	if saveErr != nil {
		return nil, saveErr
	}
	if failure.remSched != nil && failure.actorID != "" {
		_ = failure.remSched.RegisterSlotRetryReminder(ctx, ActorType, failure.actorID, failure.remName, failure.retryInterval, failure.retryInterval)
	}
	if failure.notifyRun {
		a.deliverPendingNodeEvents(ctx)
	}
	return resp, nil
}

func startFailureOwnsState(state persistedNodeState, failure startFailure, claim *registry.ClaimSlotResp) bool {
	return state.CurrentEpoch == failure.expectedEpoch &&
		state.Status == StatusRunning &&
		state.LeaseID == claim.LeaseID
}

// pauseAfterStartFailureLocked settles a pause that landed while StartNode was in flight. The pause
// intent wins over both the queued fallback and the epoch bump: no daemon task exists for this
// attempt, so there is nothing to abort.
func (a *NodeActor) pauseAfterStartFailureLocked(ctx context.Context, state *persistedNodeState) (*StartOrResumeResp, error) {
	a.pauseNodeFromPendingLocked(state)
	if saveErr := a.saveStateLocked(ctx, *state); saveErr != nil {
		return nil, saveErr
	}
	return &StartOrResumeResp{
		Accepted: false,
		Epoch:    state.CurrentEpoch,
		Status:   state.Status,
	}, nil
}

// fallbackAfterStartFailureLocked records the QUEUED_SLOT fallback, fencing the old epoch when the
// RPC outcome is unknown. It returns the response plus any save error so the caller can still abort
// the possibly-live daemon before surfacing the error.
func (a *NodeActor) fallbackAfterStartFailureLocked(
	ctx context.Context,
	state *persistedNodeState,
	failure startFailure,
	claim *registry.ClaimSlotResp,
) (*StartOrResumeResp, error) {
	if failure.unknownRPC {
		// The RPC may have reached a live daemon: fence it immediately even though the node is
		// falling back to QUEUED_SLOT, then abort the old epoch after releasing the actor lock.
		state.CurrentEpoch++
		prunePendingIntermediateEventsBelowEpoch(state, state.CurrentEpoch)
	}
	state.ClaimSeq = claimSeqOrFirst(state.ClaimSeq) + 1
	clearLeaseLocked(state)
	state.Status = StatusQueuedSlot
	state.LastError = failure.errMsg
	if failure.notifyRun {
		a.upsertPendingEventAck(state, NodeEventNotification{
			RunID:        state.RunID,
			NodeAddr:     state.NodeAddr,
			Epoch:        state.CurrentEpoch,
			Status:       StatusQueuedSlot,
			ErrorMessage: failure.errMsg,
			OccurredAt:   a.clock(),
		})
	}
	resp := &StartOrResumeResp{
		Accepted:     true,
		Epoch:        state.CurrentEpoch,
		Status:       StatusQueuedSlot,
		ErrorMessage: failure.errMsg,
	}
	return resp, a.saveStateLocked(ctx, *state)
}

// respEpochRunID and respNodeAddr read run/node identity from a persisted state snapshot. They are
// tiny helpers so the off-lock abort request never captures the mutable state value by reference.
func respEpochRunID(state persistedNodeState) string { return state.RunID }
func respNodeAddr(state persistedNodeState) string   { return state.NodeAddr }

func (a *NodeActor) enterQueuedSlot(
	ctx context.Context,
	expectedEpoch uint64,
	reason string,
	pendingKey string,
	slotMgr SlotManager,
	remSched ReminderScheduler,
	notifyRun bool,
	actorID, remName string,
	retryInterval time.Duration,
) (*StartOrResumeResp, error) {
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if state.CurrentEpoch == expectedEpoch && state.PausePending && !isTerminalStatus(state.Status) {
		// A cooperative pause landed while StartNode was failing, so the pause intent must win over
		// the queued-slot fallback: keeping the node QUEUED_SLOT would silently drop the request and
		// restart a container the human just asked to stop.
		a.pauseNodeFromPendingLocked(&state)
		if saveErr := a.saveStateLocked(ctx, state); saveErr != nil {
			a.mu.Unlock()
			return nil, saveErr
		}
		resp := &StartOrResumeResp{
			Accepted: false,
			Epoch:    state.CurrentEpoch,
			Status:   state.Status,
		}
		a.mu.Unlock()
		a.releaseSlotClaim(ctx, slotMgr, "", pendingKey)
		a.deliverPendingNodeEvents(ctx)
		return resp, nil
	}
	if state.CurrentEpoch != expectedEpoch || state.ManualPaused || isTerminalStatus(state.Status) ||
		state.Status == StatusPaused {
		// The attempt was cancelled, fenced by a newer epoch, or already finished while ClaimSlot
		// was in flight, so the pending claim this call just created has no owner left. Release it
		// rather than walk away from it (FR-019), and never resurrect QUEUED_SLOT over a pause.
		resp := &StartOrResumeResp{
			Accepted: false,
			Epoch:    state.CurrentEpoch,
			Status:   state.Status,
		}
		a.mu.Unlock()
		a.releaseSlotClaim(ctx, slotMgr, "", pendingKey)
		return resp, nil
	}
	// Keep the pending claim key (never the lease ID: the claim was NOT granted) so pausing,
	// resetting, or reworking the node can cancel the queued claim instead of leaving it to
	// deny other work until the pending TTL expires.
	clearLeaseLocked(&state)
	state.LeaseKey = pendingKey
	state.ClaimSeq = claimSeqForQueuedKey(state, pendingKey)
	state.Status = StatusQueuedSlot
	state.LastError = reason
	if notifyRun {
		a.upsertPendingEventAck(&state, NodeEventNotification{
			RunID:        state.RunID,
			NodeAddr:     state.NodeAddr,
			Epoch:        expectedEpoch,
			Status:       StatusQueuedSlot,
			ErrorMessage: reason,
			OccurredAt:   a.clock(),
		})
	}
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	if remSched != nil && actorID != "" {
		_ = remSched.RegisterSlotRetryReminder(ctx, ActorType, actorID, remName, retryInterval, retryInterval)
	}
	if notifyRun {
		a.deliverPendingNodeEvents(ctx)
	}
	return &StartOrResumeResp{
		Accepted:     true,
		Epoch:        expectedEpoch,
		Status:       StatusQueuedSlot,
		ErrorMessage: reason,
	}, nil
}

// pauseNodeFromPendingLocked settles a pending cooperative pause as PAUSED. It is only reached from
// the dispatch path, before any daemon task exists for this attempt, so it never aborts a worker and
// never bumps the epoch: the pause intent belongs to the epoch that asked for it.
func (a *NodeActor) pauseNodeFromPendingLocked(state *persistedNodeState) NodeEventNotification {
	clearLeaseLocked(state)
	state.Status = StatusPaused
	state.ManualPaused = true
	state.PausePending = false
	ev := NodeEventNotification{
		RunID:        state.RunID,
		NodeAddr:     state.NodeAddr,
		Epoch:        state.CurrentEpoch,
		Status:       StatusPaused,
		ErrorMessage: state.LastError,
		OccurredAt:   a.clock(),
	}
	a.upsertPendingEventAck(state, ev)
	return ev
}

func (a *NodeActor) failDispatch(ctx context.Context, expectedEpoch uint64, notifyRun bool, reason string) (*StartOrResumeResp, error) {
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if state.CurrentEpoch != expectedEpoch {
		resp := &StartOrResumeResp{
			Accepted: false,
			Epoch:    state.CurrentEpoch,
			Status:   state.Status,
		}
		a.mu.Unlock()
		return resp, nil
	}
	clearLeaseLocked(&state)
	state.Status = StatusFailed
	state.LastError = reason
	if notifyRun {
		a.upsertPendingEventAck(&state, NodeEventNotification{
			RunID:        state.RunID,
			NodeAddr:     state.NodeAddr,
			Epoch:        expectedEpoch,
			Status:       StatusFailed,
			ErrorMessage: reason,
			OccurredAt:   a.clock(),
		})
	}
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.mu.Unlock()

	if notifyRun {
		a.deliverPendingNodeEvents(ctx)
	}
	return &StartOrResumeResp{
		Accepted:     false,
		Epoch:        expectedEpoch,
		Status:       StatusFailed,
		ErrorMessage: reason,
	}, nil
}

func (a *NodeActor) effectiveActorID() string {
	return strings.TrimSpace(a.ID())
}

func (a *NodeActor) loadStateLocked(ctx context.Context) (persistedNodeState, error) {
	sm := a.GetStateManager()
	if sm == nil {
		return persistedNodeState{}, errors.New("node: actor state manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	actorID := a.effectiveActorID()
	exists, err := sm.Contains(ctx, nodeStateKey)
	if err != nil {
		return persistedNodeState{}, fmt.Errorf("node: check actor state: %w", err)
	}
	if !exists {
		return defaultNodeState(actorID), nil
	}
	var doc persistedNodeState
	if err := sm.Get(ctx, nodeStateKey, &doc); err != nil {
		return persistedNodeState{}, fmt.Errorf("node: load actor state: %w", err)
	}
	doc.ensureDefaults(actorID)
	return doc.clone(), nil
}

func (a *NodeActor) saveStateLocked(ctx context.Context, state persistedNodeState) error {
	sm := a.GetStateManager()
	if sm == nil {
		return errors.New("node: actor state manager not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := sm.Set(ctx, nodeStateKey, state.clone()); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("node: stage actor state: %w", err)
	}
	if err := sm.Save(ctx); err != nil {
		sm.Flush(ctx)
		return fmt.Errorf("node: save actor state: %w", err)
	}
	return nil
}

// clampSlotRetry keeps registry-advised backoff inside [1s, DefaultClaimRetryInterval] so a
// queued node neither busy-spins nor retries at (or after) the pending TTL, which would race the
// registry expiry and lose its FIFO position and drain reservation.
func clampSlotRetry(d time.Duration) time.Duration {
	if d < time.Second {
		return time.Second
	}
	if d > registry.DefaultClaimRetryInterval {
		return registry.DefaultClaimRetryInterval
	}
	return d
}

func (a *NodeActor) mergeDispatchSpec(prev *DispatchSpec, runID, nodeAddr string, req *StartOrResumeReq) *DispatchSpec {
	out := &DispatchSpec{
		RunID:    runID,
		NodeAddr: nodeAddr,
	}
	if prev != nil {
		out = cloneDispatchSpec(prev)
		out.RunID = runID
		out.NodeAddr = nodeAddr
	}
	applyDispatchMetadata(out, req)
	applyDispatchAuth(out, req)
	applyDispatchRepoIdentity(out, req)
	a.applyDispatchPrompts(out, req)
	applyDispatchResources(out, req)
	applyDispatchArtifacts(out, req)
	return out
}

func applyDispatchMetadata(out *DispatchSpec, req *StartOrResumeReq) {
	if ns := strings.TrimSpace(req.Namespace); ns != "" {
		out.Namespace = ns
	}
	if req.RunOverrides != nil {
		out.RunOverrides = maps.Clone(req.RunOverrides)
	}
	if req.RequiredEnvKeys != nil {
		out.RequiredEnvKeys = slices.Clone(req.RequiredEnvKeys)
	}
	if req.ProtectedSources != nil {
		out.ProtectedSources = slices.Clone(req.ProtectedSources)
	}
}

func applyDispatchAuth(out *DispatchSpec, req *StartOrResumeReq) {
	switch {
	case req.TokenRef != nil:
		out.TokenRef = cloneStrPtr(req.TokenRef)
		out.SSHKeyRef = nil
	case req.SSHKeyRef != nil:
		out.SSHKeyRef = cloneStrPtr(req.SSHKeyRef)
		out.TokenRef = nil
	case req.Auth.TokenRef != nil:
		out.TokenRef = cloneStrPtr(req.Auth.TokenRef)
		out.SSHKeyRef = nil
	case req.Auth.SSHKeyRef != nil:
		out.SSHKeyRef = cloneStrPtr(req.Auth.SSHKeyRef)
		out.TokenRef = nil
	}
}

func applyDispatchRepoIdentity(out *DispatchSpec, req *StartOrResumeReq) {
	if s := strings.TrimSpace(req.RepoURL); s != "" {
		out.RepoURL = s
	}
	if s := strings.TrimSpace(req.BasedSource); s != "" {
		out.BasedSource = s
	}
	if s := strings.TrimSpace(req.BaseAnchorRef); s != "" {
		out.BaseAnchorRef = s
	} else if sha := strings.TrimSpace(req.BaseSHA); sha != "" && sha != strings.TrimSpace(out.BaseSHA) {
		// A new base without an anchor must not inherit the previous base's anchor ref.
		out.BaseAnchorRef = ""
	}
	if s := strings.TrimSpace(req.BaseSHA); s != "" {
		out.BaseSHA = s
	}
	if s := strings.TrimSpace(req.RequiredArch); s != "" {
		out.RequiredArch = s
	}
}

func (a *NodeActor) applyDispatchPrompts(out *DispatchSpec, req *StartOrResumeReq) {
	if !a.domain.WorkerPlanEmpty(req.Worker) {
		out.Worker = req.Worker
	}
	if req.SystemPrompt != "" {
		out.SystemPrompt = req.SystemPrompt
	}
	if req.Prompt != "" {
		out.Prompt = req.Prompt
	}
	// The domain is the only party that can still see plan marks; a caller that already captured
	// them may also pass the flags explicitly, since JSON drops cty marks at the actor boundary.
	sysMarked, promptMarked := a.domain.PromptSensitive(req.Worker)
	out.SystemPromptSensitive = out.SystemPromptSensitive || sysMarked || req.SystemPromptSensitive
	out.PromptSensitive = out.PromptSensitive || promptMarked || req.PromptSensitive
	if req.QCPrompt != "" {
		out.QCPrompt = req.QCPrompt
	}
}

func applyDispatchResources(out *DispatchSpec, req *StartOrResumeReq) {
	if req.Sandboxes != nil {
		out.Sandboxes = maps.Clone(req.Sandboxes)
	}
	if req.Harnesses != nil {
		out.Harnesses = maps.Clone(req.Harnesses)
	}
	if req.ModelProviders != nil {
		out.ModelProviders = maps.Clone(req.ModelProviders)
	}
	if req.MCPServers != nil {
		out.MCPServers = slices.Clone(req.MCPServers)
	}
	if req.MCPResources != nil {
		out.MCPResources = slices.Clone(req.MCPResources)
	}
	if req.Tools != nil {
		out.Tools = maps.Clone(req.Tools)
	}
	if req.ToolEnvs != nil {
		out.ToolEnvs = maps.Clone(req.ToolEnvs)
	}
	if req.Imports != nil {
		out.Imports = slices.Clone(req.Imports)
	}
}

func applyDispatchArtifacts(out *DispatchSpec, req *StartOrResumeReq) {
	if req.PlanBlobKey != "" {
		out.PlanBlobKey = req.PlanBlobKey
	}
	if req.PlanSHA256 != "" {
		out.PlanSHA256 = req.PlanSHA256
	}
	if req.SensitiveVarValues != nil {
		out.SensitiveVarValues = slices.Clone(req.SensitiveVarValues)
	}
	if req.BundlePath != "" {
		out.BundlePath = req.BundlePath
	}
	if req.TargetPlatform != nil {
		p := *req.TargetPlatform
		out.TargetPlatform = &p
	}
	if req.MaxGatekeeperReworks > 0 {
		out.MaxGatekeeperReworks = req.MaxGatekeeperReworks
	}
	if req.MaxArtifactReworks > 0 {
		out.MaxArtifactReworks = req.MaxArtifactReworks
	}
	if req.StallTimeout > 0 {
		out.StallTimeout = req.StallTimeout
	}
	if req.WatchdogCheckInterval > 0 {
		out.WatchdogCheckInterval = req.WatchdogCheckInterval
	}
}

func collectRequiredKeys(spec *DispatchSpec) []string {
	if spec == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(spec.RequiredEnvKeys)+2)
	for _, k := range spec.RequiredEnvKeys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			seen[trimmed] = struct{}{}
		}
	}
	if spec.TokenRef != nil {
		if trimmed := strings.TrimSpace(*spec.TokenRef); trimmed != "" {
			seen[trimmed] = struct{}{}
		}
	}
	if spec.SSHKeyRef != nil {
		if trimmed := strings.TrimSpace(*spec.SSHKeyRef); trimmed != "" {
			seen[trimmed] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// workerCloneRef is the ref the worker clones: the Run-owned base anchor when the Run published
// one, otherwise the resolved upstream ref. BaseSHA still pins the exact commit, so the anchor can
// only ever serve that commit.
func workerCloneRef(spec *DispatchSpec) string {
	if spec == nil {
		return ""
	}
	if anchor := strings.TrimSpace(spec.BaseAnchorRef); anchor != "" {
		return anchor
	}
	return spec.BasedSource
}

func (a *NodeActor) buildDaemonStartNodeRequest(ctx context.Context, spec *DispatchSpec, epoch uint64, claim *registry.ClaimSlotResp, resolvedEnv map[string]string, secretKeys []string, presignedGetURLs map[string]string, arbitrationDirective *nibexecutor.ArbitrationResumeDirective, arbitrationCompleted bool, previousBaselineCheckpoints []checkpoint.CheckpointRecord) (daemon.StartNodeRequest, error) {
	auth := nibexecutor.AuthConfig{
		TokenRef:  cloneStrPtr(spec.TokenRef),
		SSHKeyRef: cloneStrPtr(spec.SSHKeyRef),
	}
	// The substrate cannot name the sofa-only `worker` block type, so the request carries its
	// canonical JSON encoding. Marshaling here yields the same bytes the dispatcher would have
	// produced had the field kept its concrete type.
	workerJSON, err := a.hooks.BuildStartDomainPayload(ctx, NodeState{
		RunID:      spec.RunID,
		NodeAddr:   spec.NodeAddr,
		Epoch:      epoch,
		WorkerPlan: spec.Worker,
	})
	if err != nil {
		return daemon.StartNodeRequest{}, fmt.Errorf("node: encode worker config: %w", err)
	}
	return daemon.StartNodeRequest{
		AllocatedDevices:            resolveAllocatedDevices(spec, claim),
		ProcessID:                   claim.ProcessID,
		LeaseID:                     claim.LeaseID,
		LeaseKey:                    claim.LeaseKey,
		RunID:                       spec.RunID,
		NodeAddr:                    spec.NodeAddr,
		Epoch:                       epoch,
		RepoURL:                     spec.RepoURL,
		BasedSource:                 workerCloneRef(spec),
		BaseSHA:                     spec.BaseSHA,
		Auth:                        auth,
		Worker:                      workerJSON,
		SystemPrompt:                spec.SystemPrompt,
		Prompt:                      spec.Prompt,
		QCPrompt:                    spec.QCPrompt,
		Sandboxes:                   maps.Clone(spec.Sandboxes),
		Harnesses:                   maps.Clone(spec.Harnesses),
		ModelProviders:              maps.Clone(spec.ModelProviders),
		MCPServers:                  slices.Clone(spec.MCPServers),
		MCPResources:                slices.Clone(spec.MCPResources),
		Tools:                       maps.Clone(spec.Tools),
		ToolEnvs:                    maps.Clone(spec.ToolEnvs),
		Imports:                     slices.Clone(spec.Imports),
		ResolvedEnv:                 maps.Clone(resolvedEnv),
		SecretKeys:                  slices.Clone(secretKeys),
		PlanBlobKey:                 spec.PlanBlobKey,
		PlanSHA256:                  spec.PlanSHA256,
		SecretValues:                slices.Clone(spec.SensitiveVarValues),
		BundlePath:                  spec.BundlePath,
		TargetPlatform:              spec.TargetPlatform,
		MaxGatekeeperReworks:        spec.MaxGatekeeperReworks,
		MaxArtifactReworks:          spec.MaxArtifactReworks,
		StallTimeout:                spec.StallTimeout,
		WatchdogCheckInterval:       spec.WatchdogCheckInterval,
		PresignedGetURLs:            presignedGetURLs,
		ArbitrationDirective:        cloneArbitrationDirective(arbitrationDirective),
		ArbitrationCompleted:        arbitrationCompleted,
		PreviousBaselineCheckpoints: cloneCheckpointRecords(previousBaselineCheckpoints),
	}, nil
}

// resolveAllocatedDevices prefers the allocation granted with the slot claim (the live lease) and
// falls back to the allocation stored on the dispatch spec, which is what a resume replays.
func resolveAllocatedDevices(spec *DispatchSpec, claim *registry.ClaimSlotResp) []sandboxspec.AllocatedDevice {
	if claim != nil && len(claim.AllocatedDevices) > 0 {
		return slices.Clone(claim.AllocatedDevices)
	}
	if spec == nil {
		return nil
	}
	return slices.Clone(spec.AllocatedDevices)
}

func buildDecisionCard(runID, nodeAddr string, epoch uint64, out nibexecutor.NodeOutcome, now time.Time, widget *decisionWidgetUpload) DecisionCard {
	cardID := uuid.NewString()
	if widget != nil && widget.cardID != "" {
		cardID = widget.cardID
	}
	card := DecisionCard{
		CardID:    cardID,
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		Status:    DecisionStatusPending,
		CreatedAt: now,
		UpdatedAt: now,
	}
	switch {
	case out.ArbitrationDecision != nil:
		populateArbitrationDecisionCard(&card, out)
	case out.DecisionRequest != nil:
		req := out.DecisionRequest
		card.Kind = DecisionKindRequestDecision
		card.Question = req.Question
		card.Context = req.Context
		card.Options = slices.Clone(req.Options)
		card.Recommended = req.Recommended
		card.Category = req.Category
		card.Tags = session.NormalizeDecisionTags(req.Tags)
		card.RecommendedReason = req.RecommendedReason
		card.OptionHints = maps.Clone(req.OptionHints)
		card.Questions = cloneDecisionQuestions(req.Questions)
		if req.WidgetHTML != "" {
			card.HasWidget = true
			card.WidgetHTML = req.WidgetHTML
			switch {
			case widget != nil && widget.blobKey != "":
				card.WidgetBlobKey = widget.blobKey
				card.WidgetSHA256 = widget.sha256
				card.WidgetHTML = ""
			case widget != nil && widget.err != nil:
				// The upload failed: keep the inline bytes so the operator can still see the widget.
				card.HasWidget = false
			}
		}
	default:
		card.Kind = DecisionKindPauseForHuman
		card.PauseReason = nonEmpty(out.PauseReason, "paused for human input")
	}
	return card
}

func populateArbitrationDecisionCard(card *DecisionCard, out nibexecutor.NodeOutcome) {
	arb := out.ArbitrationDecision
	card.Kind = DecisionKindArbitration
	card.Category = session.DecisionCategoryReleaseGate
	card.Tags = []string{"qc", "duo-review"}
	card.Arbitration = buildArbitrationDecisionContext(arb)
	card.PauseReason = nonEmpty(out.PauseReason, "duo_review arbitration requires a human decision")
	card.Context = arbitrationCardContext(card.Arbitration)
	switch {
	case arb.IsBudgetExhausted:
		card.Question = fmt.Sprintf(
			"Duo-review arbitration budget exhausted (%d/%d). Approve the current work, provide a directive and rework, or fail the node?",
			arb.ArbitrationsUsed, arb.MaxArbitrations,
		)
		card.Options = []string{
			string(nibexecutor.ArbitrationDirectiveApproveE2),
			string(nibexecutor.ArbitrationDirectiveClarifyAndRework),
			string(nibexecutor.ArbitrationDirectiveFail),
		}
	case arb.IsOverrideConfirm:
		card.Question = "Duo-review experts agree that QC was wrong. Approve e2 as-is, or clarify and rework?"
		card.Options = []string{
			string(nibexecutor.ArbitrationDirectiveApproveE2),
			string(nibexecutor.ArbitrationDirectiveClarifyAndRework),
		}
		card.Recommended = string(nibexecutor.ArbitrationDirectiveApproveE2)
	default:
		card.Question = "Duo-review experts disagree. Approve e2, adopt one expert remediation plan, or clarify and rework?"
		card.Options = []string{
			string(nibexecutor.ArbitrationDirectiveApproveE2),
			string(nibexecutor.ArbitrationDirectiveAdoptExpert1),
			string(nibexecutor.ArbitrationDirectiveAdoptExpert2),
			string(nibexecutor.ArbitrationDirectiveClarifyAndRework),
		}
	}
}

// buildArbitrationDecisionContext deep-copies the runner payload into the persisted card context.
func buildArbitrationDecisionContext(payload *nibexecutor.ArbitrationDecisionPayload) *ArbitrationDecisionContext {
	if payload == nil {
		return nil
	}
	return &ArbitrationDecisionContext{
		TriggerRound:      payload.TriggerRound,
		RouteReason:       payload.RouteReason,
		SplitReason:       payload.SplitReason,
		FailedCriteria:    slices.Clone(payload.FailedCriteria),
		QCSummary:         payload.QCSummary,
		Expert1:           cloneArbitratorOpinion(payload.Expert1),
		Expert2:           cloneArbitratorOpinion(payload.Expert2),
		IsOverrideConfirm: payload.IsOverrideConfirm,
		IsBudgetExhausted: payload.IsBudgetExhausted,
		ArbitrationsUsed:  payload.ArbitrationsUsed,
		MaxArbitrations:   payload.MaxArbitrations,
		ResultJSON:        append([]byte(nil), payload.ResultJSON...),
		CheckpointSeq:     payload.CheckpointSeq,
		FinalSHA:          payload.FinalSHA,
		HasArtifacts:      payload.HasArtifacts,
		ArtifactsSHA256:   payload.ArtifactsSHA256,
	}
}

// arbitrationCardContext renders the objective arbitration evidence an operator needs to rule,
// without any prompt, environment or secret material.
func arbitrationCardContext(arb *ArbitrationDecisionContext) string {
	if arb == nil {
		return ""
	}
	parts := []string{fmt.Sprintf("duo_review round %d", arb.TriggerRound)}
	if arb.IsBudgetExhausted {
		parts = append(parts, fmt.Sprintf("arbitration budget exhausted (%d/%d)", arb.ArbitrationsUsed, arb.MaxArbitrations))
	} else if arb.ArbitrationsUsed > 0 || arb.MaxArbitrations > 0 {
		parts = append(parts, fmt.Sprintf("arbitrations used %d/%d", arb.ArbitrationsUsed, arb.MaxArbitrations))
	}
	if route := strings.TrimSpace(arb.RouteReason); route != "" {
		parts = append(parts, "route="+route)
	}
	if split := strings.TrimSpace(arb.SplitReason); split != "" {
		parts = append(parts, "split="+split)
	}
	if len(arb.FailedCriteria) > 0 {
		parts = append(parts, "failed_criteria="+strings.Join(arb.FailedCriteria, ", "))
	}
	if summary := strings.TrimSpace(arb.QCSummary); summary != "" {
		parts = append(parts, "QC: "+summary)
	}
	if opinion := formatArbitratorOpinion("expert1", arb.Expert1); opinion != "" {
		parts = append(parts, opinion)
	}
	if opinion := formatArbitratorOpinion("expert2", arb.Expert2); opinion != "" {
		parts = append(parts, opinion)
	}
	return strings.Join(parts, " · ")
}

func formatArbitratorOpinion(role string, opinion *session.ArbitratorOpinion) string {
	if opinion == nil {
		return ""
	}
	verdict := strings.TrimSpace(opinion.Verdict)
	if verdict == "" {
		verdict = "no_verdict"
	}
	text := fmt.Sprintf("%s verdict=%s", role, verdict)
	if summary := strings.TrimSpace(opinion.Summary); summary != "" {
		text += ": " + summary
	}
	if plan := strings.TrimSpace(opinion.RemediationPlan); plan != "" {
		text += "; plan: " + plan
	}
	return text
}

// buildArbitrationResumeDirective validates one arbitration answer and renders the durable ruling
// that must reach the next epoch. Every rejection wraps both ErrInvalidInput and ErrInvalidDecision
// so the REST layer answers HTTP 400.
func buildArbitrationResumeDirective(card DecisionCard, selected, answer string) (*nibexecutor.ArbitrationResumeDirective, error) {
	if !slices.Contains(card.Options, selected) {
		// The trailing "not a declared" detail is what the REST error mapper keys on to answer
		// HTTP 400 instead of a 409 conflict for a malformed option.
		return nil, fmt.Errorf("%w: %w: invalid arbitration option %q: selected_option is not a declared arbitration choice",
			ErrInvalidInput, ErrInvalidDecision, selected)
	}
	arb := card.Arbitration
	if arb == nil {
		return nil, fmt.Errorf("%w: %w: arbitration card %q is missing its arbitration context",
			ErrInvalidInput, ErrInvalidDecision, card.CardID)
	}
	directive := &nibexecutor.ArbitrationResumeDirective{
		Action:        nibexecutor.ArbitrationDirectiveAction(selected),
		HumanFeedback: answer,
		TriggerRound:  arb.TriggerRound,
	}
	switch directive.Action {
	case nibexecutor.ArbitrationDirectiveApproveE2:
		directive.ResultJSON = append([]byte(nil), arb.ResultJSON...)
		directive.CheckpointSeq = arb.CheckpointSeq
		directive.FinalSHA = arb.FinalSHA
		directive.HasArtifacts = arb.HasArtifacts
		directive.ArtifactsSHA256 = arb.ArtifactsSHA256
		if err := directive.ValidateApproveE2Fingerprint(); err != nil {
			return nil, fmt.Errorf("%w: %w: arbitration card %q cannot approve e2: %w",
				ErrInvalidInput, ErrInvalidDecision, card.CardID, err)
		}
	case nibexecutor.ArbitrationDirectiveAdoptExpert1:
		if arb.Expert1 == nil {
			return nil, fmt.Errorf("%w: %w: arbitration card %q is missing the expert1 opinion",
				ErrInvalidInput, ErrInvalidDecision, card.CardID)
		}
		directive.SelectedExpertRole = "expert1"
		directive.SelectedPlan = arb.Expert1.RemediationPlan
	case nibexecutor.ArbitrationDirectiveAdoptExpert2:
		if arb.Expert2 == nil {
			return nil, fmt.Errorf("%w: %w: arbitration card %q is missing the expert2 opinion",
				ErrInvalidInput, ErrInvalidDecision, card.CardID)
		}
		directive.SelectedExpertRole = "expert2"
		directive.SelectedPlan = arb.Expert2.RemediationPlan
	case nibexecutor.ArbitrationDirectiveClarifyAndRework:
		if answer == "" {
			return nil, fmt.Errorf("%w: %w: clarify_and_rework requires non-empty answer_text: answer_text is required",
				ErrInvalidInput, ErrInvalidDecision)
		}
	case nibexecutor.ArbitrationDirectiveFail:
		directive.SelectedExpertRole = ""
		directive.SelectedPlan = ""
	}
	return directive, nil
}

// decisionWidgetUpload carries the result of the pre-lock widget offload. cardID is always set for a
// WAITING_HUMAN decision so the card and the blob key share one identity.
type decisionWidgetUpload struct {
	cardID  string
	blobKey string
	sha256  string
	err     error
}

// decisionWidgetAcceptable fences the pre-lock widget offload: it reports whether outcome handling
// would actually persist this report. The body only reads state, so a stale-epoch, stale-lease or
// aborted report is discarded here before the durable blob store is touched.
func (a *NodeActor) decisionWidgetAcceptable(ctx context.Context, req *daemon.NodeOutcomeReport) bool {
	if req.Aborted || req.Outcome.Status != nibexecutor.StatusWaitingHuman || req.Outcome.DecisionRequest == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return false
	}
	if req.Epoch != state.CurrentEpoch {
		return false
	}
	if state.LeaseID != "" && req.LeaseID != "" && req.LeaseID != state.LeaseID {
		return false
	}
	return true
}

// discardDecisionWidget removes a widget blob uploaded for a report that outcome handling rejected
// after the upload already completed (the state advanced between the pre-lock fence and the write).
// It is best-effort cleanup of an object that would otherwise be orphaned.
func (a *NodeActor) discardDecisionWidget(ctx context.Context, widget *decisionWidgetUpload) {
	if widget == nil || widget.blobKey == "" || a.blobStore == nil {
		return
	}
	_ = a.blobStore.Delete(ctx, widget.blobKey)
}

// prepareDecisionWidget writes the pending card's widget HTML into the BlobStore before the actor
// mutex is taken. It never fails the caller: a broken store or a fenced-out report degrades to the
// inline fallback.
func (a *NodeActor) prepareDecisionWidget(ctx context.Context, req *daemon.NodeOutcomeReport) *decisionWidgetUpload {
	if req.Outcome.Status != nibexecutor.StatusWaitingHuman || req.Outcome.DecisionRequest == nil {
		return nil
	}
	upload := &decisionWidgetUpload{cardID: uuid.NewString()}
	raw := req.Outcome.DecisionRequest.WidgetHTML
	if raw == "" {
		return upload
	}
	if a.blobStore == nil {
		return upload
	}
	// Never write a blob for a report the outcome handling is about to reject; the card keeps the
	// inline bytes as the documented fallback instead.
	if !a.decisionWidgetAcceptable(ctx, req) {
		return upload
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID, _, _ = DecodeNodeActorID(a.effectiveActorID())
	}
	if runID == "" {
		upload.err = errors.New("run id is unknown")
		return upload
	}
	key := fmt.Sprintf("runs/%s/decisions/%s/widget.html", runID, upload.cardID)
	sum := sha256.Sum256([]byte(raw))
	digest := hex.EncodeToString(sum[:])
	if err := blob.ValidateKey(key); err != nil {
		upload.err = err
		return upload
	}
	if _, err := a.blobStore.Put(ctx, key, strings.NewReader(raw), digest); err != nil {
		upload.err = err
		return upload
	}
	upload.blobKey = key
	upload.sha256 = digest
	return upload
}

// buildDecisionSnapshotLocked derives the objective context snapshot from authoritative node state.
// Callers must hold a.mu. It performs no I/O and reads only checkpoints, branch registrations, and
// the board timeline -- never Dispatch.Prompt, SystemPrompt, QCPrompt, ResolvedEnv, or secret values.
func buildDecisionSnapshotLocked(state *persistedNodeState, kind DecisionCardKind, commitSHA string) *DecisionContextSnapshot {
	snapshot := &DecisionContextSnapshot{NodeKind: "worker"}
	if kind == DecisionKindTrapHuman || kind == DecisionKindTrapPRClosed {
		snapshot.NodeKind = "trap.human"
	}
	if state == nil {
		return snapshot
	}
	snapshot.WorkBranch = registeredWorkBranchLocked(state)

	var newest *checkpoint.CheckpointRecord
	for i := range state.Checkpoints {
		rec := &state.Checkpoints[i]
		if rec.Status != checkpoint.StatusComplete {
			continue
		}
		if newest == nil || rec.Seq > newest.Seq {
			newest = rec
		}
	}
	if newest != nil {
		snapshot.LastCheckpointSeq = newest.Seq
		snapshot.Completed = truncateDecisionItems(newest.Diary.Completed, maxSnapshotCompleted)
		snapshot.TestEvidence = truncateDecisionItems(newest.Diary.TestEvidence, maxSnapshotTestEvidence)
	}
	snapshot.CommitSHA = strings.TrimSpace(commitSHA)
	if snapshot.CommitSHA == "" && newest != nil {
		snapshot.CommitSHA = strings.TrimSpace(newest.FinalSHA)
	}
	if snapshot.CommitSHA == "" && state.Dispatch != nil {
		snapshot.CommitSHA = strings.TrimSpace(state.Dispatch.BaseSHA)
	}
	snapshot.RecentHumanContext = newestHumanContextLocked(state)
	return snapshot
}

const (
	maxSnapshotCompleted    = 3
	maxSnapshotTestEvidence = 2
	maxSnapshotTextBytes    = 200
)

// registeredWorkBranchLocked resolves the work branch registered for the newest epoch that is not
// ahead of the current one, falling back to the highest registered epoch.
func registeredWorkBranchLocked(state *persistedNodeState) string {
	if len(state.RegisteredWorkBranches) == 0 {
		return ""
	}
	keys := make([]string, 0, len(state.RegisteredWorkBranches))
	for key := range state.RegisteredWorkBranches {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	best := ""
	var bestEpoch uint64
	for _, key := range keys {
		entry := state.RegisteredWorkBranches[key]
		if strings.TrimSpace(entry.Branch) == "" || entry.Epoch > state.CurrentEpoch {
			continue
		}
		if best == "" || entry.Epoch >= bestEpoch {
			best = strings.TrimSpace(entry.Branch)
			bestEpoch = entry.Epoch
		}
	}
	return best
}

// newestHumanContextLocked returns the newest unarchived human board message, so the operator sees
// the instruction the node was answering when it paused.
func newestHumanContextLocked(state *persistedNodeState) string {
	for i := len(state.Conversation) - 1; i >= 0; i-- {
		entry := state.Conversation[i]
		if entry.Archived || entry.Kind != session.ConversationKindHumanMessage {
			continue
		}
		if text := strings.TrimSpace(entry.Text); text != "" {
			return truncateDecisionText(text, maxSnapshotTextBytes)
		}
	}
	return ""
}

func truncateDecisionItems(items []string, limit int) []string {
	if len(items) == 0 {
		return nil
	}
	start := 0
	if len(items) > limit {
		start = len(items) - limit
	}
	out := make([]string, 0, len(items)-start)
	for _, item := range items[start:] {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, truncateDecisionText(trimmed, maxSnapshotTextBytes))
		}
	}
	return out
}

// truncateDecisionText cuts s to at most limit bytes without splitting a UTF-8 rune.
func truncateDecisionText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func cloneDecisionQuestions(src []session.DecisionQuestion) []session.DecisionQuestion {
	if len(src) == 0 {
		return nil
	}
	out := make([]session.DecisionQuestion, len(src))
	for i, question := range src {
		out[i] = session.DecisionQuestion{
			ID:          question.ID,
			Question:    question.Question,
			Options:     slices.Clone(question.Options),
			OptionHints: maps.Clone(question.OptionHints),
			MultiSelect: question.MultiSelect,
		}
	}
	return out
}

func cloneDecisionAnswers(src map[string]DecisionAnswer) map[string]DecisionAnswer {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]DecisionAnswer, len(src))
	for id, answer := range src {
		out[id] = DecisionAnswer{
			SelectedOptions: slices.Clone(answer.SelectedOptions),
			Text:            answer.Text,
		}
	}
	return out
}

func cloneDecisionSnapshot(src *DecisionContextSnapshot) *DecisionContextSnapshot {
	if src == nil {
		return nil
	}
	out := *src
	out.Completed = slices.Clone(src.Completed)
	out.TestEvidence = slices.Clone(src.TestEvidence)
	return &out
}

func invalidatePendingCardsLocked(state *persistedNodeState, now time.Time, reason string) {
	for i := range state.DecisionCards {
		if state.DecisionCards[i].Status == DecisionStatusPending {
			state.DecisionCards[i].Status = DecisionStatusInvalidated
			state.DecisionCards[i].InvalidatedReason = reason
			state.DecisionCards[i].UpdatedAt = now
		}
	}
}

// answerPendingCardsWithMessageLocked settles every still-PENDING card with the human chat reply so
// a superseded card can never be answered a second time through SubmitDecision.
func answerPendingCardsWithMessageLocked(state *persistedNodeState, answer string, now time.Time) {
	answeredAt := now
	for i := range state.DecisionCards {
		card := &state.DecisionCards[i]
		if card.Status != DecisionStatusPending {
			continue
		}
		if isSubmitDecisionOnlyKind(card.Kind) {
			// A trap or arbitration gate is only answerable through SubmitDecision.
			continue
		}
		card.Status = DecisionStatusAnswered
		card.AnswerText = answer
		card.AnsweredAt = &answeredAt
		card.UpdatedAt = now
	}
}

func findPendingDecisionCardIndex(cards []DecisionCard, cardID string) (int, error) {
	trimmedID := strings.TrimSpace(cardID)
	if trimmedID != "" {
		for i := range cards {
			if cards[i].CardID == trimmedID {
				if cards[i].Status != DecisionStatusPending {
					return -1, fmt.Errorf("%w: decision card %q has status %s, expected PENDING", ErrInvalidDecision, trimmedID, cards[i].Status)
				}
				return i, nil
			}
		}
		return -1, fmt.Errorf("%w: decision card %q not found", ErrInvalidDecision, trimmedID)
	}
	pendingIdx := -1
	for i := range cards {
		if cards[i].Status == DecisionStatusPending {
			if pendingIdx >= 0 {
				return -1, fmt.Errorf("%w: multiple pending decision cards exist; card_id is required", ErrInvalidDecision)
			}
			pendingIdx = i
		}
	}
	if pendingIdx < 0 {
		return -1, fmt.Errorf("%w: no pending decision card found", ErrInvalidDecision)
	}
	return pendingIdx, nil
}

// lookupTrapOption resolves a submitted option id against the declared trap options.
func lookupTrapOption(options []TrapOption, id string) (TrapOption, bool) {
	for _, option := range options {
		if option.ID == id {
			return option, true
		}
	}
	return TrapOption{}, false
}

func formatDecisionInterjection(card DecisionCard) string {
	if len(card.Questions) > 0 {
		return formatMultiQuestionInterjection(card)
	}
	switch {
	case card.SelectedOption != "" && card.AnswerText != "":
		return fmt.Sprintf("Human decision (%s): selected option %q — %s", nonEmpty(card.Question, card.PauseReason), card.SelectedOption, card.AnswerText)
	case card.SelectedOption != "":
		return fmt.Sprintf("Human decision (%s): selected option %q", nonEmpty(card.Question, card.PauseReason), card.SelectedOption)
	default:
		return fmt.Sprintf("Human response (%s): %s", nonEmpty(card.Question, card.PauseReason), card.AnswerText)
	}
}

// formatMultiQuestionInterjection renders exactly one fence so a woken session can never mistake
// one card's answers for another's, and keeps the declared question order so the transcript matches
// the card the operator saw. Unanswered questions are explicit instead of omitted. A card may also
// carry a legacy top-level answer (the `options` selector plus free text), which stays first inside
// the same fence so a mixed card never loses half of what the human decided.
func formatMultiQuestionInterjection(card DecisionCard) string {
	blocks := make([]string, 0, len(card.Questions)+1)
	if topLevel := formatTopLevelDecisionAnswer(card); topLevel != "" {
		blocks = append(blocks, topLevel)
	}
	for _, question := range card.Questions {
		rendered := renderDecisionAnswer(card.Answers[question.ID])
		if rendered == "" {
			rendered = "(blank)"
		}
		blocks = append(blocks, fmt.Sprintf("question_id: %s\nquestion: %s\nanswer: %s",
			question.ID, question.Question, rendered))
	}
	return fmt.Sprintf("<human_decision_response card_id=%q>\n%s\n</human_decision_response>",
		card.CardID, strings.Join(blocks, "\n\n"))
}

// formatTopLevelDecisionAnswer renders the card's legacy top-level answer (declared option id plus
// free-form text) as one fenced block, or "" when the operator supplied none.
func formatTopLevelDecisionAnswer(card DecisionCard) string {
	selected := strings.TrimSpace(card.SelectedOption)
	text := strings.TrimSpace(card.AnswerText)
	if selected == "" && text == "" {
		return ""
	}
	lines := make([]string, 0, 3)
	if question := strings.TrimSpace(card.Question); question != "" {
		lines = append(lines, "top_level_question: "+question)
	}
	if selected != "" {
		lines = append(lines, "selected_option: "+selected)
	}
	if text != "" {
		lines = append(lines, "answer: "+text)
	}
	return strings.Join(lines, "\n")
}

// renderDecisionAnswer renders one structured answer as "<selections> — <note>".
func renderDecisionAnswer(answer DecisionAnswer) string {
	parts := make([]string, 0, 2)
	if len(answer.SelectedOptions) > 0 {
		parts = append(parts, strings.Join(answer.SelectedOptions, ", "))
	}
	if text := strings.TrimSpace(answer.Text); text != "" {
		parts = append(parts, text)
	}
	return strings.Join(parts, " — ")
}

// formatStructuredAnswerSummary renders every structured answer in declared question order as one
// compact line, so the authoritative diary entry never loses the questions a mixed card asked.
func formatStructuredAnswerSummary(card DecisionCard) string {
	if len(card.Answers) == 0 {
		return ""
	}
	parts := make([]string, 0, len(card.Questions))
	for _, question := range card.Questions {
		rendered := renderDecisionAnswer(card.Answers[question.ID])
		if rendered == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s", question.ID, rendered))
	}
	return strings.Join(parts, "; ")
}

// validateDecisionAnswers enforces the structured multi-question answer contract and returns a
// normalized deep copy so nothing shares state with the caller's request.
func validateDecisionAnswers(questions []session.DecisionQuestion, answers map[string]DecisionAnswer) (map[string]DecisionAnswer, error) {
	byID := make(map[string]session.DecisionQuestion, len(questions))
	required := make([]string, 0, len(questions))
	for _, question := range questions {
		byID[question.ID] = question
		required = append(required, question.ID)
	}
	out := make(map[string]DecisionAnswer, len(answers))
	answered := false
	for id, answer := range answers {
		question, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: unknown question ID %q", ErrInvalidDecision, id)
		}
		text := strings.TrimSpace(answer.Text)
		if len(text) > session.MaxDecisionPerQuestionNoteByte {
			return nil, fmt.Errorf("%w: answer for question %q exceeds %d bytes",
				ErrInvalidDecision, id, session.MaxDecisionPerQuestionNoteByte)
		}
		selected := make([]string, 0, len(answer.SelectedOptions))
		for _, option := range answer.SelectedOptions {
			trimmed := strings.TrimSpace(option)
			if !slices.Contains(question.Options, trimmed) {
				return nil, fmt.Errorf("%w: selected option %q is not declared for question %q",
					ErrInvalidDecision, trimmed, id)
			}
			selected = append(selected, trimmed)
		}
		if len(selected) > 1 && !question.MultiSelect {
			return nil, fmt.Errorf("%w: question %q is single-select; select at most one option",
				ErrInvalidDecision, id)
		}
		if len(selected) > 0 || text != "" {
			answered = true
		}
		out[id] = DecisionAnswer{SelectedOptions: selected, Text: text}
	}
	if !answered {
		return nil, fmt.Errorf("%w: at least one answer is required for one of: %s",
			ErrInvalidDecision, strings.Join(required, ", "))
	}
	return out, nil
}

// conversationEntryID builds the persisted entry ID. A mirror entry carries the queue identity it
// stands for, so the bootstrap can associate a drained FIFO record with its authoritative entry
// without ever comparing message text.
func conversationEntryID(seq uint64, identity string) string {
	id := fmt.Sprintf("conv-%d", seq)
	if trimmed := strings.TrimSpace(identity); trimmed != "" {
		id += conversationIdentityTag + trimmed
	}
	return id
}

// decisionInterjectionID is the queue identity shared by an answered card's decision_response entry
// and the compatibility interjection SubmitDecision queues for the live session.
func decisionInterjectionID(cardID string) string {
	return "decision:" + strings.TrimSpace(cardID)
}

// nextTimelineSeqLocked allocates the next node-wide timeline position shared by checkpoints and
// board conversation entries. Callers must already hold a.mu.
func (a *NodeActor) nextTimelineSeqLocked(state *persistedNodeState) uint64 {
	if state.NextTimelineSeq == 0 {
		state.NextTimelineSeq = highestTimelineSeq(state) + 1
	}
	seq := state.NextTimelineSeq
	state.NextTimelineSeq++
	return seq
}

// latestCompletedCheckpointSeq reports the newest completed checkpoint Seq, or 0 when none exists.
func latestCompletedCheckpointSeq(state *persistedNodeState) uint64 {
	var latest uint64
	for i := range state.Checkpoints {
		rec := state.Checkpoints[i]
		if rec.Status == checkpoint.StatusComplete && rec.Seq > latest {
			latest = rec.Seq
		}
	}
	return latest
}

// conversationIdentityTag delimits the queue identity a mirrored timeline entry stands for. It is
// carried inside ConversationEntry.ID because the entry itself (internal/session) is a frozen
// contract: text is not an identity, so a drained FIFO record is consumed only when an entry
// on the timeline was written *for that record*, never because some entry happens to read alike.
const conversationIdentityTag = "#int="

// appendConversationEntryLocked appends one board conversation entry on the timeline. Only a
// human_message increments the unreplied counter; host-generated instructions pass counted=false.
func (a *NodeActor) appendConversationEntryLocked(state *persistedNodeState, kind session.ConversationKind, text string, counted bool, now time.Time) *session.ConversationEntry {
	return a.appendConversationEntryWithIdentityLocked(state, kind, text, "", counted, now)
}

// appendConversationEntryWithIdentityLocked is appendConversationEntryLocked for an entry that
// mirrors a queued human input: identity names the FIFO record this entry stands for, so the
// bootstrap can tell "already on the timeline" apart from "same words, different message".
func (a *NodeActor) appendConversationEntryWithIdentityLocked(state *persistedNodeState, kind session.ConversationKind, text, identity string, counted bool, now time.Time) *session.ConversationEntry {
	seq := a.nextTimelineSeqLocked(state)
	entry := session.ConversationEntry{
		ID:            conversationEntryID(seq, identity),
		TimelineSeq:   seq,
		Epoch:         state.CurrentEpoch,
		CheckpointSeq: latestCompletedCheckpointSeq(state),
		Kind:          kind,
		Text:          strings.TrimSpace(text),
		CreatedAt:     now,
	}
	state.Conversation = append(state.Conversation, entry)
	if counted && kind == session.ConversationKindHumanMessage {
		state.PendingUnrepliedHumanCount++
	}
	return &state.Conversation[len(state.Conversation)-1]
}

// appendDecisionRequestEntryLocked mirrors a freshly created DecisionCard onto the timeline.
func (a *NodeActor) appendDecisionRequestEntryLocked(state *persistedNodeState, card DecisionCard, now time.Time) *session.ConversationEntry {
	entry := a.appendConversationEntryLocked(state, session.ConversationKindDecisionRequest, card.Question, false, now)
	entry.CardID = card.CardID
	entry.DecisionKind = string(card.Kind)
	entry.Question = card.Question
	entry.Context = card.Context
	entry.Options = slices.Clone(card.Options)
	entry.Recommended = card.Recommended
	entry.WaitForConfirmation = isTrapDecisionKind(card.Kind)
	if strings.TrimSpace(entry.Text) == "" {
		entry.Text = card.PauseReason
	}
	return entry
}

// appendDecisionResponseEntryLocked records an answered card as a decision_response entry. The text
// carries the operator's free-form reply and, for a multi-question card, a digest of every
// structured answer: the woken session renders this entry from the diary, so dropping the answers
// here would leave the worker with an empty "Human Decision Reply".
func (a *NodeActor) appendDecisionResponseEntryLocked(state *persistedNodeState, card DecisionCard, source session.CallerSource, now time.Time) *session.ConversationEntry {
	text := strings.TrimSpace(card.AnswerText)
	if text == "" && len(card.Answers) == 0 {
		text = strings.TrimSpace(card.SelectedOption)
	}
	if summary := formatStructuredAnswerSummary(card); summary != "" {
		if text == "" {
			text = summary
		} else {
			text += "; " + summary
		}
	}
	// The card answer is also queued for the live session as a compatibility interjection keyed on
	// decisionInterjectionID; tagging the entry with that key keeps the answer from being rendered a
	// second time when the queue is replayed at bootstrap.
	entry := a.appendConversationEntryWithIdentityLocked(
		state, session.ConversationKindDecisionResponse, text, decisionInterjectionID(card.CardID), false, now,
	)
	entry.CardID = card.CardID
	entry.DecisionKind = string(card.Kind)
	entry.Question = card.Question
	entry.SelectedOption = card.SelectedOption
	entry.Source = source.Normalize()
	return entry
}

// isTrapDecisionKind reports whether a card kind is owned by the RunActor's trap chain.
func isTrapDecisionKind(kind DecisionCardKind) bool {
	return kind == DecisionKindTrapHuman || kind == DecisionKindTrapPRClosed
}

// isSubmitDecisionOnlyKind reports whether a card kind may only be resolved through SubmitDecision.
// Free-form board chat must never answer a trap gate or a duo_review arbitration gate.
func isSubmitDecisionOnlyKind(kind DecisionCardKind) bool {
	return isTrapDecisionKind(kind) || kind == DecisionKindArbitration
}

// pendingSubmitDecisionOnlyCardLocked returns the still-PENDING card that requires SubmitDecision.
func pendingSubmitDecisionOnlyCardLocked(state *persistedNodeState) *DecisionCard {
	for i := range state.DecisionCards {
		card := &state.DecisionCards[i]
		if card.Status == DecisionStatusPending && isSubmitDecisionOnlyKind(card.Kind) {
			return card
		}
	}
	return nil
}

// archiveConversationLocked marks every existing entry archived so the replay hides it without
// rewriting the append-only history.
func archiveConversationLocked(state *persistedNodeState) {
	for i := range state.Conversation {
		state.Conversation[i].Archived = true
	}
}

func appendInterjectionLocked(state *persistedNodeState, explicitID, message, target string, waitForConfirmation bool, source session.CallerSource, now time.Time) InterjectionRecord {
	id := strings.TrimSpace(explicitID)
	if id == "" {
		id = uuid.NewString()
	}
	target = normalizeInterjectionRole(target)
	state.PendingInterjections = append(state.PendingInterjections, session.HumanInterjection{
		ID:                  id,
		Message:             message,
		Target:              target,
		WaitForConfirmation: waitForConfirmation,
		Source:              source.Normalize(),
	})
	rec := InterjectionRecord{
		ID:                  id,
		Message:             message,
		Target:              target,
		WaitForConfirmation: waitForConfirmation,
		Status:              InterjectionStatusPending,
		CreatedAt:           now,
	}
	state.InterjectionLog = append(state.InterjectionLog, rec)
	return rec
}

func confirmAwaitingInterjectionsLocked(state *persistedNodeState, now time.Time) {
	for i := range state.InterjectionLog {
		if state.InterjectionLog[i].WaitForConfirmation && state.InterjectionLog[i].Status != InterjectionStatusConfirmed {
			state.InterjectionLog[i].Status = InterjectionStatusConfirmed
			state.InterjectionLog[i].ConfirmedAt = &now
		}
	}
}

// releaseSlotClaim releases one registry claim, retrying transient failures. A cancelled or
// paused node whose claim outlives the cancellation would keep denying capacity until the pending
// TTL (FR-019), so a release that keeps failing is retained in actor state and retried on the next
// scheduling sweep instead of being dropped together with its error.
func (a *NodeActor) releaseSlotClaim(ctx context.Context, slotMgr SlotManager, leaseID, leaseKey string) bool {
	if leaseID == "" && leaseKey == "" {
		return true
	}
	if slotMgr == nil {
		return a.retainPendingRelease(ctx, leaseKey)
	}
	var err error
	for attempt := 0; attempt < releaseClaimAttempts; attempt++ {
		_, err = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: leaseID, LeaseKey: leaseKey})
		if err == nil {
			a.clearPendingRelease(ctx, leaseKey)
			return true
		}
	}
	return a.retainPendingRelease(ctx, leaseKey)
}

// retainPendingRelease records a claim key whose release still failed so a later sweep retries it.
func (a *NodeActor) retainPendingRelease(ctx context.Context, leaseKey string) bool {
	if leaseKey == "" {
		return false
	}
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		a.mu.Unlock()
		return false
	}
	for _, existing := range state.PendingReleaseKeys {
		if existing == leaseKey {
			a.mu.Unlock()
			a.scheduleClaimReleaseRetry(ctx)
			return true
		}
	}
	state.PendingReleaseKeys = append(state.PendingReleaseKeys, leaseKey)
	if err := a.saveStateLocked(ctx, state); err != nil {
		a.mu.Unlock()
		return false
	}
	a.mu.Unlock()
	a.scheduleClaimReleaseRetry(ctx)
	return true
}

// scheduleClaimReleaseRetry arms the retained-release sweep. It is registered from the release
// path rather than the slot path so a cancelled node that stays paused - and therefore keeps no
// slot reminder - still hands its claim back well inside the pending-claim TTL (FR-019).
func (a *NodeActor) scheduleClaimReleaseRetry(ctx context.Context) {
	a.mu.Lock()
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	a.mu.Unlock()
	if remSched == nil || actorID == "" {
		return
	}
	_ = remSched.RegisterSlotRetryReminder(
		ctx,
		ActorType,
		actorID,
		DefaultClaimReleaseRetryReminderName,
		claimReleaseRetryInterval,
		claimReleaseRetryInterval,
	)
}

// sweepPendingReleases retries the retained claim releases and disarms the sweep reminder once
// every key is confirmed gone, so an idle cancelled node does not keep ticking forever.
func (a *NodeActor) sweepPendingReleases(ctx context.Context) {
	a.mu.Lock()
	slotMgr := a.slotManager
	a.mu.Unlock()
	a.flushPendingReleases(ctx, slotMgr)

	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	drained := err == nil && len(state.PendingReleaseKeys) == 0
	remSched := a.reminderScheduler
	actorID := a.effectiveActorID()
	a.mu.Unlock()
	if !drained || remSched == nil || actorID == "" {
		return
	}
	_ = remSched.UnregisterSlotRetryReminder(ctx, ActorType, actorID, DefaultClaimReleaseRetryReminderName)
}

// clearPendingRelease drops a retained key once its claim is confirmed gone.
func (a *NodeActor) clearPendingRelease(ctx context.Context, leaseKey string) {
	if leaseKey == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	state, err := a.loadStateLocked(ctx)
	if err != nil {
		return
	}
	kept := state.PendingReleaseKeys[:0]
	removed := false
	for _, existing := range state.PendingReleaseKeys {
		if existing == leaseKey {
			removed = true
			continue
		}
		kept = append(kept, existing)
	}
	if !removed {
		return
	}
	state.PendingReleaseKeys = kept
	_ = a.saveStateLocked(ctx, state)
}

// flushPendingReleases retries retained claim releases and keeps only the keys the registry still
// rejects. Every slot path calls it first, so a transient registry failure can only delay a
// cancelled claim's release by one sweep instead of handing capacity back only when the pending
// TTL expires.
func (a *NodeActor) flushPendingReleases(ctx context.Context, slotMgr SlotManager) {
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	keys := append([]string(nil), state.PendingReleaseKeys...)
	a.mu.Unlock()
	if err != nil || len(keys) == 0 {
		return
	}
	remaining := make([]string, 0, len(keys))
	for _, key := range keys {
		if slotMgr == nil {
			remaining = append(remaining, key)
			continue
		}
		var releaseErr error
		for attempt := 0; attempt < releaseClaimAttempts; attempt++ {
			if _, releaseErr = slotMgr.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseKey: key}); releaseErr == nil {
				break
			}
		}
		if releaseErr != nil {
			remaining = append(remaining, key)
		}
	}
	a.mu.Lock()
	if latest, loadErr := a.loadStateLocked(ctx); loadErr == nil {
		latest.PendingReleaseKeys = remaining
		_ = a.saveStateLocked(ctx, latest)
	}
	a.mu.Unlock()
}

func clearLeaseLocked(state *persistedNodeState) {
	state.LeaseID = ""
	state.LeaseKey = ""
	state.WorkerProcessID = ""
	state.WorkerAppID = ""
	state.AllocatedDevices = nil
}

func isTerminalStatus(st NodeStatus) bool {
	return st == StatusSucceeded || st == StatusFallbackTriggered
}

// checkpointObjectRe matches the checkpoint staging object names written by
// internal/checkpoint, capturing the execution epoch they belong to.
var checkpointObjectRe = regexp.MustCompile(`^seq-[0-9]{6}-e([0-9]+)-artifacts\.zip$`)

// MintScopedBlobURL mints a short-lived scoped object URL after enforcing the epoch
// fence and a strict, host-side key allow-list. The URL carries no long-lived
// credentials, so a leaked URL cannot exceed the node's own reachable objects.
func (a *NodeActor) MintScopedBlobURL(ctx context.Context, req *MintScopedBlobURLReq) (*MintScopedBlobURLResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil {
		req = &MintScopedBlobURLReq{}
	}
	a.mu.Lock()
	state, err := a.loadStateLocked(ctx)
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}

	if req.Epoch == 0 || req.Epoch != state.CurrentEpoch || state.ManualPaused || !isActiveExecutionStatus(state.Status) {
		return &MintScopedBlobURLResp{
			OK:           false,
			StaleEpoch:   true,
			ErrorCode:    errCodeStaleEpoch,
			ErrorMessage: checkpoint.ErrStaleEpoch.Error(),
		}, nil
	}

	if err := blob.ValidateKey(req.Key); err != nil {
		return &MintScopedBlobURLResp{OK: false, ErrorCode: errCodeBlobInvalidKey, ErrorMessage: err.Error()}, nil //nolint:nilerr // validation failures are encoded in the RPC response
	}

	presigner, ok := a.blobStore.(blob.Presigner)
	if !ok {
		return &MintScopedBlobURLResp{
			OK:           false,
			ErrorCode:    errCodePresignUnavailable,
			ErrorMessage: blob.ErrPresignerUnavailable.Error(),
		}, nil
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if resp := validateMintScopedMethod(method, req); resp != nil {
		return resp, nil
	}
	if err := mintScopedKeyAllowed(&state, req, method); err != nil {
		return &MintScopedBlobURLResp{OK: false, ErrorCode: errCodeBlobInvalidKey, ErrorMessage: err.Error()}, nil //nolint:nilerr // validation failures are encoded in the RPC response
	}

	out, err := mintPresignedURL(ctx, presigner, method, req, mintScopedTTL(req.TTLSeconds))
	if err != nil {
		return mintScopedErrorResponse(err)
	}
	return &MintScopedBlobURLResp{
		OK:        true,
		URL:       out.URL,
		Method:    out.Method,
		ExpiresAt: out.ExpiresAt,
		Headers:   out.Headers,
	}, nil
}

func validateMintScopedMethod(method string, req *MintScopedBlobURLReq) *MintScopedBlobURLResp {
	switch method {
	case http.MethodGet, http.MethodHead:
		return nil
	case http.MethodPut:
		if !blob.IsValidSHA256Hex(req.SHA256) {
			return &MintScopedBlobURLResp{
				OK:           false,
				ErrorCode:    errCodeBlobDigestMismatch,
				ErrorMessage: fmt.Sprintf("%v: sha256 must be 64 lowercase hex characters", blob.ErrDigestMismatch),
			}
		}
		if req.SizeBytes < 0 {
			return &MintScopedBlobURLResp{
				OK:           false,
				ErrorCode:    errCodeBlobDigestMismatch,
				ErrorMessage: fmt.Sprintf("%v: size_bytes must be non-negative", blob.ErrDigestMismatch),
			}
		}
		return nil
	default:
		return &MintScopedBlobURLResp{
			OK:           false,
			ErrorCode:    errCodeBlobInvalidKey,
			ErrorMessage: fmt.Sprintf("%v: unsupported method %q (only GET, HEAD and PUT are allowed)", blob.ErrInvalidKey, req.Method),
		}
	}
}

// mintScopedTTL clamps in seconds before converting to time.Duration: a huge positive
// TTLSeconds would otherwise overflow the int64 nanosecond product and wrap to a negative
// duration (which the presigner would read as "use the default").
func mintScopedTTL(ttlSeconds int64) time.Duration {
	if ttlSeconds > maxPresignTTLSeconds {
		ttlSeconds = maxPresignTTLSeconds
	}
	if ttlSeconds > 0 {
		return time.Duration(ttlSeconds) * time.Second
	}
	return blob.DefaultPresignTTL
}

func mintPresignedURL(
	ctx context.Context,
	presigner blob.Presigner,
	method string,
	req *MintScopedBlobURLReq,
	ttl time.Duration,
) (blob.PresignedURL, error) {
	switch method {
	case http.MethodGet:
		return presigner.PresignGet(ctx, req.Key, ttl)
	case http.MethodHead:
		return presigner.PresignHead(ctx, req.Key, ttl)
	case http.MethodPut:
		return presigner.PresignPut(ctx, req.Key, req.SHA256, req.SizeBytes, ttl)
	default:
		return blob.PresignedURL{}, fmt.Errorf("%w: unsupported method %q", blob.ErrInvalidKey, req.Method)
	}
}

func mintScopedErrorResponse(err error) (*MintScopedBlobURLResp, error) {
	switch {
	case errors.Is(err, blob.ErrInvalidKey):
		return &MintScopedBlobURLResp{OK: false, ErrorCode: errCodeBlobInvalidKey, ErrorMessage: err.Error()}, nil
	case errors.Is(err, blob.ErrDigestMismatch):
		return &MintScopedBlobURLResp{OK: false, ErrorCode: errCodeBlobDigestMismatch, ErrorMessage: err.Error()}, nil
	case errors.Is(err, blob.ErrPresignerUnavailable):
		return &MintScopedBlobURLResp{OK: false, ErrorCode: errCodePresignUnavailable, ErrorMessage: err.Error()}, nil
	}
	return nil, err
}

// presignedGetURLs returns read URLs for the dispatch's plan and import artifacts
// plus the node's own historical checkpoint staging snapshots (blueprint §1.3),
// deduplicated by key, when the blob store can presign. Non-presigning stores yield
// nil so local runs keep dispatching with empty URLs.
func (a *NodeActor) presignedGetURLs(ctx context.Context, state *persistedNodeState, spec *DispatchSpec) map[string]string {
	presigner, ok := a.blobStore.(blob.Presigner)
	if !ok || spec == nil {
		return nil
	}
	keys := make([]string, 0, 1+len(spec.Imports))
	if spec.PlanBlobKey != "" {
		keys = append(keys, spec.PlanBlobKey)
	}
	for _, imp := range spec.Imports {
		for _, src := range imp.Sources {
			if src.Artifact.BlobKey != "" {
				keys = append(keys, src.Artifact.BlobKey)
			}
		}
	}
	keys = append(keys, historicalCheckpointBlobKeys(state)...)
	urls := make(map[string]string, len(keys))
	for _, key := range keys {
		if _, seen := urls[key]; seen {
			continue
		}
		out, err := presigner.PresignGet(ctx, key, blob.DefaultPresignTTL)
		if err != nil || out.URL == "" {
			continue
		}
		urls[key] = out.URL
	}
	if len(urls) == 0 {
		return nil
	}
	return urls
}

// mintScopedKeyAllowed enforces the per-method object-key allow-list. Only the
// node's own current-epoch logs, artifacts, and checkpoint staging objects may be
// written, and only its own plan, import sources, and historical checkpoints may
// be read.
func mintScopedKeyAllowed(state *persistedNodeState, req *MintScopedBlobURLReq, method string) error {
	if err := blob.ValidateKey(req.Key); err != nil {
		return err
	}
	runSegment := sanitizeRunSegment(state.RunID)
	nodeSegment := sanitizeNodeSegment(state.NodeAddr)
	checkpointPrefix := "runs/" + runSegment + "/checkpoints/" + nodeSegment + "/"
	artifactPrefix := "runs/" + runSegment + "/artifacts/"

	switch method {
	case http.MethodPut:
		if putScopedKeyAllowed(state, req, checkpointPrefix, artifactPrefix) {
			return nil
		}
	case http.MethodGet, http.MethodHead:
		if getScopedKeyAllowed(state, req, checkpointPrefix) {
			return nil
		}
	}
	return fmt.Errorf("%w: %q is not reachable by node %s(%s) via %s", blob.ErrInvalidKey, req.Key, state.NodeAddr, runSegment, method)
}

func putScopedKeyAllowed(state *persistedNodeState, req *MintScopedBlobURLReq, checkpointPrefix, artifactPrefix string) bool {
	if req.Key == daemon.NodeLogBlobKey(state.RunID, state.NodeAddr, req.Epoch) {
		return true
	}
	if name, ok := strings.CutPrefix(req.Key, artifactPrefix); ok && isArtifactObjectName(name) {
		return true
	}
	if name, ok := strings.CutPrefix(req.Key, checkpointPrefix); ok {
		epoch, ok := checkpointObjectEpoch(name)
		return ok && epoch == req.Epoch
	}
	return false
}

func getScopedKeyAllowed(state *persistedNodeState, req *MintScopedBlobURLReq, checkpointPrefix string) bool {
	if state.Dispatch != nil {
		if state.Dispatch.PlanBlobKey != "" && req.Key == state.Dispatch.PlanBlobKey {
			return true
		}
		for _, imp := range state.Dispatch.Imports {
			for _, src := range imp.Sources {
				if src.Artifact.BlobKey != "" && req.Key == src.Artifact.BlobKey {
					return true
				}
			}
		}
	}
	if name, ok := strings.CutPrefix(req.Key, checkpointPrefix); ok {
		_, ok := checkpointObjectEpoch(name)
		return ok
	}
	return false
}

func isArtifactObjectName(name string) bool {
	return name != "" && !strings.Contains(name, "/") && strings.HasSuffix(name, ".zip")
}

// maxPresignTTLSeconds is the SigV4 X-Amz-Expires ceiling in seconds (7 days).
const maxPresignTTLSeconds int64 = 7 * 24 * 3600

// isActiveExecutionStatus reports whether the node is actively executing and
// therefore allowed to mint scoped blob URLs. Only RUNNING qualifies: leaving
// active execution (FAILED, WAITING_HUMAN, SUCCEEDED, ...) fences minting even
// when the epoch itself is unchanged.
func isActiveExecutionStatus(status NodeStatus) bool {
	return status == StatusRunning
}

// historicalCheckpointBlobKeys returns the node's own staged checkpoint snapshot
// keys recorded in persisted state, filtered to the canonical
// runs/<run>/checkpoints/<node>/seq-NNNNNN-e<E>-artifacts.zip shape and deduped.
func historicalCheckpointBlobKeys(state *persistedNodeState) []string {
	if state == nil || (len(state.Checkpoints) == 0 && len(state.PreviousBaselineCheckpoints) == 0) {
		return nil
	}
	checkpointPrefix := "runs/" + sanitizeRunSegment(state.RunID) + "/checkpoints/" + sanitizeNodeSegment(state.NodeAddr) + "/"
	total := len(state.Checkpoints) + len(state.PreviousBaselineCheckpoints)
	keys := make([]string, 0, total)
	seen := make(map[string]struct{}, total)
	for _, records := range [][]checkpoint.CheckpointRecord{state.Checkpoints, state.PreviousBaselineCheckpoints} {
		for _, rec := range records {
			if rec.ArtifactsSnapshot == nil {
				continue
			}
			key := rec.ArtifactsSnapshot.Key
			if key == "" {
				continue
			}
			name, ok := strings.CutPrefix(key, checkpointPrefix)
			if !ok {
				continue
			}
			if _, ok := checkpointObjectEpoch(name); !ok {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	return keys
}

func checkpointObjectEpoch(name string) (uint64, bool) {
	m := checkpointObjectRe.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	epoch, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return epoch, true
}

// sanitizeRunSegment mirrors internal/checkpoint's run segment sanitizer so the
// allow-list matches the keys produced by the checkpoint manager.
func sanitizeRunSegment(runID string) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(runID); i++ {
		c := runID[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "run"
	}
	return out
}

// sanitizeNodeSegment mirrors internal/checkpoint's node segment sanitizer.
func sanitizeNodeSegment(nodeAddr string) string {
	sum := sha256.Sum256([]byte(nodeAddr))
	shortHash := hex.EncodeToString(sum[:4])

	var b strings.Builder
	prevUnderscore := false
	for i := 0; i < len(nodeAddr); i++ {
		c := nodeAddr[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
			prevUnderscore = false
			continue
		}
		if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	prefix := strings.Trim(b.String(), "_-")
	if prefix == "" {
		prefix = "node"
	}
	if len(prefix) > 64 {
		prefix = strings.TrimRight(prefix[:64], "_-")
		if prefix == "" {
			prefix = "node"
		}
	}
	return prefix + "_" + shortHash
}

func staleEpochResp(current uint64) *EpochFencedResp {
	return &EpochFencedResp{
		OK:           false,
		StaleEpoch:   true,
		CurrentEpoch: current,
		ErrorCode:    errCodeStaleEpoch,
		ErrorMessage: checkpoint.ErrStaleEpoch.Error(),
	}
}

func errorResp(code, msg string) *EpochFencedResp {
	return &EpochFencedResp{
		OK:           false,
		ErrorCode:    code,
		ErrorMessage: msg,
	}
}

func (a *NodeActor) mapDomainErrToResp(err error) *EpochFencedResp {
	switch {
	case errors.Is(err, checkpoint.ErrStaleEpoch):
		return &EpochFencedResp{OK: false, StaleEpoch: true, ErrorCode: errCodeStaleEpoch, ErrorMessage: err.Error()}
	default:
		var domainErr *DomainError
		if errors.As(err, &domainErr) {
			return errorResp(domainErr.Code, err.Error())
		}
		if code := a.domain.ClassifyError(err); code != "" {
			return errorResp(code, err.Error())
		}
		return errorResp(errCodeInvalidInput, err.Error())
	}
}

func (a *NodeActor) branchRegistrationKey(repoURL, cleanBranch string) string {
	return a.domain.NormalizeRepoURL(repoURL) + "\x00" + cleanBranch
}

func findCheckpointIndex(records []checkpoint.CheckpointRecord, seq uint64) int {
	for i := range records {
		if records[i].Seq == seq {
			return i
		}
	}
	return -1
}

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneObjectMeta(m *blob.ObjectMeta) *blob.ObjectMeta {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

func cloneDiaryInput(d session.DiaryInput) session.DiaryInput {
	return session.DiaryInput{
		Completed:     slices.Clone(d.Completed),
		Hypotheses:    slices.Clone(d.Hypotheses),
		Decisions:     slices.Clone(d.Decisions),
		TestEvidence:  slices.Clone(d.TestEvidence),
		OpenQuestions: slices.Clone(d.OpenQuestions),
		NextSteps:     slices.Clone(d.NextSteps),
	}
}

// checkpointBranchBaseSHA mirrors the local store helper: the record carries the stable base of
// the epoch checkpoint branch, not the advancing InitialSHA.
func checkpointBranchBaseSHA(branches map[string]registeredBranchEntry, epoch uint64, branch string) string {
	for _, entry := range branches {
		if entry.Epoch == epoch && entry.Branch == branch {
			return entry.BaseSHA
		}
	}
	return ""
}

func cloneCheckpointRecords(src []checkpoint.CheckpointRecord) []checkpoint.CheckpointRecord {
	if len(src) == 0 {
		return nil
	}
	out := make([]checkpoint.CheckpointRecord, len(src))
	for i, r := range src {
		out[i] = r.Clone()
	}
	return out
}

func cloneInterjectionLog(src []InterjectionRecord) []InterjectionRecord {
	if len(src) == 0 {
		return nil
	}
	out := make([]InterjectionRecord, len(src))
	for i, item := range src {
		cp := item
		if item.DrainedAt != nil {
			t := *item.DrainedAt
			cp.DrainedAt = &t
		}
		if item.ConfirmedAt != nil {
			t := *item.ConfirmedAt
			cp.ConfirmedAt = &t
		}
		out[i] = cp
	}
	return out
}

func cloneDecisionCard(c DecisionCard) DecisionCard {
	cp := c
	cp.Options = slices.Clone(c.Options)
	cp.TrapOptions = slices.Clone(c.TrapOptions)
	cp.ArtifactIDs = slices.Clone(c.ArtifactIDs)
	cp.Artifacts = slices.Clone(c.Artifacts)
	cp.ResultJSON = append([]byte(nil), c.ResultJSON...)
	cp.Tags = slices.Clone(c.Tags)
	cp.OptionHints = maps.Clone(c.OptionHints)
	cp.Questions = cloneDecisionQuestions(c.Questions)
	cp.Answers = cloneDecisionAnswers(c.Answers)
	cp.Snapshot = cloneDecisionSnapshot(c.Snapshot)
	cp.Arbitration = cloneArbitrationContext(c.Arbitration)
	if c.AnsweredAt != nil {
		t := *c.AnsweredAt
		cp.AnsweredAt = &t
	}
	return cp
}

func cloneArbitrationContext(in *ArbitrationDecisionContext) *ArbitrationDecisionContext {
	if in == nil {
		return nil
	}
	out := *in
	out.FailedCriteria = slices.Clone(in.FailedCriteria)
	out.ResultJSON = append([]byte(nil), in.ResultJSON...)
	out.Expert1 = cloneArbitratorOpinion(in.Expert1)
	out.Expert2 = cloneArbitratorOpinion(in.Expert2)
	return &out
}

func cloneArbitratorOpinion(in *session.ArbitratorOpinion) *session.ArbitratorOpinion {
	if in == nil {
		return nil
	}
	out := *in
	out.FailedCriteria = slices.Clone(in.FailedCriteria)
	out.Evidence = slices.Clone(in.Evidence)
	return &out
}

func cloneArbitrationPayload(in *nibexecutor.ArbitrationDecisionPayload) *nibexecutor.ArbitrationDecisionPayload {
	if in == nil {
		return nil
	}
	out := *in
	out.FailedCriteria = slices.Clone(in.FailedCriteria)
	out.ResultJSON = append([]byte(nil), in.ResultJSON...)
	out.Expert1 = cloneArbitratorOpinion(in.Expert1)
	out.Expert2 = cloneArbitratorOpinion(in.Expert2)
	return &out
}

func cloneArbitrationDirective(in *nibexecutor.ArbitrationResumeDirective) *nibexecutor.ArbitrationResumeDirective {
	if in == nil {
		return nil
	}
	out := *in
	out.ResultJSON = append([]byte(nil), in.ResultJSON...)
	return &out
}

func cloneDecisionCards(src []DecisionCard) []DecisionCard {
	if len(src) == 0 {
		return nil
	}
	out := make([]DecisionCard, len(src))
	for i, c := range src {
		out[i] = cloneDecisionCard(c)
	}
	return out
}

func cloneNodeOutcome(o *nibexecutor.NodeOutcome) *nibexecutor.NodeOutcome {
	if o == nil {
		return nil
	}
	cp := *o
	cp.ResultJSON = append([]byte(nil), o.ResultJSON...)
	cp.Artifacts = slices.Clone(o.Artifacts)
	cp.FallbackArtifacts = slices.Clone(o.FallbackArtifacts)
	cp.ArbitrationDecision = cloneArbitrationPayload(o.ArbitrationDecision)
	if o.DecisionRequest != nil {
		dr := o.DecisionRequest.Scrub(nil)
		cp.DecisionRequest = &dr
	}
	return &cp
}

func cloneNodeEventNotification(event NodeEventNotification) NodeEventNotification {
	out := event
	out.Outcome = cloneNodeOutcome(event.Outcome)
	if event.DecisionCard != nil {
		card := cloneDecisionCard(*event.DecisionCard)
		out.DecisionCard = &card
	}
	return out
}

func cloneNodeEventNotifications(src []NodeEventNotification) []NodeEventNotification {
	if len(src) == 0 {
		return nil
	}
	out := make([]NodeEventNotification, len(src))
	for i, event := range src {
		out[i] = cloneNodeEventNotification(event)
	}
	return out
}

func isIntermediateNodeEventStatus(status NodeStatus) bool {
	return status == StatusQueuedSlot || status == StatusRunning
}

func isTerminalNodeEventStatus(status NodeStatus) bool {
	switch status {
	case StatusSucceeded, StatusWaitingHuman, StatusFallbackTriggered, StatusFailed, StatusPaused:
		return true
	default:
		return false
	}
}

// upsertPendingEventAck records one outbound node event in the durable outbox.
//
// A TrapAnswer is never merged into, deduplicated against, or dropped because of a plain status
// event: trap answers are keyed by (epoch, CardID) because several answers legitimately share one
// (epoch, RUNNING) identity, and losing one silently stalls the RunActor's `after` chain forever.
// Plain status events keep the historical replace/merge rules among themselves only.
func (a *NodeActor) upsertPendingEventAck(state *persistedNodeState, event NodeEventNotification) {
	event = cloneNodeEventNotification(event)
	// Every queued node event carries the node's full branch snapshot: this is how the RunActor
	// ledger converges without one upward RPC per registration (slice 108b).
	event.RegisteredBranches = a.collectRegisteredBranchesLocked(state)

	if event.TrapAnswer != nil {
		upsertTrapAnswerAck(state, event)
		return
	}
	if replaceMatchingStatusAck(state, event) {
		return
	}
	if isIntermediateNodeEventStatus(event.Status) && handleIntermediateAck(state, event) {
		return
	}
	if isTerminalNodeEventStatus(event.Status) && insertTerminalAck(state, event) {
		return
	}
	state.PendingEventAcks = append(state.PendingEventAcks, event)
}

// upsertTrapAnswerAck merges a trap answer by (epoch, CardID) because several answers legitimately
// share one (epoch, RUNNING) identity.
func upsertTrapAnswerAck(state *persistedNodeState, event NodeEventNotification) {
	cardID := strings.TrimSpace(event.TrapAnswer.CardID)
	for i := range state.PendingEventAcks {
		pending := &state.PendingEventAcks[i]
		if pending.TrapAnswer == nil || pending.Epoch != event.Epoch {
			continue
		}
		if strings.TrimSpace(pending.TrapAnswer.CardID) == cardID {
			*pending = event
			return
		}
	}
	state.PendingEventAcks = append(state.PendingEventAcks, event)
}

func replaceMatchingStatusAck(state *persistedNodeState, event NodeEventNotification) bool {
	for i := range state.PendingEventAcks {
		pending := &state.PendingEventAcks[i]
		if pending.TrapAnswer != nil {
			continue
		}
		if pending.Epoch == event.Epoch && pending.Status == event.Status {
			*pending = event
			return true
		}
	}
	return false
}

// handleIntermediateAck replaces an older intermediate status in the same epoch. A terminal event
// already queued for that epoch wins and the new intermediate event is dropped.
func handleIntermediateAck(state *persistedNodeState, event NodeEventNotification) bool {
	for i := range state.PendingEventAcks {
		pending := state.PendingEventAcks[i]
		if pending.TrapAnswer != nil {
			continue
		}
		if pending.Epoch != event.Epoch {
			continue
		}
		if isTerminalNodeEventStatus(pending.Status) {
			return true
		}
		if isIntermediateNodeEventStatus(pending.Status) {
			state.PendingEventAcks[i] = event
			return true
		}
	}
	return false
}

// insertTerminalAck places a terminal event before the superseded intermediate rows of its epoch,
// preserving trap answers and every other epoch. It reports whether it inserted anything.
func insertTerminalAck(state *persistedNodeState, event NodeEventNotification) bool {
	out := make([]NodeEventNotification, 0, len(state.PendingEventAcks)+1)
	inserted := false
	for _, pending := range state.PendingEventAcks {
		if pending.TrapAnswer != nil {
			out = append(out, pending)
			continue
		}
		if pending.Epoch == event.Epoch && isIntermediateNodeEventStatus(pending.Status) {
			if !inserted {
				out = append(out, event)
				inserted = true
			}
			continue
		}
		out = append(out, pending)
	}
	if !inserted {
		return false
	}
	state.PendingEventAcks = out
	return true
}

// prunePendingIntermediateEventsBelowEpoch drops superseded intermediate status events of an older
// epoch. Trap answers are epoch-independent: a human answer from an older epoch still has to reach
// the RunActor, so they are always kept.
func prunePendingIntermediateEventsBelowEpoch(state *persistedNodeState, epoch uint64) {
	if len(state.PendingEventAcks) == 0 {
		return
	}
	out := state.PendingEventAcks[:0]
	for _, event := range state.PendingEventAcks {
		if event.TrapAnswer == nil && event.Epoch < epoch && isIntermediateNodeEventStatus(event.Status) {
			continue
		}
		out = append(out, event)
	}
	state.PendingEventAcks = out
}

// removePendingEventAckByID clears exactly the outbox row carrying msgID, so a duplicate or late
// acknowledgement can never remove a different event that happens to share its epoch and status.
func removePendingEventAckByID(state *persistedNodeState, msgID string) bool {
	if msgID == "" {
		return false
	}
	for i, event := range state.PendingEventAcks {
		if NodeOutboxMessageID(event) != msgID {
			continue
		}
		state.PendingEventAcks = append(state.PendingEventAcks[:i], state.PendingEventAcks[i+1:]...)
		return true
	}
	return false
}

// appendPendingBranchReg queues one branch registration at the tail of the durable outbox. Rows are
// deduplicated by BranchOutboxMessageID so a retried turn cannot duplicate a delivery.
func appendPendingBranchReg(state *persistedNodeState, req RegisterManagedBranchReq) bool {
	msgID := BranchOutboxMessageID(req)
	for _, queued := range state.PendingBranchRegs {
		if BranchOutboxMessageID(queued) == msgID {
			return false
		}
	}
	state.PendingBranchRegs = append(state.PendingBranchRegs, req)
	return true
}

func removePendingBranchRegByID(state *persistedNodeState, msgID string) bool {
	if msgID == "" {
		return false
	}
	for i, req := range state.PendingBranchRegs {
		if BranchOutboxMessageID(req) != msgID {
			continue
		}
		state.PendingBranchRegs = append(state.PendingBranchRegs[:i], state.PendingBranchRegs[i+1:]...)
		return true
	}
	return false
}

// isNodeOutboxEmpty reports whether both durable outbox queues are drained.
func isNodeOutboxEmpty(state *persistedNodeState) bool {
	return len(state.PendingBranchRegs) == 0 && len(state.PendingEventAcks) == 0
}

// collectRegisteredBranchesLocked returns the full branch snapshot the node has registered locally.
// The snapshot is stable (sorted by repo URL, branch, then epoch) so the RunActor can merge it
// monotonically and two consecutive snapshots never disagree on ordering.
func (a *NodeActor) collectRegisteredBranchesLocked(state *persistedNodeState) []RefEntry {
	total := len(state.RegisteredCheckpointBranches) + len(state.RegisteredWorkBranches)
	if total == 0 {
		return nil
	}
	out := make([]RefEntry, 0, total)
	appendEntries := func(entries map[string]registeredBranchEntry, kind RefKind) {
		for _, entry := range entries {
			out = append(out, RefEntry{
				RepoURL:    entry.RepoURL,
				Branch:     entry.Branch,
				BaseSHA:    entry.BaseSHA,
				Kind:       kind,
				OwnerNode:  state.NodeAddr,
				Epoch:      entry.Epoch,
				Registered: true,
			})
		}
	}
	appendEntries(state.RegisteredCheckpointBranches, RefKindCheckpoint)
	for _, entry := range state.RegisteredWorkBranches {
		kind := RefKindWork
		if a.domain.IsCandidateRef(entry.Branch) {
			kind = RefKindCandidate
		}
		out = append(out, RefEntry{
			RepoURL:    entry.RepoURL,
			Branch:     entry.Branch,
			BaseSHA:    entry.BaseSHA,
			Kind:       kind,
			OwnerNode:  state.NodeAddr,
			Epoch:      entry.Epoch,
			Registered: true,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RepoURL != out[j].RepoURL {
			return out[i].RepoURL < out[j].RepoURL
		}
		if out[i].Branch != out[j].Branch {
			return out[i].Branch < out[j].Branch
		}
		return out[i].Epoch < out[j].Epoch
	})
	return out
}

// stampRegisteredBranchSnapshot refreshes the branch snapshot of every queued node event, so the
// next delivered event already carries the branches the node registered since it was queued.
func (a *NodeActor) stampRegisteredBranchSnapshot(state *persistedNodeState) {
	snapshot := a.collectRegisteredBranchesLocked(state)
	for i := range state.PendingEventAcks {
		state.PendingEventAcks[i].RegisteredBranches = slices.Clone(snapshot)
	}
}

func cloneDispatchSpec(d *DispatchSpec) *DispatchSpec {
	if d == nil {
		return nil
	}
	cp := *d
	cp.RunOverrides = maps.Clone(d.RunOverrides)
	cp.RequiredEnvKeys = slices.Clone(d.RequiredEnvKeys)
	cp.ProtectedSources = slices.Clone(d.ProtectedSources)
	cp.SensitiveVarValues = slices.Clone(d.SensitiveVarValues)
	cp.TokenRef = cloneStrPtr(d.TokenRef)
	cp.SSHKeyRef = cloneStrPtr(d.SSHKeyRef)
	cp.Sandboxes = maps.Clone(d.Sandboxes)
	cp.Harnesses = maps.Clone(d.Harnesses)
	cp.ModelProviders = maps.Clone(d.ModelProviders)
	cp.MCPServers = slices.Clone(d.MCPServers)
	cp.MCPResources = slices.Clone(d.MCPResources)
	cp.Tools = maps.Clone(d.Tools)
	cp.ToolEnvs = maps.Clone(d.ToolEnvs)
	cp.Imports = slices.Clone(d.Imports)
	cp.AllocatedDevices = slices.Clone(d.AllocatedDevices)
	if d.TargetPlatform != nil {
		p := *d.TargetPlatform
		cp.TargetPlatform = &p
	}
	return &cp
}

// Dapr production boundary implementations.

type daprConfigResolver struct {
	clientProvider func() daprclient.Client
}

func (r *daprConfigResolver) ResolveForNode(ctx context.Context, req *config.ResolveForNodeReq) (*config.ResolveForNodeResp, error) {
	c := r.clientProvider()
	if c == nil {
		return nil, errors.New("node: dapr client unavailable for ConfigActor")
	}
	return config.NewClientStub(c).ResolveForNode(ctx, req)
}

type daprSlotManager struct {
	clientProvider func() daprclient.Client
}

func (m *daprSlotManager) ClaimSlot(ctx context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	c := m.clientProvider()
	if c == nil {
		return nil, errors.New("node: dapr client unavailable for ProcessRegistryActor")
	}
	return registry.NewClientStub(c).ClaimSlot(ctx, req)
}

func (m *daprSlotManager) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	c := m.clientProvider()
	if c == nil {
		return nil, errors.New("node: dapr client unavailable for ProcessRegistryActor")
	}
	return registry.NewClientStub(c).ReleaseSlot(ctx, req)
}

func (m *daprSlotManager) ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	c := m.clientProvider()
	if c == nil {
		return nil, errors.New("node: dapr client unavailable for ProcessRegistryActor")
	}
	return registry.NewClientStub(c).ReportSuspect(ctx, req)
}

type daprWorkerDispatcher struct {
	clientProvider func() daprclient.Client
}

func (d *daprWorkerDispatcher) StartNode(ctx context.Context, appID string, req daemon.StartNodeRequest) (daemon.StartNodeResponse, error) {
	c := d.clientProvider()
	if c == nil {
		return daemon.StartNodeResponse{}, errors.New("node: dapr client unavailable for Worker start_node")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return daemon.StartNodeResponse{}, err
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "start_node", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return daemon.StartNodeResponse{}, err
	}
	var resp daemon.StartNodeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return daemon.StartNodeResponse{}, fmt.Errorf("decode start_node response: %w", err)
	}
	return resp, nil
}

func (d *daprWorkerDispatcher) AbortNode(ctx context.Context, appID string, req daemon.AbortNodeRequest) (daemon.AbortNodeResponse, error) {
	c := d.clientProvider()
	if c == nil {
		return daemon.AbortNodeResponse{}, errors.New("node: dapr client unavailable for Worker abort_node")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return daemon.AbortNodeResponse{}, err
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "abort_node", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return daemon.AbortNodeResponse{}, err
	}
	var resp daemon.AbortNodeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return daemon.AbortNodeResponse{}, fmt.Errorf("decode abort_node response: %w", err)
	}
	return resp, nil
}

func (d *daprWorkerDispatcher) PauseNode(ctx context.Context, appID string, req daemon.PauseNodeRequest) (daemon.PauseNodeResponse, error) {
	c := d.clientProvider()
	if c == nil {
		return daemon.PauseNodeResponse{}, errors.New("node: dapr client unavailable for Worker pause_node")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return daemon.PauseNodeResponse{}, err
	}
	raw, err := c.InvokeMethodWithContent(ctx, appID, "pause_node", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return daemon.PauseNodeResponse{}, err
	}
	var resp daemon.PauseNodeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return daemon.PauseNodeResponse{}, fmt.Errorf("decode pause_node response: %w", err)
	}
	return resp, nil
}

type daprRunNotifier struct {
	clientProvider func() daprclient.Client
}

func (n *daprRunNotifier) RegisterManagedBranch(ctx context.Context, req RegisterManagedBranchReq) error {
	c := n.clientProvider()
	if c == nil || strings.TrimSpace(req.RunID) == "" {
		return nil
	}
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: "RunActor",
		ActorID:   req.RunID,
		Method:    "RegisterManagedBranch",
		Data:      data,
	})
	return err
}

func (n *daprRunNotifier) NotifyNodeEvent(ctx context.Context, event NodeEventNotification) protocol.AckVerdict {
	c := n.clientProvider()
	if c == nil || strings.TrimSpace(event.RunID) == "" {
		return protocol.AckRetryableError
	}
	data, err := json.Marshal(event)
	if err != nil {
		return protocol.AckRetryableError
	}
	raw, err := c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: "RunActor",
		ActorID:   event.RunID,
		Method:    "OnNodeEvent",
		Data:      data,
	})
	if err != nil {
		return protocol.AckRetryableError
	}
	var resp struct {
		Accepted   bool   `json:"accepted"`
		StaleEpoch bool   `json:"stale_epoch,omitempty"`
		RunStatus  string `json:"run_status"`
		ErrorCode  string `json:"error_code,omitempty"`
	}
	if err := json.Unmarshal(raw.Data, &resp); err != nil {
		return protocol.AckRetryableError
	}
	if resp.StaleEpoch ||
		strings.EqualFold(resp.ErrorCode, "NOT_FOUND") ||
		strings.EqualFold(resp.RunStatus, "DELETED") {
		return protocol.AckStaleOrDeleted
	}
	if resp.Accepted {
		return protocol.AckAccepted
	}
	return protocol.AckRetryableError
}

type daprReminderScheduler struct {
	clientProvider func() daprclient.Client
}

func (s *daprReminderScheduler) RegisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	c := s.clientProvider()
	if c == nil {
		return errors.New("node: dapr client unavailable for reminder registration")
	}
	return c.RegisterActorReminder(ctx, &daprclient.RegisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
		DueTime:   dueTime.String(),
		Period:    period.String(),
	})
}

func (s *daprReminderScheduler) UnregisterSlotRetryReminder(ctx context.Context, actorType, actorID, reminderName string) error {
	c := s.clientProvider()
	if c == nil {
		return errors.New("node: dapr client unavailable for reminder unregistration")
	}
	return c.UnregisterActorReminder(ctx, &daprclient.UnregisterActorReminderRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Name:      reminderName,
	})
}

// ClientStub provides a type-safe Dapr Actor client wrapper over NodeActor
// populated via daprclient.Client.ImplActorClientStub.
type ClientStub struct {
	ActorID                  string
	StartOrResume            func(context.Context, *StartOrResumeReq) (*StartOrResumeResp, error)
	OnWorkerDead             func(context.Context, *registry.WorkerDeadNotification) (*OnWorkerDeadResp, error)
	PauseNode                func(context.Context, *PauseNodeReq) (*PauseNodeResp, error)
	AdvanceForRework         func(context.Context, *AdvanceForReworkReq) (*AdvanceForReworkResp, error)
	ResetForRerun            func(context.Context, *ResetForRerunReq) (*ResetForRerunResp, error)
	SeedReusedNode           func(context.Context, *SeedReusedNodeReq) (*SeedReusedNodeResp, error)
	ReportNodeOutcome        func(context.Context, *daemon.NodeOutcomeReport) (*ReportNodeOutcomeResp, error)
	SubmitDecision           func(context.Context, *SubmitDecisionReq) (*SubmitDecisionResp, error)
	GetState                 func(context.Context, *GetNodeStateReq) (*GetNodeStateResp, error)
	BindMigrationStart       func(context.Context, *BindMigrationStartReq) (*BindMigrationStartResp, error)
	GetMigrationStart        func(context.Context, *GetMigrationStartReq) (*GetMigrationStartResp, error)
	RegisterCheckpointBranch func(context.Context, *RegisterCheckpointBranchReq) (*EpochFencedResp, error)
	RegisterWorkBranch       func(context.Context, *RegisterWorkBranchReq) (*EpochFencedResp, error)
	BeginCheckpoint          func(context.Context, *BeginCheckpointReq) (*BeginCheckpointResp, error)
	AppendFinalSHA           func(context.Context, *AppendFinalSHAReq) (*EpochFencedResp, error)
	CompleteCheckpoint       func(context.Context, *CompleteCheckpointReq) (*EpochFencedResp, error)
	ListCheckpoints          func(context.Context, *ListCheckpointsReq) (*ListCheckpointsResp, error)
	EnqueueInterjection      func(context.Context, *EnqueueInterjectionReq) (*EnqueueInterjectionResp, error)
	DrainInterjections       func(context.Context, *DrainInterjectionsReq) (*DrainInterjectionsResp, error)
	HasPendingInterjections  func(context.Context, *HasPendingInterjectionsReq) (*HasPendingInterjectionsResp, error)
	SaveQCLedgerSnapshot     func(context.Context, *SaveQCLedgerSnapshotReq) (*EpochFencedResp, error)
	LoadQCLedgerSnapshot     func(context.Context, *LoadQCLedgerSnapshotReq) (*LoadQCLedgerSnapshotResp, error)
	RecordAfterSteps         func(context.Context, *RecordAfterStepsReq) (*RecordAfterStepsResp, error)
	RaiseTrapDecision        func(context.Context, *RaiseTrapDecisionReq) (*RaiseTrapDecisionResp, error)
	MintScopedBlobURL        func(context.Context, *MintScopedBlobURLReq) (*MintScopedBlobURLResp, error)
	ListConversation         func(context.Context, *ListConversationReq) (*ListConversationResp, error)
	PostBoardMessage         func(context.Context, *PostBoardMessageReq) (*PostBoardMessageResp, error)
	BootstrapSessionContext  func(context.Context, *BootstrapSessionContextReq) (*BootstrapSessionContextResp, error)
}

// Type implements actor.Client.
func (c *ClientStub) Type() string {
	return ActorType
}

// ID implements actor.Client.
func (c *ClientStub) ID() string {
	return c.ActorID
}

// NewClientStub constructs a ClientStub for actorID bound to client via ImplActorClientStub.
func NewClientStub(actorID string, client daprclient.Client) *ClientStub {
	stub := &ClientStub{ActorID: actorID}
	if client != nil {
		client.ImplActorClientStub(stub)
	}
	return stub
}

// NewClientStubForNode encodes (runID, canonicalNodeAddr) and constructs a bound ClientStub.
func NewClientStubForNode(runID, canonicalNodeAddr string, client daprclient.Client) (*ClientStub, error) {
	actorID, err := EncodeNodeActorID(runID, canonicalNodeAddr)
	if err != nil {
		return nil, err
	}
	return NewClientStub(actorID, client), nil
}
