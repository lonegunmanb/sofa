package daemon_test

import (
	"context"
	"encoding/json"
	"fmt"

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

// TestNodeLogPipeline_ReasoningSubQuotaPreservesToolLogs proves a high-volume reasoning stream
// cannot consume the 16 MiB primary log pool: 4 KiB coalescing keeps event volume bounded, the
// 4 MiB reasoning sub-quota caps reasoning bytes, and every interleaved/trailing tool and
// assistant event lands in the archive with zero main-pool log_truncated markers.
func TestNodeLogPipeline_ReasoningSubQuotaPreservesToolLogs(t *testing.T) {
	events, _ := runReasoningSubQuotaNode(t,
		"run-reasoning-subquota", "worker.reasoning-subquota", strings.Repeat("r", 550))

	assertReasoningSubQuotaArchive(t, events)
}

func TestNodeLogPipeline_ReasoningEscapedSubQuotaPreservesToolLogs(t *testing.T) {
	events, raw := runReasoningSubQuotaNode(t,
		"run-reasoning-escaped", "worker.reasoning-escaped", strings.Repeat("<", 550))

	assertReasoningSubQuotaArchive(t, events)

	var (
		encodedReasoningBytes int64
		reasoningEvents       int
		warnings              int
	)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev daemon.LogEvent
		require.NoError(t, json.Unmarshal([]byte(line), &ev))
		switch {
		case ev.Kind == "assistant_reasoning_delta":
			reasoningEvents++
			encodedReasoningBytes += int64(len(line) + 1)
		case ev.Kind == "session_warning" && strings.HasPrefix(ev.Text, "reasoning_log_truncated:"):
			warnings++
			encodedReasoningBytes += int64(len(line) + 1)
		}
	}
	assert.Greater(t, reasoningEvents, 0, "the escaped stream must retain its bounded reasoning prefix")
	assert.LessOrEqual(t, reasoningEvents, 1100, "the escaped stream must still be coalesced")
	assert.Equal(t, 1, warnings, "the escaped stream must emit exactly one truncation warning")
	assert.LessOrEqual(t, encodedReasoningBytes, daemon.DefaultMaxLogBufferBytes/4,
		"escaped JSONL framing and the warning must stay inside the 4 MiB reasoning sub-quota")
}

