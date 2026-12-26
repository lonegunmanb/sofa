package mcpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

// Event names exposed by the SEP-3415 catalogue.
const (
	EventRunStateChanged   = "sofa.run.state_changed"
	EventDecisionRequested = "sofa.decision.requested"
	EventDecisionResolved  = "sofa.decision.resolved"
	EventNodeAttention     = "sofa.node.attention_needed"
	EventNodeBoardReplied  = "sofa.node.board_replied"
	EventNodeStateChanged  = "sofa.node.state_changed"
	EventClusterCapacity   = "sofa.cluster.capacity_alert"
	// The four first-class worker lifecycle events of Stage 9 Track E. They are published to
	// registry.DefaultWorkerEventsTopic and projected here without touching the journal actor.
	EventWorkerTaskStarted       = "sofa.worker.task_started"
	EventWorkerDrained           = "sofa.worker.drained"
	EventWorkerTaintsCleared     = "sofa.worker.taints_cleared"
	EventWorkerLivenessChanged   = "sofa.worker.liveness_changed"
	EventWorkerShutdownRequested = "sofa.worker.shutdown_requested"
	EventWorkerShutdownCompleted = "sofa.worker.shutdown_completed"
	EventQCVerdict               = "sofa.qc.verdict"
	EventControlAggregate        = "sofa.control.event"
	DefaultCapacityInterval      = 15 * time.Second
	DefaultCapacityCooldown      = 5 * time.Minute
	// GlobalCapacityProcessID is the fixed process id used for cluster-wide queue blockage.
	GlobalCapacityProcessID = "global"
)

// JournalPort is the consumer-owned ledger port. The MCP package never imports Dapr.
type JournalPort interface {
	Append(ctx context.Context, req *mcpjournal.AppendReq) (*mcpjournal.AppendResp, error)
	Query(ctx context.Context, req *mcpjournal.QueryReq) (*mcpjournal.QueryResp, error)
}

// EventOccurrence is one event delivered by poll or stream. Cursor is populated only for stream
// frames; it is deliberately excluded from events/poll payloads.
type EventOccurrence struct {
	EventID   string          `json:"eventId"`
	Name      string          `json:"name"`
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
	Cursor    string          `json:"-"`
}

// PollRequest is one normalized events/poll request.
type PollRequest struct {
	Name      string
	Arguments map[string]any
	Cursor    *string
	MaxAgeMs  int64
	MaxEvents int
}

// PollResult is the SEP-3415 poll result shape.
type PollResult struct {
	Events    []EventOccurrence
	Cursor    string
	Truncated bool
	HasMore   bool
}

// RunObservation is the minimal run projection the ingestor diffs against its previous snapshot.
type RunObservation struct {
	RunID     string
	Namespace string
	Status    string
	PlanSHA   string
	Nodes     []NodeObservation
	Decisions []DecisionObservation
}

// NodeObservation is one node's status, rework epoch and the transition context the
// sofa.node.state_changed payload carries. Nothing here is card data.
type NodeObservation struct {
	NodeAddr       string
	NodeKind       string
	Status         string
	Epoch          uint64
	ReworkCount    int
	QCOpenBlockers int
	WorkBranch     string
	ErrorMessage   string
}

// DecisionObservation is one card. Question/Context/WidgetHTML exist so tests can prove the
// ingestor never serializes them; no event payload reads these fields.
type DecisionObservation struct {
	CardID     string
	NodeAddr   string
	Kind       string
	Category   string
	Tags       []string
	HasWidget  bool
	Status     string
	ResolvedBy string
	Question   string
	Context    string
	WidgetHTML string
}

// BoardMessageObservation is one WorkerDaemon board message.
type BoardMessageObservation struct {
	RunID       string
	NodeAddr    string
	Namespace   string
	Epoch       uint64
	TimelineSeq int64
	// EventID is the daemon log-event id. It is the dedup key when the frame carries no node board
	// timeline position, which is the common case for streamed board messages.
	EventID             string
	EntryID             string
	WaitForConfirmation bool
	Timestamp           time.Time
}

// QCVerdictIssueInput is one open QC issue carried by a sofa.qc.verdict event.
type QCVerdictIssueInput struct {
	ID        string `json:"id"`
	Criterion string `json:"criterion"`
	Code      string `json:"code"`
	Severity  string `json:"severity"`
	Message   string `json:"message"`
	Path      string `json:"path"`
}

// QCVerdictEventInput is one per-round QC verdict summary observed from the node log stream.
type QCVerdictEventInput struct {
	RunID     string
	NodeAddr  string
	Namespace string
	// VerdictID is the stable producer-assigned identity carried by the QC verdict summary. When
	// set, the journal event id derives solely from it so redelivery deduplicates regardless of
	// journal retention while distinct verdicts stay distinct.
	VerdictID                 string
	Epoch                     uint64
	Round                     int
	Decision                  string
	Summary                   string
	BlockerCount              int
	NitCount                  int
	OriginalDecision          string
	TriagedDowngrades         int
	TriageDowngradedIDs       []string
	QCCircuitBroken           bool
	ConsecutivePedanticRounds int
	Issues                    []QCVerdictIssueInput
	Timestamp                 time.Time
}

// ProcessObservation is one worker process snapshot used for capacity alerts.
type ProcessObservation struct {
	ProcessID      string
	Hostname       string
	Status         string
	ActiveSlots    int
	MaxConcurrency int
	// Taints is the worker's current taint set. A tainted worker cannot accept an untolerated
	// task, so it must never contribute free slots to the cluster capacity projection.
	Taints        []string
	UnhealthyGPUs []string
}

// CapacitySnapshot is one registry read. PendingQueueDepth is the registry's single global claim
// queue, so it is carried once for the whole cluster instead of being copied into every process.
type CapacitySnapshot struct {
	Processes         []ProcessObservation
	PendingQueueDepth int
}

// CapacityLister is the registry read the 15s sampler needs.
type CapacityLister interface {
	ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error)
}

// EventIngestorOptions configures the ingestor. Zero values fall back to production defaults.
type EventIngestorOptions struct {
	Journal          JournalPort
	Now              func() time.Time
	CapacityCooldown time.Duration
	CapacityInterval time.Duration
	// ShutdownJournalTimeout bounds one asynchronous shutdown-event append and its mirror absorb.
	// Zero falls back to the production default so a slow journal can never pin the worker bridge.
	ShutdownJournalTimeout time.Duration
}

// EventIngestor converts control-plane state changes into the bounded journal, keeps the
// process-local read mirror, and answers poll queries without touching the actor in steady state.
type EventIngestor struct {
	journal JournalPort
	now     func() time.Time

	capacityCooldown       time.Duration
	capacityInterval       time.Duration
	shutdownJournalTimeout time.Duration

	mu         sync.Mutex
	runs       map[string]*observedRun
	namespaces map[string]string

	// mirror is an immutable, gap-free suffix of the shared journal. Poll loads the pointer and
	// never takes mu, so a poll can never block behind journal I/O or a producer.
	mirror atomic.Pointer[mirrorSnapshot]

	// Shutdown lifecycle observations are queued before taking mu so the shared nib bridge and
	// public WebSocket fan-out never wait on the journal. A single drainer preserves arrival order.
	shutdownQueue chan mcpjournal.AppendEntry
	shutdownOnce  sync.Once

	capacitySeen map[string]time.Time
}

const (
	shutdownJournalQueueSize   = 64
	defaultShutdownJournalTime = 5 * time.Second
)

// maxMirrorCatchUpPages bounds how many ledger pages one rebuild may read; the window is at most
// MaxJournalEntries records, so this always covers it.
const maxMirrorCatchUpPages = 8

// mirrorSnapshot is one immutable view of the journal. entries is always contiguous and ordered by
// Seq, so a cursor that falls inside it can be served without consulting the actor.
type mirrorSnapshot struct {
	epoch       string
	entries     []mcpjournal.Entry
	tail        uint64
	firstSeq    uint64
	validatedAt time.Time
}

// mirrorTrustWindow bounds how long a snapshot may be served without renewing its epoch against
// the ledger. A journal rotation is only observable through the ledger, so an unrefreshed snapshot
// eventually stops answering polls; a live system renews it from every append and ledger page.
const mirrorTrustWindow = 30 * time.Second

// trustedAt reports whether the snapshot's epoch is fresh enough to answer a poll without asking
// the ledger whether the journal has rotated since.
func (s *mirrorSnapshot) trustedAt(now time.Time) bool {
	return s != nil && !now.After(s.validatedAt.Add(mirrorTrustWindow))
}

// renewed re-stamps the snapshot after the ledger confirmed its epoch. The entries are immutable,
// so only the stamp changes.
func (s *mirrorSnapshot) renewed(now time.Time) *mirrorSnapshot {
	return &mirrorSnapshot{epoch: s.epoch, entries: s.entries, tail: s.tail, firstSeq: s.firstSeq, validatedAt: now}
}

