package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	dapractor "github.com/dapr/go-sdk/actor"
	actorcfg "github.com/dapr/go-sdk/actor/config"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubDaprClient emulates the Dapr actor transport: the client stub is populated only through
// ImplActorClientStub, and every failure crosses the boundary as a bare message, which is exactly
// the shape that loses Go sentinel identity in production.
type stubDaprClient struct {
	daprclient.Client

	runState   *run.GetRunStateResp
	runTraps   []node.DecisionCard
	nodeStates map[string]*node.GetNodeStateResp

	interjectErr   error
	interjectResp  *node.EnqueueInterjectionResp
	interjectCalls []node.EnqueueInterjectionReq
}

func (c *stubDaprClient) ImplActorClientStub(stub dapractor.Client, _ ...actorcfg.Option) {
	switch s := stub.(type) {
	case *run.RunClientStub:
		s.GetRunState = func(context.Context, *run.GetRunStateReq) (*run.GetRunStateResp, error) {
			return c.runState, nil
		}
		s.ListDecisions = func(_ context.Context, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
			runID := ""
			if c.runState != nil {
				runID = c.runState.RunID
			}
			if req == nil || req.NodeAddr == "" {
				return &run.ListDecisionsResp{RunID: runID, Decisions: c.runTraps}, nil
			}
			scoped := make([]node.DecisionCard, 0, len(c.runTraps))
			for _, card := range c.runTraps {
				if card.NodeAddr == req.NodeAddr {
					scoped = append(scoped, card)
				}
			}
			return &run.ListDecisionsResp{RunID: runID, Decisions: scoped}, nil
		}
	case *node.ClientStub:
		s.GetState = func(_ context.Context, req *node.GetNodeStateReq) (*node.GetNodeStateResp, error) {
			if st, ok := c.nodeStates[s.ActorID]; ok {
				return st, nil
			}
			return nil, run.ErrNodeNotFound
		}
		s.EnqueueInterjection = func(_ context.Context, req *node.EnqueueInterjectionReq) (*node.EnqueueInterjectionResp, error) {
			c.interjectCalls = append(c.interjectCalls, *req)
			if c.interjectErr != nil {
				return nil, c.interjectErr
			}
			if c.interjectResp != nil {
				return c.interjectResp, nil
			}
			return &node.EnqueueInterjectionResp{ID: "int-1", Status: node.InterjectionStatusPending, Epoch: 2}, nil
		}
	}
}

// newTrapFixtureServer wires the REST API to the production daprBackend over stubDaprClient, so the
// board contract is exercised across the same translation layer that production uses.
func newTrapFixtureServer(t *testing.T, client *stubDaprClient, nodeAddr string, kind string, status node.NodeStatus) *httptest.Server {
	t.Helper()
	if client.runState == nil {
		client.runState = &run.GetRunStateResp{
			RunID:     "run-trap",
			Namespace: "default",
			Status:    run.RunStatusWaitingHuman,
			Nodes: []run.NodeRunSummary{
				{
					Address:          nodeAddr,
					CanonicalAddress: nodeAddr,
					Kind:             kind,
					Status:           status,
					CurrentEpoch:     2,
				},
			},
		}
	}
	srv, _, _ := newTestServer(t, func(cfg *server.Config) {
		cfg.Backend = server.NewDaprBackend(func() daprclient.Client { return client })
	})
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	return ts
}

func nodeActorID(t *testing.T, runID, nodeAddr string) string {
	t.Helper()
	id, err := node.EncodeNodeActorID(runID, nodeAddr)
	require.NoError(t, err)
	return id
}

// parkedTrap is a RunActor-owned gate, the storage the RunActor uses for merge hosts and for
// closed-PR workers: no NodeActor holds the card.
func parkedTrap(host, cardID string, kind node.DecisionCardKind) node.DecisionCard {
	return node.DecisionCard{
		CardID:   cardID,
		RunID:    "run-trap",
		NodeAddr: host,
		Kind:     kind,
		Status:   node.DecisionStatusPending,
		TrapName: "close_pr",
		Question: "The pull request was closed without merging. What now?",
		Options:  []string{"rework", "abort"},
		Epoch:    2,
	}
}

