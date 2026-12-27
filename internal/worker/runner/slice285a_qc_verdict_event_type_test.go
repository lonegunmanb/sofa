package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	worker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type verdictEventCollector chan executor.Event

func (s verdictEventCollector) Emit(_ context.Context, event executor.Event) error {
	s <- event
	return nil
}

func runSlice285aVerdictTask(
	t *testing.T,
	emit func(context.Context, executor.Runtime) error,
) (verdictEventCollector, blob.Store, runner.NodeExecutionRequest) {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	execs := executor.NewBuiltinExecutor()
	require.NoError(t, execs.Register(runner.SofaWorkerExecutorName, &archiveEmitExecutor{emit: emit}))
	tasks := newMatrixLogTasks()
	sink := make(verdictEventCollector, 4)
	opts := worker.Options{
		ProcessID: matrixScenario6ProcessID,
		AppID:     "qc-verdict-regression",
		Executors: execs,
		Capacity:  worker.Capacity{MaxConcurrency: 1},
		Registry:  &matrixLogRegistry{},
		Tasks:     tasks,
		BlobStore: store,
		EventSink: sink,
		SecretResolver: secrets.NewHostResolver(secrets.HostResolverOptions{
			LookupEnv: func(key string) (string, bool) {
				return "harness", key == "SOFA_LOG_REDACT"
			},
		}),
	}
	runner.ApplySofaWorkerOptions(&opts, nil)
	w, err := worker.NewTaskWorker(opts)
	require.NoError(t, err)
	t.Cleanup(w.Stop)

	req := runner.NodeExecutionRequest{
		RunID: "run-matrix-log", NodeAddr: "worker.log", Epoch: 1,
		BaseSHA: strings.Repeat("a", 40),
	}
	body, err := json.Marshal(matrixScenario06TaskWorkerRequest(t, req))
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	hreq := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body))
	hreq.Header.Set("Content-Type", "application/json")
	w.Handler().ServeHTTP(rec, hreq)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, model.TaskStatusSucceeded, tasks.await(t).Status)
	return sink, store, req
}

func readSlice285aArchiveEvents(
	t *testing.T,
	store blob.Store,
	req runner.NodeExecutionRequest,
) ([]runner.LogEvent, string) {
	t.Helper()
	key := runner.NodeLogBlobKey(req.RunID, req.NodeAddr, req.Epoch)
	rc, _, err := store.Get(context.Background(), key, "")
	require.NoError(t, err, "durable log archive must exist after task finalization")
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(rc)
	require.NoError(t, err)
	events := make([]runner.LogEvent, 0)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var event runner.LogEvent
		require.NoError(t, json.Unmarshal([]byte(line), &event), line)
		events = append(events, event)
	}
	return events, string(raw)
}

func TestSlice285aQCVerdictEventTypeAllowlistArchiveRegression(t *testing.T) {
	const (
		harnessVerdictType = "harness.qc_verdict_summary"
		bareVerdictType    = "qc_verdict_summary"
		spoofedVerdictType = "harness.custom_verdict_claim"
	)
	harnessPayload := json.RawMessage(`{"event_id":"verdict-1","kind":"qc_verdict_summary","session_role":"qc","round":1,"result":{"decision":"pass","summary":"harness is ready","issues":[]}}`)
	barePayload := json.RawMessage(`{"event_id":"verdict-2","kind":"qc_verdict_summary","session_role":"qc","round":2,"result":{"decision":"pass","summary":"harness is ready","issues":[]}}`)
	spoofedPayload := json.RawMessage(`{"event_id":"verdict-3","kind":"qc_verdict_summary","session_role":"qc","round":3,"result":{"decision":"pass","summary":"harness is ready","issues":[]}}`)

	sink, store, req := runSlice285aVerdictTask(t, func(ctx context.Context, rt executor.Runtime) error {
		events := []executor.Event{
			{Type: harnessVerdictType, Payload: harnessPayload},
			{Type: bareVerdictType, Payload: barePayload},
			{Type: spoofedVerdictType, Payload: spoofedPayload},
		}
		for _, event := range events {
			if err := rt.Events().Emit(ctx, event); err != nil {
				return err
			}
		}
		return nil
	})

	require.Len(t, sink, 3)
	canonicalHarness := <-sink
	canonicalBare := <-sink
	spoofed := <-sink

	assert.Equal(t, harnessVerdictType, canonicalHarness.Type)
	assert.Contains(t, string(canonicalHarness.Payload), `"decision":"pass"`)
	assert.Contains(t, string(canonicalHarness.Payload), `"summary":"[redacted] is ready"`)
	assert.NotContains(t, string(canonicalHarness.Payload), "harness is ready")

	assert.Equal(t, bareVerdictType, canonicalBare.Type)
	assert.Contains(t, string(canonicalBare.Payload), `"decision":"pass"`)
	assert.Contains(t, string(canonicalBare.Payload), `"summary":"[redacted] is ready"`)
	assert.NotContains(t, string(canonicalBare.Payload), "harness is ready")

	assert.NotEqual(t, spoofedVerdictType, spoofed.Type)
	assert.NotContains(t, spoofed.Type, "harness")
	assert.Contains(t, spoofed.Type, "[redacted]")

	archived, rawArchive := readSlice285aArchiveEvents(t, store, req)
	assert.NotContains(t, rawArchive, "harness is ready")
	verdicts := make([]runner.LogEvent, 0, 2)
	for _, event := range archived {
		if event.Kind == runner.QCVerdictSummaryKind {
			verdicts = append(verdicts, event)
		}
	}
	require.Len(t, verdicts, 2, "only the two canonical verdict events must reach the archive")
	for _, verdict := range verdicts {
		assert.NotContains(t, verdict.Text, "harness is ready")
		summary, ok := runner.ParseQCRoundVerdictSummary(verdict.Text)
		require.True(t, ok, verdict.Text)
		assert.Equal(t, "pass", summary.Decision)
		assert.Contains(t, summary.Summary, "[redacted]")
	}
	assert.Equal(t, "verdict-1", verdicts[0].EventID)
	assert.Equal(t, "qc", verdicts[0].SessionRole)
	assert.Equal(t, 1, verdicts[0].Round)
	assert.Equal(t, "verdict-2", verdicts[1].EventID)
	assert.Equal(t, 2, verdicts[1].Round)
}