type observedRun struct {
	status    string
	planSHA   string
	namespace string
	statusSeq uint64
	// nodeOrdinals holds the highest ordinal already used for each (address, status) pair. Keying the
	// ordinal on the status instead of the address is what keeps a transition identity independent of
	// the observation path: a replica that sees QUEUED_SLOT and one that skips it still compute the
	// same ordinal for the later RUNNING->FAILED transition, so the journal stores it once.
	nodeOrdinals map[string]uint64
	// nodeLatest holds the ledger's last committed transition per node address. It is the authority a
	// stale replica compares against: an exact (prev_status, status, epoch) match means the transition
	// is already journaled, so it is not minted a second time. The entry is replaced on every publish
	// rather than consumed, because the same transition legitimately recurs later in a run.
	nodeLatest map[string]nodeSeed
	// nodeRetained records which addresses still have at least one committed transition inside the
	// journal's retention window. It scopes the high-water floor: it applies only to an address whose
	// own history is gone, where continuing from the run-wide maximum is the only evidence available.
	nodeRetained map[string]bool
	// nodeHighWater is the highest ordinal this run has ever used. A rebirth of an address whose own
	// entries have fallen out of the retention window continues above it instead of restarting at one.
	nodeHighWater uint64
	// nodeWatermark is the highest ledger sequence this process had already seen for an address when it
	// took its baseline. It is the ordering evidence suppression needs: only a transition committed
	// after the baseline is provably one this replica has not yet accounted for. A matching entry at or
	// below the watermark predates the baseline snapshot, so publishing it is the at-least-once choice
	// instead of silently dropping a genuine recurrence.
	nodeWatermark map[string]uint64
	nodes         map[string]observedNode
	decisions     map[string]observedDecision
}

type observedNode struct {
	status string
	epoch  uint64
}

// nodeSeed is the durable state recovered from the ledger for one node address: the highest
// transition ordinal already committed plus that transition's (prev_status, status, epoch) identity.
// Comparing the whole identity is what lets a replica whose snapshot predates the commit tell
// "already journaled" apart from a genuinely new transition, in either ordering.
type nodeSeed struct {
	ordinal    uint64
	prevStatus string
	status     string
	epoch      uint64
	// seq is the ledger sequence the transition was committed at, so a suppression decision can be
	// ordered against this ingestor's own baseline instead of inferring snapshot freshness from the
	// status alone.
	seq uint64
}

// nodeLedgerSeed is one ledger scan projected onto what the node diff needs: the highest ordinal per
// (address, status), the last committed transition per address, which addresses still have a retained
// entry at all, and the run-wide high-water ordinal.
type nodeLedgerSeed struct {
	ordinals  map[string]uint64
	latest    map[string]nodeSeed
	retained  map[string]bool
	highWater uint64
}

// nodeStatusKey scopes an ordinal to one node address and status.
func nodeStatusKey(addr, status string) string {
	return addr + "\x00" + status
}

type observedDecision struct {
	status    string
	kind      string
	category  string
	tags      []string
	hasWidget bool
	nodeAddr  string
}

// NewEventIngestor constructs an ingestor. A nil journal falls back to the in-process ledger.
func NewEventIngestor(opts EventIngestorOptions) *EventIngestor {
	journal := opts.Journal
	if journal == nil {
		journal = mcpjournal.NewMemoryJournal()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	cooldown := opts.CapacityCooldown
	if cooldown <= 0 {
		cooldown = DefaultCapacityCooldown
	}
	interval := opts.CapacityInterval
	if interval <= 0 {
		interval = DefaultCapacityInterval
	}
	shutdownTimeout := opts.ShutdownJournalTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = defaultShutdownJournalTime
	}
	return &EventIngestor{
		journal:                journal,
		now:                    now,
		capacityCooldown:       cooldown,
		capacityInterval:       interval,
		shutdownJournalTimeout: shutdownTimeout,
		runs:                   make(map[string]*observedRun),
		namespaces:             make(map[string]string),
		shutdownQueue:          make(chan mcpjournal.AppendEntry, shutdownJournalQueueSize),
		capacitySeen:           make(map[string]time.Time),
	}
}