// QC-012: the node projection must include the RunActor-owned trap gate of that host, otherwise a
// merge host or a closed-PR worker renders as a finished node with no approval card.
func TestGetNodeProjectsRunOwnedTrapCard(t *testing.T) {
	client := &stubDaprClient{
		runTraps: []node.DecisionCard{
			parkedTrap("merge.m", "card-merge", node.DecisionKindTrapHuman),
			parkedTrap("worker.w1", "card-pr", node.DecisionKindTrapPRClosed),
			parkedTrap("worker.w2", "card-other", node.DecisionKindTrapPRClosed),
		},
		nodeStates: map[string]*node.GetNodeStateResp{},
	}
	ts := newTrapFixtureServer(t, client, "merge.m", "merge", node.StatusWaitingHuman)
	// A merge host has no initialized NodeActor: the actor exists with its default PENDING state and
	// no decision cards at all.
	client.nodeStates[nodeActorID(t, "run-trap", "merge.m")] = &node.GetNodeStateResp{
		RunID:        "run-trap",
		NodeAddr:     "merge.m",
		Status:       node.StatusPending,
		CurrentEpoch: 1,
	}

	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-trap/nodes/merge.m", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var detail struct {
		DecisionCards []node.DecisionCard `json:"decision_cards"`
	}
	require.NoError(t, json.Unmarshal(raw, &detail))
	require.Len(t, detail.DecisionCards, 1, "only the selected host's parked gate is projected: %s", string(raw))
	assert.Equal(t, "card-merge", detail.DecisionCards[0].CardID)
	assert.Equal(t, node.DecisionKindTrapHuman, detail.DecisionCards[0].Kind)

	// A worker whose closed-PR gate lives on the run is projected the same way.
	workerTS := newTrapFixtureServer(t, &stubDaprClient{runTraps: client.runTraps, nodeStates: map[string]*node.GetNodeStateResp{
		nodeActorID(t, "run-trap", "worker.w1"): {
			RunID:        "run-trap",
			NodeAddr:     "worker.w1",
			Status:       node.StatusSucceeded,
			CurrentEpoch: 2,
		},
	}}, "worker.w1", "worker", node.StatusSucceeded)

	resp, raw = doBoardRequest(t, workerTS, http.MethodGet, "/api/v1/runs/run-trap/nodes/worker.w1", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.NoError(t, json.Unmarshal(raw, &detail))
	require.Len(t, detail.DecisionCards, 1, string(raw))
	assert.Equal(t, "card-pr", detail.DecisionCards[0].CardID)
	assert.Equal(t, node.DecisionKindTrapPRClosed, detail.DecisionCards[0].Kind)
}

// QC-016: a parked RunActor-owned gate must refuse board messages on both POST routes with the
// readable trap-specific 409 and without mutating anything. The NodeActor in this fixture would
// happily accept the message (default PENDING state), which is the production hazard.
func TestPostBoardMessageRefusesRunOwnedTrapOnBothRoutes(t *testing.T) {
	cases := []struct {
		name   string
		host   string
		kind   string
		status node.NodeStatus
		cardID string
		card   node.DecisionCardKind
	}{
		{name: "merge trap_human", host: "merge.m", kind: "merge", status: node.StatusWaitingHuman, cardID: "card-merge", card: node.DecisionKindTrapHuman},
		{name: "worker closed PR", host: "worker.w1", kind: "worker", status: node.StatusSucceeded, cardID: "card-pr", card: node.DecisionKindTrapPRClosed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &stubDaprClient{
				runTraps:   []node.DecisionCard{parkedTrap(tc.host, tc.cardID, tc.card)},
				nodeStates: map[string]*node.GetNodeStateResp{},
			}
			ts := newTrapFixtureServer(t, client, tc.host, tc.kind, tc.status)
			// The node actor state defaults to PENDING with no cards: enqueue would accept it.
			client.nodeStates[nodeActorID(t, "run-trap", tc.host)] = &node.GetNodeStateResp{
				RunID:        "run-trap",
				NodeAddr:     tc.host,
				Status:       node.StatusPending,
				CurrentEpoch: 1,
			}

			for _, route := range []string{"messages", "diary-messages"} {
				client.interjectCalls = nil
				path := fmt.Sprintf("/api/v1/runs/run-trap/nodes/%s/%s", tc.host, route)
				resp, raw := doBoardRequest(t, ts, http.MethodPost, path, `{"message":"please continue"}`)
				require.Equal(t, http.StatusConflict, resp.StatusCode, "%s: %s", route, string(raw))
				assert.Contains(t, string(raw), tc.cardID, "%s must name the blocking card: %s", route, string(raw))
				assert.Contains(t, string(raw), string(tc.card), "%s must name the trap kind: %s", route, string(raw))
				assert.Contains(t, string(raw), node.ErrInvalidDecision.Error(), "%s must keep the decision refusal reason: %s", route, string(raw))
				assert.Empty(t, client.interjectCalls, "%s must not mutate node state", route)
			}
		})
	}
}

