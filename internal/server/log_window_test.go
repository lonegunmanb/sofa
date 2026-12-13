package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/stretchr/testify/require"
)

// --- 116 QC-011: MCP and REST log tails stream instead of materialising whole shards ---------

// TestNodeLogTailStreamsLargeShardsWithoutBufferingThem seeds one shard far larger than the
// returned window and proves every adapter (explicit epoch, cross-epoch window, REST tail) keeps
// only the newest records: materialising the shard would allocate at least its full size and blow
// the bound below.
func TestNodeLogTailStreamsLargeShardsWithoutBufferingThem(t *testing.T) {
	srv, backend, store := newBoardTestServer(t, run.RunStatusRunning, false)
	putBoardNode(backend, "worker.a", node.StatusRunning, 1)
	ctx := context.Background()

	const (
		recordCount = 280000
		recordBytes = 120
	)
	record := strings.Repeat("x", recordBytes-1) + "\n"
	newest := strings.TrimSuffix(record, "\n")
	shardSize := recordCount * recordBytes
	_, err := store.Put(ctx, daemon.NodeLogBlobKey("run-board", "worker.a", 1),
		strings.NewReader(strings.Repeat(record, recordCount)), "")
	require.NoError(t, err)

	boundedWindow := func(t *testing.T, call func()) {
		t.Helper()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		call()
		runtime.ReadMemStats(&after)
		allocated := after.TotalAlloc - before.TotalAlloc
		t.Logf("allocated %d bytes tailing a %d-byte shard (bound %d)", allocated, shardSize, shardSize/4)
		require.Less(t, allocated, uint64(shardSize/4),
			"a log tail must retain the window, not the shard: allocated %d bytes for a %d-byte shard",
			allocated, shardSize)
	}

	// Both MCP epoch modes share the one streaming window.
	for _, tc := range []struct {
		name  string
		epoch uint64
	}{
		{name: "explicit_epoch_branch", epoch: 1},
		{name: "cross_epoch_window_branch", epoch: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var page *mcpserver.NodeLogsPage
			boundedWindow(t, func() {
				var pageErr error
				page, pageErr = srv.MCPNodeLogs(ctx, mcpserver.NodeLogsQuery{
					RunID:     "run-board",
					NodeAddr:  "worker.a",
					Epoch:     tc.epoch,
					TailLines: 200,
				})
				require.NoError(t, pageErr)
			})
			require.NotNil(t, page)
			require.Len(t, page.Lines, 200, "the window must hold exactly the newest 200 records")
			require.True(t, page.Truncated)
			require.Equal(t, newest, page.Lines[len(page.Lines)-1])
		})
	}

	// REST tail_lines parity: same window, same truncation header.
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	var resp *http.Response
	var raw []byte
	boundedWindow(t, func() {
		resp, raw = doBoardRequest(t, ts, http.MethodGet,
			"/api/v1/runs/run-board/nodes/worker.a/logs?tail_lines=200", "")
	})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Equal(t, "true", resp.Header.Get("X-Sofa-Logs-Truncated"))
	lines := nonEmptyLines(string(raw))
	require.Len(t, lines, 200)
	require.Equal(t, newest, lines[len(lines)-1])
}
