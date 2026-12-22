package domain

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/lonegunmanb/sofa/nib/internal/jsoncodec"
)

// CompletedRecord is one completed-attempt ledger entry.
type CompletedRecord struct {
	ProcessID string          `json:"process_id"`
	LeaseID   string          `json:"lease_id,omitempty"`
	Attempt   AttemptIdentity `json:"attempt"`
}

// CompletedLedger is a bounded ring buffer of completed attempts used to
// reject duplicate dispatch retries.
type CompletedLedger struct {
	Limit     int               `json:"limit"`
	Next      int               `json:"next"`
	Records   []CompletedRecord `json:"records,omitempty"`
	byLease   map[string]int
	byAttempt map[AttemptIdentity]int
	tx        *txLog
}

func newCompletedLedger(limit int) CompletedLedger {
	return CompletedLedger{
		Limit:     limit,
		byLease:   make(map[string]int),
		byAttempt: make(map[AttemptIdentity]int),
	}
}

// Matches reports whether the completion ledger already contains the
// identified attempt for processID. The zero value safely returns false.
func (l CompletedLedger) Matches(processID, leaseID string, attempt AttemptIdentity) bool {
	if leaseID != "" {
		if idx, ok := l.byLease[leaseID]; ok && validRecordIndex(l.Records, idx) && l.Records[idx].ProcessID == processID {
			return true
		}
	}
	if idx, ok := l.byAttempt[attempt]; ok && validRecordIndex(l.Records, idx) && l.Records[idx].ProcessID == processID {
		return true
	}
	return false
}

func validRecordIndex(records []CompletedRecord, idx int) bool {
	return idx >= 0 && idx < len(records)
}

// RetainedKeys returns the retained completion keys in retention order,
// oldest first. Each key matches the ActiveKey identity used for active slots.
func (l CompletedLedger) RetainedKeys() []string {
	if len(l.Records) == 0 {
		return nil
	}
	out := make([]string, 0, len(l.Records))
	if l.Limit > 0 && len(l.Records) >= l.Limit {
		start := l.Next
		if start < 0 || start >= len(l.Records) {
			start = 0
		}
		for i := 0; i < len(l.Records); i++ {
			rec := l.Records[(start+i)%len(l.Records)]
			out = append(out, ActiveKey(rec.LeaseID, rec.Attempt))
		}
		return out
	}
	for _, rec := range l.Records {
		out = append(out, ActiveKey(rec.LeaseID, rec.Attempt))
	}
	return out
}

// Clone returns a deep copy of the ledger.
func (l CompletedLedger) Clone() CompletedLedger {
	out := l
	out.tx = nil
	out.Records = slices.Clone(l.Records)
	if l.byLease != nil {
		out.byLease = maps.Clone(l.byLease)
	}
	if l.byAttempt != nil {
		out.byAttempt = maps.Clone(l.byAttempt)
	}
	return out
}

func recordCompleted(l *CompletedLedger, processID, leaseID string, attempt AttemptIdentity) {
	if l.Limit <= 0 {
		l.Limit = DefaultLedgerLimit
	}
	if l.byLease == nil {
		l.byLease = make(map[string]int)
	}
	if l.byAttempt == nil {
		l.byAttempt = make(map[AttemptIdentity]int)
	}
	if l.Matches(processID, leaseID, attempt) {
		return
	}
	rec := CompletedRecord{ProcessID: processID, LeaseID: leaseID, Attempt: attempt}
	slot := len(l.Records)
	if slot >= l.Limit {
		if l.Next < 0 || l.Next >= l.Limit {
			l.Next = 0
		}
		slot = l.Next
		old := l.Records[slot]
		if old.LeaseID != "" && l.byLease[old.LeaseID] == slot {
			completedDeleteByLease(l, old.LeaseID)
		}
		if l.byAttempt[old.Attempt] == slot {
			completedDeleteByAttempt(l, old.Attempt)
		}
		completedSetRecord(l, slot, rec)
		l.Next = (slot + 1) % l.Limit
	} else {
		l.Records = append(l.Records, rec)
	}
	if leaseID != "" {
		completedSetByLease(l, leaseID, slot)
	}
	completedSetByAttempt(l, attempt, slot)
}

