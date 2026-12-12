package mcpjournal

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
)

// JournalClient is the consumer-facing ledger port. internal/mcpserver depends on this shape (and
// on the DTOs) only, so the MCP package never imports Dapr.
type JournalClient interface {
	Append(ctx context.Context, req *AppendReq) (*AppendResp, error)
	Query(ctx context.Context, req *QueryReq) (*QueryResp, error)
}

// NewDaprClient returns a client that invokes the singleton journal actor.
func NewDaprClient(provider func() daprclient.Client) JournalClient {
	return &daprJournalClient{provider: provider}
}

type daprJournalClient struct {
	provider func() daprclient.Client
}

func (c *daprJournalClient) Append(ctx context.Context, req *AppendReq) (*AppendResp, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var resp AppendResp
	if err := c.invoke(ctx, "Append", raw, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *daprJournalClient) Query(ctx context.Context, req *QueryReq) (*QueryResp, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var resp QueryResp
	if err := c.invoke(ctx, "Query", raw, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *daprJournalClient) invoke(ctx context.Context, method string, payload []byte, reply any) error {
	if c.provider == nil {
		return errors.New("mcpjournal: no dapr client provider")
	}
	client := c.provider()
	if client == nil {
		return errors.New("mcpjournal: dapr client is not ready")
	}
	raw, err := client.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: ActorType,
		ActorID:   GlobalActorID,
		Method:    method,
		Data:      payload,
	})
	if err != nil {
		return err
	}
	if raw == nil || len(raw.Data) == 0 {
		return errors.New("mcpjournal: empty actor response")
	}
	return json.Unmarshal(raw.Data, reply)
}

// MemoryJournal is the in-process ledger used when Dapr is not configured (single-node `--dev`,
// unit tests, and any surface that only needs a local event view). It keeps exactly the same
// bounds, dedup and cursor semantics as the actor so callers cannot tell them apart.
type MemoryJournal struct {
	mu    sync.Mutex
	state persistedJournalState
	now   func() time.Time
}

// NewMemoryJournal returns an empty in-process ledger.
func NewMemoryJournal() *MemoryJournal {
	return &MemoryJournal{now: time.Now}
}

func (m *MemoryJournal) Append(_ context.Context, req *AppendReq) (*AppendResp, error) {
	if req == nil {
		return nil, errors.New("mcpjournal: append request is nil")
	}
	// Validate the whole batch before touching live state so a rejected request leaves entries,
	// dedup records and NextSeq exactly as they were (actor/memory parity).
	if err := validateAppendEntries(req.Entries); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().UTC()
	if m.state.JournalEpoch == "" {
		m.state.JournalEpoch = newEpoch()
	}
	if m.state.NextSeq == 0 {
		m.state.NextSeq = 1
	}
	if m.state.RecentDedup == nil {
		m.state.RecentDedup = make(map[string]uint64)
	}
	out := make([]Entry, 0, len(req.Entries))
	for _, candidate := range req.Entries {
		if seq, ok := m.state.RecentDedup[candidate.EventID]; ok {
			if entry, found := findEntry(m.state.Entries, seq); found {
				out = append(out, entry)
				continue
			}
			delete(m.state.RecentDedup, candidate.EventID)
		}
		ts := candidate.Timestamp
		if ts.IsZero() {
			ts = now
		}
		entry := Entry{
			Seq:       m.state.NextSeq,
			EventID:   candidate.EventID,
			Name:      candidate.Name,
			Namespace: candidate.Namespace,
			RunID:     candidate.RunID,
			NodeAddr:  candidate.NodeAddr,
			Timestamp: ts.UTC(),
			Data:      candidate.Data,
		}
		m.state.NextSeq++
		m.state.Entries = append(m.state.Entries, entry)
		m.state.RecentDedup[entry.EventID] = entry.Seq
		out = append(out, entry)
	}
	m.state.evict(now)
	return &AppendResp{
		Entries: out,
		// Same rule as the actor: the response cursor is the log tail, so an empty batch (or a batch
		// that only replayed duplicates) never indexes an empty result.
		Cursor:       EncodeCursor(m.state.JournalEpoch, m.state.NextSeq-1),
		JournalEpoch: m.state.JournalEpoch,
	}, nil
}

func (m *MemoryJournal) Query(_ context.Context, req *QueryReq) (*QueryResp, error) {
	if req == nil {
		req = &QueryReq{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.JournalEpoch == "" {
		m.state.JournalEpoch = newEpoch()
	}
	if m.state.NextSeq == 0 {
		m.state.NextSeq = 1
	}
	return queryEntries(&m.state, req, m.now().UTC())
}

// SetClock lets tests pin the memory journal's eviction clock.
func (m *MemoryJournal) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now != nil {
		m.now = now
	}
}
