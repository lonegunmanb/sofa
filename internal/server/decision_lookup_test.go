package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// decisionLookupBackend models a purged/unknown run: GetRunState reports ErrRunNotFound while
// GetNodeState rejects an empty canonical address exactly like node.EncodeNodeActorID does.
type decisionLookupBackend struct {
	Backend

	mu             sync.Mutex
	nodeStateCalls int
}

func (b *decisionLookupBackend) GetRunState(context.Context, string) (*run.GetRunStateResp, error) {
	return nil, run.ErrRunNotFound
}

func (b *decisionLookupBackend) GetNodeState(_ context.Context, _, nodeAddr string) (*node.GetNodeStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nodeStateCalls++
	if strings.TrimSpace(nodeAddr) == "" {
		return nil, errors.New("node: invalid node actor id: canonical_node_addr is required")
	}
	return nil, run.ErrNodeNotFound
}

func (b *decisionLookupBackend) reads() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.nodeStateCalls
}

func TestGetDecisionUnknownRunReturns404WithoutNodeRead(t *testing.T) {
	backend := &decisionLookupBackend{}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", APIToken: sidecarTestToken, Backend: backend})
	require.NoError(t, err)
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)

	resp := sidecarRequest(t, ts, http.MethodGet, "/api/v1/decisions/card-1?run=missing-run", "")
	defer func() { _ = resp.Body.Close() }()

	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, 0, backend.reads())
}
