package daemon_test

import (
	"context"
	"encoding/json"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// putCountingBlobStore records how many archive uploads the log pipeline performed while delegating
// every other operation to the real local store.
type putCountingBlobStore struct {
	blob.Store
	mu   sync.Mutex
	puts int
}

func (s *putCountingBlobStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	s.mu.Lock()
	s.puts++
	s.mu.Unlock()
	return s.Store.Put(ctx, key, r, expectedSHA256)
}

func (s *putCountingBlobStore) PutCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.puts
}

func startNodeForLogTest(t *testing.T, store blob.Store, opts daemon.Options, req daemon.StartNodeRequest) *fakeNodeReporter {
	t.Helper()
	nodeRep := &fakeNodeReporter{}
	opts.ProcessID = req.ProcessID
	opts.AppID = "sofa-worker-" + req.ProcessID
	opts.MaxConcurrency = registry.DefaultWorkerMaxConcurrency
	opts.Arch = "linux/amd64"
	opts.Registry = &fakeRegistryClient{}
	opts.PubSub = &fakePubSub{}
	opts.BlobStore = store
	opts.NodeReporter = nodeRep
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = 10 * time.Second
	}
	d, err := daemon.New(opts)
	require.NoError(t, err)
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", req)
	require.NoError(t, err)
	return nodeRep
}

func readArchivedLog(t *testing.T, store blob.Store, runID, nodeAddr string, epoch uint64) []byte {
	t.Helper()
	logKey := daemon.NodeLogBlobKey(runID, nodeAddr, epoch)
	require.Eventually(t, func() bool {
		_, statErr := store.Stat(context.Background(), logKey)
		return statErr == nil
	}, 5*time.Second, 15*time.Millisecond, "node completion must flush the JSONL archive")
	rc, _, err := store.Get(context.Background(), logKey, "")
	require.NoError(t, err)
	raw, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	return raw
}

func decodeArchivedEvents(t *testing.T, raw []byte) []daemon.LogEvent {
	t.Helper()
	var events []daemon.LogEvent
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev daemon.LogEvent
		require.NoError(t, json.Unmarshal([]byte(line), &ev), "archived line must stay valid JSON: %q", line)
		events = append(events, ev)
	}
	return events
}

