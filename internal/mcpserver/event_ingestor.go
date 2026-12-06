package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
)

// Event names exposed by the SEP-3415 catalogue.
const (
	EventRunStateChanged    = "sofa.run.state_changed"
	EventDecisionRequested  = "sofa.decision.requested"
	EventDecisionResolved   = "sofa.decision.resolved"
	EventNodeAttention      = "sofa.node.attention_needed"
	EventNodeBoardReplied   = "sofa.node.board_replied"
	EventClusterCapacity    = "sofa.cluster.capacity_alert"
	EventControlAggregate   = "sofa.control.event"
	DefaultCapacityInterval = 15 * time.Second
	DefaultCapacityCooldown = 5 * time.Minute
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

// NodeObservation is one node's status and rework epoch.
type NodeObservation struct {
	NodeAddr       string
	Status         string
	Epoch          uint64
	ReworkCount    int
	QCOpenBlockers int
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

// ProcessObservation is one worker process snapshot used for capacity alerts.
type ProcessObservation struct {
	ProcessID      string
	Hostname       string
	Status         string
	ActiveSlots    int
	MaxConcurrency int
	UnhealthyGPUs  []string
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
}

// EventIngestor converts control-plane state changes into the bounded journal, keeps the
// process-local read mirror, and answers poll queries without touching the actor in steady state.
type EventIngestor struct {
	journal JournalPort
	now     func() time.Time

	capacityCooldown time.Duration
	capacityInterval time.Duration

	mu         sync.Mutex
	runs       map[string]*observedRun
	namespaces map[string]string

	// mirror is an immutable, gap-free suffix of the shared journal. Poll loads the pointer and
	// never takes mu, so a poll can never block behind journal I/O or a producer.
	mirror atomic.Pointer[mirrorSnapshot]

	capacitySeen map[string]time.Time
}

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
	nodes     map[string]observedNode
	decisions map[string]observedDecision
}

type observedNode struct {
	status string
	epoch  uint64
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
	return &EventIngestor{
		journal:          journal,
		now:              now,
		capacityCooldown: cooldown,
		capacityInterval: interval,
		runs:             make(map[string]*observedRun),
		namespaces:       make(map[string]string),
		capacitySeen:     make(map[string]time.Time),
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
	cur := &observedRun{
		status:    obs.Status,
		planSHA:   obs.PlanSHA,
		namespace: obs.Namespace,
		nodes:     make(map[string]observedNode, len(obs.Nodes)),
		decisions: make(map[string]observedDecision, len(obs.Decisions)),
	}
	if obs.Namespace != "" {
		i.namespaces[obs.RunID] = obs.Namespace
	}
	if prev == nil {
		// First observation is the baseline: emitting it would replay history the client never
		// subscribed to. The transition ordinal still has to come from the durable ledger, because a
		// process-local counter restarts at zero and would reuse evt_run_<run>_1 after a restart,
		// letting the idempotent journal suppress a genuinely new transition.
		seeded, err := i.seedRunStateSeqLocked(ctx, obs.RunID)
		if err != nil {
			return err
		}
		cur.statusSeq = seeded
		for _, node := range obs.Nodes {
			cur.nodes[node.NodeAddr] = observedNode{status: node.Status, epoch: node.Epoch}
		}
		for _, card := range obs.Decisions {
			cur.decisions[card.CardID] = observedDecision{
				status: card.Status, kind: card.Kind, category: card.Category,
				tags: append([]string(nil), card.Tags...), hasWidget: card.HasWidget, nodeAddr: card.NodeAddr,
			}
		}
		i.runs[obs.RunID] = cur
		return nil
	}
	cur.statusSeq = prev.statusSeq

	var pending []mcpjournal.AppendEntry
	if prev.status != obs.Status {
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
		pending = append(pending, mcpjournal.AppendEntry{
			EventID:   fmt.Sprintf("evt_run_%s_%d", obs.RunID, cur.statusSeq),
			Name:      EventRunStateChanged,
			Namespace: obs.Namespace,
			RunID:     obs.RunID,
			Timestamp: now,
			Data:      mustJSON(data),
		})
	}

	for _, card := range obs.Decisions {
		record := observedDecision{
			status: card.Status, kind: card.Kind, category: card.Category,
			tags: append([]string(nil), card.Tags...), hasWidget: card.HasWidget, nodeAddr: card.NodeAddr,
		}
		cur.decisions[card.CardID] = record
		prevCard, known := prev.decisions[card.CardID]
		switch {
		case card.Status == "PENDING" && (!known || prevCard.status != "PENDING"):
			namespace := firstNonEmpty(obs.Namespace, i.namespaces[obs.RunID])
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
			pending = append(pending, mcpjournal.AppendEntry{
				EventID:   fmt.Sprintf("evt_decreq_%s_%s", obs.RunID, card.CardID),
				Name:      EventDecisionRequested,
				Namespace: namespace,
				RunID:     obs.RunID,
				NodeAddr:  card.NodeAddr,
				Timestamp: now,
				Data:      mustJSON(data),
			})
		case known && prevCard.status == "PENDING" && (card.Status == "ANSWERED" || card.Status == "INVALIDATED"):
			resolution := strings.ToLower(card.Status)
			namespace := firstNonEmpty(obs.Namespace, i.namespaces[obs.RunID])
			data := map[string]any{
				"card_id":     card.CardID,
				"run_id":      obs.RunID,
				"node_addr":   card.NodeAddr,
				"namespace":   namespace,
				"resolution":  resolution,
				"resolved_by": card.ResolvedBy,
			}
			pending = append(pending, mcpjournal.AppendEntry{
				EventID:   fmt.Sprintf("evt_decres_%s_%s_%s", obs.RunID, card.CardID, resolution),
				Name:      EventDecisionResolved,
				Namespace: namespace,
				RunID:     obs.RunID,
				NodeAddr:  card.NodeAddr,
				Timestamp: now,
				Data:      mustJSON(data),
			})
		}
	}

	for _, node := range obs.Nodes {
		cur.nodes[node.NodeAddr] = observedNode{status: node.Status, epoch: node.Epoch}
		reason := attentionReason(prev.nodes[node.NodeAddr], node)
		if reason == "" {
			continue
		}
		namespace := firstNonEmpty(obs.Namespace, i.namespaces[obs.RunID])
		data := map[string]any{
			"run_id":           obs.RunID,
			"namespace":        namespace,
			"node_addr":        node.NodeAddr,
			"epoch":            node.Epoch,
			"reason":           reason,
			"rework_count":     node.ReworkCount,
			"qc_open_blockers": node.QCOpenBlockers,
		}
		pending = append(pending, mcpjournal.AppendEntry{
			EventID: fmt.Sprintf("evt_attn_%s_%s_e%d_%s_%d",
				obs.RunID, node.NodeAddr, node.Epoch, reason, node.ReworkCount),
			Name:      EventNodeAttention,
			Namespace: namespace,
			RunID:     obs.RunID,
			NodeAddr:  node.NodeAddr,
			Timestamp: now,
			Data:      mustJSON(data),
		})
	}

	// Commit the new baseline only after the journal accepted the batch. If the append fails the
	// previous baseline survives, so replaying the same observation re-emits the same transitions
	// (same event ids) instead of losing them.
	if err := i.appendLocked(ctx, pending); err != nil {
		return err
	}
	i.runs[obs.RunID] = cur
	return nil
}

// seedRunStateSeqLocked recovers a run's status-transition ordinal from the shared ledger so event
// ids stay stable across restarts and replica handoffs.
func (i *EventIngestor) seedRunStateSeqLocked(ctx context.Context, runID string) (uint64, error) {
	head, err := i.journal.Query(ctx, &mcpjournal.QueryReq{})
	if err != nil {
		return 0, err
	}
	if head == nil || head.JournalEpoch == "" {
		return 0, nil
	}
	cursor := mcpjournal.EncodeCursor(head.JournalEpoch, 0)
	var seeded uint64
	for page := 0; page < 16; page++ {
		resp, err := i.journal.Query(ctx, &mcpjournal.QueryReq{Cursor: cursor, MaxEvents: mcpjournal.MaxPollEvents})
		if err != nil {
			return 0, err
		}
		if resp == nil {
			return seeded, nil
		}
		for _, entry := range resp.Entries {
			if entry.Name != EventRunStateChanged || entry.RunID != runID {
				continue
			}
			if ordinal, ok := runStateOrdinal(entry.EventID); ok && ordinal > seeded {
				seeded = ordinal
			}
		}
		if !resp.HasMore || resp.Cursor == "" || resp.Cursor == cursor {
			return seeded, nil
		}
		cursor = resp.Cursor
	}
	return seeded, nil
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
			if slots := proc.MaxConcurrency - proc.ActiveSlots; slots > 0 {
				freeSlots += slots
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
	switch entry.Name {
	case EventRunStateChanged:
		if states := listArg(args, "target_states"); len(states) > 0 && !containsString(states, asString(data["status"])) {
			return false
		}
	case EventDecisionRequested:
		if kinds := listArg(args, "decision_kinds"); len(kinds) > 0 && !containsString(kinds, asString(data["decision_kind"])) {
			return false
		}
		if categories := listArg(args, "categories"); len(categories) > 0 && !containsString(categories, asString(data["category"])) {
			return false
		}
	case EventNodeAttention:
		if reasons := listArg(args, "reasons"); len(reasons) > 0 && !containsString(reasons, asString(data["reason"])) {
			return false
		}
	case EventClusterCapacity:
		if kinds := listArg(args, "alert_kinds"); len(kinds) > 0 && !containsString(kinds, asString(data["alert_kind"])) {
			return false
		}
	}
	if name == EventControlAggregate {
		if names := listArg(args, "event_names"); len(names) > 0 && !containsString(names, entry.Name) {
			return false
		}
	}
	return true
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