func TestNodeLogPipeline_ReasoningPreservesUsageAcrossCoalescingAndExhaustion(t *testing.T) {
	const (
		runID    = "run-reasoning-usage"
		nodeAddr = "worker.reasoning-usage"
		epoch    = uint64(8)
	)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	reasoningEvent := func(eventID, text, usageID string) harnessruntime.Event {
		return harnessruntime.Event{
			EventID:     eventID,
			Kind:        harnessruntime.EventAssistantReasoningDelta,
			MessageID:   "reasoning-usage-message",
			Text:        text,
			Usage:       &harnessruntime.TokenUsage{APICallID: usageID, InputTokens: 10, OutputTokens: 2},
			SessionRole: "worker",
			Round:       3,
			SessionID:   "session-reasoning-usage",
			Model:       "model-reasoning-usage",
		}
	}
	opts := daemon.Options{
		MaxLogBufferBytes: 64 * 1024,
		LogMetadataBytes:  daemon.DefaultLogMetadataBytes,
		LogFlushInterval:  time.Hour,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			require.NotNil(t, env.OnEvent)
			env.OnEvent(reasoningEvent("usage-0", "hello ", "0"))
			env.OnEvent(reasoningEvent("usage-1", "world", "1"))
			env.OnEvent(reasoningEvent("usage-empty", "", "empty"))
			env.OnEvent(reasoningEvent("usage-2", strings.Repeat("z", 20*1024), "2"))
			env.OnEvent(reasoningEvent("usage-3", "dropped-after-exhaustion", "3"))
			env.OnEvent(reasoningEvent("usage-4", "also-dropped", "4"))
			env.OnEvent(harnessruntime.Event{
				EventID: "tool-start-after-usage", Kind: harnessruntime.EventToolExecutionStart,
				ToolCallID: "call-usage", ToolName: "shell",
				SessionRole: "worker", Round: 3, SessionID: "session-reasoning-usage",
			})
			env.OnEvent(harnessruntime.Event{
				EventID: "tool-output-after-usage", Kind: harnessruntime.EventToolShellOutput,
				ToolCallID: "call-usage", Text: "ok",
				SessionRole: "worker", Round: 3, SessionID: "session-reasoning-usage",
			})
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-reasoning-usage/step1",
				CommitSHA:  strings.Repeat("b", 40),
			}, nil
		}),
	}
	nodeRep := startNodeForLogTest(t, store, opts, daemon.StartNodeRequest{
		ProcessID: "proc-reasoning-usage",
		LeaseID:   "lease-reasoning-usage",
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})
	waitForNodeReports(t, nodeRep, 1)
	events := decodeArchivedEvents(t, readArchivedLog(t, store, runID, nodeAddr, epoch))

	var (
		usageIDs      []string
		reasoningText int64
		warnings      int
		truncations   int
		toolStarts    int
		shellOutputs  int
		emptyAfter    int
	)
	for _, ev := range events {
		switch {
		case ev.Kind == "log_truncated":
			truncations++
		case ev.Kind == "session_warning" && strings.HasPrefix(ev.Text, "reasoning_log_truncated:"):
			warnings++
		case ev.Kind == "assistant_reasoning_delta":
			reasoningText += int64(len(ev.Text))
			if ev.Usage != nil {
				usageIDs = append(usageIDs, ev.Usage.APICallID)
				assert.Equal(t, "worker", ev.SessionRole)
				assert.Equal(t, 3, ev.Round)
				assert.Equal(t, "session-reasoning-usage", ev.SessionID)
				assert.Equal(t, "model-reasoning-usage", ev.Model)
				if ev.Usage.APICallID == "3" || ev.Usage.APICallID == "4" {
					emptyAfter++
					assert.Empty(t, ev.Text, "post-exhaustion usage records must not bypass the reasoning text cap")
				}
			}
		case ev.Kind == "tool_execution_start":
			toolStarts++
		case ev.Kind == "tool_shell_output":
			shellOutputs++
		}
	}
	assert.Zero(t, truncations, "the scaled reasoning sub-quota must keep the primary pool untruncated")
	assert.Equal(t, 1, warnings, "the truncated reasoning stream must warn exactly once")
	assert.LessOrEqual(t, reasoningText, int64(64*1024/4), "reasoning text must respect the scaled sub-quota")
	assert.Equal(t, []string{"0", "1", "empty", "2", "3", "4"}, usageIDs,
		"every usage record must survive coalescing, empty text, and exhaustion in order")
	assert.Equal(t, 2, emptyAfter, "usage-only records after exhaustion must keep empty text")
	assert.Equal(t, 1, toolStarts, "tool logs must still survive after reasoning exhaustion")
	assert.Equal(t, 1, shellOutputs, "shell output must still survive after reasoning exhaustion")
}

