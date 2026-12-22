package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
)

func writeNodeLogShard(t *testing.T, store blob.Store, runID, nodeAddr string, epoch uint64, events []runnerpkg.LogEvent) {
	t.Helper()
	var body bytes.Buffer
	for _, ev := range events {
		raw, err := json.Marshal(ev)
		require.NoError(t, err)
		body.Write(raw)
		body.WriteByte('\n')
	}
	_, err := store.Put(context.Background(), runnerpkg.NodeLogBlobKey(runID, nodeAddr, epoch), bytes.NewReader(body.Bytes()), "")
	require.NoError(t, err)
}

func verdictLogEvent(epoch uint64, round int, decision string, ts time.Time) runnerpkg.LogEvent {
	text, _ := json.Marshal(runnerpkg.QCRoundVerdictSummary{
		Round:        round,
		Decision:     decision,
		Summary:      decision + " summary",
		BlockerCount: 0,
		NitCount:     1,
		Issues: []runnerpkg.QCRoundVerdictIssueSummary{{
			ID: "qc-1", Criterion: "c", Code: "N", Severity: "suggestion", Message: "nit",
			Path: "internal/foo.go",
		}},
		Timestamp: ts,
	})
	return runnerpkg.LogEvent{
		Timestamp: ts, RunID: "run-1", NodeAddr: "worker.qc", Epoch: epoch,
		Kind: runnerpkg.QCVerdictSummaryKind, Text: string(text), SessionRole: "qc", Round: round,
	}
}

func TestProjectNodeQCVerdictsAcrossEpochsSortsAndDedups(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	ts := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	writeNodeLogShard(t, store, "run-1", "worker.qc", 1, []runnerpkg.LogEvent{
		{Timestamp: ts, RunID: "run-1", NodeAddr: "worker.qc", Epoch: 1, Kind: "assistant_message", Text: "hello"},
		verdictLogEvent(1, 2, "revise", ts.Add(2*time.Minute)),
		verdictLogEvent(1, 1, "pass", ts.Add(time.Minute)),
	})
	writeNodeLogShard(t, store, "run-1", "worker.qc", 2, []runnerpkg.LogEvent{
		verdictLogEvent(2, 1, "pass", ts.Add(3*time.Minute)),
		verdictLogEvent(2, 1, "pass", ts.Add(4*time.Minute)),
		{Timestamp: ts, RunID: "run-1", NodeAddr: "worker.qc", Epoch: 2, Kind: runnerpkg.QCVerdictSummaryKind, Text: "garbage"},
	})

	srv := &Server{cfg: Config{BlobStore: store}}
	verdicts := srv.projectNodeQCVerdictsForNode(ctx, "run-1", "worker.qc", "", nil, 2)
	require.Len(t, verdicts, 3)
	assert.Equal(t, []int{1, 2, 1}, []int{verdicts[0].Round, verdicts[1].Round, verdicts[2].Round})
	assert.Equal(t, "pass", verdicts[0].Decision)
	assert.Equal(t, "revise", verdicts[1].Decision)
	assert.Equal(t, "pass", verdicts[2].Decision)
}

func TestProjectNodeQCVerdictsOmitsWhenAbsentOrUnavailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	writeNodeLogShard(t, store, "run-old", "worker.old", 1, []runnerpkg.LogEvent{
		{Timestamp: time.Unix(0, 0).UTC(), RunID: "run-old", NodeAddr: "worker.old", Epoch: 1, Kind: "assistant_message", Text: "legacy"},
	})
	srv := &Server{cfg: Config{BlobStore: store}}
	assert.Empty(t, srv.projectNodeQCVerdictsForNode(ctx, "run-old", "worker.old", "", nil, 1), "legacy logs must omit qc_verdicts")
	assert.Empty(t, srv.projectNodeQCVerdictsForNode(ctx, "missing", "worker.missing", "", nil, 2))
	assert.Empty(t, (&Server{}).projectNodeQCVerdictsForNode(ctx, "run-old", "worker.old", "", nil, 1))
}