// QC-001: the production Dapr backend must reclassify transport-shaped actor refusals. Only the
// error text survives the gRPC boundary, so errors.Is can never succeed here.
func TestDaprBackendBoardRefusalsMapToConflict(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "terminal node", err: fmt.Errorf("%s: node status SUCCEEDED cannot accept a board message", node.ErrInvalidState.Error())},
		{name: "trap human", err: fmt.Errorf("%s: pending %s decision \"card-1\" must be resolved with SubmitDecision", node.ErrInvalidDecision.Error(), node.DecisionKindTrapHuman)},
		{name: "trap pr closed", err: fmt.Errorf("%s: pending %s decision \"card-2\" must be resolved with SubmitDecision", node.ErrInvalidDecision.Error(), node.DecisionKindTrapPRClosed)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &stubDaprClient{
				interjectErr: tc.err,
				nodeStates:   map[string]*node.GetNodeStateResp{},
			}
			ts := newTrapFixtureServer(t, client, "worker.a", "worker", node.StatusRunning)
			client.nodeStates[nodeActorID(t, "run-trap", "worker.a")] = &node.GetNodeStateResp{
				RunID:        "run-trap",
				NodeAddr:     "worker.a",
				Status:       node.StatusRunning,
				CurrentEpoch: 2,
			}

			for _, route := range []string{"messages", "diary-messages"} {
				path := fmt.Sprintf("/api/v1/runs/run-trap/nodes/worker.a/%s", route)
				resp, raw := doBoardRequest(t, ts, http.MethodPost, path, `{"message":"hi"}`)
				require.Equal(t, http.StatusConflict, resp.StatusCode, "%s: %s", route, string(raw))
				var body struct {
					Error string `json:"error"`
				}
				require.NoError(t, json.Unmarshal(raw, &body), string(raw))
				assert.Contains(t, body.Error, tc.err.Error(), "%s must surface the actor refusal reason", route)
				assert.NotContains(t, body.Error, tc.err.Error()+": "+tc.err.Error(), "%s must not duplicate the reason", route)
				require.Len(t, client.interjectCalls, 1, "%s must reach the node actor before refusing", route)
				client.interjectCalls = nil
			}
		})
	}
}

// QC-013: `tail_lines` accepts any positive count, so the window must never be sized from the
// request. A huge K against an empty or small archive answers 200 with the available records.
func TestGetNodeLogsHugeTailWindowDoesNotPreallocate(t *testing.T) {
	srv, backend, store := newBoardTestServer(t, run.RunStatusRunning, false)
	putBoardNode(backend, "worker.a", node.StatusRunning, 3)
	ctx := context.Background()

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	huge := strconv.Itoa(int(^uint(0) >> 1))

	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?tail_lines="+huge, "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Empty(t, raw, "an empty archive answers an empty body, not an allocation panic")
	assert.Empty(t, resp.Header.Get("X-Sofa-Logs-Truncated"))

	_, err := store.Put(ctx, daemon.NodeLogBlobKey("run-board", "worker.a", 2), strings.NewReader(`{"epoch":2,"n":1}`+"\n"), "")
	require.NoError(t, err)
	_, err = store.Put(ctx, daemon.NodeLogBlobKey("run-board", "worker.a", 3), strings.NewReader(`{"epoch":3,"n":1}`+"\n"), "")
	require.NoError(t, err)

	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?tail_lines="+huge, "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	lines := nonEmptyLines(string(raw))
	require.Len(t, lines, 2, string(raw))
	assert.JSONEq(t, `{"epoch":2,"n":1}`, lines[0])
	assert.JSONEq(t, `{"epoch":3,"n":1}`, lines[1])
	assert.Empty(t, resp.Header.Get("X-Sofa-Logs-Truncated"), "a window larger than the archive omits nothing")

	// A window that exactly fits the records still omits nothing.
	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?tail_lines=2", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Empty(t, resp.Header.Get("X-Sofa-Logs-Truncated"))
	assert.Len(t, nonEmptyLines(string(raw)), 2)
}