// TestNodeLogPipeline_PersistsStructuralEventsPastCap proves the byte cap never suppresses the
// runtime metadata (usage, rounds, gatekeeper results, final summaries) the Node Inspector needs.
func TestNodeLogPipeline_PersistsStructuralEventsPastCap(t *testing.T) {
	const (
		maxBytes        = int64(2048)
		metadataBytes   = int64(8 * 1024)
		runID           = "run-cap"
		nodeAddr        = "worker.cap"
		epoch           = uint64(4)
		deltaTextSize   = 512
		deltaEventCount = 20
	)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	deltaText := strings.Repeat("x", deltaTextSize)
	opts := daemon.Options{
		MaxLogBufferBytes: maxBytes,
		LogMetadataBytes:  metadataBytes,
		// Effectively disable periodic flushes for this test; the checkpoint flush plus the final
		// FlushAndClose are the interesting uploads.
		LogFlushInterval: time.Hour,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			require.NotNil(t, env.OnEvent)
			for i := 0; i < deltaEventCount; i++ {
				env.OnEvent(harnessruntime.Event{
					EventID:     "ev-delta-" + string(rune('a'+i)),
					Kind:        harnessruntime.EventAssistantMessageDelta,
					Text:        deltaText,
					SessionRole: "worker",
					Round:       1,
					SessionID:   "sess-work-1",
				})
			}
			env.OnEvent(harnessruntime.Event{
				EventID:     "ev-usage-worker",
				Kind:        harnessruntime.EventAssistantUsage,
				SessionRole: "worker",
				Round:       2,
				SessionID:   "sess-work-2",
				Usage: &harnessruntime.TokenUsage{
					InputTokens:      100,
					OutputTokens:     20,
					ReasoningTokens:  5,
					CacheReadTokens:  3,
					CacheWriteTokens: 1,
				},
			})
			env.OnEvent(harnessruntime.Event{
				EventID:     "ev-usage-qc",
				Kind:        harnessruntime.EventAssistantUsage,
				SessionRole: "qc",
				Round:       3,
				SessionID:   "sess-qc-3",
				Usage: &harnessruntime.TokenUsage{
					InputTokens:     50,
					OutputTokens:    7,
					ReasoningTokens: 2,
				},
			})
			env.OnEvent(harnessruntime.Event{
				EventID:     "ev-gatekeeper-result",
				Kind:        harnessruntime.EventGatekeeperResult,
				Text:        "all checks passed",
				SessionRole: "gatekeeper",
				Round:       1,
			})
			env.OnEvent(harnessruntime.Event{
				EventID:     "ev-final-summary",
				Kind:        harnessruntime.EventToolExecutionComplete,
				ToolName:    "sofa_checkpoint",
				Text:        "final summary: delivered",
				SessionRole: "worker",
				Round:       2,
				SessionID:   "sess-work-2",
			})
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-cap/step1",
				CommitSHA:  strings.Repeat("d", 40),
			}, nil
		}),
	}
	nodeRep := startNodeForLogTest(t, store, opts, daemon.StartNodeRequest{
		ProcessID: "proc-cap",
		LeaseID:   "lease-cap",
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})

	waitForNodeReports(t, nodeRep, 1)
	raw := readArchivedLog(t, store, runID, nodeAddr, epoch)
	events := decodeArchivedEvents(t, raw)

	var (
		workerUsage, qcUsage *daemon.LogEvent
		gatekeeperResult     *daemon.LogEvent
		finalSummary         *daemon.LogEvent
		truncatedMarker      *daemon.LogEvent
		deltas               int
	)
	for i := range events {
		ev := &events[i]
		switch {
		case ev.Kind == "log_truncated":
			truncatedMarker = ev
		case ev.Kind == "assistant_message_delta":
			deltas++
		case ev.Kind == "assistant_usage" && ev.SessionRole == "worker":
			workerUsage = ev
		case ev.Kind == "assistant_usage" && ev.SessionRole == "qc":
			qcUsage = ev
		case ev.Kind == "gatekeeper_result":
			gatekeeperResult = ev
		case ev.Kind == "tool_execution_complete" && ev.ToolName == "sofa_checkpoint":
			finalSummary = ev
		}
	}

	require.NotNil(t, truncatedMarker, "suppression must be explicit in the archive")
	assert.Contains(t, truncatedMarker.Text, "truncated")

	require.NotNil(t, workerUsage, "worker usage must survive the primary cap")
	assert.Equal(t, 2, workerUsage.Round)
	require.NotNil(t, workerUsage.Usage)
	assert.EqualValues(t, 100, workerUsage.Usage.InputTokens)

	require.NotNil(t, qcUsage, "QC round usage must survive the primary cap")
	assert.Equal(t, 3, qcUsage.Round)
	require.NotNil(t, qcUsage.Usage)
	assert.EqualValues(t, 50, qcUsage.Usage.InputTokens)

	require.NotNil(t, gatekeeperResult, "gatekeeper phase results must survive the primary cap")
	require.NotNil(t, finalSummary, "the final checkpoint summary must survive the primary cap")

	assert.Less(t, deltas, deltaEventCount, "streaming deltas must be suppressed once the cap is reached")
	assert.Greater(t, int64(len(raw)), maxBytes, "the archive should carry bytes beyond the primary cap")

	const markerOverhead = int64(4 * 1024)
	assert.LessOrEqual(t, int64(len(raw)), maxBytes+metadataBytes+markerOverhead,
		"total archive growth must stay bounded by the primary cap plus the metadata allowance")
}