func resetCompleted(l *CompletedLedger) {
	l.Records = nil
	l.Next = 0
	l.byLease = make(map[string]int)
	l.byAttempt = make(map[AttemptIdentity]int)
}

// PauseHandoffKey identifies one paused attempt's handoff record.
type PauseHandoffKey struct {
	ProcessID  string `json:"process_id"`
	LeaseID    string `json:"lease_id,omitempty"`
	TaskID     string `json:"task_id"`
	Generation uint64 `json:"generation"`
	Attempt    uint64 `json:"attempt"`
}

// PauseHandoffResult is the retained result of a pause checkpoint handoff.
type PauseHandoffResult struct {
	Accepted   bool   `json:"accepted"`
	HTTPStatus int    `json:"http_status"`
	Reason     string `json:"reason,omitempty"`
}

// NormalizedStatus returns the effective HTTP status for the handoff result.
func (r PauseHandoffResult) NormalizedStatus() int {
	if r.Accepted {
		return HTTPStatusOK
	}
	if r.HTTPStatus >= 400 {
		return r.HTTPStatus
	}
	return HTTPStatusBadGateway
}

// NormalizedReason returns the effective non-empty failure reason.
func (r PauseHandoffResult) NormalizedReason() string {
	if !r.Accepted && r.Reason == "" {
		return "pause checkpoint handoff was not confirmed"
	}
	return r.Reason
}

// PauseHandoffEntry pairs a handoff key with its retained result.
type PauseHandoffEntry struct {
	Key    PauseHandoffKey    `json:"key"`
	Result PauseHandoffResult `json:"result"`
}

const pauseNoSlot = -1

// pauseLeaseIndexKey identifies the fuzzy lookup form that pins process, task,
// generation and lease ID while leaving the attempt unconstrained.
type pauseLeaseIndexKey struct {
	ProcessID  string
	TaskID     string
	Generation uint64
	LeaseID    string
}

// pauseAttemptIndexKey identifies the fuzzy lookup form that pins process,
// task, generation and attempt number while leaving the lease ID unconstrained.
type pauseAttemptIndexKey struct {
	ProcessID  string
	TaskID     string
	Generation uint64
	Attempt    uint64
}

// pauseIndexSpan points at the oldest and newest live slots sharing one
// secondary index key. Slots sharing a key are linked oldest-first through the
// node's secondary links, so the newest match is always span.tail.
type pauseIndexSpan struct {
	head int
	tail int
}

// pauseHandoffNode is one arena slot in the pause handoff order list. Live
// slots are linked oldest-first through head/prev/next; evicted or removed
// slots sit on the free list through freeNext so appends reuse capacity without
// shifting or reindexing retained entries. Secondary lease/attempt chains link
// the same live slots for O(1) fuzzy lookup without scanning unrelated entries.
type pauseHandoffNode struct {
	entry       PauseHandoffEntry
	prev        int
	next        int
	freeNext    int
	live        bool
	leasePrev   int
	leaseNext   int
	attemptPrev int
	attemptNext int
}

// PauseHandoffLedger stores retained pause handoff results in strict FIFO
// order with a bounded capacity. Live mutation uses an order-indexed arena so
// exact-key removal, head eviction and append are amortized O(1) without
// shifting or reindexing the retained suffix. Secondary lease/attempt indexes
// resolve fuzzy lookup forms in O(1) and are maintained transactionally.
// Entries is a snapshot projection materialized by Clone and MarshalJSON in
// oldest-first order. The embedded SliceBody promotes Limit and Entries while
// supplying the decoding hook that clears stale entries when a legacy payload
// omits the "entries" key.
type PauseHandoffLedger struct {
	jsoncodec.SliceBody[PauseHandoffEntry]
	byKey        map[PauseHandoffKey]int
	leaseIndex   map[pauseLeaseIndexKey]pauseIndexSpan
	attemptIndex map[pauseAttemptIndexKey]pauseIndexSpan
	nodes        []pauseHandoffNode
	head         int
	tail         int
	freeHead     int
	liveCount    int
	hydrated     bool
	tx           *txLog
}