func TestNodeLogPipeline_ReasoningUsageOverflowPreservesNearCapToolOutput(t *testing.T) {
	const (
		runID       = "run-reasoning-usage-tools"
		nodeAddr    = "worker.reasoning-usage-tools"
		epoch       = uint64(9)
		primaryMax  = int64(64 * 1024)
		shellLength = 47 * 1024
	)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	reasoning := func(eventID, text, usageID string) harnessruntime.Event {
		ev := harnessruntime.Event{
			EventID:     eventID,
			Kind:        harnessruntime.EventAssistantReasoningDelta,
			MessageID:   "reasoning-usage-tools-msg",
			Text:        text,
			SessionRole: "worker",
			Round:       3,
			SessionID:   "session-reasoning-usage-tools",
			Model:       "model-reasoning-usage-tools",
		}
		if usageID != "" {
			ev.Usage = &harnessruntime.TokenUsage{APICallID: usageID, InputTokens: 10, OutputTokens: 2}
		}
		return ev
	}
	toolEvent := func(eventID string, kind harnessruntime.EventKind, toolName string, text string) harnessruntime.Event {
		return harnessruntime.Event{
			EventID:     eventID,
			Kind:        kind,
			ToolCallID:  "call-near-cap",
			ToolName:    toolName,
			Text:        text,
			SessionRole: "worker",
			Round:       3,
			SessionID:   "session-reasoning-usage-tools",
			Model:       "model-reasoning-usage-tools",
		}
	}

	opts := daemon.Options{
		MaxLogBufferBytes: primaryMax,
		LogMetadataBytes:  daemon.DefaultLogMetadataBytes,
		LogFlushInterval:  time.Hour,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			require.NotNil(t, env.OnEvent)
			for i := 0; i < 9; i++ {
				usageID := ""
				if i == 0 {
					usageID = "0"
				}
				env.OnEvent(reasoning(fmt.Sprintf("reason-%d", i), strings.Repeat("r", 2000), usageID))
			}
			for i := 1; i <= 5; i++ {
				env.OnEvent(reasoning(fmt.Sprintf("usage-%d", i), "", fmt.Sprintf("%d", i)))
			}
			env.OnEvent(toolEvent("tool-start-near-cap", harnessruntime.EventToolExecutionStart, "shell", ""))
			env.OnEvent(toolEvent("tool-output-near-cap", harnessruntime.EventToolShellOutput, "", strings.Repeat("o", shellLength)))
			env.OnEvent(toolEvent("tool-complete-near-cap", harnessruntime.EventToolExecutionComplete, "shell", ""))
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-reasoning-usage-tools/step1",
				CommitSHA:  strings.Repeat("c", 40),
			}, nil
		}),
	}
	nodeRep := startNodeForLogTest(t, store, opts, daemon.StartNodeRequest{
		ProcessID: "proc-reasoning-usage-tools",
		LeaseID:   "lease-reasoning-usage-tools",
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})
	waitForNodeReports(t, nodeRep, 1)
	events := decodeArchivedEvents(t, readArchivedLog(t, store, runID, nodeAddr, epoch))

	var (
		usageIDs     []string
		warnings     int
		truncations  int
		shellOutputs int
		shellText    string
	)
	for _, ev := range events {
		switch {
		case ev.Kind == "log_truncated":
			truncations++
		case ev.Kind == "session_warning" && strings.HasPrefix(ev.Text, "reasoning_log_truncated:"):
			warnings++
		case ev.Kind == "assistant_reasoning_delta" && ev.Usage != nil:
			usageIDs = append(usageIDs, ev.Usage.APICallID)
		case ev.Kind == "tool_shell_output":
			shellOutputs++
			shellText = ev.Text
		}
	}
	assert.Zero(t, truncations, "reasoning usage overflow must not displace tool output inside the 75% primary reserve")
	assert.Equal(t, 1, warnings, "exactly one reasoning truncation warning must be archived")
	assert.Equal(t, []string{"0", "1", "2", "3", "4", "5"}, usageIDs,
		"every usage record must survive across primary reasoning headroom and metadata overflow")
	assert.Equal(t, 1, shellOutputs, "the near-cap shell output must be retained")
	assert.Len(t, shellText, shellLength)
}

func TestNodeLogPipeline_ReasoningCoalescedRejectionPreservesFirstUsage(t *testing.T) {
	const (
		runID          = "run-reasoning-reject"
		nodeAddr       = "worker.reasoning-reject"
		processID      = "proc-reasoning-reject"
		epoch          = uint64(10)
		primaryMax     = int64(64 * 1024)
		metadataBytes  = int64(1024)
		remainingBytes = int64(500)
	)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	fixedTS := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC).UnixNano()
	meta := logArchiveMeta{runID: runID, nodeAddr: nodeAddr, processID: processID, epoch: epoch}

	opts := daemon.Options{
		MaxLogBufferBytes: primaryMax,
		LogMetadataBytes:  metadataBytes,
		LogFlushInterval:  time.Hour,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			filler := harnessruntime.Event{
				EventID:           "filler",
				Kind:              harnessruntime.EventAssistantMessageDelta,
				SessionRole:       "worker",
				Round:             1,
				TimestampUnixNano: fixedTS,
			}
			filler.Text = testTextForDaemonLogLine(t, meta, filler, "assistant_message_delta", primaryMax-remainingBytes)
			env.OnEvent(filler)
			env.OnEvent(harnessruntime.Event{
				EventID:           "usage-short",
				Kind:              harnessruntime.EventAssistantReasoningDelta,
				MessageID:         "reasoning-reject-msg",
				Text:              "short",
				Usage:             &harnessruntime.TokenUsage{APICallID: "0", InputTokens: 10, OutputTokens: 2},
				SessionRole:       "worker",
				Round:             2,
				SessionID:         "session-reasoning-reject",
				Model:             "model-reasoning-reject",
				TimestampUnixNano: fixedTS,
			})
			env.OnEvent(harnessruntime.Event{
				EventID:           "plain-large",
				Kind:              harnessruntime.EventAssistantReasoningDelta,
				MessageID:         "reasoning-reject-msg",
				Text:              strings.Repeat("p", 4*1024),
				SessionRole:       "worker",
				Round:             2,
				SessionID:         "session-reasoning-reject",
				Model:             "model-reasoning-reject",
				TimestampUnixNano: fixedTS,
			})
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-reasoning-reject/step1",
				CommitSHA:  strings.Repeat("d", 40),
			}, nil
		}),
	}
	nodeRep := startNodeForLogTest(t, store, opts, daemon.StartNodeRequest{
		ProcessID: processID,
		LeaseID:   "lease-reasoning-reject",
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})
	waitForNodeReports(t, nodeRep, 1)
	raw := readArchivedLog(t, store, runID, nodeAddr, epoch)
	events := decodeArchivedEvents(t, raw)

	usageIndex, markerIndex := -1, -1
	var usageIDs []string
	for i, ev := range events {
		if ev.Kind == "assistant_reasoning_delta" && ev.Usage != nil {
			usageIndex = i
			usageIDs = append(usageIDs, ev.Usage.APICallID)
			assert.Equal(t, "usage-short", ev.EventID)
			assert.Equal(t, "session-reasoning-reject", ev.SessionID)
			assert.Equal(t, "model-reasoning-reject", ev.Model)
			assert.Empty(t, ev.Text, "the recovered usage record must not reintroduce rejected text")
		}
		if ev.Kind == "log_truncated" && markerIndex == -1 {
			markerIndex = i
		}
	}
	assert.Equal(t, []string{"0"}, usageIDs, "the first delta's usage must survive spool-cap rejection")
	require.NotEqual(t, -1, markerIndex, "rejecting the coalesced text must still leave Issue #22 markers")
	assert.Less(t, usageIndex, markerIndex, "the usage record must be archived before the truncation marker")
	assert.LessOrEqual(t, int64(len(raw)), primaryMax+metadataBytes+4*1024,
		"recovered usage and markers must stay within the Issue #22 hard caps")
}