// QC-002: a supplied-but-empty window is invalid input, never the unwindowed path.
func TestGetNodeLogsRejectsSuppliedEmptyTailLines(t *testing.T) {
	srv, backend, _ := newBoardTestServer(t, run.RunStatusRunning, false)
	putBoardNode(backend, "worker.a", node.StatusRunning, 1)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	for _, query := range []string{"tail_lines=", "tail_lines=%20", "tail_lines=%09"} {
		resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?"+query, "")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "%s: %s", query, string(raw))
		assert.Contains(t, string(raw), "invalid tail_lines", "%s must explain the invalid window", query)
	}
}

// erroringStatStore hides the metadata of one shard while keeping its records readable, which is the
// case where a truncation probe must inspect the shard instead of guessing.
type erroringStatStore struct {
	blob.Store
	epoch uint64
}

func (p *erroringStatStore) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	if epoch, ok := parseLogShardEpoch(key); ok && epoch == p.epoch {
		return blob.ObjectMeta{}, errors.New("blob metadata backend unavailable")
	}
	return p.Store.Stat(ctx, key)
}

// QC-002: unknown metadata must not fabricate truncation. The header is set only when the older
// shard really holds a record.
func TestGetNodeLogsTailTruncationRequiresRealRecords(t *testing.T) {
	statErrEpoch := uint64(1)
	probe := &erroringStatStore{epoch: statErrEpoch}
	srv, backend, inner := newBoardTestServerWithStore(t, run.RunStatusRunning, false, func(s blob.Store) blob.Store {
		probe.Store = s
		return probe
	})
	putBoardNode(backend, "worker.a", node.StatusRunning, 2)
	ctx := context.Background()

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// Exact fit on epoch 2 while epoch 1's metadata is unreadable and the shard does not exist.
	_, err := inner.Put(ctx, daemon.NodeLogBlobKey("run-board", "worker.a", 2), strings.NewReader(`{"epoch":2,"n":1}`+"\n"+`{"epoch":2,"n":2}`+"\n"), "")
	require.NoError(t, err)

	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?tail_lines=2", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Empty(t, resp.Header.Get("X-Sofa-Logs-Truncated"), "an unreadable but absent older shard omits nothing: %s", string(raw))
	assert.Len(t, nonEmptyLines(string(raw)), 2)

	// The same metadata failure with a record-bearing older shard is a real truncation.
	_, err = inner.Put(ctx, daemon.NodeLogBlobKey("run-board", "worker.a", 1), strings.NewReader(`{"epoch":1,"n":1}`+"\n"), "")
	require.NoError(t, err)

	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a/logs?tail_lines=2", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, "true", resp.Header.Get("X-Sofa-Logs-Truncated"), string(raw))
	assert.Len(t, nonEmptyLines(string(raw)), 2)
}

// QC-014: the board refresh projection must not open the log archive; the full projection still
// carries the session runtime digest.
func TestGetNodeBoardProjectionSkipsLogArchive(t *testing.T) {
	probe := &boardStoreProbe{openGate: make(chan struct{})}
	srv, backend, inner := newBoardTestServerWithStore(t, run.RunStatusRunning, false, func(s blob.Store) blob.Store {
		probe.Store = s
		return probe
	})
	putBoardNode(backend, "worker.a", node.StatusRunning, 2)
	ctx := context.Background()
	shard := `{"epoch":2,"kind":"session_start","session_id":"sess-1","role":"worker"}` + "\n"
	_, err := inner.Put(ctx, daemon.NodeLogBlobKey("run-board", "worker.a", 2), strings.NewReader(shard), "")
	require.NoError(t, err)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a?projection=board", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Empty(t, probe.GetCalls(), "the board projection must not read log shards")

	resp, raw = doBoardRequest(t, ts, http.MethodGet, "/api/v1/runs/run-board/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Equal(t, []uint64{2}, probe.GetCalls(), "the full projection still reads the current epoch")
}