func newPauseHandoffLedger(limit int) PauseHandoffLedger {
	return PauseHandoffLedger{
		SliceBody:    jsoncodec.SliceBody[PauseHandoffEntry]{Limit: limit},
		byKey:        make(map[PauseHandoffKey]int),
		leaseIndex:   make(map[pauseLeaseIndexKey]pauseIndexSpan),
		attemptIndex: make(map[pauseAttemptIndexKey]pauseIndexSpan),
		head:         pauseNoSlot,
		tail:         pauseNoSlot,
		freeHead:     pauseNoSlot,
		hydrated:     true,
	}
}

// exactSlot resolves key to its live arena slot in O(1).
func (l PauseHandoffLedger) exactSlot(key PauseHandoffKey) (int, bool) {
	slot, ok := l.byKey[key]
	if !ok || slot < 0 || slot >= len(l.nodes) {
		return 0, false
	}
	node := l.nodes[slot]
	if !node.live || node.entry.Key != key {
		return 0, false
	}
	return slot, true
}

// snapshotEntries materializes the oldest-first contiguous projection.
func (l PauseHandoffLedger) snapshotEntries() []PauseHandoffEntry {
	// A non-nil Entries slice is the source of truth for a decoded (or cloned)
	// projection, including an empty non-nil slice produced by restoring an
	// empty JSON snapshot into an initialized ledger.
	if l.Entries != nil || !l.hydrated {
		return slices.Clone(l.Entries)
	}
	if l.liveCount <= 0 {
		return nil
	}
	out := make([]PauseHandoffEntry, 0, l.liveCount)
	for slot := l.head; slot != pauseNoSlot && slot >= 0 && slot < len(l.nodes); slot = l.nodes[slot].next {
		out = append(out, l.nodes[slot].entry)
	}
	return out
}

func (l PauseHandoffLedger) lookupUnhydrated(key PauseHandoffKey) (PauseHandoffResult, bool) {
	for _, entry := range l.Entries {
		if entry.Key == key {
			return entry.Result, true
		}
	}
	if key.LeaseID == "" && key.Attempt == 0 {
		return PauseHandoffResult{}, false
	}
	if key.LeaseID != "" && key.Attempt != 0 {
		return PauseHandoffResult{}, false
	}
	for i := len(l.Entries) - 1; i >= 0; i-- {
		entry := l.Entries[i]
		if entry.Key.ProcessID != key.ProcessID || entry.Key.TaskID != key.TaskID || entry.Key.Generation != key.Generation {
			continue
		}
		if key.LeaseID != "" && entry.Key.LeaseID != key.LeaseID {
			continue
		}
		if key.Attempt != 0 && entry.Key.Attempt != key.Attempt {
			continue
		}
		return entry.Result, true
	}
	return PauseHandoffResult{}, false
}

// Lookup resolves a retained handoff result. An exact key match wins;
// otherwise a fuzzy match on process/task/generation plus any non-empty
// lease ID or non-zero attempt is resolved through the newest-first secondary
// index in O(1). A fully qualified miss (both lease ID and attempt set) cannot
// match any fuzzy entry and returns immediately without touching unrelated
// retained entries.
func (l PauseHandoffLedger) Lookup(key PauseHandoffKey) (PauseHandoffResult, bool) {
	if l.Entries != nil || !l.hydrated {
		return l.lookupUnhydrated(key)
	}
	if slot, ok := l.exactSlot(key); ok {
		return l.nodes[slot].entry.Result, true
	}
	switch {
	case key.LeaseID == "" && key.Attempt == 0:
		return PauseHandoffResult{}, false
	case key.LeaseID != "" && key.Attempt != 0:
		return PauseHandoffResult{}, false
	case key.LeaseID != "":
		span, ok := l.leaseIndex[pauseLeaseIndexKeyOf(key)]
		return l.pauseSpanResult(span, ok)
	default:
		span, ok := l.attemptIndex[pauseAttemptIndexKeyOf(key)]
		return l.pauseSpanResult(span, ok)
	}
}