func TestNodeLogPipeline_ReasoningAttributionChangeKeeps75PercentToolOutput(t *testing.T) {
	const (
		runID        = "run-qc005"
		nodeAddr     = "n"
		processID    = "p"
		epoch        = uint64(11)
		workerTarget = int64(4_193_914)
		shellTarget  = int64(12_582_912)
		reasoningCap = int64(daemon.DefaultMaxLogBufferBytes / 4)
	)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	fixedTS := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC).UnixNano()
	meta := logArchiveMeta{runID: runID, nodeAddr: nodeAddr, processID: processID, epoch: epoch}

	var shellText string
	opts := daemon.Options{
		MaxLogBufferBytes: daemon.DefaultMaxLogBufferBytes,
		LogMetadataBytes:  daemon.DefaultLogMetadataBytes,
		LogFlushInterval:  time.Hour,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			worker := harnessruntime.Event{
				EventID:           "worker-chunk",
				Kind:              harnessruntime.EventAssistantReasoningDelta,
				MessageID:         "worker-msg",
				SessionRole:       "worker",
				Round:             1,
				SessionID:         "w",
				Model:             "m",
				TimestampUnixNano: fixedTS,
			}
			worker.Text = testTextForDaemonLogLine(t, meta, worker, "assistant_reasoning_delta", workerTarget)
			env.OnEvent(worker)
			env.OnEvent(harnessruntime.Event{
				EventID:           "qc-delta",
				Kind:              harnessruntime.EventAssistantReasoningDelta,
				MessageID:         "qc-msg",
				Text:              strings.Repeat("q", 32),
				SessionRole:       "qc",
				Round:             2,
				SessionID:         "123e4567-e89b-12d3-a456-426614174000",
				Model:             "deepseek-v4.1-flash-1214",
				TimestampUnixNano: fixedTS,
			})
			env.OnEvent(harnessruntime.Event{
				EventID:           "tool-start-exact",
				Kind:              harnessruntime.EventToolExecutionStart,
				ToolCallID:        "call-exact",
				ToolName:          "shell",
				SessionRole:       "worker",
				Round:             2,
				SessionID:         "w2",
				Model:             "m",
				TimestampUnixNano: fixedTS,
			})
			shell := harnessruntime.Event{
				EventID:           "tool-output-exact",
				Kind:              harnessruntime.EventToolShellOutput,
				ToolCallID:        "call-exact",
				SessionRole:       "worker",
				Round:             2,
				SessionID:         "w2",
				Model:             "m",
				TimestampUnixNano: fixedTS,
			}
			shell.Text = testTextForDaemonLogLine(t, meta, shell, "tool_shell_output", shellTarget)
			shellText = shell.Text
			env.OnEvent(shell)
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-qc005/step1",
				CommitSHA:  strings.Repeat("e", 40),
			}, nil
		}),
	}
	nodeRep := startNodeForLogTest(t, store, opts, daemon.StartNodeRequest{
		ProcessID: processID,
		LeaseID:   "lease-qc005",
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})
	waitForNodeReports(t, nodeRep, 1)
	raw := readArchivedLog(t, store, runID, nodeAddr, epoch)
	events := decodeArchivedEvents(t, raw)

	var (
		warnings      int
		truncations   int
		shellOutputs  int
		encodedReason int64
	)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev daemon.LogEvent
		require.NoError(t, json.Unmarshal([]byte(line), &ev))
		if ev.Kind == "assistant_reasoning_delta" ||
			(ev.Kind == "session_warning" && strings.HasPrefix(ev.Text, "reasoning_log_truncated:")) {
			encodedReason += int64(len(line) + 1)
		}
	}
	for _, ev := range events {
		switch {
		case ev.Kind == "log_truncated":
			truncations++
		case ev.Kind == "session_warning" && strings.HasPrefix(ev.Text, "reasoning_log_truncated:"):
			warnings++
		case ev.Kind == "tool_shell_output":
			shellOutputs++
			assert.Equal(t, shellText, ev.Text, "the exact 75% tool output must be retained")
		}
	}
	assert.Zero(t, truncations, "short-to-long attribution must not push tool output out of the reserved 12 MiB")
	assert.Equal(t, 1, warnings, "exactly one reasoning truncation warning must be archived")
	assert.Equal(t, 1, shellOutputs, "the exact-capacity tool output must survive")
	assert.LessOrEqual(t, encodedReason, reasoningCap,
		"reasoning text plus its attributed warning must fit inside the 4 MiB sub-quota")
}