// ObserveRun diffs one run snapshot and appends the resulting events.
func (i *EventIngestor) ObserveRun(ctx context.Context, obs RunObservation) error {
	if strings.TrimSpace(obs.RunID) == "" {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()

	now := i.now().UTC()
	prev := i.runs[obs.RunID]
	cur := newObservedRun(obs)
	if obs.Namespace != "" {
		i.namespaces[obs.RunID] = obs.Namespace
	}
	if prev == nil {
		// First observation is the baseline: it is never replayed. The transition ordinals still come
		// from the durable ledger, because a process-local counter restarts at zero and would reuse
		// evt_run_<run>_1 / evt_node_<run>_<addr>_<status>_1 after a restart, letting the idempotent
		// journal suppress a genuinely new transition.
		if err := i.initializeObservedRunLocked(ctx, obs, cur); err != nil {
			return err
		}
		i.runs[obs.RunID] = cur
		return nil
	}
	copyObservedRunProgress(cur, prev)

	var pending []mcpjournal.AppendEntry
	pending = append(pending, runStatusTransition(prev, cur, obs, now)...)
	pending = append(pending, decisionTransitions(prev, cur, obs, i.namespaces[obs.RunID], now)...)
	pending = append(pending, i.nodeTransitions(prev, cur, obs, now)...)

	// Commit the new baseline only after the journal accepted the batch. If the append fails the
	// previous baseline survives, so replaying the same observation re-emits the same transitions
	// (same event ids) instead of losing them.
	if err := i.appendLocked(ctx, pending); err != nil {
		return err
	}
	i.runs[obs.RunID] = cur
	return nil
}

func newObservedRun(obs RunObservation) *observedRun {
	cur := &observedRun{
		status:    obs.Status,
		planSHA:   obs.PlanSHA,
		namespace: obs.Namespace,
		nodes:     make(map[string]observedNode, len(obs.Nodes)),
		decisions: make(map[string]observedDecision, len(obs.Decisions)),
	}
	for _, node := range obs.Nodes {
		// The snapshot status is the baseline verbatim. Inferring freshness from a mismatch with
		// the ledger is wrong in both directions: it turns an unchanged snapshot into a phantom
		// transition and swallows a real return to the previously committed status. Replica
		// convergence is handled per transition against the ledger instead (nodeLatest).
		cur.nodes[node.NodeAddr] = observedNode{status: node.Status, epoch: node.Epoch}
	}
	for _, card := range obs.Decisions {
		cur.decisions[card.CardID] = observedDecision{
			status: card.Status, kind: card.Kind, category: card.Category,
			tags: append([]string(nil), card.Tags...), hasWidget: card.HasWidget, nodeAddr: card.NodeAddr,
		}
	}
	return cur
}

func (i *EventIngestor) initializeObservedRunLocked(ctx context.Context, obs RunObservation, cur *observedRun) error {
	seeded, nodeSeeds, err := i.seedTransitionSeqLocked(ctx, obs.RunID)
	if err != nil {
		return err
	}
	cur.statusSeq = seeded
	cur.nodeOrdinals = nodeSeeds.ordinals
	cur.nodeLatest = nodeSeeds.latest
	cur.nodeRetained = nodeSeeds.retained
	cur.nodeHighWater = nodeSeeds.highWater
	cur.nodeWatermark = make(map[string]uint64, len(nodeSeeds.latest))
	for addr, seed := range nodeSeeds.latest {
		cur.nodeWatermark[addr] = seed.seq
	}
	return nil
}

func copyObservedRunProgress(cur, prev *observedRun) {
	cur.statusSeq = prev.statusSeq
	cur.nodeOrdinals = make(map[string]uint64, len(prev.nodeOrdinals))
	for key, ordinal := range prev.nodeOrdinals {
		cur.nodeOrdinals[key] = ordinal
	}
	cur.nodeLatest = make(map[string]nodeSeed, len(prev.nodeLatest))
	for addr, seed := range prev.nodeLatest {
		cur.nodeLatest[addr] = seed
	}
	cur.nodeRetained = make(map[string]bool, len(prev.nodeRetained))
	for addr, retained := range prev.nodeRetained {
		cur.nodeRetained[addr] = retained
	}
	cur.nodeHighWater = prev.nodeHighWater
	cur.nodeWatermark = make(map[string]uint64, len(prev.nodeWatermark))
	for addr, watermark := range prev.nodeWatermark {
		cur.nodeWatermark[addr] = watermark
	}
}

func runStatusTransition(prev, cur *observedRun, obs RunObservation, now time.Time) []mcpjournal.AppendEntry {
	if prev.status == obs.Status {
		return nil
	}
	cur.statusSeq++
	failed := make([]string, 0, len(obs.Nodes))
	for _, node := range obs.Nodes {
		if node.Status == "FAILED" {
			failed = append(failed, node.NodeAddr)
		}
	}
	data := map[string]any{
		"run_id":            obs.RunID,
		"namespace":         obs.Namespace,
		"prev_status":       prev.status,
		"status":            obs.Status,
		"plan_sha256":       obs.PlanSHA,
		"failed_node_addrs": failed,
	}
	return []mcpjournal.AppendEntry{{
		EventID:   fmt.Sprintf("evt_run_%s_%d", obs.RunID, cur.statusSeq),
		Name:      EventRunStateChanged,
		Namespace: obs.Namespace,
		RunID:     obs.RunID,
		Timestamp: now,
		Data:      mustJSON(data),
	}}
}

func decisionTransitions(prev, cur *observedRun, obs RunObservation, fallbackNamespace string, now time.Time) []mcpjournal.AppendEntry {
	var pending []mcpjournal.AppendEntry
	for _, card := range obs.Decisions {
		cur.decisions[card.CardID] = observedDecision{
			status: card.Status, kind: card.Kind, category: card.Category,
			tags: append([]string(nil), card.Tags...), hasWidget: card.HasWidget, nodeAddr: card.NodeAddr,
		}
		prevCard, known := prev.decisions[card.CardID]
		switch {
		case card.Status == "PENDING" && (!known || prevCard.status != "PENDING"):
			pending = append(pending, decisionRequestedEntry(obs, card, fallbackNamespace, now))
		case known && prevCard.status == "PENDING" && (card.Status == "ANSWERED" || card.Status == "INVALIDATED"):
			pending = append(pending, decisionResolvedEntry(obs, card, fallbackNamespace, now))
		}
	}
	return pending
}

func decisionRequestedEntry(obs RunObservation, card DecisionObservation, fallbackNamespace string, now time.Time) mcpjournal.AppendEntry {
	namespace := firstNonEmpty(obs.Namespace, fallbackNamespace)
	data := map[string]any{
		"card_id":       card.CardID,
		"run_id":        obs.RunID,
		"node_addr":     card.NodeAddr,
		"namespace":     namespace,
		"decision_kind": card.Kind,
		"category":      card.Category,
		"tags":          nonNilStrings(card.Tags),
		"has_widget":    card.HasWidget,
		"deeplink":      fmt.Sprintf("/decisions/%s?run=%s&node=%s", card.CardID, obs.RunID, card.NodeAddr),
	}
	return mcpjournal.AppendEntry{
		EventID:   fmt.Sprintf("evt_decreq_%s_%s", obs.RunID, card.CardID),
		Name:      EventDecisionRequested,
		Namespace: namespace,
		RunID:     obs.RunID,
		NodeAddr:  card.NodeAddr,
		Timestamp: now,
		Data:      mustJSON(data),
	}
}

func decisionResolvedEntry(obs RunObservation, card DecisionObservation, fallbackNamespace string, now time.Time) mcpjournal.AppendEntry {
	resolution := strings.ToLower(card.Status)
	namespace := firstNonEmpty(obs.Namespace, fallbackNamespace)
	data := map[string]any{
		"card_id":     card.CardID,
		"run_id":      obs.RunID,
		"node_addr":   card.NodeAddr,
		"namespace":   namespace,
		"resolution":  resolution,
		"resolved_by": card.ResolvedBy,
	}
	return mcpjournal.AppendEntry{
		EventID:   fmt.Sprintf("evt_decres_%s_%s_%s", obs.RunID, card.CardID, resolution),
		Name:      EventDecisionResolved,
		Namespace: namespace,
		RunID:     obs.RunID,
		NodeAddr:  card.NodeAddr,
		Timestamp: now,
		Data:      mustJSON(data),
	}
}

func (i *EventIngestor) nodeTransitions(prev, cur *observedRun, obs RunObservation, now time.Time) []mcpjournal.AppendEntry {
	// A run being deleted no longer owns its node instances, but its snapshots can still carry the
	// retained summaries. Diffing those would synthesize node transitions (and rework attention) out
	// of state the run has already given up, so the node projection is silenced for the duration of
	// the deletion while the run-level lifecycle event keeps flowing.
	nodeEventsSuppressed := obs.Status == string(run.RunStatusDeleting) || obs.Status == string(run.RunStatusDeleted)
	var pending []mcpjournal.AppendEntry
	for _, node := range obs.Nodes {
		if node.NodeAddr == "" {
			// An unnamed node cannot be addressed by a consumer, so it is never journaled.
			continue
		}
		prevNode := prev.nodes[node.NodeAddr]
		next := observedNode{status: node.Status, epoch: node.Epoch}
		namespace := firstNonEmpty(obs.Namespace, i.namespaces[obs.RunID])
		if entry, ok := i.nodeStateTransitionEntry(obs.RunID, prev, cur, node, namespace, now, nodeEventsSuppressed); ok {
			pending = append(pending, entry)
		}
		cur.nodes[node.NodeAddr] = next
		if entry, ok := nodeAttentionEntry(obs.RunID, prevNode, node, namespace, now, nodeEventsSuppressed); ok {
			pending = append(pending, entry)
		}
	}
	return pending
}

func (i *EventIngestor) nodeStateTransitionEntry(
	runID string,
	prev, cur *observedRun,
	node NodeObservation,
	namespace string,
	now time.Time,
	suppressed bool,
) (mcpjournal.AppendEntry, bool) {
	prevNode := prev.nodes[node.NodeAddr]
	// Every visible status change is a transition, including a node that only appears after the
	// baseline (its prev_status is then empty). An epoch bump alone is not a status transition:
	// sofa.node.attention_needed already reports rework for it.
	if suppressed || prevNode.status == node.Status {
		return mcpjournal.AppendEntry{}, false
	}
	// Suppression compares the transition's whole identity against the ledger's last commit for
	// this address AND orders that commit against this process's baseline watermark. Identity
	// alone cannot tell a stale replay from a recurrence: the same (prev_status, status, epoch)
	// recurs legitimately, so suppressing on identity would drop it. Requiring the matching entry
	// to have been committed after the baseline is what makes the decision provable - that is the
	// catch-up case, where the replica has simply not yet accounted for a transition the ledger
	// already holds. An entry at or below the watermark predates the baseline snapshot, so it
	// cannot be distinguished from a new occurrence and is published (at-least-once).
	// The address must likewise have been present in the previous snapshot: a node that
	// reappears repeats the birth identity of an earlier occurrence and must still be published.
	seed, committed := cur.nodeLatest[node.NodeAddr]
	_, existed := prev.nodes[node.NodeAddr]
	alreadyJournaled := committed && existed &&
		seed.prevStatus == prevNode.status && seed.status == node.Status && seed.epoch == node.Epoch &&
		seed.seq > cur.nodeWatermark[node.NodeAddr]
	if alreadyJournaled {
		return mcpjournal.AppendEntry{}, false
	}
	seq := cur.nextNodeOrdinalLocked(node.NodeAddr, node.Status)
	cur.nodeRetained[node.NodeAddr] = true
	// The locally published entry carries no ledger sequence: its commit position is not known
	// here, and this process cannot observe the same transition twice in a row, so it is never the
	// entry suppression needs ordering evidence for.
	cur.nodeLatest[node.NodeAddr] = nodeSeed{
		ordinal: seq, prevStatus: prevNode.status, status: node.Status, epoch: node.Epoch,
	}
	data := map[string]any{
		"run_id":        runID,
		"namespace":     namespace,
		"node_addr":     node.NodeAddr,
		"node_kind":     node.NodeKind,
		"prev_status":   prevNode.status,
		"status":        node.Status,
		"epoch":         node.Epoch,
		"work_branch":   node.WorkBranch,
		"error_message": nodeErrorSummary(node.ErrorMessage),
	}
	return mcpjournal.AppendEntry{
		EventID:   fmt.Sprintf("evt_node_%s_%s_%s_%d", runID, node.NodeAddr, node.Status, seq),
		Name:      EventNodeStateChanged,
		Namespace: namespace,
		RunID:     runID,
		NodeAddr:  node.NodeAddr,
		Timestamp: now,
		Data:      mustJSON(data),
	}, true
}

func nodeAttentionEntry(runID string, prevNode observedNode, node NodeObservation, namespace string, now time.Time, suppressed bool) (mcpjournal.AppendEntry, bool) {
	reason := attentionReason(prevNode, node)
	if suppressed || reason == "" {
		return mcpjournal.AppendEntry{}, false
	}
	data := map[string]any{
		"run_id":           runID,
		"namespace":        namespace,
		"node_addr":        node.NodeAddr,
		"epoch":            node.Epoch,
		"reason":           reason,
		"rework_count":     node.ReworkCount,
		"qc_open_blockers": node.QCOpenBlockers,
	}
	return mcpjournal.AppendEntry{
		EventID: fmt.Sprintf("evt_attn_%s_%s_e%d_%s_%d",
			runID, node.NodeAddr, node.Epoch, reason, node.ReworkCount),
		Name:      EventNodeAttention,
		Namespace: namespace,
		RunID:     runID,
		NodeAddr:  node.NodeAddr,
		Timestamp: now,
		Data:      mustJSON(data),
	}, true
}

// nextNodeOrdinalLocked mints the next transition ordinal for one (address, status) pair and raises
// the run's high-water mark. The ordinal is the occurrence index of that status for that address, so
// it does not depend on how many intermediate snapshots this replica happened to observe.
func (r *observedRun) nextNodeOrdinalLocked(addr, status string) uint64 {
	key := nodeStatusKey(addr, status)
	seq := r.nodeOrdinals[key] + 1
	// With no retained entry for the address there is no per-status history to continue from, so the
	// run-wide high-water mark becomes the floor: a rebirth must not reuse an ordinal that has already
	// left the retention window.
	if !r.nodeRetained[addr] && seq <= r.nodeHighWater {
		seq = r.nodeHighWater + 1
	}
	r.nodeOrdinals[key] = seq
	if seq > r.nodeHighWater {
		r.nodeHighWater = seq
	}
	return seq
}

// seedTransitionSeqLocked recovers a run's durable transition ordinals from the shared ledger so
// event ids stay stable across restarts and replica handoffs. The run-status ordinal and the
// per-node state come from one scan because both live in the same retained window: a process-local
// counter would restart at zero and let the idempotent journal suppress a genuinely new transition.
func (i *EventIngestor) seedTransitionSeqLocked(ctx context.Context, runID string) (uint64, nodeLedgerSeed, error) {
	seed := nodeLedgerSeed{
		ordinals: make(map[string]uint64),
		latest:   make(map[string]nodeSeed),
		retained: make(map[string]bool),
	}
	head, err := i.journal.Query(ctx, &mcpjournal.QueryReq{})
	if err != nil {
		return 0, seed, err
	}
	if head == nil || head.JournalEpoch == "" {
		return 0, seed, nil
	}
	cursor := mcpjournal.EncodeCursor(head.JournalEpoch, 0)
	var seeded uint64
	latestAt := make(map[string]uint64)
	for page := 0; page < 16; page++ {
		resp, err := i.journal.Query(ctx, &mcpjournal.QueryReq{Cursor: cursor, MaxEvents: mcpjournal.MaxPollEvents})
		if err != nil {
			return 0, seed, err
		}
		if resp == nil {
			return seeded, seed, nil
		}
		for _, entry := range resp.Entries {
			if entry.RunID != runID {
				continue
			}
			seeded = seedFromLedgerEntry(entry, &seed, latestAt, seeded)
		}
		if !resp.HasMore || resp.Cursor == "" || resp.Cursor == cursor {
			return seeded, seed, nil
		}
		cursor = resp.Cursor
	}
	return seeded, seed, nil
}

func seedFromLedgerEntry(entry mcpjournal.Entry, seed *nodeLedgerSeed, latestAt map[string]uint64, seeded uint64) uint64 {
	ordinal, ok := runStateOrdinal(entry.EventID)
	if !ok {
		return seeded
	}
	switch entry.Name {
	case EventRunStateChanged:
		if ordinal > seeded {
			return ordinal
		}
	case EventNodeStateChanged:
		seedNodeLedgerEntry(entry, ordinal, seed, latestAt)
	}
	return seeded
}

func seedNodeLedgerEntry(entry mcpjournal.Entry, ordinal uint64, seed *nodeLedgerSeed, latestAt map[string]uint64) {
	data := decodeData(entry.Data)
	addr := entry.NodeAddr
	if addr == "" {
		addr = asString(data["node_addr"])
	}
	if addr == "" {
		return
	}
	status := asString(data["status"])
	if key := nodeStatusKey(addr, status); ordinal > seed.ordinals[key] {
		seed.ordinals[key] = ordinal
	}
	if ordinal > seed.highWater {
		seed.highWater = ordinal
	}
	seed.retained[addr] = true
	// The last committed transition is the newest entry in ledger order, not the one with
	// the highest ordinal: ordinals are scoped per status now, so they are not ordered.
	if entry.Seq >= latestAt[addr] {
		latestAt[addr] = entry.Seq
		seed.latest[addr] = nodeSeed{
			ordinal:    ordinal,
			prevStatus: asString(data["prev_status"]),
			status:     status,
			epoch:      asUint64(data["epoch"]),
			seq:        entry.Seq,
		}
	}
}

// runStateOrdinal parses the trailing ordinal of an evt_run_<run_id>_<n> event id.
func runStateOrdinal(eventID string) (uint64, bool) {
	idx := strings.LastIndex(eventID, "_")
	if idx < 0 || idx == len(eventID)-1 {
		return 0, false
	}
	ordinal, err := strconv.ParseUint(eventID[idx+1:], 10, 64)
	if err != nil {
		return 0, false
	}
	return ordinal, true
}

// maxNodeErrorSummary bounds the error summary carried by a node transition, truncation marker
// included. A gatekeeper failure reason embeds the failing step's raw stdout/stderr, so the journal
// keeps a short summary instead of shipping stack traces and artifact excerpts through every
// delivery path.
const maxNodeErrorSummary = 200

// nodeErrorSummaryMarker is the visible truncation marker; it is part of the published string, so it
// is counted inside maxNodeErrorSummary rather than appended past it.
const nodeErrorSummaryMarker = "..."

// nodeErrorSummaryFallback is published when a failure reason opens straight into raw diagnostics, so
// error_message stays present without ever forwarding captured output.
const nodeErrorSummaryFallback = "node failed"

// diagnosticBoundaryPrefixes open a machine-generated diagnostic block. Everything from such a line
// onward is captured output, not prose, so the projection stops there instead of relying on a length
// budget: short stdout or a stack frame near the start of the reason would otherwise survive.
var diagnosticBoundaryPrefixes = []string{
	"- stdout:", "- stderr:", "- output:", "- traceback", "- panic:",
	"stdout:", "stderr:", "output:", "traceback", "panic:",
	"goroutine ", "---", "===", "```",
}

// nodeErrorSummary projects a raw failure reason onto one bounded prose line. It keeps the
// human-readable header a formatter put in front of the diagnostics and drops the captured
// diagnostics themselves, so the result is independent of how much output the failing step produced.
func nodeErrorSummary(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	text := errorProse(raw)
	if text == "" {
		return nodeErrorSummaryFallback
	}
	if len(text) <= maxNodeErrorSummary {
		return text
	}
	cut := maxNodeErrorSummary - len(nodeErrorSummaryMarker)
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimSpace(text[:cut]) + nodeErrorSummaryMarker
}

// errorProse keeps only the leading prose of a failure reason: it normalises line endings, stops at
// the first structural diagnostic boundary, and collapses the surviving lines onto one line.
func errorProse(raw string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	var kept []string
	for _, line := range strings.Split(raw, "\n") {
		if isDiagnosticLine(line) {
			break
		}
		kept = append(kept, line)
	}
	return strings.Join(strings.Fields(strings.Join(kept, " ")), " ")
}

// isDiagnosticLine reports whether a reason line starts captured output: a blank separator, an
// indented stack frame, an output marker, or a panic/trace header.
func isDiagnosticLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "    ") {
		return true
	}
	lower := strings.ToLower(trimmed)
	for _, prefix := range diagnosticBoundaryPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func attentionReason(prev observedNode, cur NodeObservation) string {
	switch cur.Status {
	case "FAILED":
		if prev.status != "FAILED" {
			return "failed"
		}
	case "FALLBACK_TRIGGERED":
		if prev.status != "FALLBACK_TRIGGERED" {
			return "fallback_triggered"
		}
	}
	if prev.status != "" && cur.Epoch > prev.epoch {
		return "rework"
	}
	return ""
}