func (l PauseHandoffLedger) pauseSpanResult(span pauseIndexSpan, ok bool) (PauseHandoffResult, bool) {
	if !ok || span.tail == pauseNoSlot || span.tail < 0 || span.tail >= len(l.nodes) {
		return PauseHandoffResult{}, false
	}
	node := l.nodes[span.tail]
	if !node.live {
		return PauseHandoffResult{}, false
	}
	return node.entry.Result, true
}

// Clone returns a deep copy of the ledger.
func (l PauseHandoffLedger) Clone() PauseHandoffLedger {
	out := l
	out.tx = nil
	out.Entries = l.snapshotEntries()
	if len(out.Entries) > 0 || l.Entries != nil || !l.hydrated {
		out.hydrated = false
	}
	if l.byKey != nil {
		out.byKey = maps.Clone(l.byKey)
	}
	if l.leaseIndex != nil {
		out.leaseIndex = maps.Clone(l.leaseIndex)
	}
	if l.attemptIndex != nil {
		out.attemptIndex = maps.Clone(l.attemptIndex)
	}
	if l.nodes != nil {
		out.nodes = slices.Clone(l.nodes)
	}
	return out
}

// MarshalJSON emits the snapshot projection without exposing arena internals.
// It always writes an explicit entries array so restoring an empty snapshot
// into an initialized ledger resets decoded entries instead of leaving them
// untouched by the JSON decoder.
func (l PauseHandoffLedger) MarshalJSON() ([]byte, error) {
	entries := l.snapshotEntries()
	if entries == nil {
		entries = []PauseHandoffEntry{}
	}
	return json.Marshal(struct {
		Limit   int                 `json:"limit"`
		Entries []PauseHandoffEntry `json:"entries"`
	}{Limit: l.Limit, Entries: entries})
}

func ensurePauseLedger(l *PauseHandoffLedger) {
	// The hydrated arena is the source of truth only while Entries is nil.
	// A non-nil Entries slice (including an empty decoded one) means the JSON
	// or clone projection must replace the arena and indexes as a unit.
	if l.hydrated && l.Entries == nil {
		return
	}
	oldEntries := l.Entries
	oldByKey := l.byKey
	oldLeaseIndex := l.leaseIndex
	oldAttemptIndex := l.attemptIndex
	oldNodes := l.nodes
	oldHead, oldTail, oldFreeHead, oldLive, oldHydrated := l.head, l.tail, l.freeHead, l.liveCount, l.hydrated
	txRecord(l.tx, func() {
		l.Entries = oldEntries
		l.byKey = oldByKey
		l.leaseIndex = oldLeaseIndex
		l.attemptIndex = oldAttemptIndex
		l.nodes = oldNodes
		l.head, l.tail, l.freeHead, l.liveCount, l.hydrated = oldHead, oldTail, oldFreeHead, oldLive, oldHydrated
	})
	n := len(l.Entries)
	nodes := make([]pauseHandoffNode, n)
	byKey, leaseIndex, attemptIndex := hydratePauseLedgerIndexes(l.Entries, nodes)
	l.nodes = nodes
	l.byKey = byKey
	l.leaseIndex = leaseIndex
	l.attemptIndex = attemptIndex
	if n > 0 {
		l.head, l.tail = 0, n-1
	} else {
		l.head, l.tail = pauseNoSlot, pauseNoSlot
	}
	l.freeHead = pauseNoSlot
	l.liveCount = n
	l.hydrated = true
	l.Entries = nil
}