type logArchiveMeta struct {
	runID     string
	nodeAddr  string
	processID string
	epoch     uint64
}

func testTextForDaemonLogLine(t *testing.T, meta logArchiveMeta, ev harnessruntime.Event, kind string, target int64) string {
	t.Helper()
	ev.Text = ""
	emptySize := expectedDaemonLogLineLen(t, meta, ev, kind)
	probe := ev
	probe.Text = "x"
	overhead := expectedDaemonLogLineLen(t, meta, probe, kind) - emptySize - 1
	n := target - emptySize - overhead
	require.Greater(t, n, int64(0), "target line length %d is too small", target)
	return strings.Repeat("w", int(n))
}

func expectedDaemonLogLineLen(t *testing.T, meta logArchiveMeta, ev harnessruntime.Event, kind string) int64 {
	t.Helper()
	ts := time.Now().UTC()
	if ev.TimestampUnixNano > 0 {
		ts = time.Unix(0, ev.TimestampUnixNano).UTC()
	}
	line, err := json.Marshal(daemon.LogEvent{
		Timestamp:   ts,
		RunID:       meta.runID,
		NodeAddr:    meta.nodeAddr,
		Epoch:       meta.epoch,
		ProcessID:   meta.processID,
		EventID:     ev.EventID,
		Kind:        kind,
		ToolCallID:  ev.ToolCallID,
		ToolName:    ev.ToolName,
		Text:        ev.Text,
		Error:       ev.ErrorMessage,
		Usage:       ev.Usage,
		SessionRole: ev.SessionRole,
		Round:       ev.Round,
		SessionID:   ev.SessionID,
		Model:       ev.Model,
	})
	require.NoError(t, err)
	return int64(len(line) + 1)
}