func qcPollCursor(t *testing.T, journal mcpserver.JournalPort) *string {
	t.Helper()
	baseline, err := journal.Query(context.Background(), &mcpjournal.QueryReq{})
	require.NoError(t, err)
	parts, err := mcpjournal.DecodeCursor(baseline.Cursor)
	require.NoError(t, err)
	cursor := mcpjournal.EncodeCursor(parts.Epoch, 0)
	return &cursor
}

func TestGetNodeDetailProjectsQCVerdictsFromPersistedShards(t *testing.T) {
	t.Parallel()
	store := newIssueBlobStore()
	ts := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	first := verdictLogEvent(1, 1, "pass", ts.Add(time.Minute))
	first.NodeAddr = "worker.a"
	second := verdictLogEvent(1, 2, "revise", ts.Add(2*time.Minute))
	second.NodeAddr = "worker.a"
	firstEpochTwo := verdictLogEvent(2, 1, "pass", ts.Add(3*time.Minute))
	firstEpochTwo.NodeAddr = "worker.a"
	writeNodeLogShard(t, store, "run-1", "worker.a", 1, []runnerpkg.LogEvent{
		{Timestamp: ts, RunID: "run-1", NodeAddr: "worker.a", Epoch: 1, Kind: "assistant_message", Text: "legacy frame"},
		second,
		first,
	})
	writeNodeLogShard(t, store, "run-1", "worker.a", 2, []runnerpkg.LogEvent{
		firstEpochTwo,
		firstEpochTwo,
	})

	backend := &issueBackend{
		runState:     issueWorkerRunState("task-1", 5, 2),
		nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("no legacy node actor")),
	}
	nib := &issueNibClient{task: &task.GetTaskResp{
		Found: true, Status: model.TaskStatusRunning, Generation: 5,
	}}
	srv := issueTestServer(t, backend, nib, store)

	resp := issueHTTP(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Contains(t, string(raw), `"qc_verdicts":[`)

	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(raw, &detail))
	require.Len(t, detail.QCVerdicts, 3)
	assert.Equal(t, []int{1, 2, 1}, []int{
		detail.QCVerdicts[0].Round, detail.QCVerdicts[1].Round, detail.QCVerdicts[2].Round,
	})
	assert.Equal(t, []string{"pass", "revise", "pass"}, []string{
		detail.QCVerdicts[0].Decision, detail.QCVerdicts[1].Decision, detail.QCVerdicts[2].Decision,
	})
	require.Len(t, detail.QCVerdicts[2].Issues, 1)
	assert.Equal(t, "internal/foo.go", detail.QCVerdicts[2].Issues[0].Path)
}

func TestGetNodeDetailOmitsQCVerdictsForLegacyAndBoardProjection(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	t.Run("legacy logs omit qc_verdicts", func(t *testing.T) {
		store := newIssueBlobStore()
		writeNodeLogShard(t, store, "run-1", "worker.a", 1, []runnerpkg.LogEvent{
			{Timestamp: ts, RunID: "run-1", NodeAddr: "worker.a", Epoch: 1, Kind: "assistant_message", Text: "legacy"},
		})
		backend := &issueBackend{
			runState:     issueWorkerRunState("task-1", 5, 1),
			nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("no legacy node actor")),
		}
		nib := &issueNibClient{task: &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 5,
		}}
		srv := issueTestServer(t, backend, nib, store)
		resp := issueHTTP(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.NotContains(t, string(raw), `"qc_verdicts"`)
	})

	t.Run("board projection skips verdicts", func(t *testing.T) {
		store := newIssueBlobStore()
		ev := verdictLogEvent(1, 1, "pass", ts)
		ev.NodeAddr = "worker.a"
		writeNodeLogShard(t, store, "run-1", "worker.a", 1, []runnerpkg.LogEvent{ev})
		backend := &issueBackend{
			runState:     issueWorkerRunState("task-1", 5, 1),
			nodeStateErr: errors.Join(run.ErrNodeNotFound, errors.New("no legacy node actor")),
		}
		nib := &issueNibClient{task: &task.GetTaskResp{
			Found: true, Status: model.TaskStatusRunning, Generation: 5,
		}}
		srv := issueTestServer(t, backend, nib, store)
		resp := issueHTTP(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.a?projection=board", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.NotContains(t, string(raw), `"qc_verdicts"`)
	})
}