// ObserveBoardMessage appends sofa.node.board_replied. The caller has already verified
// kind == "board_message"; every other streaming frame is dropped before this point.
func (i *EventIngestor) ObserveBoardMessage(ctx context.Context, msg BoardMessageObservation) error {
	if strings.TrimSpace(msg.RunID) == "" {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()

	namespace := firstNonEmpty(msg.Namespace, i.namespaces[msg.RunID])
	// The dedup key must be stable across redeliveries of the same frame, so a missing board
	// timeline falls back to the daemon event id instead of collapsing every message of a node.
	seqKey := fmt.Sprintf("seq%d", msg.TimelineSeq)
	if msg.TimelineSeq == 0 && msg.EventID != "" {
		seqKey = "evt" + msg.EventID
	}
	entryID := firstNonEmpty(msg.EntryID, msg.EventID, fmt.Sprintf("board_%d", msg.TimelineSeq))
	ts := msg.Timestamp
	if ts.IsZero() {
		ts = i.now().UTC()
	}
	data := map[string]any{
		"run_id":                msg.RunID,
		"namespace":             namespace,
		"node_addr":             msg.NodeAddr,
		"epoch":                 msg.Epoch,
		"timeline_seq":          msg.TimelineSeq,
		"entry_id":              entryID,
		"wait_for_confirmation": msg.WaitForConfirmation,
	}
	return i.appendLocked(ctx, []mcpjournal.AppendEntry{{
		EventID:   fmt.Sprintf("evt_reply_%s_%s_%s", msg.RunID, msg.NodeAddr, seqKey),
		Name:      EventNodeBoardReplied,
		Namespace: namespace,
		RunID:     msg.RunID,
		NodeAddr:  msg.NodeAddr,
		Timestamp: ts.UTC(),
		Data:      mustJSON(data),
	}})
}

// RecordQCVerdict writes one per-round QC verdict summary into the journal. A producer-assigned
// verdict identity maps deterministically to a journal id independent of currently retained
// entries, so distinct same-epoch recovery attempts stay distinct while exact redelivery always
// deduplicates. Legacy observations without a producer identity fall back to the
// (run_id, node_addr, epoch, round) base id plus a content-hash suffix on collision.
func (i *EventIngestor) RecordQCVerdict(ctx context.Context, ev QCVerdictEventInput) error {
	runID := strings.TrimSpace(ev.RunID)
	nodeAddr := strings.TrimSpace(ev.NodeAddr)
	if runID == "" || nodeAddr == "" {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()

	namespace := firstNonEmpty(strings.TrimSpace(ev.Namespace), i.namespaces[runID])
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = i.now().UTC()
	}
	issues := ev.Issues
	if issues == nil {
		issues = []QCVerdictIssueInput{}
	}
	// Project the resolved namespace for consumers while keeping semantic replay comparison
	// independent of mutable cache enrichment; a compatible namespace-enriched payload also keeps
	// legacy content-suffix identities stable across mixed-version writers.
	payloadInput := ev
	payloadInput.Namespace = namespace
	payload := mustJSON(qcVerdictEventData(runID, nodeAddr, payloadInput, issues))
	baseID := fmt.Sprintf("evt_qcverdict_%s_%s_e%d_r%d", runID, nodeAddr, ev.Epoch, ev.Round)
	candidate := mcpjournal.AppendEntry{
		EventID:   baseID,
		Name:      EventQCVerdict,
		Namespace: namespace,
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Timestamp: ts.UTC(),
		Data:      payload,
	}
	if verdictID := strings.TrimSpace(ev.VerdictID); verdictID != "" {
		return i.appendProducerQCVerdictLocked(ctx, candidate, verdictID)
	}
	return i.appendLegacyQCVerdictLocked(ctx, candidate, baseID)
}

// maxLegacyVerdictScanPages covers the entire retained journal window: legacy entries persisted
// before producer verdict ids have collision-suffixed ids derived from a namespace-enriched
// payload, so replay must scan retained records and reconcile semantic equality before appending.
const maxLegacyVerdictScanPages = (mcpjournal.MaxJournalEntries + mcpjournal.MaxPollEvents - 1) / mcpjournal.MaxPollEvents

func (i *EventIngestor) appendProducerQCVerdictLocked(
	ctx context.Context,
	candidate mcpjournal.AppendEntry,
	verdictID string,
) error {
	sum := sha256.Sum256([]byte(verdictID))
	candidate.EventID += "_" + hex.EncodeToString(sum[:16])
	resp, err := i.journal.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{candidate}})
	if err != nil {
		return err
	}
	return i.absorbAppendLocked(ctx, resp)
}