func runReasoningSubQuotaNode(t *testing.T, runID, nodeAddr, reasoningText string) ([]daemon.LogEvent, []byte) {
	t.Helper()
	const (
		epoch          = uint64(7)
		cycles         = 100
		deltasPerCycle = 400
	)
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	shellText := strings.Repeat("o", 4*1024)
	messageText := strings.Repeat("m", 2*1024)
	opts := daemon.Options{
		MaxLogBufferBytes: daemon.DefaultMaxLogBufferBytes,
		LogMetadataBytes:  daemon.DefaultLogMetadataBytes,
		LogFlushInterval:  time.Hour,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			for cycle := 0; cycle < cycles; cycle++ {
				for i := 0; i < deltasPerCycle; i++ {
					env.OnEvent(harnessruntime.Event{
						EventID:     fmt.Sprintf("reason-%d-%d", cycle, i),
						Kind:        harnessruntime.EventAssistantReasoningDelta,
						MessageID:   "reasoning-message-1",
						Text:        reasoningText,
						SessionRole: "worker",
						Round:       1,
						SessionID:   "session-reasoning-1",
					})
				}
				env.OnEvent(harnessruntime.Event{
					EventID:     fmt.Sprintf("tool-start-%d", cycle),
					Kind:        harnessruntime.EventToolExecutionStart,
					ToolCallID:  fmt.Sprintf("call-%d", cycle),
					ToolName:    "shell",
					SessionRole: "worker",
					Round:       1,
					SessionID:   "session-reasoning-1",
				})
				env.OnEvent(harnessruntime.Event{
					EventID:     fmt.Sprintf("tool-output-%d", cycle),
					Kind:        harnessruntime.EventToolShellOutput,
					ToolCallID:  fmt.Sprintf("call-%d", cycle),
					Text:        shellText,
					SessionRole: "worker",
					Round:       1,
					SessionID:   "session-reasoning-1",
				})
				env.OnEvent(harnessruntime.Event{
					EventID:     fmt.Sprintf("tool-complete-%d", cycle),
					Kind:        harnessruntime.EventToolExecutionComplete,
					ToolCallID:  fmt.Sprintf("call-%d", cycle),
					ToolName:    "shell",
					SessionRole: "worker",
					Round:       1,
					SessionID:   "session-reasoning-1",
				})
				env.OnEvent(harnessruntime.Event{
					EventID:     fmt.Sprintf("assistant-message-%d", cycle),
					Kind:        harnessruntime.EventAssistantMessage,
					Text:        messageText,
					SessionRole: "worker",
					Round:       1,
					SessionID:   "session-reasoning-1",
				})
			}
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-reasoning-subquota/step1",
				CommitSHA:  strings.Repeat("a", 40),
			}, nil
		}),
	}
	nodeRep := startNodeForLogTest(t, store, opts, daemon.StartNodeRequest{
		ProcessID: "proc-" + runID,
		LeaseID:   "lease-" + runID,
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})

	waitForNodeReports(t, nodeRep, 1)
	raw := readArchivedLog(t, store, runID, nodeAddr, epoch)
	return decodeArchivedEvents(t, raw), raw
}

func assertReasoningSubQuotaArchive(t *testing.T, events []daemon.LogEvent) {
	t.Helper()
	const (
		cycles        = 100
		maxEvents     = 1100
		maxReasoningB = int64(4 * 1024 * 1024)
	)
	var (
		reasoningEvents int
		reasoningBytes  int64
		warnings        int
		truncations     int
		toolStarts      int
		shellOutputs    int
		toolCompletes   int
		assistantMsgs   int
		lastAssistantID string
	)
	for _, ev := range events {
		switch {
		case ev.Kind == "log_truncated":
			truncations++
		case ev.Kind == "assistant_reasoning_delta":
			reasoningEvents++
			reasoningBytes += int64(len(ev.Text))
		case ev.Kind == "session_warning" && strings.HasPrefix(ev.Text, "reasoning_log_truncated:"):
			warnings++
		case ev.Kind == "tool_execution_start":
			toolStarts++
		case ev.Kind == "tool_shell_output":
			shellOutputs++
		case ev.Kind == "tool_execution_complete":
			toolCompletes++
		case ev.Kind == "assistant_message":
			assistantMsgs++
			lastAssistantID = ev.EventID
		}
	}

	assert.Zero(t, truncations, "the 4 MiB reasoning sub-quota must keep the 16 MiB primary pool untruncated")
	assert.LessOrEqual(t, reasoningEvents, maxEvents, "4 KiB coalescing must compress 40k reasoning deltas")
	assert.LessOrEqual(t, reasoningBytes, maxReasoningB, "reasoning text must stay within the 4 MiB sub-quota")
	assert.Equal(t, 1, warnings, "exactly one reasoning_log_truncated warning must be archived")
	assert.Equal(t, cycles, toolStarts, "every tool start must survive")
	assert.Equal(t, cycles, shellOutputs, "every shell output must survive")
	assert.Equal(t, cycles, toolCompletes, "every tool completion must survive")
	assert.Equal(t, cycles, assistantMsgs, "every assistant message must survive")
	assert.Equal(t, fmt.Sprintf("assistant-message-%d", cycles-1), lastAssistantID,
		"trailing assistant message must survive")
}