func TestWSHubPublishesQCVerdictToEventIngestor(t *testing.T) {
	t.Parallel()
	fixedNow := func() time.Time { return time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC) }
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(fixedNow)
	ing := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{Journal: journal, Now: fixedNow})
	hub := NewWSHub(8)
	t.Cleanup(hub.Close)
	hub.SetOnQCVerdict(func(ctx context.Context, ev mcpserver.QCVerdictEventInput) {
		_ = ing.RecordQCVerdict(ctx, ev)
	})

	ev := verdictLogEvent(2, 3, "revise", time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC))
	payload, err := json.Marshal(ev)
	require.NoError(t, err)
	frame := WSEvent{
		Topic:     runnerpkg.EventsTopic,
		Type:      ev.Kind,
		RunID:     ev.RunID,
		NodeAddr:  ev.NodeAddr,
		Epoch:     ev.Epoch,
		Timestamp: ev.Timestamp,
		Payload:   payload,
	}
	hub.Publish(frame)
	hub.Publish(frame)

	cursor := qcPollCursor(t, journal)
	require.Eventually(t, func() bool {
		result, pollErr := ing.Poll(context.Background(), mcpserver.PollRequest{
			Name:      mcpserver.EventQCVerdict,
			Cursor:    cursor,
			MaxEvents: 10,
		})
		return pollErr == nil && len(result.Events) == 1
	}, 2*time.Second, 10*time.Millisecond)
}

func TestWSHubHandlePubSubEventIngestsQCVerdictIdempotently(t *testing.T) {
	t.Parallel()
	fixedNow := func() time.Time { return time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC) }
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(fixedNow)
	ing := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{Journal: journal, Now: fixedNow})
	hub := NewWSHub(8)
	t.Cleanup(hub.Close)
	hub.SetOnQCVerdict(func(ctx context.Context, ev mcpserver.QCVerdictEventInput) {
		_ = ing.RecordQCVerdict(ctx, ev)
	})

	ev := verdictLogEvent(2, 3, "revise", time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC))
	raw, err := json.Marshal(ev)
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		require.NoError(t, hub.HandlePubSubEvent(context.Background(), runnerpkg.EventsTopic, raw))
	}

	cursor := qcPollCursor(t, journal)
	var events []mcpserver.EventOccurrence
	require.Eventually(t, func() bool {
		result, pollErr := ing.Poll(context.Background(), mcpserver.PollRequest{
			Name:      mcpserver.EventQCVerdict,
			Cursor:    cursor,
			MaxEvents: 10,
		})
		if pollErr != nil || len(result.Events) != 1 {
			return false
		}
		events = result.Events
		return true
	}, 2*time.Second, 10*time.Millisecond)
	require.Len(t, events, 1)
	assert.Equal(t, mcpserver.EventQCVerdict, events[0].Name)
	assert.Equal(t, "evt_qcverdict_run-1_worker.qc_e2_r3", events[0].EventID)
	var data map[string]any
	require.NoError(t, json.Unmarshal(events[0].Data, &data))
	assert.Equal(t, "run-1", data["run_id"])
	assert.Equal(t, "worker.qc", data["node_addr"])
	assert.Equal(t, "revise", data["decision"])
	assert.Equal(t, float64(0), data["blocker_count"])
	assert.Equal(t, float64(1), data["nit_count"])
	assert.Equal(t, float64(2), data["epoch"])
	assert.Equal(t, float64(3), data["round"])
}