func (i *EventIngestor) appendLegacyQCVerdictLocked(
	ctx context.Context,
	candidate mcpjournal.AppendEntry,
	baseID string,
) error {
	matched, epoch, found, err := i.findRetainedLegacyQCVerdictLocked(ctx, candidate, baseID)
	if err != nil {
		return err
	}
	if found {
		return i.absorbAppendLocked(ctx, &mcpjournal.AppendResp{
			Entries:      []mcpjournal.Entry{matched},
			JournalEpoch: epoch,
		})
	}
	resp, err := i.journal.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{candidate}})
	if err != nil {
		return err
	}
	if matched, ok := legacyQCVerdictMatchedEntry(resp, candidate, baseID); ok {
		return i.reconcileMatchedLegacyQCVerdictLocked(ctx, resp, matched)
	}
	// The base id is occupied by a semantically different payload. A legacy content-suffixed
	// record may have been inserted after our scan, so reconcile before allocating a new suffix.
	if matched, epoch, found, err := i.findRetainedLegacyQCVerdictLocked(ctx, candidate, baseID); err != nil {
		return err
	} else if found {
		return i.absorbAppendLocked(ctx, &mcpjournal.AppendResp{
			Entries:      []mcpjournal.Entry{matched},
			JournalEpoch: epoch,
		})
	}
	sum := sha256.Sum256(candidate.Data)
	candidate.EventID = baseID + "_" + hex.EncodeToString(sum[:8])
	if resp, err = i.journal.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{candidate}}); err != nil {
		return err
	}
	if matched, ok := legacyQCVerdictMatchedEntry(resp, candidate, baseID); ok {
		return i.reconcileMatchedLegacyQCVerdictLocked(ctx, resp, matched)
	}
	// Reconcile against a legacy record inserted concurrently with the suffix append.
	if matched, epoch, found, err := i.findRetainedLegacyQCVerdictLocked(ctx, candidate, baseID); err != nil {
		return err
	} else if found {
		return i.absorbAppendLocked(ctx, &mcpjournal.AppendResp{
			Entries:      []mcpjournal.Entry{matched},
			JournalEpoch: epoch,
		})
	}
	return i.absorbAppendLocked(ctx, resp)
}

func legacyQCVerdictMatchedEntry(
	resp *mcpjournal.AppendResp,
	candidate mcpjournal.AppendEntry,
	baseID string,
) (mcpjournal.Entry, bool) {
	if resp == nil || len(resp.Entries) == 0 {
		return mcpjournal.Entry{}, false
	}
	entry := resp.Entries[0]
	if !legacyQCVerdictEntryMatches(entry, candidate, baseID) {
		return mcpjournal.Entry{}, false
	}
	return entry, true
}

// reconcileMatchedLegacyQCVerdictLocked absorbs the append response for a semantically matched
// legacy entry and catches the local mirror up when the ledger tail advanced past it concurrently
// (for example a racing replica also appended a content-suffixed legacy record).
func (i *EventIngestor) reconcileMatchedLegacyQCVerdictLocked(
	ctx context.Context,
	resp *mcpjournal.AppendResp,
	entry mcpjournal.Entry,
) error {
	if err := i.absorbAppendLocked(ctx, resp); err != nil {
		return err
	}
	if resp == nil || resp.Cursor == "" {
		return nil
	}
	if parts, decodeErr := mcpjournal.DecodeCursor(resp.Cursor); decodeErr == nil && parts.Seq > entry.Seq {
		return i.refreshLocked(ctx)
	}
	return nil
}

func (i *EventIngestor) findRetainedLegacyQCVerdictLocked(
	ctx context.Context,
	candidate mcpjournal.AppendEntry,
	baseID string,
) (mcpjournal.Entry, string, bool, error) {
	head, err := i.journal.Query(ctx, &mcpjournal.QueryReq{})
	if err != nil {
		return mcpjournal.Entry{}, "", false, err
	}
	if head == nil || head.JournalEpoch == "" {
		return mcpjournal.Entry{}, "", false, nil
	}
	cursor := mcpjournal.EncodeCursor(head.JournalEpoch, 0)
	for page := 0; page < maxLegacyVerdictScanPages; page++ {
		resp, err := i.journal.Query(ctx, &mcpjournal.QueryReq{
			Cursor:    cursor,
			MaxEvents: mcpjournal.MaxPollEvents,
		})
		if err != nil {
			return mcpjournal.Entry{}, "", false, err
		}
		if resp == nil {
			break
		}
		for _, entry := range resp.Entries {
			if legacyQCVerdictEntryMatches(entry, candidate, baseID) {
				return entry, resp.JournalEpoch, true, nil
			}
		}
		if !resp.HasMore || resp.Cursor == "" || resp.Cursor == cursor {
			break
		}
		cursor = resp.Cursor
	}
	return mcpjournal.Entry{}, "", false, nil
}

func legacyQCVerdictEntryMatches(entry mcpjournal.Entry, candidate mcpjournal.AppendEntry, baseID string) bool {
	if entry.Name != EventQCVerdict || entry.RunID != candidate.RunID || entry.NodeAddr != candidate.NodeAddr {
		return false
	}
	if entry.EventID != baseID && !isLegacyQCVerdictSuffixID(entry.EventID, baseID) {
		return false
	}
	return qcVerdictPayloadSemanticallyEqual(entry.Data, candidate.Data)
}