func hydratePauseLedgerIndexes(entries []PauseHandoffEntry, nodes []pauseHandoffNode) (map[PauseHandoffKey]int, map[pauseLeaseIndexKey]pauseIndexSpan, map[pauseAttemptIndexKey]pauseIndexSpan) {
	n := len(entries)
	byKey := make(map[PauseHandoffKey]int, n)
	leaseIndex := make(map[pauseLeaseIndexKey]pauseIndexSpan, n)
	attemptIndex := make(map[pauseAttemptIndexKey]pauseIndexSpan, n)
	for i, entry := range entries {
		prev := i - 1
		next := i + 1
		if i == 0 {
			prev = pauseNoSlot
		}
		if next >= n {
			next = pauseNoSlot
		}
		nodes[i] = pauseHandoffNode{
			entry: entry, prev: prev, next: next, freeNext: pauseNoSlot, live: true,
			leasePrev: pauseNoSlot, leaseNext: pauseNoSlot,
			attemptPrev: pauseNoSlot, attemptNext: pauseNoSlot,
		}
		byKey[entry.Key] = i
		hydratePauseLeaseIndex(nodes, leaseIndex, i, entry.Key)
		hydratePauseAttemptIndex(nodes, attemptIndex, i, entry.Key)
	}
	return byKey, leaseIndex, attemptIndex
}

func hydratePauseLeaseIndex(nodes []pauseHandoffNode, index map[pauseLeaseIndexKey]pauseIndexSpan, slot int, key PauseHandoffKey) {
	if key.LeaseID == "" {
		return
	}
	idxKey := pauseLeaseIndexKeyOf(key)
	span, ok := index[idxKey]
	if !ok {
		index[idxKey] = pauseIndexSpan{head: slot, tail: slot}
		return
	}
	nodes[span.tail].leaseNext = slot
	nodes[slot].leasePrev = span.tail
	span.tail = slot
	index[idxKey] = span
}

func hydratePauseAttemptIndex(nodes []pauseHandoffNode, index map[pauseAttemptIndexKey]pauseIndexSpan, slot int, key PauseHandoffKey) {
	if key.Attempt == 0 {
		return
	}
	idxKey := pauseAttemptIndexKeyOf(key)
	span, ok := index[idxKey]
	if !ok {
		index[idxKey] = pauseIndexSpan{head: slot, tail: slot}
		return
	}
	nodes[span.tail].attemptNext = slot
	nodes[slot].attemptPrev = span.tail
	span.tail = slot
	index[idxKey] = span
}

func updatePauseResult(l *PauseHandoffLedger, slot int, res PauseHandoffResult) {
	nodes := l.nodes
	old := nodes[slot]
	txRecord(l.tx, func() {
		nodes[slot] = old
	})
	nodes[slot].entry.Result = res
}

func evictPauseHead(l *PauseHandoffLedger) {
	slot := l.head
	if slot == pauseNoSlot {
		return
	}
	nodes := l.nodes
	oldSelf := nodes[slot]
	next := oldSelf.next
	var nextOld pauseHandoffNode
	if next != pauseNoSlot {
		nextOld = nodes[next]
	}
	oldHead, oldTail, oldFreeHead, oldLive := l.head, l.tail, l.freeHead, l.liveCount
	txRecord(l.tx, func() {
		nodes[slot] = oldSelf
		if next != pauseNoSlot {
			nodes[next] = nextOld
		}
		l.head, l.tail, l.freeHead, l.liveCount = oldHead, oldTail, oldFreeHead, oldLive
	})
	unlinkPauseSecondaryIndexes(l, slot)
	if next != pauseNoSlot {
		nodes[next].prev = pauseNoSlot
	} else {
		l.tail = pauseNoSlot
	}
	l.head = next
	nodes[slot] = pauseHandoffNode{freeNext: oldFreeHead}
	l.freeHead = slot
	l.liveCount--
	pauseHandoffDeleteByKey(l, oldSelf.entry.Key)
}

