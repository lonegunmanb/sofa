package minimaldomain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
)

// workerDaemon is the example's local canonical worker daemon adapter. It owns the in-process
// start/abort/pause task lifecycle and executes the injected NodeExecutor without the removed
// legacy worker stack.
type workerDaemon struct {
	mu        sync.Mutex
	processID string
	appID     string
	store     blob.Store
	executor  *miniExecutor
	reporter  runner.NodeResultReporter
	nodeActor *nodeActor
	tasks     map[string]*miniTask
	wg        sync.WaitGroup
	stopped   bool
}

type miniTask struct {
	cancel         context.CancelFunc
	aborted        atomic.Bool
	pauseRequested atomic.Bool
}

func newMiniWorkerDaemon(
	store *blob.LocalStore,
	executor *miniExecutor,
	nodeActor *nodeActor,
	processID string,
	appID string,
) (*workerDaemon, error) {
	if store == nil || executor == nil || nodeActor == nil {
		return nil, errors.New("minimal domain: worker daemon dependencies are required")
	}
	return &workerDaemon{
		processID: processID,
		appID:     appID,
		store:     store,
		executor:  executor,
		reporter:  &miniNodeReporter{actor: nodeActor},
		nodeActor: nodeActor,
		tasks:     make(map[string]*miniTask),
	}, nil
}

func (d *workerDaemon) RegisterHandlers(svc common.Service) error {
	if svc == nil {
		return errors.New("minimal domain: Dapr service is required")
	}
	routes := []struct {
		route   string
		handler common.ServiceInvocationHandler
	}{
		{route: "start_node", handler: d.handleStartNode},
		{route: "abort_node", handler: d.handleAbortNode},
		{route: "pause_node", handler: d.handlePauseNode},
	}
	for _, r := range routes {
		if err := svc.AddServiceInvocationHandler(r.route, r.handler); err != nil {
			return fmt.Errorf("register handler %q: %w", r.route, err)
		}
	}
	return nil
}

func (d *workerDaemon) handleStartNode(ctx context.Context, in *common.InvocationEvent) (*common.Content, error) {
	if in == nil || len(in.Data) == 0 {
		return nil, errors.New("minimal domain: start_node payload is required")
	}
	var req runner.ExecuteNodeRequest
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return nil, fmt.Errorf("minimal domain: decode start_node request: %w", err)
	}
	if strings.TrimSpace(req.RunID) == "" || strings.TrimSpace(req.NodeAddr) == "" || req.Epoch == 0 {
		return nil, errors.New("minimal domain: run_id, node_addr, and epoch > 0 are required")
	}
	if strings.TrimSpace(req.RepoURL) == "" {
		return nil, errors.New("minimal domain: repo_url is required")
	}
	key := nodeTaskKey(req.RunID, req.NodeAddr, req.Epoch)

	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return nil, errors.New("minimal domain: worker daemon is stopped")
	}
	if expected := strings.TrimSpace(req.ProcessID); expected != "" && expected != d.processID {
		active := d.processID
		d.mu.Unlock()
		return nil, fmt.Errorf("minimal domain: process_id mismatch: expected %q, active %q", expected, active)
	}
	if _, exists := d.tasks[key]; exists {
		pid := d.processID
		d.mu.Unlock()
		return marshalJSONContent(runner.StartNodeResponse{
			Accepted: true, AlreadyRunning: true, ProcessID: pid,
		})
	}
	taskCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	task := &miniTask{cancel: cancel}
	d.tasks[key] = task
	d.wg.Add(1)
	pid := d.processID
	d.mu.Unlock()

	go d.runTask(taskCtx, cancel, key, task, pid, req)
	return marshalJSONContent(runner.StartNodeResponse{Accepted: true, ProcessID: pid})
}