// isLegacyQCVerdictSuffixID matches only the pre-upgrade collision suffix (16 lowercase hex chars
// from sha256[:8]) and deliberately excludes producer-derived verdict ids (32 hex chars), which
// identify distinct attempts and must never absorb a legacy observation.
func isLegacyQCVerdictSuffixID(eventID, baseID string) bool {
	suffix, ok := strings.CutPrefix(eventID, baseID+"_")
	if !ok || len(suffix) != 16 {
		return false
	}
	for _, r := range suffix {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// qcVerdictPayloadSemanticallyEqual compares two verdict payloads after dropping the mutable
// namespace field: pre-upgrade entries resolved namespace from the observation cache while replay
// derives it from the source event only.
func qcVerdictPayloadSemanticallyEqual(left, right []byte) bool {
	if bytes.Equal(left, right) {
		return true
	}
	var l, r map[string]any
	if json.Unmarshal(left, &l) != nil || json.Unmarshal(right, &r) != nil {
		return false
	}
	delete(l, "namespace")
	delete(r, "namespace")
	ln, err := json.Marshal(l)
	if err != nil {
		return false
	}
	rn, err := json.Marshal(r)
	if err != nil {
		return false
	}
	return bytes.Equal(ln, rn)
}

// qcVerdictEventData builds the journal payload from immutable source-event fields plus the
// resolved namespace projected for consumers. Replay comparison in qcVerdictPayloadSemanticallyEqual
// ignores namespace, so mutable cache enrichment between redeliveries cannot turn an exact replay
// into a distinct event.
func qcVerdictEventData(
	runID, nodeAddr string,
	ev QCVerdictEventInput,
	issues []QCVerdictIssueInput,
) map[string]any {
	data := map[string]any{
		"run_id":        runID,
		"namespace":     strings.TrimSpace(ev.Namespace),
		"node_addr":     nodeAddr,
		"epoch":         ev.Epoch,
		"round":         ev.Round,
		"decision":      strings.ToLower(strings.TrimSpace(ev.Decision)),
		"summary":       ev.Summary,
		"blocker_count": ev.BlockerCount,
		"nit_count":     ev.NitCount,
		"issues":        issues,
	}
	if original := strings.ToLower(strings.TrimSpace(ev.OriginalDecision)); original != "" {
		data["original_decision"] = original
	}
	if ev.TriagedDowngrades > 0 {
		data["triaged_downgrades"] = ev.TriagedDowngrades
	}
	if len(ev.TriageDowngradedIDs) > 0 {
		data["triage_downgraded_ids"] = append([]string(nil), ev.TriageDowngradedIDs...)
	}
	if ev.QCCircuitBroken {
		data["qc_circuit_broken"] = true
	}
	if ev.ConsecutivePedanticRounds > 0 {
		data["consecutive_pedantic_rounds"] = ev.ConsecutivePedanticRounds
	}
	return data
}

// workerEventProjection maps a registry lifecycle kind onto its SEP-3415 event name and the
// deterministic event-id prefix the registry allocates for it.
func workerEventProjection(kind string) (name, prefix string, ok bool) {
	switch kind {
	case registry.WorkerEventTaskStarted:
		return EventWorkerTaskStarted, "evt_wtask", true
	case registry.WorkerEventDrained:
		return EventWorkerDrained, "evt_wdrain", true
	case registry.WorkerEventTaintsCleared:
		return EventWorkerTaintsCleared, "evt_wtclear", true
	case registry.WorkerEventLivenessChanged:
		return EventWorkerLivenessChanged, "evt_wlive", true
	case registry.WorkerEventShutdownRequested:
		return EventWorkerShutdownRequested, "evt_wshutreq", true
	case registry.WorkerEventShutdownCompleted:
		return EventWorkerShutdownCompleted, "evt_wshutdone", true
	default:
		return "", "", false
	}
}

// ObserveWorkerEvent projects one sofa.worker.events payload onto the journal. The registry only
// publishes after its turn commits, so an unknown kind or a missing process id is a no-op: the
// journal is an observability sidecar and must never fail the PubSub delivery that carried it.
func (i *EventIngestor) ObserveWorkerEvent(ctx context.Context, ev registry.WorkerLifecycleEvent) error {
	name, prefix, ok := workerEventProjection(ev.Kind)
	processID := strings.TrimSpace(ev.ProcessID)
	if !ok || processID == "" {
		return nil
	}

	// The registry id is the dedup key of a redelivery. Rebuilding it from (kind, process, seq)
	// keeps the journal contract intact for a producer that omitted it.
	eventID := strings.TrimSpace(ev.EventID)
	if eventID == "" {
		eventID = fmt.Sprintf("%s_%s_%d", prefix, processID, ev.Seq)
	}
	ts := ev.Timestamp
	if ts.IsZero() {
		ts = i.now().UTC()
	}
	data := map[string]any{
		"process_id":      processID,
		"hostname":        ev.Hostname,
		"active_slots":    ev.ActiveSlots,
		"max_concurrency": ev.MaxConcurrency,
		"taints":          nonNilStrings(ev.Taints),
		"tainted":         ev.Tainted,
	}
	entry := mcpjournal.AppendEntry{
		EventID:   eventID,
		Name:      name,
		Timestamp: ts.UTC(),
	}
	switch name {
	case EventWorkerTaskStarted:
		data["lease_id"] = ev.LeaseID
		data["lease_key"] = ev.LeaseKey
		data["task_kind"] = ev.TaskKind
		data["run_id"] = ev.RunID
		data["node_addr"] = ev.NodeAddr
		// task_started is the only kind carrying a run scope, so it is the only one the
		// ?run_id= WebSocket filter and the run_id argument filter may match.
		entry.RunID = ev.RunID
		entry.NodeAddr = ev.NodeAddr
	case EventWorkerDrained:
		data["reason"] = ev.Reason
	case EventWorkerTaintsCleared:
		data["previous_taints"] = nonNilStrings(ev.PreviousTaints)
		data["taints"] = []string{}
		data["tainted"] = false
	case EventWorkerLivenessChanged:
		data["prev_status"] = ev.PrevStatus
		data["status"] = ev.Status
		data["reason"] = ev.Reason
		data["purged_leases"] = ev.PurgedLeases
	case EventWorkerShutdownRequested, EventWorkerShutdownCompleted:
		// Graceful shutdown is cluster-scoped operator telemetry: never inherit run provenance
		// from a producer payload that happens to carry stray run_id/node_addr fields. The nib
		// bridge decodes WorkerShutdownEvent into this lifecycle DTO, where active_tasks is not
		// represented, so an absent/zero active_slots is unknown rather than a truthful idle
		// worker. Only emit a positive count when the producer actually supplied one.
		data = map[string]any{
			"process_id": processID,
			"event_id":   eventID,
		}
		if ev.ActiveSlots > 0 {
			data["active_slots"] = ev.ActiveSlots
		}
		entry.RunID = ""
		entry.NodeAddr = ""
	}
	entry.Data = mustJSON(data)

	// Enqueue shutdown observations before touching i.mu: a slow journal append must never block
	// the single nib bridge reader or public WebSocket fan-out for the shutdown frame itself.
	if name == EventWorkerShutdownRequested || name == EventWorkerShutdownCompleted {
		i.enqueueShutdownEntry(entry)
		return nil
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	return i.appendLocked(ctx, []mcpjournal.AppendEntry{entry})
}

func (i *EventIngestor) enqueueShutdownEntry(entry mcpjournal.AppendEntry) {
	i.shutdownOnce.Do(func() {
		go i.drainShutdownQueue()
	})
	select {
	case i.shutdownQueue <- entry:
	default:
		// Bounded best-effort queue: drop the newest observation instead of stalling the bridge.
	}
}

func (i *EventIngestor) drainShutdownQueue() {
	for entry := range i.shutdownQueue {
		i.appendShutdownEntry(entry)
	}
}

func (i *EventIngestor) appendShutdownEntry(entry mcpjournal.AppendEntry) {
	ctx, cancel := context.WithTimeout(context.Background(), i.shutdownJournalTimeout)
	resp, err := i.journal.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{entry}})
	cancel()
	if err != nil || resp == nil {
		return
	}
	absorbCtx, absorbCancel := context.WithTimeout(context.Background(), i.shutdownJournalTimeout)
	defer absorbCancel()
	i.mu.Lock()
	defer i.mu.Unlock()
	_ = i.absorbAppendLocked(absorbCtx, resp)
}

// ObserveCapacity compares one worker snapshot and emits cooldown-suppressed capacity alerts.
func (i *EventIngestor) ObserveCapacity(ctx context.Context, snapshot CapacitySnapshot) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	now := i.now().UTC()
	pending := snapshot.PendingQueueDepth
	var entries []mcpjournal.AppendEntry
	freeSlots := 0
	for _, proc := range snapshot.Processes {
		if isHealthyProcess(proc.Status) {
			// A tainted worker is alive but unschedulable for untolerated work, so counting its
			// free slots would mask a blocked claim queue behind maintenance machines.
			if len(proc.Taints) == 0 {
				if slots := proc.MaxConcurrency - proc.ActiveSlots; slots > 0 {
					freeSlots += slots
				}
			}
			continue
		}
		if proc.ProcessID == "" {
			continue
		}
		entries = append(entries, i.capacityEntryLocked(now, proc.ProcessID, proc, "worker_offline", pending))
	}
	// The claim queue is global: evaluate it exactly once for the cluster, and regardless of how
	// many workers are healthy. Zero healthy workers means zero free slots, which is precisely the
	// case the operator most needs to hear about.
	if pending > freeSlots {
		entries = append(entries, i.capacityEntryLocked(now, GlobalCapacityProcessID,
			ProcessObservation{Hostname: "cluster"}, "queue_blocked", pending))
	}
	return i.appendLocked(ctx, entries)
}

func (i *EventIngestor) capacityEntryLocked(now time.Time, processID string, proc ProcessObservation, kind string, pending int) mcpjournal.AppendEntry {
	cooldownKey := processID + "/" + kind
	if last, ok := i.capacitySeen[cooldownKey]; ok && now.Sub(last) < i.capacityCooldown {
		return mcpjournal.AppendEntry{}
	}
	i.capacitySeen[cooldownKey] = now
	data := map[string]any{
		"process_id":          processID,
		"hostname":            proc.Hostname,
		"alert_kind":          kind,
		"unhealthy_gpu_ids":   nonNilStrings(proc.UnhealthyGPUs),
		"pending_queue_depth": pending,
	}
	return mcpjournal.AppendEntry{
		EventID:   fmt.Sprintf("evt_cap_%s_%s_m%d", processID, kind, now.Unix()/60),
		Name:      EventClusterCapacity,
		Timestamp: now,
		Data:      mustJSON(data),
	}
}

