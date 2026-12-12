// Package mcpjournal re-exports the domain-neutral control-plane event ledger that now lives in
// nib/actor/mcpjournal. The aliases keep existing sofa call sites compiling unchanged while the
// implementation stays free of any sofa/internal dependency.
package mcpjournal

import (
	"time"

	daprclient "github.com/dapr/go-sdk/client"

	nibmcpjournal "github.com/lonegunmanb/sofa/nib/actor/mcpjournal"
)

const (
	// ActorType is the Dapr actor type of the global event journal.
	ActorType = nibmcpjournal.ActorType
	// GlobalActorID is the only journal instance; the ledger must be globally ordered.
	GlobalActorID = nibmcpjournal.GlobalActorID
	// StateKey is the single persisted state key described by the Stage 8 design.
	StateKey = nibmcpjournal.StateKey
	// MaxJournalEntries bounds the retained window.
	MaxJournalEntries = nibmcpjournal.MaxJournalEntries
	// MaxJournalAge is the time-based half of the same bound.
	MaxJournalAge = nibmcpjournal.MaxJournalAge
	// CursorVersion prefixes every cursor so a future encoding can be rejected explicitly.
	CursorVersion = nibmcpjournal.CursorVersion
	// DefaultMaxEvents is the poll page size used when the request omits maxEvents.
	DefaultMaxEvents = nibmcpjournal.DefaultMaxEvents
	// MaxPollEvents is the hard per-poll ceiling.
	MaxPollEvents = nibmcpjournal.MaxPollEvents
)

// JournalActor is the singleton bounded event ledger.
type JournalActor = nibmcpjournal.JournalActor

// JournalClient is the transport-neutral ledger surface used by the event ingestor.
type JournalClient = nibmcpjournal.JournalClient

// MemoryJournal is the in-process ledger used by tests and single-replica runs.
type MemoryJournal = nibmcpjournal.MemoryJournal

// Entry is one immutable journal record.
type Entry = nibmcpjournal.Entry

// AppendEntry is one producer-supplied record before sequencing.
type AppendEntry = nibmcpjournal.AppendEntry

// AppendReq is the batch append request.
type AppendReq = nibmcpjournal.AppendReq

// AppendResp is the sequenced batch reply.
type AppendResp = nibmcpjournal.AppendResp

// QueryReq is the cursor-paged read request.
type QueryReq = nibmcpjournal.QueryReq

// QueryResp is the cursor-paged read reply.
type QueryResp = nibmcpjournal.QueryResp

// CursorParts is the decoded cursor.
type CursorParts = nibmcpjournal.CursorParts

// NewJournalActor constructs the ledger.
func NewJournalActor(clientProvider func() daprclient.Client) *JournalActor {
	return nibmcpjournal.NewJournalActor(clientProvider)
}

// NewDaprClient returns the Dapr-backed ledger client.
func NewDaprClient(provider func() daprclient.Client) JournalClient {
	return nibmcpjournal.NewDaprClient(provider)
}

// NewMemoryJournal constructs an in-process ledger.
func NewMemoryJournal() *MemoryJournal { return nibmcpjournal.NewMemoryJournal() }

// QueryEntries pages a snapshot with the journal's cursor and retention rules.
func QueryEntries(entries []Entry, epoch string, nextSeq uint64, req *QueryReq, now time.Time) (*QueryResp, error) {
	return nibmcpjournal.QueryEntries(entries, epoch, nextSeq, req, now)
}

// EncodeCursor renders an opaque cursor for (epoch, seq).
func EncodeCursor(epoch string, seq uint64) string { return nibmcpjournal.EncodeCursor(epoch, seq) }

// DecodeCursor parses an opaque cursor.
func DecodeCursor(cursor string) (CursorParts, error) { return nibmcpjournal.DecodeCursor(cursor) }
