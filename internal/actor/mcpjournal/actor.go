package mcpjournal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"

	"github.com/lonegunmanb/sofa/nib/daprhost"
)

// JournalActor is the singleton bounded event ledger.
//
// Every method runs under one mutex and touches one state key, so a turn is a small fixed amount of
// JSON decode/encode work (<5ms) no matter how many runs the control plane is driving.
type JournalActor struct {
	actor.ServerImplBaseCtx

	mu             sync.Mutex
	clientProvider func() daprclient.Client
	now            func() time.Time
}

// NewJournalActor constructs the ledger. A nil clientProvider keeps the caller-injected
// StateManagerContext, which is what unit tests use.
func NewJournalActor(clientProvider func() daprclient.Client) *JournalActor {
	return &JournalActor{clientProvider: clientProvider, now: time.Now}
}

// Type implements actor.ServerContext.
func (a *JournalActor) Type() string { return ActorType }

// SetStateManager binds Dapr-backed persistence when a client provider is configured, while still
// accepting direct StateManagerContext injection in tests.
func (a *JournalActor) SetStateManager(sm actor.StateManagerContext) {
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

// Append sequences the batch, deduplicating by EventID, and evicts entries beyond the count or age
// bound. The operation is deliberately idempotent: a retried append returns the original sequences.
func (a *JournalActor) Append(ctx context.Context, req *AppendReq) (*AppendResp, error) {
	if req == nil {
		return nil, errors.New("mcpjournal: append request is nil")
	}
	// Validate the whole batch first: Append is atomic, so a rejected request must not sequence
	// any of its candidates.
	if err := validateAppendEntries(req.Entries); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	store, err := a.loadStore(ctx)
	if err != nil {
		return nil, err
	}
	now := a.now().UTC()
	normalized := false
	if store.JournalEpoch == "" {
		store.JournalEpoch = newEpoch()
		normalized = true
	}
	if store.NextSeq == 0 {
		store.NextSeq = 1
		normalized = true
	}
	if store.RecentDedup == nil {
		store.RecentDedup = make(map[string]uint64)
	}

	out := make([]Entry, 0, len(req.Entries))
	for _, candidate := range req.Entries {
		if seq, ok := store.RecentDedup[candidate.EventID]; ok {
			if entry, found := findEntry(store.Entries, seq); found {
				out = append(out, entry)
				continue
			}
			// The dedup record outlived its entry; drop it so the id can be sequenced again.
			delete(store.RecentDedup, candidate.EventID)
		}
		ts := candidate.Timestamp
		if ts.IsZero() {
			ts = now
		}
		entry := Entry{
			Seq:       store.NextSeq,
			EventID:   candidate.EventID,
			Name:      candidate.Name,
			Namespace: candidate.Namespace,
			RunID:     candidate.RunID,
			NodeAddr:  candidate.NodeAddr,
			Timestamp: ts.UTC(),
			Data:      candidate.Data,
		}
		store.NextSeq++
		store.Entries = append(store.Entries, entry)
		store.RecentDedup[entry.EventID] = entry.Seq
		out = append(out, entry)
	}

	store.evict(now)
	// An empty batch (or one that only replayed duplicates) still returns the current tail so the
	// response is a usable cursor. Nothing but state normalization needs persisting in that case.
	if len(out) > 0 || normalized {
		if err := a.saveStore(ctx, store); err != nil {
			return nil, err
		}
	}
	return &AppendResp{
		Entries: out,
		// The cursor is always the log tail, never the last element of out: a duplicate hit can be
		// older than an entry appended earlier in the same batch, and a cursor must not go backwards.
		Cursor:       EncodeCursor(store.JournalEpoch, store.NextSeq-1),
		JournalEpoch: store.JournalEpoch,
	}, nil
}

// Query returns entries strictly after the cursor. A nil cursor bootstraps at the tail so a new
// client never replays history it never asked for.
func (a *JournalActor) Query(ctx context.Context, req *QueryReq) (*QueryResp, error) {
	if req == nil {
		req = &QueryReq{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	store, err := a.loadStore(ctx)
	if err != nil {
		return nil, err
	}
	if store.JournalEpoch == "" {
		store.JournalEpoch = newEpoch()
		if err := a.saveStore(ctx, store); err != nil {
			return nil, err
		}
	}
	return queryEntries(store, req, a.now().UTC())
}

func queryEntries(store *persistedJournalState, req *QueryReq, now time.Time) (*QueryResp, error) {
	maxEvents := clampQueryMaxEvents(req.MaxEvents)
	// NextSeq is 1-based, but a never-written store may still be zero. Clamping here keeps the
	// tail cursor at sequence 0 instead of underflowing to math.MaxUint64.
	nextSeq := store.NextSeq
	if nextSeq == 0 {
		nextSeq = 1
	}
	tail := nextSeq - 1
	if strings.TrimSpace(req.Cursor) == "" {
		return &QueryResp{
			Entries:      []Entry{},
			Cursor:       EncodeCursor(store.JournalEpoch, tail),
			JournalEpoch: store.JournalEpoch,
		}, nil
	}
	parts, err := DecodeCursor(req.Cursor)
	if err != nil {
		return nil, err
	}

	ageCutoff := queryAgeCutoff(now, req.MaxAgeMs)

	resp := &QueryResp{Entries: []Entry{}, JournalEpoch: store.JournalEpoch}
	cursor := parts.Seq
	// A cursor from another epoch, or from beyond this journal's tail (an old high sequence after
	// an epoch rotation), cannot be matched to retained records; the caller must resynchronize.
	truncated := parts.Epoch != store.JournalEpoch || parts.Seq > tail

	start := firstRetainedIndex(store.Entries, parts.Seq, ageCutoff)
	if start < 0 {
		// Nothing retained after the cursor. Park the caller at the real tail instead of echoing a
		// foreign sequence, which would hide every future event below it.
		if parts.Seq < tail {
			truncated = true
		}
		resp.Truncated = truncated
		resp.Cursor = EncodeCursor(store.JournalEpoch, tail)
		return resp, nil
	}
	// Entries can expire out of the middle, so a gap between the cursor and the first retained
	// record is a truncation even when the epoch still matches.
	if store.Entries[start].Seq > parts.Seq+1 {
		truncated = true
	}

	cursor = collectRetainedEntries(resp, store.Entries, start, cursor, maxEvents, ageCutoff)
	if len(resp.Entries) == 0 {
		// Every retained record in the window had expired: hand back the tail so the next poll
		// starts from a position that can actually see new events.
		cursor = tail
		truncated = truncated || parts.Seq < tail
	}
	resp.HasMore = hasRetainedAfter(store.Entries, cursor, ageCutoff)
	resp.Truncated = truncated
	resp.Cursor = EncodeCursor(store.JournalEpoch, cursor)
	return resp, nil
}

func clampQueryMaxEvents(maxEvents int) int {
	if maxEvents <= 0 {
		return DefaultMaxEvents
	}
	if maxEvents > MaxPollEvents {
		return MaxPollEvents
	}
	return maxEvents
}

// queryAgeCutoff applies retention to every read path. A caller's max_age_ms can only narrow
// the window, never widen it past MaxJournalAge.
func queryAgeCutoff(now time.Time, maxAgeMs int64) time.Time {
	ageCutoff := now.Add(-MaxJournalAge)
	if maxAgeMs > 0 {
		if callerCutoff := now.Add(-time.Duration(maxAgeMs) * time.Millisecond); callerCutoff.After(ageCutoff) {
			ageCutoff = callerCutoff
		}
	}
	return ageCutoff
}

func entryExpired(entry Entry, cutoff time.Time) bool {
	return entry.Timestamp.Before(cutoff)
}

func firstRetainedIndex(entries []Entry, afterSeq uint64, cutoff time.Time) int {
	for idx, entry := range entries {
		if entryExpired(entry, cutoff) {
			continue
		}
		if entry.Seq <= afterSeq {
			continue
		}
		return idx
	}
	return -1
}

func collectRetainedEntries(resp *QueryResp, entries []Entry, start int, cursor uint64, maxEvents int, cutoff time.Time) uint64 {
	for idx := start; idx < len(entries) && len(resp.Entries) < maxEvents; idx++ {
		entry := entries[idx]
		if entryExpired(entry, cutoff) || entry.Seq <= cursor {
			continue
		}
		resp.Entries = append(resp.Entries, entry)
		cursor = entry.Seq
	}
	return cursor
}

func hasRetainedAfter(entries []Entry, cursor uint64, cutoff time.Time) bool {
	for _, entry := range entries {
		if entry.Seq <= cursor || entryExpired(entry, cutoff) {
			continue
		}
		return true
	}
	return false
}

// evict prunes expired records wherever they sit. Producer timestamps are not assumed to be
// ordered: a stale record can be appended after a fresh one, so a prefix trim would retain it
// forever. Dedup records leave with their entries so an evicted id can be sequenced again.
func (s *persistedJournalState) evict(now time.Time) {
	cutoff := now.Add(-MaxJournalAge)
	kept := make([]Entry, 0, len(s.Entries))
	for _, entry := range s.Entries {
		if entry.Timestamp.Before(cutoff) {
			delete(s.RecentDedup, entry.EventID)
			continue
		}
		kept = append(kept, entry)
	}
	if overflow := len(kept) - MaxJournalEntries; overflow > 0 {
		for _, entry := range kept[:overflow] {
			delete(s.RecentDedup, entry.EventID)
		}
		kept = kept[overflow:]
	}
	s.Entries = kept
}

// validateAppendEntries rejects a batch before either journal mutates any state, so actor and
// in-process implementations share one atomicity contract.
func validateAppendEntries(entries []AppendEntry) error {
	for _, candidate := range entries {
		if candidate.EventID == "" {
			return errors.New("mcpjournal: event_id is required")
		}
		if candidate.Name == "" {
			return errors.New("mcpjournal: event name is required")
		}
	}
	return nil
}

func findEntry(entries []Entry, seq uint64) (Entry, bool) {
	for _, entry := range entries {
		if entry.Seq == seq {
			return entry, true
		}
	}
	return Entry{}, false
}

func (a *JournalActor) loadStore(ctx context.Context) (*persistedJournalState, error) {
	sm := a.GetStateManager()
	if sm == nil {
		return &persistedJournalState{}, nil
	}
	store := &persistedJournalState{}
	ok, err := sm.Contains(ctx, StateKey)
	if err != nil {
		return nil, err
	}
	if !ok {
		return store, nil
	}
	if err := sm.Get(ctx, StateKey, store); err != nil {
		return nil, err
	}
	return store, nil
}

func (a *JournalActor) saveStore(ctx context.Context, store *persistedJournalState) error {
	sm := a.GetStateManager()
	if sm == nil {
		return nil
	}
	if err := sm.Set(ctx, StateKey, store); err != nil {
		return err
	}
	return sm.Save(ctx)
}

func newEpoch() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf[:])
}

// QueryEntries applies the same cursor/pagination/truncation rules to an in-process copy of the
// retained window. The MCP read mirror uses it so mirror reads and actor reads can never disagree.
func QueryEntries(entries []Entry, epoch string, nextSeq uint64, req *QueryReq, now time.Time) (*QueryResp, error) {
	if req == nil {
		req = &QueryReq{}
	}
	state := &persistedJournalState{JournalEpoch: epoch, NextSeq: nextSeq, Entries: entries}
	return queryEntries(state, req, now)
}