// StartCapacitySampler polls the worker registry every CapacityInterval until ctx is done. The
// returned stop function is idempotent.
func (i *EventIngestor) StartCapacitySampler(ctx context.Context, lister CapacityLister) func() {
	if lister == nil {
		return func() {}
	}
	samplerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sample := func() {
			resp, err := lister.ListProcesses(samplerCtx, &registry.ListProcessesReq{})
			if err != nil || resp == nil {
				return
			}
			_ = i.ObserveCapacity(samplerCtx, capacityFromRegistry(resp))
		}
		// Sample once at start so a boot-time queue backlog is alerted immediately instead of one
		// full interval later.
		sample()
		ticker := time.NewTicker(i.capacityInterval)
		defer ticker.Stop()
		for {
			select {
			case <-samplerCtx.Done():
				return
			case <-ticker.C:
				sample()
			}
		}
	}()
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			cancel()
			<-done
		})
	}
}

func capacityFromRegistry(resp *registry.ListProcessesResp) CapacitySnapshot {
	snapshot := CapacitySnapshot{
		Processes:         make([]ProcessObservation, 0, len(resp.Processes)),
		PendingQueueDepth: len(resp.PendingQueue),
	}
	for _, proc := range resp.Processes {
		obs := ProcessObservation{
			ProcessID:      proc.ProcessID,
			Status:         string(proc.Status),
			ActiveSlots:    proc.ActiveSlots,
			MaxConcurrency: proc.MaxConcurrency,
			Taints:         nonNilStrings(proc.Taints),
		}
		if proc.Attributes != nil {
			obs.Hostname = proc.Attributes["hostname"]
		}
		for _, group := range proc.Devices {
			for _, instance := range group.Instances {
				if !instance.Healthy {
					obs.UnhealthyGPUs = append(obs.UnhealthyGPUs, instance.ID)
				}
			}
		}
		snapshot.Processes = append(snapshot.Processes, obs)
	}
	return snapshot
}

// tryMirror answers the query from the in-memory snapshot when the snapshot provably covers the
// cursor and its epoch is still trusted. It reports served=false whenever the ledger must be asked:
// cold or lagging mirror, a cursor the snapshot cannot prove, or an expired trust stamp.
func (i *EventIngestor) tryMirror(ctx context.Context, queryReq *mcpjournal.QueryReq) (*mcpjournal.QueryResp, bool, error) {
	snapshot := i.snapshot()
	if !canServeFromMirror(snapshot, queryReq.Cursor) {
		return nil, false, nil
	}
	now := i.now().UTC()
	if !snapshot.trustedAt(now) {
		// One entry-free bootstrap call renews the epoch. A rotation invalidates every entry the
		// snapshot holds, so the window is rebuilt before anything is served from it.
		head, err := i.journal.Query(ctx, &mcpjournal.QueryReq{})
		if err != nil {
			return nil, false, err
		}
		if head == nil || head.JournalEpoch != snapshot.epoch {
			if err := i.refresh(ctx); err != nil {
				return nil, false, err
			}
			snapshot = i.snapshot()
			if !canServeFromMirror(snapshot, queryReq.Cursor) {
				return nil, false, nil
			}
		} else {
			i.mu.Lock()
			if current := i.snapshot(); current != nil && current.epoch == head.JournalEpoch {
				i.publishLocked(current.renewed(now))
			}
			snapshot = i.snapshot()
			i.mu.Unlock()
			if !canServeFromMirror(snapshot, queryReq.Cursor) {
				return nil, false, nil
			}
		}
	}
	page, err := mcpjournal.QueryEntries(snapshot.entries, snapshot.epoch, snapshot.tail+1, queryReq, now)
	if err != nil {
		return nil, false, err
	}
	return page, true, nil
}

// refresh renews the mirror under mu without holding the lock across the read in tryMirror.
func (i *EventIngestor) refresh(ctx context.Context) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.refreshLocked(ctx)
}

// Poll answers one events/poll request from the mirror, falling back to the ledger only when the
// mirror cannot satisfy the cursor (cold start, another replica, or a newer ledger epoch).
func (i *EventIngestor) Poll(ctx context.Context, req PollRequest) (*PollResult, error) {
	cursor := ""
	if req.Cursor != nil {
		cursor = strings.TrimSpace(*req.Cursor)
	}
	queryReq := &mcpjournal.QueryReq{Cursor: cursor, MaxEvents: req.MaxEvents, MaxAgeMs: req.MaxAgeMs}

	var page *mcpjournal.QueryResp
	var err error
	var served bool
	if page, served, err = i.tryMirror(ctx, queryReq); err != nil {
		return nil, err
	}
	if !served {
		// Never hold mu across journal I/O: a poll must not queue behind a producer's append.
		page, err = i.journal.Query(ctx, queryReq)
		if err != nil {
			return nil, err
		}
		i.mu.Lock()
		i.absorbPageLocked(page)
		i.mu.Unlock()
	}

	maxEvents := req.MaxEvents
	if maxEvents <= 0 {
		maxEvents = mcpjournal.DefaultMaxEvents
	}
	if maxEvents > mcpjournal.MaxPollEvents {
		maxEvents = mcpjournal.MaxPollEvents
	}
	result := &PollResult{Events: []EventOccurrence{}, Cursor: page.Cursor, Truncated: page.Truncated}
	for _, entry := range page.Entries {
		if !matchesEventFilter(entry, req.Name, req.Arguments) {
			continue
		}
		if len(result.Events) >= maxEvents {
			result.HasMore = true
			break
		}
		occurrence := EventOccurrence{
			EventID:   entry.EventID,
			Name:      entry.Name,
			Timestamp: entry.Timestamp,
			Data:      entry.Data,
		}
		if req.Name == EventControlAggregate {
			occurrence.Data = aggregateData(entry)
		}
		occurrence.Cursor = mcpjournal.EncodeCursor(page.JournalEpoch, entry.Seq)
		result.Events = append(result.Events, occurrence)
		result.Cursor = occurrence.Cursor
	}
	if len(result.Events) > 0 && result.Cursor == "" {
		result.Cursor = page.Cursor
	}
	if page.HasMore {
		result.HasMore = true
	}
	return result, nil
}

// HasActiveRuns reports whether any observed run is still progressing; nextPollMs uses it.
func (i *EventIngestor) HasActiveRuns() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, run := range i.runs {
		switch run.status {
		case "PENDING", "RUNNING", "WAITING_HUMAN", "PAUSING", "PAUSED":
			return true
		}
	}
	return false
}

// MirrorSize reports how many events the read mirror currently holds.
func (i *EventIngestor) MirrorSize() int {
	if snapshot := i.snapshot(); snapshot != nil {
		return len(snapshot.entries)
	}
	return 0
}