// TestNodeLogPipeline_FlushesOnPhaseAndRoundTransitions proves role/round transitions upload the
// spool before the task finishes, independently of `sofa_checkpoint` and the periodic ticker.
func TestNodeLogPipeline_FlushesOnPhaseAndRoundTransitions(t *testing.T) {
	const (
		runID    = "run-transition"
		nodeAddr = "worker.transition"
		epoch    = uint64(2)
	)
	base, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &putCountingBlobStore{Store: base}

	emitted1 := make(chan struct{})
	emitted2 := make(chan struct{})
	emitted3 := make(chan struct{})
	step1 := make(chan struct{})
	step2 := make(chan struct{})
	step3 := make(chan struct{})

	opts := daemon.Options{
		MaxLogBufferBytes: daemon.DefaultMaxLogBufferBytes,
		LogFlushInterval:  time.Hour,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			env.OnEvent(harnessruntime.Event{
				EventID:     "ev-worker-1",
				Kind:        harnessruntime.EventAssistantMessageDelta,
				Text:        "worker start",
				SessionRole: "worker",
				Round:       1,
			})
			close(emitted1)
			<-step1
			env.OnEvent(harnessruntime.Event{
				EventID:     "ev-gatekeeper-start",
				Kind:        harnessruntime.EventGatekeeperStart,
				Text:        "run unit",
				SessionRole: "gatekeeper",
				Round:       1,
			})
			close(emitted2)
			<-step2
			env.OnEvent(harnessruntime.Event{
				EventID:     "ev-worker-round-2",
				Kind:        harnessruntime.EventAssistantUsage,
				SessionRole: "worker",
				Round:       2,
				Usage:       &harnessruntime.TokenUsage{InputTokens: 5},
			})
			close(emitted3)
			<-step3
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-transition/step1",
				CommitSHA:  strings.Repeat("e", 40),
			}, nil
		}),
	}
	nodeRep := startNodeForLogTest(t, store, opts, daemon.StartNodeRequest{
		ProcessID: "proc-transition",
		LeaseID:   "lease-transition",
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})

	<-emitted1
	assert.Equal(t, 0, store.PutCount(), "no upload may happen before a transition or checkpoint")

	close(step1)
	<-emitted2
	assert.Equal(t, 1, store.PutCount(), "worker->gatekeeper must trigger exactly one upload")

	close(step2)
	<-emitted3
	assert.Equal(t, 2, store.PutCount(), "a round change must trigger exactly one upload")

	close(step3)
	waitForNodeReports(t, nodeRep, 1)
	readArchivedLog(t, store, runID, nodeAddr, epoch)
	require.Eventually(t, func() bool { return store.PutCount() >= 3 }, 5*time.Second, 15*time.Millisecond,
		"FlushAndClose must still upload the final spool")
}

// TestNodeLogPipeline_FlushesPeriodicallyWhileDirty proves a long-running QC round is archived
// incrementally without waiting for a checkpoint or task completion.
func TestNodeLogPipeline_FlushesPeriodicallyWhileDirty(t *testing.T) {
	const (
		runID    = "run-periodic"
		nodeAddr = "worker.periodic"
		epoch    = uint64(1)
	)
	base, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &putCountingBlobStore{Store: base}

	emitted1 := make(chan struct{})
	emitted2 := make(chan struct{})
	step1 := make(chan struct{})
	step2 := make(chan struct{})

	opts := daemon.Options{
		MaxLogBufferBytes: daemon.DefaultMaxLogBufferBytes,
		LogFlushInterval:  20 * time.Millisecond,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			env.OnEvent(harnessruntime.Event{
				EventID:     "ev-periodic-1",
				Kind:        harnessruntime.EventAssistantMessageDelta,
				Text:        "first delta",
				SessionRole: "qc",
				Round:       1,
			})
			close(emitted1)
			<-step1
			env.OnEvent(harnessruntime.Event{
				EventID:     "ev-periodic-2",
				Kind:        harnessruntime.EventAssistantMessageDelta,
				Text:        "second delta",
				SessionRole: "qc",
				Round:       1,
			})
			close(emitted2)
			<-step2
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-periodic/step1",
				CommitSHA:  strings.Repeat("f", 40),
			}, nil
		}),
	}
	nodeRep := startNodeForLogTest(t, store, opts, daemon.StartNodeRequest{
		ProcessID: "proc-periodic",
		LeaseID:   "lease-periodic",
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})

	<-emitted1
	require.Eventually(t, func() bool { return store.PutCount() >= 1 }, 3*time.Second, 10*time.Millisecond,
		"a dirty spool must upload on the periodic interval")

	close(step1)
	<-emitted2
	require.Eventually(t, func() bool { return store.PutCount() >= 2 }, 3*time.Second, 10*time.Millisecond,
		"subsequent dirty bytes must upload on the next tick")

	close(step2)
	waitForNodeReports(t, nodeRep, 1)
	readArchivedLog(t, store, runID, nodeAddr, epoch)
}