func appendPauseNode(l *PauseHandoffLedger, entry PauseHandoffEntry) {
	oldNodes := l.nodes
	oldHead, oldTail, oldFreeHead, oldLive := l.head, l.tail, l.freeHead, l.liveCount
	tailSlot := l.tail
	var tailOld pauseHandoffNode
	if tailSlot != pauseNoSlot {
		tailOld = oldNodes[tailSlot]
	}
	var slot int
	if l.freeHead != pauseNoSlot {
		slot = l.freeHead
		reusedOld := oldNodes[slot]
		nextFree := reusedOld.freeNext
		txRecord(l.tx, func() {
			oldNodes[slot] = reusedOld
			if tailSlot != pauseNoSlot {
				oldNodes[tailSlot] = tailOld
			}
			l.nodes = oldNodes
			l.head, l.tail, l.freeHead, l.liveCount = oldHead, oldTail, oldFreeHead, oldLive
		})
		l.freeHead = nextFree
	} else {
		slot = len(l.nodes)
		txRecord(l.tx, func() {
			if tailSlot != pauseNoSlot {
				oldNodes[tailSlot] = tailOld
			}
			l.nodes = oldNodes
			l.head, l.tail, l.freeHead, l.liveCount = oldHead, oldTail, oldFreeHead, oldLive
		})
		l.nodes = append(l.nodes, pauseHandoffNode{})
	}
	l.nodes[slot] = pauseHandoffNode{
		entry: entry, prev: tailSlot, next: pauseNoSlot, freeNext: pauseNoSlot, live: true,
		leasePrev: pauseNoSlot, leaseNext: pauseNoSlot,
		attemptPrev: pauseNoSlot, attemptNext: pauseNoSlot,
	}
	if tailSlot != pauseNoSlot {
		l.nodes[tailSlot].next = slot
	} else {
		l.head = slot
	}
	l.tail = slot
	l.liveCount++
	pauseHandoffSetByKey(l, entry.Key, slot)
	linkPauseSecondaryIndexes(l, slot)
}

func unlinkPauseNode(l *PauseHandoffLedger, slot int) {
	nodes := l.nodes
	node := nodes[slot]
	prev, next := node.prev, node.next
	var prevOld, nextOld pauseHandoffNode
	if prev != pauseNoSlot {
		prevOld = nodes[prev]
	}
	if next != pauseNoSlot {
		nextOld = nodes[next]
	}
	oldHead, oldTail, oldFreeHead, oldLive := l.head, l.tail, l.freeHead, l.liveCount
	txRecord(l.tx, func() {
		nodes[slot] = node
		if prev != pauseNoSlot {
			nodes[prev] = prevOld
		}
		if next != pauseNoSlot {
			nodes[next] = nextOld
		}
		l.head, l.tail, l.freeHead, l.liveCount = oldHead, oldTail, oldFreeHead, oldLive
	})
	unlinkPauseSecondaryIndexes(l, slot)
	if prev != pauseNoSlot {
		nodes[prev].next = next
	} else {
		l.head = next
	}
	if next != pauseNoSlot {
		nodes[next].prev = prev
	} else {
		l.tail = prev
	}
	nodes[slot] = pauseHandoffNode{freeNext: oldFreeHead}
	l.freeHead = slot
	l.liveCount--
	pauseHandoffDeleteByKey(l, node.entry.Key)
}

func unlinkPauseSecondaryIndexes(l *PauseHandoffLedger, slot int) {
	if slot < 0 || slot >= len(l.nodes) || !l.nodes[slot].live {
		return
	}
	if l.nodes[slot].entry.Key.LeaseID != "" {
		unlinkPauseLeaseIndex(l, slot)
	}
	if l.nodes[slot].entry.Key.Attempt != 0 {
		unlinkPauseAttemptIndex(l, slot)
	}
}

func linkPauseSecondaryIndexes(l *PauseHandoffLedger, slot int) {
	if l.nodes[slot].entry.Key.LeaseID != "" {
		linkPauseLeaseIndex(l, slot)
	}
	if l.nodes[slot].entry.Key.Attempt != 0 {
		linkPauseAttemptIndex(l, slot)
	}
}

