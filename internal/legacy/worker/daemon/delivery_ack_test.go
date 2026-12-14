package daemon_test

import (
	"context"
	"errors"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/actor/registry"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"strings"
	"sync"
	"testing"
	"time"
)

const deliveryAckTestStepTimeout = 100 * time.Millisecond

type scriptedNodeReporter struct {
	mu        sync.Mutex
	reports   []daemon.NodeOutcomeReport
	attemptCh chan int
	reportFn  func(context.Context, int, daemon.NodeOutcomeReport) error
}

func (r *scriptedNodeReporter) ReportNodeOutcome(ctx context.Context, report daemon.NodeOutcomeReport) error {
	r.mu.Lock()
	attempt := len(r.reports)
	r.reports = append(r.reports, report)
	r.mu.Unlock()

	if r.attemptCh != nil {
		r.attemptCh <- attempt + 1
	}
	if r.reportFn != nil {
		return r.reportFn(ctx, attempt, report)
	}
	return nil
}

func (r *scriptedNodeReporter) Reports() []daemon.NodeOutcomeReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]daemon.NodeOutcomeReport, len(r.reports))
	copy(out, r.reports)
	return out
}

type scriptedMergeReporter struct {
	mu        sync.Mutex
	reports   []daemon.MergeOutcomeReport
	attemptCh chan int
	reportFn  func(context.Context, int, daemon.MergeOutcomeReport) error
}

func (r *scriptedMergeReporter) ReportCandidateResult(ctx context.Context, report daemon.MergeOutcomeReport) error {
	r.mu.Lock()
	attempt := len(r.reports)
	r.reports = append(r.reports, report)
	r.mu.Unlock()

	if r.attemptCh != nil {
		r.attemptCh <- attempt + 1
	}
	if r.reportFn != nil {
		return r.reportFn(ctx, attempt, report)
	}
	return nil
}

func (r *scriptedMergeReporter) Reports() []daemon.MergeOutcomeReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]daemon.MergeOutcomeReport, len(r.reports))
	copy(out, r.reports)
	return out
}

func waitForDeliveryAttempt(t *testing.T, attempts <-chan int, want int) {
	t.Helper()
	select {
	case got := <-attempts:
		require.Equal(t, want, got)
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for delivery attempt %d", want)
	}
}

func TestWorkerDaemon_NodeOutcomeRetriesUntilAckBeforeReleasingSlot(t *testing.T) {
	reg := &fakeRegistryClient{}
	nodeRep := &scriptedNodeReporter{attemptCh: make(chan int, 8)}
	var releaseCounts []int
	nodeRep.reportFn = func(ctx context.Context, attempt int, _ daemon.NodeOutcomeReport) error {
		_, hasDeadline := ctx.Deadline()
		assert.True(t, hasDeadline, "each delivery attempt must use a bounded step context")
		releaseCounts = append(releaseCounts, len(reg.Releases()))
		if attempt < 3 {
			return context.DeadlineExceeded
		}
		return nil
	}

	d, err := daemon.New(daemon.Options{
		ProcessID:                  "proc-delivery-node",
		AppID:                      "sofa-worker-proc-delivery-node",
		Registry:                   reg,
		NodeReporter:               nodeRep,
		OutcomeReportTimeout:       deliveryAckTestStepTimeout,
		OutcomeRetryInitialBackoff: time.Millisecond,
		OutcomeRetryMaxBackoff:     2 * time.Millisecond,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/node-delivery-a/step",
				CommitSHA:  strings.Repeat("a", 40),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))
	startResp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-delivery-node",
		LeaseID:   "lease-delivery-node",
		LeaseKey:  "run-delivery-node/worker.a/e1",
		RunID:     "run-delivery-node",
		NodeAddr:  "worker.a",
		Epoch:     1,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	for attempt := 1; attempt <= 3; attempt++ {
		waitForDeliveryAttempt(t, nodeRep.attemptCh, attempt)
	}
	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 4 && len(reg.Releases()) == 1
	}, 2*time.Second, 5*time.Millisecond)

	assert.Equal(t, []int{0, 0, 0, 0}, releaseCounts, "slot must stay occupied through every retryable attempt")
	reports := nodeRep.Reports()
	assert.Equal(t, nibexecutor.StatusSucceeded, reports[3].Outcome.Status)
	assert.Equal(t, strings.Repeat("a", 40), reports[3].Outcome.CommitSHA)
	assert.Equal(t, "lease-delivery-node", reg.Releases()[0].LeaseID)

	time.Sleep(20 * time.Millisecond)
	assert.Len(t, nodeRep.Reports(), 4)
	assert.Len(t, reg.Releases(), 1)
}

