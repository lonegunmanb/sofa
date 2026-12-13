// Package mcpjournal implements the bounded, idempotent control-plane event ledger consumed by the
// SEP-3415 events surface.
//
// The ledger is a single-actor singleton keyed by GlobalActorID so that every control-plane replica
// observes one monotonic sequence. It deliberately knows nothing about runs, nodes or decisions: it
// stores opaque entries produced by the ingestor, which keeps the actor small and lets the read
// surface evolve without touching actor state machines.
package mcpjournal

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// ActorType is the Dapr actor type of the global event journal.
	ActorType = "MCPEventJournalActor"
	// GlobalActorID is the only journal instance; the ledger must be globally ordered.
	GlobalActorID = "global"
	// StateKey is the single persisted state key described by the Stage 8 design.
	StateKey = "mcp_event_journal_v1"
	// MaxJournalEntries bounds the retained window. 2048 small entries stay far below the 600 KB
	// state budget while giving slow clients several minutes of history.
	MaxJournalEntries = 2048
	// MaxJournalAge is the time-based half of the same bound.
	MaxJournalAge = 72 * time.Hour
	// CursorVersion prefixes every cursor so a future encoding can be rejected explicitly.
	CursorVersion = "v1"
	// DefaultMaxEvents is the poll page size used when the request omits maxEvents.
	DefaultMaxEvents = 100
	// MaxPollEvents is the hard per-poll ceiling.
	MaxPollEvents = 500
)

// Entry is one immutable journal record.
type Entry struct {
	Seq       uint64          `json:"seq"`
	EventID   string          `json:"event_id"`
	Name      string          `json:"name"`
	Namespace string          `json:"namespace,omitempty"`
	RunID     string          `json:"run_id,omitempty"`
	NodeAddr  string          `json:"node_addr,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

// AppendEntry is one producer-supplied record before sequencing.
type AppendEntry struct {
	EventID   string          `json:"event_id"`
	Name      string          `json:"name"`
	Namespace string          `json:"namespace,omitempty"`
	RunID     string          `json:"run_id,omitempty"`
	NodeAddr  string          `json:"node_addr,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

// AppendReq appends a batch atomically.
type AppendReq struct {
	Entries []AppendEntry `json:"entries"`
}

// AppendResp returns the sequenced entries in request order. A duplicate EventID returns the
// originally assigned sequence instead of a new one.
type AppendResp struct {
	Entries      []Entry `json:"entries"`
	Cursor       string  `json:"cursor"`
	JournalEpoch string  `json:"journal_epoch"`
}

// QueryReq reads one page strictly after Cursor. A nil/empty cursor bootstraps at the tail.
type QueryReq struct {
	Cursor    string `json:"cursor"`
	MaxEvents int    `json:"max_events,omitempty"`
	MaxAgeMs  int64  `json:"max_age_ms,omitempty"`
}

// QueryResp is one bounded page plus truncation/pagination guidance.
type QueryResp struct {
	Entries      []Entry `json:"entries"`
	Cursor       string  `json:"cursor"`
	Truncated    bool    `json:"truncated"`
	HasMore      bool    `json:"has_more"`
	JournalEpoch string  `json:"journal_epoch"`
}

// persistedJournalState is the entire actor state. RecentDedup is kept in lockstep with Entries so
// idempotency and the memory bound can never disagree.
type persistedJournalState struct {
	JournalEpoch string            `json:"journal_epoch"`
	NextSeq      uint64            `json:"next_seq"`
	Entries      []Entry           `json:"entries"`
	RecentDedup  map[string]uint64 `json:"recent_dedup"`
}

// CursorParts is a decoded cursor.
type CursorParts struct {
	Epoch string
	Seq   uint64
}

// EncodeCursor renders v1:<journal_epoch>:<seq>.
func EncodeCursor(epoch string, seq uint64) string {
	return fmt.Sprintf("%s:%s:%d", CursorVersion, epoch, seq)
}

// DecodeCursor parses v1:<journal_epoch>:<seq>. Any deviation is an error so the RPC layer can
// answer -32602 instead of silently restarting a client's stream.
func DecodeCursor(cursor string) (CursorParts, error) {
	trimmed := strings.TrimSpace(cursor)
	if trimmed == "" {
		return CursorParts{}, fmt.Errorf("mcpjournal: empty cursor")
	}
	parts := strings.Split(trimmed, ":")
	if len(parts) != 3 || parts[0] != CursorVersion {
		return CursorParts{}, fmt.Errorf("mcpjournal: malformed cursor %q", cursor)
	}
	if parts[1] == "" {
		return CursorParts{}, fmt.Errorf("mcpjournal: cursor %q has no journal epoch", cursor)
	}
	seq, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil {
		return CursorParts{}, fmt.Errorf("mcpjournal: cursor %q has an invalid sequence: %w", cursor, err)
	}
	return CursorParts{Epoch: parts[1], Seq: seq}, nil
}