func linkPauseLeaseIndex(l *PauseHandoffLedger, slot int) {
	wasNil := l.leaseIndex == nil
	if wasNil {
		l.leaseIndex = make(map[pauseLeaseIndexKey]pauseIndexSpan)
	}
	idxKey := pauseLeaseIndexKeyOf(l.nodes[slot].entry.Key)
	span, existed := l.leaseIndex[idxKey]
	var tailOld pauseHandoffNode
	hasTail := existed && span.tail != pauseNoSlot && span.tail >= 0 && span.tail < len(l.nodes)
	if hasTail {
		tailOld = l.nodes[span.tail]
	}
	oldSpan := span
	txRecord(l.tx, func() {
		if hasTail {
			l.nodes[span.tail] = tailOld
		}
		if wasNil {
			l.leaseIndex = nil
			return
		}
		if existed {
			l.leaseIndex[idxKey] = oldSpan
		} else {
			delete(l.leaseIndex, idxKey)
		}
	})
	if !hasTail {
		l.nodes[slot].leasePrev = pauseNoSlot
		l.nodes[slot].leaseNext = pauseNoSlot
		l.leaseIndex[idxKey] = pauseIndexSpan{head: slot, tail: slot}
		return
	}
	l.nodes[span.tail].leaseNext = slot
	l.nodes[slot].leasePrev = span.tail
	l.nodes[slot].leaseNext = pauseNoSlot
	span.tail = slot
	l.leaseIndex[idxKey] = span
}

func linkPauseAttemptIndex(l *PauseHandoffLedger, slot int) {
	wasNil := l.attemptIndex == nil
	if wasNil {
		l.attemptIndex = make(map[pauseAttemptIndexKey]pauseIndexSpan)
	}
	idxKey := pauseAttemptIndexKeyOf(l.nodes[slot].entry.Key)
	span, existed := l.attemptIndex[idxKey]
	var tailOld pauseHandoffNode
	hasTail := existed && span.tail != pauseNoSlot && span.tail >= 0 && span.tail < len(l.nodes)
	if hasTail {
		tailOld = l.nodes[span.tail]
	}
	oldSpan := span
	txRecord(l.tx, func() {
		if hasTail {
			l.nodes[span.tail] = tailOld
		}
		if wasNil {
			l.attemptIndex = nil
			return
		}
		if existed {
			l.attemptIndex[idxKey] = oldSpan
		} else {
			delete(l.attemptIndex, idxKey)
		}
	})
	if !hasTail {
		l.nodes[slot].attemptPrev = pauseNoSlot
		l.nodes[slot].attemptNext = pauseNoSlot
		l.attemptIndex[idxKey] = pauseIndexSpan{head: slot, tail: slot}
		return
	}
	l.nodes[span.tail].attemptNext = slot
	l.nodes[slot].attemptPrev = span.tail
	l.nodes[slot].attemptNext = pauseNoSlot
	span.tail = slot
	l.attemptIndex[idxKey] = span
}

func unlinkPauseLeaseIndex(l *PauseHandoffLedger, slot int) {
	node := l.nodes[slot]
	idxKey := pauseLeaseIndexKeyOf(node.entry.Key)
	span, existed := l.leaseIndex[idxKey]
	if !existed {
		return
	}
	prev, next := node.leasePrev, node.leaseNext
	var prevOld, nextOld pauseHandoffNode
	if prev != pauseNoSlot && prev >= 0 && prev < len(l.nodes) {
		prevOld = l.nodes[prev]
	} else {
		prev = pauseNoSlot
	}
	if next != pauseNoSlot && next >= 0 && next < len(l.nodes) {
		nextOld = l.nodes[next]
	} else {
		next = pauseNoSlot
	}
	oldSpan := span
	txRecord(l.tx, func() {
		if prev != pauseNoSlot {
			l.nodes[prev] = prevOld
		}
		if next != pauseNoSlot {
			l.nodes[next] = nextOld
		}
		l.leaseIndex[idxKey] = oldSpan
	})
	if prev != pauseNoSlot {
		l.nodes[prev].leaseNext = next
	} else {
		span.head = next
	}
	if next != pauseNoSlot {
		l.nodes[next].leasePrev = prev
	} else {
		span.tail = prev
	}
	if span.head == pauseNoSlot || span.tail == pauseNoSlot {
		delete(l.leaseIndex, idxKey)
		return
	}
	l.leaseIndex[idxKey] = span
}