func TestWorkerDaemon_MergeOutcomeRetriesUntilAckBeforeReleasingSlot(t *testing.T) {
	reg := &fakeRegistryClient{}
	mergeRep := &scriptedMergeReporter{attemptCh: make(chan int, 8)}
	var releaseCounts []int
	mergeRep.reportFn = func(ctx context.Context, attempt int, _ daemon.MergeOutcomeReport) error {
		_, hasDeadline := ctx.Deadline()
		assert.True(t, hasDeadline, "each delivery attempt must use a bounded step context")
		releaseCounts = append(releaseCounts, len(reg.Releases()))
		if attempt < 2 {
			return errors.New("control plane temporarily unavailable")
		}
		return nil
	}

	d, err := daemon.New(daemon.Options{
		ProcessID:                  "proc-delivery-merge",
		AppID:                      "sofa-worker-proc-delivery-merge",
		Registry:                   reg,
		MergeReporter:              mergeRep,
		OutcomeReportTimeout:       deliveryAckTestStepTimeout,
		OutcomeRetryInitialBackoff: time.Millisecond,
		OutcomeRetryMaxBackoff:     2 * time.Millisecond,
		MergeExecutor: funcMergeExecutor(func(_ context.Context, _ daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			return daemon.MergeCandidateResult{
				Status:          nibexecutor.MergeStatusSucceeded,
				LatestTargetSHA: strings.Repeat("b", 40),
				MergedCommitSHA: strings.Repeat("b", 40),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))
	startResp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-delivery-merge",
		RequestID:       "mreq-delivery-merge",
		LeaseID:         "lease-delivery-merge",
		LeaseKey:        "merge/delivery/e1",
		RunID:           "run-delivery-merge",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-delivery-merge/worker.a",
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	for attempt := 1; attempt <= 2; attempt++ {
		waitForDeliveryAttempt(t, mergeRep.attemptCh, attempt)
	}
	require.Eventually(t, func() bool {
		return len(mergeRep.Reports()) == 3 && len(reg.Releases()) == 1
	}, 2*time.Second, 5*time.Millisecond)

	assert.Equal(t, []int{0, 0, 0}, releaseCounts, "slot must stay occupied through every retryable attempt")
	reports := mergeRep.Reports()
	assert.Equal(t, nibexecutor.MergeStatusSucceeded, reports[2].Result.Status)
	assert.Equal(t, strings.Repeat("b", 40), reports[2].Result.MergedCommitSHA)
	assert.Equal(t, "lease-delivery-merge", reg.Releases()[0].LeaseID)

	time.Sleep(20 * time.Millisecond)
	assert.Len(t, mergeRep.Reports(), 3)
	assert.Len(t, reg.Releases(), 1)
}

func TestWorkerDaemon_OutcomeRetryAbortsImmediatelyOnGenerationFence(t *testing.T) {
	reg := &fakeRegistryClient{}
	fenced := make(chan string, 1)
	reg.onHeartbeat = func(req registry.HeartbeatReq) registry.HeartbeatResp {
		if req.ProcessID == "proc-delivery-fence" {
			return registry.HeartbeatResp{Status: registry.StatusDead, FenceRequired: true}
		}
		return registry.HeartbeatResp{Status: registry.StatusHealthy}
	}

	nodeRep := &scriptedNodeReporter{attemptCh: make(chan int, 8)}
	nodeRep.reportFn = func(_ context.Context, _ int, _ daemon.NodeOutcomeReport) error {
		return context.DeadlineExceeded
	}

	d, err := daemon.New(daemon.Options{
		ProcessID:                  "proc-delivery-fence",
		AppID:                      "sofa-worker-proc-delivery-fence",
		Registry:                   reg,
		NodeReporter:               nodeRep,
		HeartbeatInterval:          5 * time.Millisecond,
		OutcomeReportTimeout:       deliveryAckTestStepTimeout,
		OutcomeRetryInitialBackoff: 25 * time.Millisecond,
		OutcomeRetryMaxBackoff:     25 * time.Millisecond,
		OnFence: func(_ context.Context, deadPID string) {
			fenced <- deadPID
		},
		NodeExecutor: funcNodeExecutor(func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))
	startResp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-delivery-fence",
		LeaseID:   "lease-delivery-fence",
		LeaseKey:  "run-delivery-fence/worker.a/e1",
		RunID:     "run-delivery-fence",
		NodeAddr:  "worker.a",
		Epoch:     1,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	waitForDeliveryAttempt(t, nodeRep.attemptCh, 1)
	require.NoError(t, d.Start(context.Background()))
	defer func() {
		require.NoError(t, d.Stop(context.Background()))
	}()

	select {
	case deadPID := <-fenced:
		assert.Equal(t, "proc-delivery-fence", deadPID)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for generation self-fence")
	}

	time.Sleep(75 * time.Millisecond)
	assert.Len(t, nodeRep.Reports(), 1, "fenced generation must not send another stale outcome")
	assert.Empty(t, reg.Releases(), "fenced generation must not release a lease owned by control-plane recovery")
}

func TestWorkerDaemon_OutcomeRetryRespectsDaemonShutdown(t *testing.T) {
	reg := &fakeRegistryClient{}
	mergeRep := &scriptedMergeReporter{attemptCh: make(chan int, 8)}
	mergeRep.reportFn = func(_ context.Context, _ int, _ daemon.MergeOutcomeReport) error {
		return errors.New("control plane unavailable")
	}

	d, err := daemon.New(daemon.Options{
		ProcessID:                  "proc-delivery-stop",
		AppID:                      "sofa-worker-proc-delivery-stop",
		Registry:                   reg,
		MergeReporter:              mergeRep,
		OutcomeReportTimeout:       deliveryAckTestStepTimeout,
		OutcomeRetryInitialBackoff: time.Second,
		OutcomeRetryMaxBackoff:     time.Second,
		MergeExecutor: funcMergeExecutor(func(_ context.Context, _ daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			return daemon.MergeCandidateResult{Status: nibexecutor.MergeStatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))
	startResp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-delivery-stop",
		RequestID:       "mreq-delivery-stop",
		LeaseID:         "lease-delivery-stop",
		LeaseKey:        "merge/delivery-stop/e1",
		RunID:           "run-delivery-stop",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-delivery-stop/worker.a",
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	waitForDeliveryAttempt(t, mergeRep.attemptCh, 1)
	stopStarted := time.Now()
	require.NoError(t, d.Stop(context.Background()))
	stopElapsed := time.Since(stopStarted)

	assert.Less(t, stopElapsed, 500*time.Millisecond, "shutdown must interrupt the pending backoff wait")
	assert.Len(t, mergeRep.Reports(), 1)
	assert.Empty(t, reg.Releases())
	assert.Zero(t, d.ActiveTaskCount())

	time.Sleep(30 * time.Millisecond)
	assert.Len(t, mergeRep.Reports(), 1)
	assert.Empty(t, reg.Releases())
}