func (d *workerDaemon) runTask(
	ctx context.Context,
	cancel context.CancelFunc,
	key string,
	task *miniTask,
	processID string,
	req runner.ExecuteNodeRequest,
) {
	defer d.wg.Done()
	defer cancel()
	defer d.removeTask(key, task)
	outcome, execErr := d.execute(ctx, req, task)
	errMsg := ""
	if execErr != nil {
		errMsg = execErr.Error()
		if outcome.Status == "" {
			outcome.Status = runner.StatusFailed
			outcome.FailureReason = errMsg
		}
	}
	reportCtx, reportCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer reportCancel()
	_ = d.reporter.ReportNodeOutcome(reportCtx, runner.NodeOutcomeReport{
		RunID: req.RunID, NodeAddr: req.NodeAddr, Epoch: req.Epoch,
		LeaseID: req.LeaseID, LeaseKey: req.LeaseKey, ProcessID: processID,
		Aborted: task.aborted.Load(), Outcome: outcome, ErrMessage: errMsg,
	})
}

func (d *workerDaemon) execute(
	ctx context.Context,
	req runner.ExecuteNodeRequest,
	task *miniTask,
) (outcome runner.NodeOutcome, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("minimal domain: node executor panic: %v", recovered)
			outcome = runner.NodeOutcome{Status: runner.StatusFailed, FailureReason: err.Error()}
		}
	}()
	env := runner.ExecutionEnv{
		RunID: req.RunID, NodeAddr: req.NodeAddr, Epoch: req.Epoch,
		BlobStore: d.store, GitAdapter: stubGitAdapter{}, TempRoot: os.TempDir(),
		HostOS: runtime.GOOS, PauseRequested: task.pauseRequested.Load,
		ControlPlane: miniControlPlaneFor(d.nodeActor),
	}
	return d.executor.ExecuteNode(ctx, req, env)
}

func (d *workerDaemon) removeTask(key string, task *miniTask) {
	d.mu.Lock()
	if current, ok := d.tasks[key]; ok && current == task {
		delete(d.tasks, key)
	}
	d.mu.Unlock()
}

func (d *workerDaemon) handleAbortNode(_ context.Context, in *common.InvocationEvent) (*common.Content, error) {
	var req runner.AbortNodeRequest
	if err := decodeEvent(in, &req, "abort_node"); err != nil {
		return nil, err
	}
	key := nodeTaskKey(req.RunID, req.NodeAddr, req.Epoch)
	d.mu.Lock()
	task, ok := d.tasks[key]
	if ok {
		task.aborted.Store(true)
		task.cancel()
		delete(d.tasks, key)
	}
	d.mu.Unlock()
	return marshalJSONContent(runner.AbortNodeResponse{Aborted: ok})
}

func (d *workerDaemon) handlePauseNode(_ context.Context, in *common.InvocationEvent) (*common.Content, error) {
	var req runner.PauseNodeRequest
	if err := decodeEvent(in, &req, "pause_node"); err != nil {
		return nil, err
	}
	key := nodeTaskKey(req.RunID, req.NodeAddr, req.Epoch)
	d.mu.Lock()
	task, ok := d.tasks[key]
	if ok {
		task.pauseRequested.Store(true)
	}
	d.mu.Unlock()
	return marshalJSONContent(runner.PauseNodeResponse{Accepted: ok})
}

func (d *workerDaemon) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		<-d.waitDone()
		return nil
	}
	d.stopped = true
	for key, task := range d.tasks {
		task.aborted.Store(true)
		task.cancel()
		delete(d.tasks, key)
	}
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *workerDaemon) waitDone() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	return done
}

func decodeEvent(in *common.InvocationEvent, out any, route string) error {
	if in == nil || len(in.Data) == 0 {
		return fmt.Errorf("minimal domain: %s payload is required", route)
	}
	if err := json.Unmarshal(in.Data, out); err != nil {
		return fmt.Errorf("minimal domain: decode %s request: %w", route, err)
	}
	return nil
}

func marshalJSONContent(v any) (*common.Content, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("minimal domain: encode response: %w", err)
	}
	return &common.Content{Data: data, ContentType: "application/json"}, nil
}

func nodeTaskKey(runID, nodeAddr string, epoch uint64) string {
	return fmt.Sprintf("%s|%s|%d", runID, nodeAddr, epoch)
}

var (
	_ runner.NodeExecutor       = (*miniExecutor)(nil)
	_ runner.NodeResultReporter = (*miniNodeReporter)(nil)
)

// compile-time reference to run.StartOrResumeReq keeps the canonical DTO import anchored.
var _ *run.StartOrResumeReq