func (i *EventIngestor) appendLocked(ctx context.Context, candidates []mcpjournal.AppendEntry) error {
	filtered := make([]mcpjournal.AppendEntry, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.EventID != "" {
			filtered = append(filtered, candidate)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	resp, err := i.journal.Append(ctx, &mcpjournal.AppendReq{Entries: filtered})
	if err != nil {
		return err
	}
	return i.absorbAppendLocked(ctx, resp)
}

// snapshot returns the current immutable mirror view, or nil before the first publish.
func (i *EventIngestor) snapshot() *mirrorSnapshot {
	return i.mirror.Load()
}

// newMirrorSnapshot publishes entries as one immutable value. The slice is copied (callers keep
// mutating their own) and bounded to the retention window.
func newMirrorSnapshot(epoch string, entries []mcpjournal.Entry, validatedAt time.Time) *mirrorSnapshot {
	if overflow := len(entries) - mcpjournal.MaxJournalEntries; overflow > 0 {
		entries = entries[overflow:]
	}
	snapshot := &mirrorSnapshot{epoch: epoch, entries: append([]mcpjournal.Entry(nil), entries...), validatedAt: validatedAt}
	if len(snapshot.entries) > 0 {
		snapshot.firstSeq = snapshot.entries[0].Seq
		snapshot.tail = snapshot.entries[len(snapshot.entries)-1].Seq
	}
	return snapshot
}

// canServeFromMirror reports whether the mirror can answer a cursor without consulting the actor.
// It is deliberately conservative: any cursor the mirror cannot prove it covers falls through to
// the shared ledger, so a warm replica can never skip a committed event.
func canServeFromMirror(snapshot *mirrorSnapshot, cursor string) bool {
	if snapshot == nil || snapshot.epoch == "" || len(snapshot.entries) == 0 {
		return false
	}
	if cursor == "" {
		// Bootstrap must report the real ledger tail. The mirror can only prove what it has already
		// seen, so answering "" from it would hand the caller a tail that hides a remote commit.
		return false
	}
	parts, err := mcpjournal.DecodeCursor(cursor)
	if err != nil {
		return false // the ledger reports the malformed cursor to the caller
	}
	if parts.Epoch != snapshot.epoch {
		return false
	}
	if parts.Seq >= snapshot.tail {
		// At or past the local tail: another replica may have appended since, so only the ledger
		// can prove there is nothing newer.
		return false
	}
	return parts.Seq+1 >= snapshot.firstSeq
}

// absorbAppendLocked merges one append response into the mirror. Entries older than the local tail
// are not dropped silently: a sequence hole means this replica missed another replica's commit, so
// the mirror is rebuilt from the ledger before it is trusted again.
func (i *EventIngestor) absorbAppendLocked(ctx context.Context, resp *mcpjournal.AppendResp) error {
	snapshot := i.snapshot()
	if snapshot == nil || snapshot.epoch != resp.JournalEpoch {
		// First write on this replica, or the journal rotated: a pre-rotation window must never be
		// served under the new epoch, so rebuild instead of merging.
		return i.refreshLocked(ctx)
	}
	fresh := make([]mcpjournal.Entry, 0, len(resp.Entries))
	for _, entry := range resp.Entries {
		if entry.Seq > snapshot.tail {
			fresh = append(fresh, entry)
		}
	}
	if len(fresh) == 0 {
		return nil // every candidate was an idempotent replay; the tail did not move
	}
	sort.Slice(fresh, func(a, b int) bool { return fresh[a].Seq < fresh[b].Seq })
	if fresh[0].Seq != snapshot.tail+1 {
		return i.refreshLocked(ctx)
	}
	merged := make([]mcpjournal.Entry, 0, len(snapshot.entries)+len(fresh))
	merged = append(merged, snapshot.entries...)
	last := snapshot.tail
	for _, entry := range fresh {
		if entry.Seq != last+1 {
			continue
		}
		merged = append(merged, entry)
		last = entry.Seq
	}
	i.publishLocked(newMirrorSnapshot(snapshot.epoch, merged, i.now().UTC()))
	return nil
}

// refreshLocked rebuilds the mirror from the shared ledger, replaying the retained window from its
// start so a cold, rotated or gapped mirror becomes a usable contiguous snapshot again. Callers
// hold mu, so the rebuild is serialized against producers; poll reads never take part in it.
func (i *EventIngestor) refreshLocked(ctx context.Context) error {
	epoch := ""
	if snapshot := i.snapshot(); snapshot != nil {
		epoch = snapshot.epoch
	}
	if epoch == "" {
		head, err := i.journal.Query(ctx, &mcpjournal.QueryReq{})
		if err != nil {
			return err
		}
		if head == nil || head.JournalEpoch == "" {
			return nil
		}
		epoch = head.JournalEpoch
	}
	cursor := mcpjournal.EncodeCursor(epoch, 0)
	entries := make([]mcpjournal.Entry, 0, mcpjournal.MaxPollEvents)
	for page := 0; page < maxMirrorCatchUpPages; page++ {
		resp, err := i.journal.Query(ctx, &mcpjournal.QueryReq{Cursor: cursor, MaxEvents: mcpjournal.MaxPollEvents})
		if err != nil {
			return err
		}
		if resp == nil {
			break
		}
		if resp.JournalEpoch != "" {
			epoch = resp.JournalEpoch
		}
		entries = append(entries, resp.Entries...)
		if !resp.HasMore || resp.Cursor == "" || resp.Cursor == cursor {
			break
		}
		cursor = resp.Cursor
	}
	i.publishLocked(newMirrorSnapshot(epoch, entries, i.now().UTC()))
	return nil
}

// absorbPageLocked publishes one ledger page. A page that starts a new epoch or reports truncation
// replaces the mirror outright; otherwise only the contiguous prefix is appended.
func (i *EventIngestor) absorbPageLocked(page *mcpjournal.QueryResp) {
	if page == nil {
		return
	}
	snapshot := i.snapshot()
	if snapshot == nil || page.JournalEpoch != snapshot.epoch || page.Truncated || len(snapshot.entries) == 0 {
		// A fresh or rotated mirror, or a page that starts at the retention boundary, cannot be
		// stitched onto what came before; the page itself is the new contiguous window.
		i.publishLocked(newMirrorSnapshot(page.JournalEpoch, page.Entries, i.now().UTC()))
		return
	}
	if len(page.Entries) == 0 {
		return
	}
	merged := make([]mcpjournal.Entry, 0, len(snapshot.entries)+len(page.Entries))
	merged = append(merged, snapshot.entries...)
	last := snapshot.tail
	for _, entry := range page.Entries {
		if entry.Seq <= last {
			continue
		}
		if entry.Seq != last+1 {
			break // keep only the provably contiguous prefix
		}
		merged = append(merged, entry)
		last = entry.Seq
	}
	i.publishLocked(newMirrorSnapshot(page.JournalEpoch, merged, i.now().UTC()))
}

func (i *EventIngestor) publishLocked(snapshot *mirrorSnapshot) {
	i.mirror.Store(snapshot)
}

func matchesEventFilter(entry mcpjournal.Entry, name string, args map[string]any) bool {
	if name == "" {
		return false
	}
	if name != EventControlAggregate && entry.Name != name {
		return false
	}
	if len(args) == 0 {
		return true
	}
	data := decodeData(entry.Data)
	if !matchesEventCommonFilter(entry, data, args) {
		return false
	}
	if !matchesEventNameFilter(entry.Name, data, args) {
		return false
	}
	if name == EventControlAggregate {
		if names := listArg(args, "event_names"); len(names) > 0 && !containsString(names, entry.Name) {
			return false
		}
	}
	return true
}

// matchesEventCommonFilter applies the identity and taint filters shared by every event name.
func matchesEventCommonFilter(entry mcpjournal.Entry, data map[string]any, args map[string]any) bool {
	if value, ok := stringArg(args, "namespace"); ok && value != "" {
		if firstNonEmpty(entry.Namespace, asString(data["namespace"])) != value {
			return false
		}
	}
	if value, ok := stringArg(args, "run_id"); ok && value != "" {
		if firstNonEmpty(entry.RunID, asString(data["run_id"])) != value {
			return false
		}
	}
	if value, ok := stringArg(args, "node_addr"); ok && value != "" {
		if firstNonEmpty(entry.NodeAddr, asString(data["node_addr"])) != value {
			return false
		}
	}
	if value, ok := stringArg(args, "process_id"); ok && value != "" {
		if asString(data["process_id"]) != value {
			return false
		}
	}
	// tainted_only only constrains when it is literally true: false or absent means "no filter",
	// which keeps taints_cleared (tainted == false) reachable for a wait-idle subscription.
	if taintedOnly, ok := boolArg(args, "tainted_only"); ok && taintedOnly {
		if !asBool(data["tainted"]) {
			return false
		}
	}
	return true
}

// matchesEventNameFilter applies the per-event attribute lists (states, kinds, reasons, ...).
func matchesEventNameFilter(entryName string, data map[string]any, args map[string]any) bool {
	switch entryName {
	case EventRunStateChanged, EventNodeStateChanged:
		return listMatches(args, "target_states", asString(data["status"]))
	case EventDecisionRequested:
		if !listMatches(args, "decision_kinds", asString(data["decision_kind"])) {
			return false
		}
		return listMatches(args, "categories", asString(data["category"]))
	case EventNodeAttention:
		return listMatches(args, "reasons", asString(data["reason"]))
	case EventClusterCapacity:
		return listMatches(args, "alert_kinds", asString(data["alert_kind"]))
	case EventWorkerTaskStarted:
		return listMatches(args, "task_kinds", asString(data["task_kind"]))
	case EventWorkerDrained:
		return listMatches(args, "reasons", asString(data["reason"]))
	case EventWorkerLivenessChanged:
		return listMatches(args, "target_statuses", asString(data["status"]))
	case EventQCVerdict:
		if value, ok := stringArg(args, "decision"); ok && value != "" {
			return strings.EqualFold(asString(data["decision"]), value)
		}
	}
	return true
}

func listMatches(args map[string]any, key, target string) bool {
	values := listArg(args, key)
	return len(values) == 0 || containsString(values, target)
}

func aggregateData(entry mcpjournal.Entry) json.RawMessage {
	var payload map[string]any
	if err := json.Unmarshal(entry.Data, &payload); err != nil || payload == nil {
		payload = map[string]any{}
	}
	payload["event_name"] = entry.Name
	return mustJSON(payload)
}

func decodeData(raw json.RawMessage) map[string]any {
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func stringArg(args map[string]any, key string) (string, bool) {
	raw, ok := args[key]
	if !ok {
		return "", false
	}
	value, ok := raw.(string)
	return value, ok
}

func boolArg(args map[string]any, key string) (bool, bool) {
	raw, ok := args[key]
	if !ok {
		return false, false
	}
	value, ok := raw.(bool)
	return value, ok
}

func listArg(args map[string]any, key string) []string {
	raw, ok := args[key]
	if !ok {
		return nil
	}
	switch typed := raw.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if value, ok := item.(string); ok {
				out = append(out, value)
			}
		}
		return out
	default:
		return nil
	}
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func asString(value any) string {
	text, _ := value.(string)
	return text
}

func asBool(value any) bool {
	flag, _ := value.(bool)
	return flag
}

func asUint64(value any) uint64 {
	switch typed := value.(type) {
	case float64:
		if typed < 0 {
			return 0
		}
		return uint64(typed)
	case int64:
		if typed < 0 {
			return 0
		}
		return uint64(typed)
	case uint64:
		return typed
	case int:
		if typed < 0 {
			return 0
		}
		return uint64(typed)
	case json.Number:
		parsed, err := strconv.ParseUint(typed.String(), 10, 64)
		if err != nil {
			return 0
		}
		return parsed
	default:
		return 0
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return append([]string(nil), values...)
}

func mustJSON(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

func isHealthyProcess(status string) bool {
	switch strings.ToUpper(status) {
	case "HEALTHY", "ONLINE", "ACTIVE", "READY":
		return true
	default:
		return false
	}
}