func unlinkPauseAttemptIndex(l *PauseHandoffLedger, slot int) {
	node := l.nodes[slot]
	idxKey := pauseAttemptIndexKeyOf(node.entry.Key)
	span, existed := l.attemptIndex[idxKey]
	if !existed {
		return
	}
	prev, next := node.attemptPrev, node.attemptNext
	var prevOld, nextOld pauseHandoffNode
	if prev != pauseNoSlot && prev >= 0 && prev < len(l.nodes) {
		prevOld = l.nodes[prev]
	} else {
		prev = pauseNoSlot
	}
	if next != pauseNoSlot && next >= 0 && next < len(l.nodes) {
		nextOld = l.nodes[next]
	} else {
		next = pauseNoSlot
	}
	oldSpan := span
	txRecord(l.tx, func() {
		if prev != pauseNoSlot {
			l.nodes[prev] = prevOld
		}
		if next != pauseNoSlot {
			l.nodes[next] = nextOld
		}
		l.attemptIndex[idxKey] = oldSpan
	})
	if prev != pauseNoSlot {
		l.nodes[prev].attemptNext = next
	} else {
		span.head = next
	}
	if next != pauseNoSlot {
		l.nodes[next].attemptPrev = prev
	} else {
		span.tail = prev
	}
	if span.head == pauseNoSlot || span.tail == pauseNoSlot {
		delete(l.attemptIndex, idxKey)
		return
	}
	l.attemptIndex[idxKey] = span
}

func recordPauseHandoff(l *PauseHandoffLedger, key PauseHandoffKey, res PauseHandoffResult) {
	if l.Limit <= 0 {
		l.Limit = DefaultLedgerLimit
	}
	ensurePauseLedger(l)
	if slot, ok := l.exactSlot(key); ok {
		updatePauseResult(l, slot, res)
		return
	}
	for l.liveCount >= l.Limit {
		evictPauseHead(l)
	}
	appendPauseNode(l, PauseHandoffEntry{Key: key, Result: res})
}

func removePauseHandoff(l *PauseHandoffLedger, key PauseHandoffKey) {
	ensurePauseLedger(l)
	slot, ok := l.exactSlot(key)
	if !ok {
		return
	}
	unlinkPauseNode(l, slot)
}

func resetPauseHandoff(l *PauseHandoffLedger) {
	l.Entries = nil
	l.byKey = make(map[PauseHandoffKey]int)
	l.leaseIndex = make(map[pauseLeaseIndexKey]pauseIndexSpan)
	l.attemptIndex = make(map[pauseAttemptIndexKey]pauseIndexSpan)
	l.nodes = nil
	l.head, l.tail, l.freeHead = pauseNoSlot, pauseNoSlot, pauseNoSlot
	l.liveCount = 0
	l.hydrated = true
}

func pauseLeaseIndexKeyOf(key PauseHandoffKey) pauseLeaseIndexKey {
	return pauseLeaseIndexKey{ProcessID: key.ProcessID, TaskID: key.TaskID, Generation: key.Generation, LeaseID: key.LeaseID}
}

func pauseAttemptIndexKeyOf(key PauseHandoffKey) pauseAttemptIndexKey {
	return pauseAttemptIndexKey{ProcessID: key.ProcessID, TaskID: key.TaskID, Generation: key.Generation, Attempt: key.Attempt}
}

func pauseKeyForEntry(entry ActiveEntry) PauseHandoffKey {
	return PauseHandoffKey{
		ProcessID:  entry.ProcessID,
		LeaseID:    entry.LeaseID,
		TaskID:     entry.TaskID,
		Generation: entry.Generation,
		Attempt:    entry.Attempt,
	}
}

func pauseKeyForControl(req ControlReq, fallbackProcessID string) PauseHandoffKey {
	processID := req.ProcessID
	if processID == "" {
		processID = fallbackProcessID
	}
	return PauseHandoffKey{
		ProcessID:  processID,
		LeaseID:    req.LeaseID,
		TaskID:     req.TaskID,
		Generation: req.Generation,
		Attempt:    req.Attempt,
	}
}
