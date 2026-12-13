package daemon_test

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/nib/blob"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

// newPauseNodeTestDaemon builds a daemon whose node executor is the supplied fake.
func newPauseNodeTestDaemon(t *testing.T, execute funcNodeExecutor) (*daemon.WorkerDaemon, *fakeService, *fakeNodeReporter) {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	reporter := &fakeNodeReporter{}
	d, err := daemon.New(daemon.Options{
		ProcessID:    "proc-pause",
		AppID:        "sofa-worker-proc-pause",
		Registry:     &fakeRegistryClient{},
		BlobStore:    store,
		NodeReporter: reporter,
		NodeExecutor: execute,
	})
	require.NoError(t, err)
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))
	return d, svc, reporter
}

func startPausedTestNode(t *testing.T, svc *fakeService, runID, nodeAddr string, epoch uint64) {
	t.Helper()
	resp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-pause",
		LeaseID:   "lease-" + runID,
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     epoch,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
}

// TestWorkerDaemon_PauseNodeSetsFlagWithoutCancelling proves pause_node flips the per-task flag
// while the task context (and therefore the running container) stays alive.
func TestWorkerDaemon_PauseNodeSetsFlagWithoutCancelling(t *testing.T) {
	started := make(chan func() bool, 1)
	contextAlive := make(chan bool, 1)
	pauseOutcome := nibexecutor.NodeOutcome{Status: nibexecutor.StatusPaused}

	_, svc, reporter := newPauseNodeTestDaemon(t, funcNodeExecutor(func(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		if env.PauseRequested == nil {
			started <- nil
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: "pause_requested not wired"}, nil
		}
		started <- env.PauseRequested
		for range 3000 {
			if env.PauseRequested() {
				contextAlive <- ctx.Err() == nil
				return pauseOutcome, nil
			}
			select {
			case <-ctx.Done():
				contextAlive <- false
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: ctx.Err().Error()}, ctx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
		contextAlive <- false
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: "pause flag never observed"}, nil
	}))

	startPausedTestNode(t, svc, "run-pause", "worker.pause", 1)

	pauseFn := <-started
	require.NotNil(t, pauseFn, "runNodeTask must wire pauseRequested.Load into NodeExecutionRequest")
	require.False(t, pauseFn(), "a freshly started task must not be paused")

	resp, err := invokeFakeHandler[daemon.PauseNodeRequest, daemon.PauseNodeResponse](t, svc, "pause_node", daemon.PauseNodeRequest{
		RunID:    "run-pause",
		NodeAddr: "worker.pause",
		Epoch:    1,
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)

	require.Eventually(t, func() bool {
		return len(reporter.Reports()) == 1
	}, 2*time.Second, 10*time.Millisecond, "the paused outcome must be reported")
	report := reporter.Reports()[0]
	assert.Equal(t, nibexecutor.StatusPaused, report.Outcome.Status)
	assert.False(t, report.Aborted)
	assert.True(t, <-contextAlive, "pause_node must not cancel the task context")
}

// TestWorkerDaemon_PauseNodeUnknownTaskIsNotAnError proves an unknown (or already finished) task is
// reported as not accepted instead of failing the RPC.
func TestWorkerDaemon_PauseNodeUnknownTaskIsNotAnError(t *testing.T) {
	_, svc, _ := newPauseNodeTestDaemon(t, funcNodeExecutor(func(context.Context, daemon.NodeExecutionRequest, daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}))

	resp, err := invokeFakeHandler[daemon.PauseNodeRequest, daemon.PauseNodeResponse](t, svc, "pause_node", daemon.PauseNodeRequest{
		RunID:    "run-missing",
		NodeAddr: "worker.missing",
		Epoch:    7,
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
}

// TestWorkerDaemon_PauseNodeIsEpochFenced proves a pause aimed at a stale epoch neither matches the
// live task nor flips its flag.
func TestWorkerDaemon_PauseNodeIsEpochFenced(t *testing.T) {
	started := make(chan func() bool, 1)
	release := make(chan struct{})

	_, svc, reporter := newPauseNodeTestDaemon(t, funcNodeExecutor(func(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		started <- env.PauseRequested
		select {
		case <-release:
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		case <-ctx.Done():
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: ctx.Err().Error()}, ctx.Err()
		}
	}))

	startPausedTestNode(t, svc, "run-fence", "worker.fence", 2)
	pauseFn := <-started
	require.NotNil(t, pauseFn)
	require.False(t, pauseFn())

	resp, err := invokeFakeHandler[daemon.PauseNodeRequest, daemon.PauseNodeResponse](t, svc, "pause_node", daemon.PauseNodeRequest{
		RunID:    "run-fence",
		NodeAddr: "worker.fence",
		Epoch:    1,
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	time.Sleep(50 * time.Millisecond)
	assert.False(t, pauseFn(), "a stale epoch pause must not set the live task flag")

	close(release)
	require.Eventually(t, func() bool {
		return len(reporter.Reports()) == 1
	}, 2*time.Second, 10*time.Millisecond, "the task must finish before the test returns")
}

// TestWorkerDaemon_PauseNodeIsIdempotent proves repeated cooperative pause requests keep being
// accepted while the task is alive, without duplicating or cancelling anything.
func TestWorkerDaemon_PauseNodeIsIdempotent(t *testing.T) {
	started := make(chan func() bool, 1)
	release := make(chan struct{})

	_, svc, reporter := newPauseNodeTestDaemon(t, funcNodeExecutor(func(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		started <- env.PauseRequested
		select {
		case <-release:
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		case <-ctx.Done():
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: ctx.Err().Error()}, ctx.Err()
		}
	}))

	startPausedTestNode(t, svc, "run-idem", "worker.idem", 3)
	pauseFn := <-started
	require.NotNil(t, pauseFn)

	for range 2 {
		resp, err := invokeFakeHandler[daemon.PauseNodeRequest, daemon.PauseNodeResponse](t, svc, "pause_node", daemon.PauseNodeRequest{
			RunID:    "run-idem",
			NodeAddr: "worker.idem",
			Epoch:    3,
		})
		require.NoError(t, err)
		assert.True(t, resp.Accepted)
	}
	assert.True(t, pauseFn())

	close(release)
	require.Eventually(t, func() bool {
		return len(reporter.Reports()) == 1
	}, 2*time.Second, 10*time.Millisecond, "the task must finish before the test returns")
}

// TestWorkerDaemon_PauseNodeValidatesPayload proves the handler mirrors abort_node payload checks.
func TestWorkerDaemon_PauseNodeValidatesPayload(t *testing.T) {
	_, svc, _ := newPauseNodeTestDaemon(t, funcNodeExecutor(func(context.Context, daemon.NodeExecutionRequest, daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
		return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
	}))

	handler, ok := svc.handlers["pause_node"]
	require.True(t, ok, "pause_node route must be registered")

	_, err := handler(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pause_node payload is required")

	_, err = invokeFakeHandler[daemon.PauseNodeRequest, daemon.PauseNodeResponse](t, svc, "pause_node", daemon.PauseNodeRequest{
		NodeAddr: "worker.b",
		Epoch:    1,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "run_id, node_addr, and epoch > 0 are required")

	_, err = invokeFakeHandler[daemon.PauseNodeRequest, daemon.PauseNodeResponse](t, svc, "pause_node", daemon.PauseNodeRequest{
		RunID:    "run-1",
		NodeAddr: "worker.b",
		Epoch:    0,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "run_id, node_addr, and epoch > 0 are required")
}
