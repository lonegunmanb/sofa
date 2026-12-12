package daemon_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dapr/go-sdk/actor"
	actorconfig "github.com/dapr/go-sdk/actor/config"
	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/golden"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/blob/presigned"
	"github.com/lonegunmanb/sofa/nib/checkpoint"

	"github.com/lonegunmanb/sofa/nib/harness"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/plan"
	"github.com/lonegunmanb/sofa/nib/provider"
	"github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"

	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/session"
	nibspec "github.com/lonegunmanb/sofa/nib/spec"

	"github.com/lonegunmanb/sofa/nib/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type fakeRegistryClient struct {
	mu          sync.Mutex
	registered  []registry.RegisterProcessReq
	heartbeats  []registry.HeartbeatReq
	released    []registry.ReleaseSlotReq
	nextHBResp  registry.HeartbeatResp
	hbErr       error
	onHeartbeat func(req registry.HeartbeatReq) registry.HeartbeatResp
	onRegister  func(req registry.RegisterProcessReq)
}

func (f *fakeRegistryClient) RegisterProcess(_ context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registered = append(f.registered, *req)
	if f.onRegister != nil {
		f.onRegister(*req)
	}
	return &registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy}, nil
}

func (f *fakeRegistryClient) Heartbeat(_ context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heartbeats = append(f.heartbeats, *req)
	if f.hbErr != nil {
		return nil, f.hbErr
	}
	if f.onHeartbeat != nil {
		resp := f.onHeartbeat(*req)
		return &resp, nil
	}
	resp := f.nextHBResp
	if resp.Status == "" {
		resp.Status = registry.StatusHealthy
	}
	return &resp, nil
}

func (f *fakeRegistryClient) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, *req)
	return &registry.ReleaseSlotResp{Released: true}, nil
}

func (f *fakeRegistryClient) Registrations() []registry.RegisterProcessReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]registry.RegisterProcessReq, len(f.registered))
	copy(out, f.registered)
	return out
}

func (f *fakeRegistryClient) Releases() []registry.ReleaseSlotReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]registry.ReleaseSlotReq, len(f.released))
	copy(out, f.released)
	return out
}

type publishedRecord struct {
	PubSub string
	Topic  string
	Event  daemon.LogEvent
	// Raw is the exact JSON payload handed to the publisher, so tests can assert wire shape and
	// archive parity without losing omitempty behavior.
	Raw json.RawMessage
}

type fakePubSub struct {
	mu      sync.Mutex
	records []publishedRecord
}

func (p *fakePubSub) PublishEvent(_ context.Context, pubsubName, topicName string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var ev daemon.LogEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records = append(p.records, publishedRecord{
		PubSub: pubsubName,
		Topic:  topicName,
		Event:  ev,
		Raw:    append(json.RawMessage(nil), raw...),
	})
	return nil
}

func (p *fakePubSub) Records() []publishedRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]publishedRecord, len(p.records))
	copy(out, p.records)
	return out
}

type fakeNodeReporter struct {
	mu      sync.Mutex
	reports []daemon.NodeOutcomeReport
}

func (r *fakeNodeReporter) ReportNodeOutcome(_ context.Context, report daemon.NodeOutcomeReport) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports = append(r.reports, report)
	return nil
}

func (r *fakeNodeReporter) Reports() []daemon.NodeOutcomeReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]daemon.NodeOutcomeReport, len(r.reports))
	copy(out, r.reports)
	return out
}

type fakeMergeReporter struct {
	mu      sync.Mutex
	reports []daemon.MergeOutcomeReport
}

func (r *fakeMergeReporter) ReportCandidateResult(_ context.Context, report daemon.MergeOutcomeReport) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports = append(r.reports, report)
	return nil
}

func (r *fakeMergeReporter) Reports() []daemon.MergeOutcomeReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]daemon.MergeOutcomeReport, len(r.reports))
	copy(out, r.reports)
	return out
}

// capturedNodeExecution pairs the substrate request with the environment the daemon assembled, so a
// test can assert on both halves of the NodeExecutor SPI boundary.
type capturedNodeExecution struct {
	Req daemon.NodeExecutionRequest
	Env daemon.ExecutionEnv
}

type funcNodeExecutor func(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error)

func (fn funcNodeExecutor) ExecuteNode(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
	return fn(ctx, req, env)
}

type funcMergeExecutor func(ctx context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error)

func (fn funcMergeExecutor) ExecuteMergeCandidate(ctx context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
	return fn(ctx, req)
}

type fakeService struct {
	common.Service
	handlers map[string]common.ServiceInvocationHandler
}

func (s *fakeService) AddServiceInvocationHandler(route string, fn common.ServiceInvocationHandler) error {
	if s.handlers == nil {
		s.handlers = make(map[string]common.ServiceInvocationHandler)
	}
	s.handlers[route] = fn
	return nil
}

func (s *fakeService) AddTopicEventHandler(_ *common.Subscription, _ common.TopicEventHandler) error {
	return nil
}
func (s *fakeService) AddTopicEventSubscriber(_ *common.Subscription, _ common.TopicEventSubscriber) error {
	return nil
}
func (s *fakeService) AddBindingInvocationHandler(_ string, _ common.BindingInvocationHandler) error {
	return nil
}
func (s *fakeService) RegisterActorImplFactory(_ actor.Factory, _ ...actorconfig.Option) {}
func (s *fakeService) RegisterActorImplFactoryContext(_ actor.FactoryContext, _ ...actorconfig.Option) {
}
func (s *fakeService) AddJobEventHandler(_ string, _ common.JobEventHandler) error { return nil }
func (s *fakeService) Start() error                                                { return nil }
func (s *fakeService) Stop() error                                                 { return nil }
func (s *fakeService) GracefulStop() error                                         { return nil }
func (s *fakeService) AddHealthCheckHandler(_ string, _ common.HealthCheckHandler) error {
	return nil
}

func invokeFakeHandler[Req any, Resp any](t *testing.T, svc *fakeService, route string, req Req) (Resp, error) {
	return invokeFakeHandlerCtx[Req, Resp](t, context.Background(), svc, route, req)
}

func invokeFakeHandlerCtx[Req any, Resp any](t *testing.T, ctx context.Context, svc *fakeService, route string, req Req) (Resp, error) {
	t.Helper()
	h, ok := svc.handlers[route]
	require.True(t, ok, "route %q not registered", route)
	data, err := json.Marshal(req)
	require.NoError(t, err)
	out, err := h(ctx, &common.InvocationEvent{
		Verb:        "POST",
		ContentType: "application/json",
		Data:        data,
	})
	var resp Resp
	if err != nil {
		return resp, err
	}
	if out != nil && len(out.Data) > 0 {
		require.NoError(t, json.Unmarshal(out.Data, &resp))
	}
	return resp, nil
}

func TestWorkerDaemon_PingStartAbortEnvIsolationAndDualLogging(t *testing.T) {
	t.Setenv("HOST_ONLY_SECRET", "must-never-leak-to-worker-runner")

	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	reg := &fakeRegistryClient{}
	pubsub := &fakePubSub{}
	nodeRep := &fakeNodeReporter{}

	var (
		capturedLookupOK   bool
		capturedLookupVal  string
		capturedManagedVal string
		nodeStarted        = make(chan struct{})
		allowFinish        = make(chan struct{})
		checkpointDone     = make(chan struct{})
	)

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-init-1",
		AppID:             "sofa-worker-proc-init-1",
		MaxConcurrency:    registry.DefaultWorkerMaxConcurrency,
		Arch:              "linux/amd64",
		Registry:          reg,
		PubSub:            pubsub,
		BlobStore:         store,
		NodeReporter:      nodeRep,
		HeartbeatInterval: 10 * time.Second,
		NodeExecutor: funcNodeExecutor(func(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			require.NotNil(t, env.LookupEnv, "LookupEnv must never be nil (would fall back to os.LookupEnv)")
			capturedLookupVal, capturedLookupOK = env.LookupEnv("HOST_ONLY_SECRET")
			capturedManagedVal, _ = env.LookupEnv("MANAGED_KEY")

			if env.OnEvent != nil {
				env.OnEvent(harnessruntime.Event{
					EventID: "ev-1",
					Kind:    harnessruntime.EventAssistantMessageDelta,
					Text:    "working on task",
				})
				env.OnEvent(harnessruntime.Event{
					EventID:  "ev-2",
					Kind:     harnessruntime.EventToolExecutionComplete,
					ToolName: "sofa_checkpoint",
				})
			}
			close(checkpointDone)
			close(nodeStarted)

			select {
			case <-allowFinish:
				return nibexecutor.NodeOutcome{
					Status:     nibexecutor.StatusSucceeded,
					WorkBranch: "sofa/work/run-1/step1",
					CommitSHA:  strings.Repeat("a", 40),
				}, nil
			case <-ctx.Done():
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: ctx.Err().Error()}, ctx.Err()
			}
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	// Ping matches active ProcessID and rejects mismatched ProcessID.
	pingOK, err := invokeFakeHandler[daemon.PingRequest, daemon.PingResponse](t, svc, "ping", daemon.PingRequest{ProcessID: "proc-init-1"})
	require.NoError(t, err)
	assert.True(t, pingOK.OK)
	assert.Equal(t, "proc-init-1", pingOK.ProcessID)

	_, err = invokeFakeHandler[daemon.PingRequest, daemon.PingResponse](t, svc, "ping", daemon.PingRequest{ProcessID: "stale-proc-0"})
	require.Error(t, err)

	// StartNode returns immediately (non-blocking) and executes asynchronously.
	startBegin := time.Now()
	startResp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-init-1",
		LeaseID:   "lease-1",
		LeaseKey:  "run-1/dynamic_worker.dyn[\"check/1\"]/e2",
		RunID:     "run-1",
		NodeAddr:  `dynamic_worker.dyn["check/1"]`,
		Epoch:     2,
		RepoURL:   "https://example.com/repo.git",
		ResolvedEnv: map[string]string{
			"MANAGED_KEY": "managed-secret-val",
		},
	})
	require.NoError(t, err)
	assert.True(t, startResp.Accepted)
	assert.False(t, startResp.AlreadyRunning)
	assert.Less(t, time.Since(startBegin), 500*time.Millisecond)

	// Duplicate StartNode for same (RunID, NodeAddr, Epoch) is idempotent.
	dupResp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-init-1",
		LeaseID:   "lease-1",
		RunID:     "run-1",
		NodeAddr:  `dynamic_worker.dyn["check/1"]`,
		Epoch:     2,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)
	assert.True(t, dupResp.Accepted)
	assert.True(t, dupResp.AlreadyRunning)

	<-nodeStarted
	<-checkpointDone

	// Security red line: HOST_ONLY_SECRET from host os.Environ MUST NOT be visible!
	assert.False(t, capturedLookupOK)
	assert.Empty(t, capturedLookupVal)
	assert.Equal(t, "managed-secret-val", capturedManagedVal)

	// Verify checkpoint uploaded JSONL to BlobStore AND PubSub received events!
	logKey := daemon.NodeLogBlobKey("run-1", `dynamic_worker.dyn["check/1"]`, 2)
	require.NoError(t, blob.ValidateKey(logKey))
	require.Eventually(t, func() bool {
		_, statErr := store.Stat(context.Background(), logKey)
		return statErr == nil
	}, 2*time.Second, 15*time.Millisecond, "checkpoint event must flush JSONL log to BlobStore")

	rc, _, err := store.Get(context.Background(), logKey, "")
	require.NoError(t, err)
	ckptBytes, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Contains(t, string(ckptBytes), "working on task")
	assert.Contains(t, string(ckptBytes), "sofa_checkpoint")

	pubRecs := pubsub.Records()
	require.GreaterOrEqual(t, len(pubRecs), 2)
	assert.Equal(t, "sofa-pubsub", pubRecs[0].PubSub)
	assert.Equal(t, "sofa-events", pubRecs[0].Topic)

	// Let node finish and verify NodeOutcomeReport + ReleaseSlot.
	close(allowFinish)
	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 1 && len(reg.Releases()) == 1
	}, 2*time.Second, 15*time.Millisecond)
	assert.Equal(t, nibexecutor.StatusSucceeded, nodeRep.Reports()[0].Outcome.Status)
	assert.False(t, nodeRep.Reports()[0].Aborted)
	assert.Equal(t, "lease-1", reg.Releases()[0].LeaseID)

	// Verify AbortNode cancels an active task immediately, marks Aborted=true, and is idempotent.
	abortedChan := make(chan struct{})
	abortRep := &fakeNodeReporter{}
	d2, err := daemon.New(daemon.Options{
		ProcessID:    "proc-abort",
		AppID:        "sofa-worker-proc-abort",
		Registry:     reg,
		BlobStore:    store,
		NodeReporter: abortRep,
		NodeExecutor: funcNodeExecutor(func(ctx context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			<-ctx.Done()
			close(abortedChan)
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: "aborted"}, ctx.Err()
		}),
	})
	require.NoError(t, err)
	svc2 := &fakeService{}
	require.NoError(t, d2.RegisterHandlers(svc2))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc2, "start_node", daemon.StartNodeRequest{
		LeaseID:  "lease-abort",
		RunID:    "run-abort",
		NodeAddr: "worker.b",
		Epoch:    1,
		RepoURL:  "https://example.com/repo.git",
	})
	require.NoError(t, err)

	abortResp, err := invokeFakeHandler[daemon.AbortNodeRequest, daemon.AbortNodeResponse](t, svc2, "abort_node", daemon.AbortNodeRequest{
		RunID:    "run-abort",
		NodeAddr: "worker.b",
		Epoch:    1,
	})
	require.NoError(t, err)
	assert.True(t, abortResp.Aborted)

	select {
	case <-abortedChan:
	case <-time.After(2 * time.Second):
		t.Fatal("abort_node did not cancel in-flight node task")
	}

	require.Eventually(t, func() bool {
		return len(abortRep.Reports()) == 1
	}, 2*time.Second, 15*time.Millisecond)
	assert.True(t, abortRep.Reports()[0].Aborted)

	// Second abort is idempotent (Aborted: false, no error).
	abortDup, err := invokeFakeHandler[daemon.AbortNodeRequest, daemon.AbortNodeResponse](t, svc2, "abort_node", daemon.AbortNodeRequest{
		RunID:    "run-abort",
		NodeAddr: "worker.b",
		Epoch:    1,
	})
	require.NoError(t, err)
	assert.False(t, abortDup.Aborted)

	// Even when aborted, JSONL exit log is archived.
	abortLogKey := daemon.NodeLogBlobKey("run-abort", "worker.b", 1)
	require.Eventually(t, func() bool {
		_, statErr := store.Stat(context.Background(), abortLogKey)
		return statErr == nil
	}, 2*time.Second, 15*time.Millisecond)
}

func TestWorkerDaemon_RunMergeCandidateAndSelfFenceRotation(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistryClient{}
	mergeRep := &fakeMergeReporter{}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	var (
		fenceSignal   = make(chan string, 1)
		taskCancelled = make(chan struct{})
		fenceOnce     sync.Once
	)

	reg.onHeartbeat = func(req registry.HeartbeatReq) registry.HeartbeatResp {
		// Force DEAD on first heartbeat for proc-initial, healthy thereafter.
		if req.ProcessID == "proc-initial" {
			return registry.HeartbeatResp{Status: registry.StatusDead, FenceRequired: true}
		}
		return registry.HeartbeatResp{Status: registry.StatusHealthy, FenceRequired: false}
	}

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-initial",
		AppID:             "sofa-worker-proc-initial",
		DevMode:           false,
		MaxConcurrency:    registry.DefaultWorkerMaxConcurrency,
		Arch:              "linux/amd64",
		Registry:          reg,
		BlobStore:         store,
		MergeReporter:     mergeRep,
		HeartbeatInterval: 25 * time.Millisecond,
		OnFence: func(_ context.Context, deadPID string) {
			fenceOnce.Do(func() {
				fenceSignal <- deadPID
			})
		},
		NodeExecutor: funcNodeExecutor(func(ctx context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			<-ctx.Done()
			close(taskCancelled)
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: "fenced"}, ctx.Err()
		}),
		MergeExecutor: funcMergeExecutor(func(_ context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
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

	// Execute run_merge_candidate asynchronously and verify MergeOutcomeReport + ReleaseSlot.
	mergeResp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-initial",
		RequestID:       "mreq-1",
		LeaseID:         "lease-merge-1",
		LeaseKey:        "merge/m1/e1",
		RunID:           "run-merge-1",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-merge-1/w1",
	})
	require.NoError(t, err)
	assert.True(t, mergeResp.Accepted)

	require.Eventually(t, func() bool {
		return len(mergeRep.Reports()) == 1 && len(reg.Releases()) == 1
	}, 2*time.Second, 15*time.Millisecond)
	assert.Equal(t, nibexecutor.MergeStatusSucceeded, mergeRep.Reports()[0].Result.Status)
	assert.False(t, mergeRep.Reports()[0].Aborted)
	assert.Equal(t, "lease-merge-1", reg.Releases()[0].LeaseID)

	// Start a blocking node task, then start daemon heartbeat loop -> must fence, cancel task, call OnFence, rotate ProcessID & re-register!
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-initial",
		LeaseID:   "lease-fence-1",
		RunID:     "run-fence-1",
		NodeAddr:  "worker.a",
		Epoch:     1,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	require.NoError(t, d.Start(runCtx))
	defer func() {
		_ = d.Stop(context.Background())
	}()

	select {
	case deadPID := <-fenceSignal:
		assert.Equal(t, "proc-initial", deadPID)
	case <-time.After(3 * time.Second):
		t.Fatal("expected OnFence callback when heartbeat returned DEAD")
	}

	select {
	case <-taskCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected active task context to be cancelled on self-fence")
	}

	require.Eventually(t, func() bool {
		return len(reg.Registrations()) >= 2
	}, 2*time.Second, 15*time.Millisecond)

	regs := reg.Registrations()
	assert.Equal(t, "proc-initial", regs[0].ProcessID)
	assert.NotEqual(t, "proc-initial", regs[1].ProcessID)
	assert.Equal(t, regs[1].ProcessID, d.ProcessID())
	assert.Equal(t, "sofa-worker-"+regs[1].ProcessID, d.AppID())

	// Old ProcessID ping must now fail, new ProcessID ping must succeed.
	_, err = invokeFakeHandler[daemon.PingRequest, daemon.PingResponse](t, svc, "ping", daemon.PingRequest{ProcessID: "proc-initial"})
	require.Error(t, err)

	pingNew, err := invokeFakeHandler[daemon.PingRequest, daemon.PingResponse](t, svc, "ping", daemon.PingRequest{ProcessID: regs[1].ProcessID})
	require.NoError(t, err)
	assert.True(t, pingNew.OK)
	assert.Equal(t, regs[1].ProcessID, pingNew.ProcessID)

	// Verify DevMode keeps fixed AppID on rotation.
	devReg := &fakeRegistryClient{
		onHeartbeat: func(req registry.HeartbeatReq) registry.HeartbeatResp {
			if req.ProcessID == "dev-pid-1" {
				return registry.HeartbeatResp{Status: registry.StatusDead, FenceRequired: true}
			}
			return registry.HeartbeatResp{Status: registry.StatusHealthy}
		},
	}
	dDev, err := daemon.New(daemon.Options{
		ProcessID:         "dev-pid-1",
		AppID:             "sofa-dev",
		DevMode:           true,
		MaxConcurrency:    registry.DefaultDevMaxConcurrency,
		Registry:          devReg,
		HeartbeatInterval: 25 * time.Millisecond,
	})
	require.NoError(t, err)
	devCtx, cancelDev := context.WithCancel(context.Background())
	defer cancelDev()
	require.NoError(t, dDev.Start(devCtx))
	defer func() {
		_ = dDev.Stop(context.Background())
	}()

	require.Eventually(t, func() bool {
		return len(devReg.Registrations()) >= 2
	}, 2*time.Second, 15*time.Millisecond)
	devRegs := devReg.Registrations()
	assert.NotEqual(t, "dev-pid-1", devRegs[1].ProcessID)
	assert.Equal(t, "sofa-dev", devRegs[1].AppID, "dev mode must preserve fixed AppID across ProcessID rotation")
}

func TestWorkerDaemon_AbortMergeIdempotentAndFlagged(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistryClient{}
	mergeRep := &fakeMergeReporter{}
	mergeCancelled := make(chan struct{})

	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-merge-abort",
		AppID:         "sofa-worker-proc-merge-abort",
		Registry:      reg,
		MergeReporter: mergeRep,
		MergeExecutor: funcMergeExecutor(func(ctx context.Context, _ daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			<-ctx.Done()
			close(mergeCancelled)
			return daemon.MergeCandidateResult{}, ctx.Err()
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	startResp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-merge-abort",
		RequestID:       "mreq-abort-1",
		LeaseID:         "lease-m-abort",
		RunID:           "run-m-abort",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-m-abort/w1",
	})
	require.NoError(t, err)
	assert.True(t, startResp.Accepted)

	abortResp, err := invokeFakeHandler[daemon.AbortMergeRequest, daemon.AbortMergeResponse](t, svc, "abort_merge", daemon.AbortMergeRequest{
		RequestID: "mreq-abort-1",
	})
	require.NoError(t, err)
	assert.True(t, abortResp.Aborted)

	select {
	case <-mergeCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("abort_merge did not cancel in-flight merge candidate")
	}

	require.Eventually(t, func() bool {
		return len(mergeRep.Reports()) == 1 && len(reg.Releases()) == 1
	}, 2*time.Second, 15*time.Millisecond)
	assert.True(t, mergeRep.Reports()[0].Aborted)
	assert.Equal(t, "mreq-abort-1", mergeRep.Reports()[0].RequestID)
	assert.Equal(t, "lease-m-abort", reg.Releases()[0].LeaseID)

	// Second abort_merge is idempotent.
	abortDup, err := invokeFakeHandler[daemon.AbortMergeRequest, daemon.AbortMergeResponse](t, svc, "abort_merge", daemon.AbortMergeRequest{
		RequestID: "mreq-abort-1",
	})
	require.NoError(t, err)
	assert.False(t, abortDup.Aborted)
}

func TestWorkerDaemon_RunMergeCandidateIsolatedGitEnv(t *testing.T) {
	t.Setenv("HOST_GIT_TOKEN", "host-secret-must-not-leak")

	reg := &fakeRegistryClient{}
	mergeRep := &fakeMergeReporter{}

	var (
		hostOK      bool
		hostVal     string
		managedOK   bool
		managedVal  string
		adapterUsed bool
	)

	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-merge-env",
		AppID:         "sofa-worker-proc-merge-env",
		Registry:      reg,
		MergeReporter: mergeRep,
		MergeExecutor: funcMergeExecutor(func(_ context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			// The host injects the Git adapter: the daemon forwards Options.GitAdapter verbatim and
			// SofaMergeExecutor supplies the default, so nil here is the expected contract.
			require.Nil(t, req.GitAdapter, "the daemon must forward the injected adapter unchanged")
			require.NotNil(t, req.LookupEnv, "LookupEnv must never be nil (would fall back to os.LookupEnv)")
			adapterUsed = true
			hostVal, hostOK = req.LookupEnv("HOST_GIT_TOKEN")
			managedVal, managedOK = req.LookupEnv("MANAGED_GIT_TOKEN")
			return daemon.MergeCandidateResult{
				Status:          nibexecutor.MergeStatusSucceeded,
				LatestTargetSHA: strings.Repeat("c", 40),
				MergedCommitSHA: strings.Repeat("c", 40),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	tokRef := "MANAGED_GIT_TOKEN"
	resp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-merge-env",
		RequestID:       "mreq-env-1",
		LeaseID:         "lease-m-env",
		RunID:           "run-m-env",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-m-env/w1",
		Auth:            nibexecutor.AuthConfig{TokenRef: &tokRef},
		ResolvedEnv: map[string]string{
			"MANAGED_GIT_TOKEN": "managed-tok-val",
		},
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)

	require.Eventually(t, func() bool {
		return len(mergeRep.Reports()) == 1
	}, 2*time.Second, 15*time.Millisecond)
	assert.True(t, adapterUsed)
	assert.False(t, hostOK, "host os.Environ secret must not leak into the merge lookup environment")
	assert.Empty(t, hostVal)
	assert.True(t, managedOK)
	assert.Equal(t, "managed-tok-val", managedVal)
}

func TestWorkerDaemon_UsesWorkerOptionsPluginDirTempDirAndHostOS(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistryClient{}
	nodeRep := &fakeNodeReporter{}
	mergeRep := &fakeMergeReporter{}

	var (
		mu        sync.Mutex
		nodeReqs  []capturedNodeExecution
		mergeReqs []daemon.MergeCandidateRequest
	)

	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-defaults",
		AppID:         "sofa-worker-proc-defaults",
		Registry:      reg,
		NodeReporter:  nodeRep,
		MergeReporter: mergeRep,
		PluginDir:     "/opt/sofa/plugins",
		TempDir:       "/var/tmp/sofa-worker",
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			mu.Lock()
			nodeReqs = append(nodeReqs, capturedNodeExecution{Req: req, Env: env})
			mu.Unlock()
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
		MergeExecutor: funcMergeExecutor(func(_ context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			mu.Lock()
			mergeReqs = append(mergeReqs, req)
			mu.Unlock()
			return daemon.MergeCandidateResult{
				Status:          nibexecutor.MergeStatusSucceeded,
				LatestTargetSHA: strings.Repeat("d", 40),
				MergedCommitSHA: strings.Repeat("d", 40),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-defaults",
		LeaseID:   "lease-1",
		RunID:     "run-def",
		NodeAddr:  "worker.a",
		Epoch:     1,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)

	_, err = invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-defaults",
		RequestID:       "mreq-def-1",
		LeaseID:         "lease-m-1",
		RunID:           "run-def",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-def/worker.a",
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 1 && len(mergeRep.Reports()) == 1
	}, 2*time.Second, 15*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, nodeReqs, 1)
	require.Len(t, mergeReqs, 1)
	assert.Equal(t, "/opt/sofa/plugins", nodeReqs[0].Env.PluginDir)
	assert.Equal(t, "/var/tmp/sofa-worker", nodeReqs[0].Env.TempRoot)
	assert.Equal(t, runtime.GOOS, nodeReqs[0].Env.HostOS)

	assert.Equal(t, "/var/tmp/sofa-worker", mergeReqs[0].TempRoot)
	assert.Equal(t, runtime.GOOS, mergeReqs[0].HostOS)
}

type countingBlobStore struct {
	blob.Store
	getCalls atomic.Int32
	onGet    func(key string)
}

func (s *countingBlobStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.getCalls.Add(1)
	if s.onGet != nil {
		s.onGet(key)
	}
	return s.Store.Get(ctx, key, expectedSHA256)
}

func buildDaemonTestPlanBlob(t *testing.T, store blob.Store, runID string, withLock bool) (blob.ObjectMeta, harness.PluginLockFile) {
	t.Helper()
	configDir := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.MkdirAll(filepath.Join(configDir, "skills"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "policy.txt"), []byte("Never hallucinate\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "skills", "SKILL.md"), []byte("# skill\n"), 0o644))

	modDir := filepath.Join(t.TempDir(), "modules")
	require.NoError(t, os.MkdirAll(filepath.Join(modDir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(modDir, "sub", "mod.txt"), []byte("sub module\n"), 0o644))

	var lockFile *harness.PluginLockFile
	if withLock {
		lf := harness.PluginLockFile{
			FormatVersion: harness.LockFormatVersion,
			Plugins: []harness.PluginLockEntry{
				{
					Name:              "copilot",
					Source:            "github.com/example/sofa-harness-copilot",
					Version:           "0.1.0",
					VerifiedSignature: "none",
					Assets: map[string]harness.PluginAsset{
						"linux_amd64": {
							Filename: "sofa-harness-copilot_linux_amd64.zip",
							SHA256:   strings.Repeat("a", 64),
						},
					},
				},
			},
		}
		lockFile = &lf
	}

	childPlan, err := plan.New(plan.Args{
		Directory:  filepath.Join(modDir, "sub"),
		BundlePath: "modules/sub",
	})
	require.NoError(t, err)

	planned, err := plan.New(plan.Args{
		Directory:  configDir,
		BundlePath: "config",
		PluginLock: lockFile,
		Nodes: []plan.NodeSpec{
			{
				Address:          "module.sub",
				CanonicalAddress: "module.sub",
				Kind:             "module",
				Module: &plan.ModuleSpec{
					Plan:             childPlan,
					Source:           "./modules/sub",
					CanonicalAddress: "module.sub",
					BundlePath:       "modules/sub",
				},
			},
		},
	})
	require.NoError(t, err)

	archivePath := filepath.Join(t.TempDir(), "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{
		ConfigDir:  configDir,
		ModulesDir: modDir,
		PluginLock: lockFile,
	}))

	f, err := os.Open(archivePath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	meta, err := store.Put(context.Background(), "runs/"+runID+"/plan/plan.sofaplan", f, "")
	require.NoError(t, err)
	if lockFile == nil {
		return meta, harness.PluginLockFile{}
	}
	return meta, *lockFile
}

func TestWorkerDaemon_BundleSingleflightReuseSHAMismatchAndMerge(t *testing.T) {
	t.Parallel()

	localStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)

	meta, wantLock := buildDaemonTestPlanBlob(t, localStore, "run-bundle-1", true)

	getEntered := make(chan struct{})
	releaseGet := make(chan struct{})
	var getOnce sync.Once
	store := &countingBlobStore{
		Store: localStore,
		onGet: func(_ string) {
			getOnce.Do(func() {
				close(getEntered)
				<-releaseGet
			})
		},
	}

	workerTempDir := filepath.Join(t.TempDir(), "worker-tmp")
	workerPluginDir := filepath.Join(t.TempDir(), "worker-plugins")
	reg := &fakeRegistryClient{}
	nodeRep := &fakeNodeReporter{}
	mergeRep := &fakeMergeReporter{}

	var (
		mu        sync.Mutex
		nodeReqs  []capturedNodeExecution
		mergeReqs []daemon.MergeCandidateRequest
	)

	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-bundle-1",
		AppID:         "sofa-worker-proc-bundle-1",
		Registry:      reg,
		BlobStore:     store,
		NodeReporter:  nodeRep,
		MergeReporter: mergeRep,
		TempDir:       workerTempDir,
		PluginDir:     workerPluginDir,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			mu.Lock()
			nodeReqs = append(nodeReqs, capturedNodeExecution{Req: req, Env: env})
			mu.Unlock()
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
		MergeExecutor: funcMergeExecutor(func(_ context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			mu.Lock()
			mergeReqs = append(mergeReqs, req)
			mu.Unlock()
			return daemon.MergeCandidateResult{
				Status:          nibexecutor.MergeStatusSucceeded,
				LatestTargetSHA: strings.Repeat("e", 40),
				MergedCommitSHA: strings.Repeat("e", 40),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	// Dispatch two concurrent start_node requests for the same run -> singleflight must invoke BlobStore.Get only once!
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-bundle-1",
		LeaseID:     "lease-sf-1",
		RunID:       "run-bundle-1",
		NodeAddr:    "worker.a",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		BundlePath:  "config",
	})
	require.NoError(t, err)

	<-getEntered

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-bundle-1",
		LeaseID:     "lease-sf-2",
		RunID:       "run-bundle-1",
		NodeAddr:    "module.sub.worker.b",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		BundlePath:  "modules/sub",
	})
	require.NoError(t, err)

	close(releaseGet)

	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 2
	}, 5*time.Second, 15*time.Millisecond)
	assert.Equal(t, int32(1), store.getCalls.Load(), "concurrent tasks of same run must share one BlobStore download via singleflight")

	// Third task (worker.c) + merge task must reuse extracted bundle without calling BlobStore.Get again.
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-bundle-1",
		LeaseID:     "lease-sf-3",
		RunID:       "run-bundle-1",
		NodeAddr:    "worker.c",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		BundlePath:  "config",
	})
	require.NoError(t, err)

	_, err = invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-bundle-1",
		RequestID:       "mreq-bundle-1",
		LeaseID:         "lease-m-1",
		RunID:           "run-bundle-1",
		MergeNodeAddr:   "merge.final",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-bundle-1/worker.a",
		PlanBlobKey:     meta.Key,
		PlanSHA256:      meta.SHA256,
		BundlePath:      "config",
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 3 && len(mergeRep.Reports()) == 1
	}, 5*time.Second, 15*time.Millisecond)
	assert.Equal(t, int32(1), store.getCalls.Load(), "subsequent node and merge tasks must reuse extracted bundle")

	extractRoot := filepath.Join(workerTempDir, "bundles", "run-bundle-1")
	mu.Lock()
	byNode := make(map[string]capturedNodeExecution, len(nodeReqs))
	for _, r := range nodeReqs {
		byNode[r.Req.NodeAddr] = r
	}
	require.Len(t, mergeReqs, 1)
	mReq := mergeReqs[0]
	mu.Unlock()

	assert.Equal(t, extractRoot, byNode["worker.a"].Env.BundleDir)
	assert.Equal(t, extractRoot, byNode["module.sub.worker.b"].Env.BundleDir)
	assert.Equal(t, extractRoot, byNode["worker.c"].Env.BundleDir)
	assert.Equal(t, runtime.GOOS, byNode["worker.a"].Env.HostOS)
	assert.Equal(t, workerTempDir, byNode["worker.a"].Env.TempRoot)
	assert.Equal(t, workerPluginDir, byNode["worker.a"].Env.PluginDir)
	assert.Equal(t, wantLock, byNode["worker.a"].Env.PluginLockFile)

	assert.Equal(t, extractRoot, mReq.BundleDir)
	assert.Equal(t, runtime.GOOS, mReq.HostOS)
	assert.Equal(t, workerTempDir, mReq.TempRoot)

	// Invalid bundle_path must still be rejected even though extractRoot is passed directly.
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-bundle-1",
		LeaseID:     "lease-bad-bp",
		RunID:       "run-bundle-1",
		NodeAddr:    "worker.bad_bp",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		BundlePath:  "../escape",
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 4
	}, 5*time.Second, 15*time.Millisecond)
	assert.Equal(t, nibexecutor.StatusFailed, nodeRep.Reports()[3].Outcome.Status)
	assert.Contains(t, nodeRep.Reports()[3].ErrMessage, "bundle_path")

	// Task with mismatched SHA against existing marker must fail clearly without re-downloading.
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-bundle-1",
		LeaseID:     "lease-bad-sha",
		RunID:       "run-bundle-1",
		NodeAddr:    "worker.bad_sha",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: meta.Key,
		PlanSHA256:  strings.Repeat("f", 64),
		BundlePath:  "config",
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 5
	}, 5*time.Second, 15*time.Millisecond)
	badReport := nodeRep.Reports()[4]
	assert.Equal(t, nibexecutor.StatusFailed, badReport.Outcome.Status)
	assert.NotEmpty(t, badReport.ErrMessage)
	assert.Equal(t, int32(1), store.getCalls.Load())

	// Fresh run with mismatched SHA against blob must fail clearly and not leave a bundle marker.
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-bundle-1",
		LeaseID:     "lease-fresh-bad-sha",
		RunID:       "run-bundle-bad-fresh",
		NodeAddr:    "worker.bad_fresh",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: meta.Key,
		PlanSHA256:  strings.Repeat("e", 64),
		BundlePath:  "config",
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 6
	}, 5*time.Second, 15*time.Millisecond)
	assert.Equal(t, nibexecutor.StatusFailed, nodeRep.Reports()[5].Outcome.Status)
	assert.NotEmpty(t, nodeRep.Reports()[5].ErrMessage)
	_, freshBadStat := os.Stat(filepath.Join(workerTempDir, "bundles", "run-bundle-bad-fresh"))
	assert.ErrorIs(t, freshBadStat, os.ErrNotExist)
}

func TestWorkerDaemon_CleanupRun(t *testing.T) {
	t.Parallel()

	localStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	meta, _ := buildDaemonTestPlanBlob(t, localStore, "run-cleanup-1", false)

	workerTempDir := filepath.Join(t.TempDir(), "worker-tmp")
	reg := &fakeRegistryClient{}
	nodeRep := &fakeNodeReporter{}
	mergeRep := &fakeMergeReporter{}

	nodeStarted := make(chan struct{})
	nodeRelease := make(chan struct{})
	mergeStarted := make(chan struct{})
	mergeRelease := make(chan struct{})

	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-cleanup-1",
		AppID:         "sofa-worker-proc-cleanup-1",
		Registry:      reg,
		BlobStore:     localStore,
		NodeReporter:  nodeRep,
		MergeReporter: mergeRep,
		TempDir:       workerTempDir,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			close(nodeStarted)
			<-nodeRelease
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
		MergeExecutor: funcMergeExecutor(func(_ context.Context, _ daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			close(mergeStarted)
			<-mergeRelease
			return daemon.MergeCandidateResult{
				Status:          nibexecutor.MergeStatusSucceeded,
				LatestTargetSHA: strings.Repeat("1", 40),
				MergedCommitSHA: strings.Repeat("1", 40),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	// Unknown run returns removed: false without error.
	unknownResp, err := invokeFakeHandler[daemon.CleanupRunRequest, daemon.CleanupRunResponse](t, svc, "cleanup_run", daemon.CleanupRunRequest{
		RunID: "run-does-not-exist",
	})
	require.NoError(t, err)
	assert.False(t, unknownResp.Removed)
	assert.False(t, unknownResp.Busy)

	// Start blocking node task -> cleanup_run must refuse with busy: true.
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-cleanup-1",
		LeaseID:     "lease-c-1",
		RunID:       "run-cleanup-1",
		NodeAddr:    "worker.a",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		BundlePath:  "config",
	})
	require.NoError(t, err)
	<-nodeStarted

	busyNodeResp, err := invokeFakeHandler[daemon.CleanupRunRequest, daemon.CleanupRunResponse](t, svc, "cleanup_run", daemon.CleanupRunRequest{
		RunID: "run-cleanup-1",
	})
	require.NoError(t, err)
	assert.False(t, busyNodeResp.Removed)
	assert.True(t, busyNodeResp.Busy)

	close(nodeRelease)
	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 1
	}, 2*time.Second, 15*time.Millisecond)

	// Bundle directory MUST NOT be removed when task finishes!
	extractRoot := filepath.Join(workerTempDir, "bundles", "run-cleanup-1")
	_, statErr := os.Stat(extractRoot)
	require.NoError(t, statErr, "bundle directory must persist after node task finishes")

	// Start blocking merge task -> cleanup_run must refuse with busy: true.
	_, err = invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-cleanup-1",
		RequestID:       "mreq-c-1",
		LeaseID:         "lease-cm-1",
		RunID:           "run-cleanup-1",
		MergeNodeAddr:   "merge.final",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-cleanup-1/worker.a",
		PlanBlobKey:     meta.Key,
		PlanSHA256:      meta.SHA256,
		BundlePath:      "config",
	})
	require.NoError(t, err)
	<-mergeStarted

	busyMergeResp, err := invokeFakeHandler[daemon.CleanupRunRequest, daemon.CleanupRunResponse](t, svc, "cleanup_run", daemon.CleanupRunRequest{
		RunID: "run-cleanup-1",
	})
	require.NoError(t, err)
	assert.False(t, busyMergeResp.Removed)
	assert.True(t, busyMergeResp.Busy)

	close(mergeRelease)
	require.Eventually(t, func() bool {
		return len(mergeRep.Reports()) == 1
	}, 2*time.Second, 15*time.Millisecond)

	// Idle run cleanup removes directory and returns removed: true.
	cleanResp, err := invokeFakeHandler[daemon.CleanupRunRequest, daemon.CleanupRunResponse](t, svc, "cleanup_run", daemon.CleanupRunRequest{
		RunID: "run-cleanup-1",
	})
	require.NoError(t, err)
	assert.True(t, cleanResp.Removed)
	assert.False(t, cleanResp.Busy)

	_, statAfterErr := os.Stat(extractRoot)
	assert.ErrorIs(t, statAfterErr, os.ErrNotExist)

	// Abort + slow teardown: abort_node deletes from nodeTasks immediately, but executor goroutine
	// is still blocked winding down beyond cleanup_run's 50ms context -> must return busy: true and keep dir.
	slowMeta, _ := buildDaemonTestPlanBlob(t, localStore, "run-abort-cleanup-slow", false)
	slowStarted := make(chan struct{})
	slowRelease := make(chan struct{})
	defer func() {
		select {
		case <-slowRelease:
		default:
			close(slowRelease)
		}
	}()

	fastMeta, _ := buildDaemonTestPlanBlob(t, localStore, "run-abort-cleanup-fast", false)
	fastStarted := make(chan struct{})
	fastMergeMeta, _ := buildDaemonTestPlanBlob(t, localStore, "run-abort-merge-fast", false)
	fastMergeStarted := make(chan struct{})

	dAbort, err := daemon.New(daemon.Options{
		ProcessID:     "proc-cleanup-abort",
		AppID:         "sofa-worker-proc-cleanup-abort",
		Registry:      reg,
		BlobStore:     localStore,
		NodeReporter:  nodeRep,
		MergeReporter: mergeRep,
		TempDir:       workerTempDir,
		NodeExecutor: funcNodeExecutor(func(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			switch req.RunID {
			case "run-abort-cleanup-slow":
				close(slowStarted)
				<-slowRelease
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: "aborted slow"}, nil
			case "run-abort-cleanup-fast":
				close(fastStarted)
				<-ctx.Done()
				time.Sleep(30 * time.Millisecond)
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusFailed, FailureReason: "aborted fast"}, ctx.Err()
			default:
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
			}
		}),
		MergeExecutor: funcMergeExecutor(func(ctx context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			if req.RunID == "run-abort-merge-fast" {
				close(fastMergeStarted)
				<-ctx.Done()
				time.Sleep(30 * time.Millisecond)
				return daemon.MergeCandidateResult{}, ctx.Err()
			}
			return daemon.MergeCandidateResult{Status: nibexecutor.MergeStatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)
	defer func() {
		_ = dAbort.Stop(context.Background())
	}()
	svcAbort := &fakeService{}
	require.NoError(t, dAbort.RegisterHandlers(svcAbort))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svcAbort, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-cleanup-abort",
		LeaseID:     "lease-slow-1",
		RunID:       "run-abort-cleanup-slow",
		NodeAddr:    "worker.slow",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: slowMeta.Key,
		PlanSHA256:  slowMeta.SHA256,
		BundlePath:  "config",
	})
	require.NoError(t, err)
	<-slowStarted

	abortSlowResp, err := invokeFakeHandler[daemon.AbortNodeRequest, daemon.AbortNodeResponse](t, svcAbort, "abort_node", daemon.AbortNodeRequest{
		RunID:    "run-abort-cleanup-slow",
		NodeAddr: "worker.slow",
		Epoch:    1,
	})
	require.NoError(t, err)
	assert.True(t, abortSlowResp.Aborted)

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	slowCleanupResp, err := invokeFakeHandlerCtx[daemon.CleanupRunRequest, daemon.CleanupRunResponse](t, shortCtx, svcAbort, "cleanup_run", daemon.CleanupRunRequest{
		RunID: "run-abort-cleanup-slow",
	})
	require.NoError(t, err)
	assert.False(t, slowCleanupResp.Removed)
	assert.True(t, slowCleanupResp.Busy, "cleanup_run must report busy:true while aborted goroutine is still winding down")

	slowExtractRoot := filepath.Join(workerTempDir, "bundles", "run-abort-cleanup-slow")
	_, slowStatErr := os.Stat(slowExtractRoot)
	require.NoError(t, slowStatErr, "bundle directory must NOT be deleted while aborted goroutine is still running")

	close(slowRelease)
	require.Eventually(t, func() bool {
		resp, cErr := invokeFakeHandler[daemon.CleanupRunRequest, daemon.CleanupRunResponse](t, svcAbort, "cleanup_run", daemon.CleanupRunRequest{
			RunID: "run-abort-cleanup-slow",
		})
		return cErr == nil && resp.Removed && !resp.Busy
	}, 2*time.Second, 15*time.Millisecond)

	// Abort + fast teardown (node): abort_node followed immediately by cleanup_run waits briefly for
	// the aborted goroutine to exit, then removes the bundle directory.
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svcAbort, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-cleanup-abort",
		LeaseID:     "lease-fast-1",
		RunID:       "run-abort-cleanup-fast",
		NodeAddr:    "worker.fast",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: fastMeta.Key,
		PlanSHA256:  fastMeta.SHA256,
		BundlePath:  "config",
	})
	require.NoError(t, err)
	<-fastStarted

	abortFastResp, err := invokeFakeHandler[daemon.AbortNodeRequest, daemon.AbortNodeResponse](t, svcAbort, "abort_node", daemon.AbortNodeRequest{
		RunID:    "run-abort-cleanup-fast",
		NodeAddr: "worker.fast",
		Epoch:    1,
	})
	require.NoError(t, err)
	assert.True(t, abortFastResp.Aborted)

	fastCtx, fastCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer fastCancel()
	fastCleanupResp, err := invokeFakeHandlerCtx[daemon.CleanupRunRequest, daemon.CleanupRunResponse](t, fastCtx, svcAbort, "cleanup_run", daemon.CleanupRunRequest{
		RunID: "run-abort-cleanup-fast",
	})
	require.NoError(t, err)
	assert.True(t, fastCleanupResp.Removed)
	assert.False(t, fastCleanupResp.Busy)
	_, fastStatErr := os.Stat(filepath.Join(workerTempDir, "bundles", "run-abort-cleanup-fast"))
	assert.ErrorIs(t, fastStatErr, os.ErrNotExist)

	// Abort + fast teardown (merge): abort_merge followed immediately by cleanup_run waits briefly and removes bundle.
	_, err = invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svcAbort, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-cleanup-abort",
		RequestID:       "mreq-fast-1",
		LeaseID:         "lease-fast-m-1",
		RunID:           "run-abort-merge-fast",
		MergeNodeAddr:   "merge.fast",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-abort-merge-fast/w1",
		PlanBlobKey:     fastMergeMeta.Key,
		PlanSHA256:      fastMergeMeta.SHA256,
		BundlePath:      "config",
	})
	require.NoError(t, err)
	<-fastMergeStarted

	abortFastMergeResp, err := invokeFakeHandler[daemon.AbortMergeRequest, daemon.AbortMergeResponse](t, svcAbort, "abort_merge", daemon.AbortMergeRequest{
		RequestID: "mreq-fast-1",
	})
	require.NoError(t, err)
	assert.True(t, abortFastMergeResp.Aborted)

	fastMergeCleanupResp, err := invokeFakeHandlerCtx[daemon.CleanupRunRequest, daemon.CleanupRunResponse](t, fastCtx, svcAbort, "cleanup_run", daemon.CleanupRunRequest{
		RunID: "run-abort-merge-fast",
	})
	require.NoError(t, err)
	assert.True(t, fastMergeCleanupResp.Removed)
	assert.False(t, fastMergeCleanupResp.Busy)
	_, fastMergeStatErr := os.Stat(filepath.Join(workerTempDir, "bundles", "run-abort-merge-fast"))
	assert.ErrorIs(t, fastMergeStatErr, os.ErrNotExist)
}

func TestWorkerDaemon_HostSandboxGuard(t *testing.T) {
	t.Parallel()

	hostSandbox := sandboxspec.SandboxConfig{Runtime: "host", Network: "host"}

	newHarness := func(t *testing.T, devMode, allowHostSandbox bool) (*fakeService, *fakeNodeReporter, *fakeMergeReporter) {
		t.Helper()
		nodeRep := &fakeNodeReporter{}
		mergeRep := &fakeMergeReporter{}
		d, err := daemon.New(daemon.Options{
			ProcessID:        "proc-host-guard",
			AppID:            "sofa-worker-proc-host-guard",
			Registry:         &fakeRegistryClient{},
			NodeReporter:     nodeRep,
			MergeReporter:    mergeRep,
			DevMode:          devMode,
			AllowHostSandbox: allowHostSandbox,
			NodeExecutor: funcNodeExecutor(func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
				return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
			}),
			MergeExecutor: funcMergeExecutor(func(_ context.Context, _ daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
				return daemon.MergeCandidateResult{
					Status:          nibexecutor.MergeStatusSucceeded,
					LatestTargetSHA: strings.Repeat("e", 40),
					MergedCommitSHA: strings.Repeat("e", 40),
				}, nil
			}),
		})
		require.NoError(t, err)
		svc := &fakeService{}
		require.NoError(t, d.RegisterHandlers(svc))
		return svc, nodeRep, mergeRep
	}

	startReq := func() daemon.StartNodeRequest {
		return daemon.StartNodeRequest{
			ProcessID: "proc-host-guard",
			LeaseID:   "lease-host-guard",
			RunID:     "run-host-guard",
			NodeAddr:  "worker.a",
			Epoch:     1,
			RepoURL:   "https://example.com/repo.git",
			Sandboxes: map[string]sandboxspec.SandboxConfig{"worker.a": hostSandbox},
		}
	}

	mergeReq := func() daemon.RunMergeCandidateRequest {
		return daemon.RunMergeCandidateRequest{
			ProcessID:       "proc-host-guard",
			RequestID:       "mreq-host-guard",
			LeaseID:         "lease-host-merge",
			RunID:           "run-host-guard",
			MergeNodeAddr:   "merge.int",
			Epoch:           1,
			RepoURL:         "https://example.com/repo.git",
			CandidateBranch: "sofa/work/run-host-guard/worker.a",
			Sandbox:         hostSandbox,
		}
	}

	t.Run("start_node rejects host sandbox when not dev mode", func(t *testing.T) {
		t.Parallel()
		svc, nodeRep, _ := newHarness(t, false, false)

		_, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", startReq())
		require.Error(t, err)
		assert.Contains(t, err.Error(), `runtime "host"`)
		assert.Contains(t, err.Error(), `sofa server --dev`)
		assert.Empty(t, nodeRep.Reports())
	})

	t.Run("run_merge_candidate rejects host sandbox when not dev mode", func(t *testing.T) {
		t.Parallel()
		svc, _, mergeRep := newHarness(t, false, false)

		_, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", mergeReq())
		require.Error(t, err)
		assert.Contains(t, err.Error(), `runtime "host"`)
		assert.Contains(t, err.Error(), `sofa server --dev`)
		assert.Empty(t, mergeRep.Reports())
	})

	t.Run("start_node rejects host-only qc sandbox when worker sandbox is container", func(t *testing.T) {
		t.Parallel()
		svc, nodeRep, _ := newHarness(t, false, false)

		req := startReq()
		req.Sandboxes = map[string]sandboxspec.SandboxConfig{
			"go_env":    {Runtime: "podman", Image: "ghcr.io/example/go:1.27"},
			"sec_audit": hostSandbox,
		}

		_, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"sec_audit"`)
		assert.Contains(t, err.Error(), `runtime "host"`)
		assert.Contains(t, err.Error(), `sofa server --dev`)
		assert.Empty(t, nodeRep.Reports())
	})

	t.Run("dev mode accepts host sandbox", func(t *testing.T) {
		t.Parallel()
		svc, nodeRep, mergeRep := newHarness(t, true, false)

		startResp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", startReq())
		require.NoError(t, err)
		assert.True(t, startResp.Accepted)

		mergeResp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", mergeReq())
		require.NoError(t, err)
		assert.True(t, mergeResp.Accepted)

		require.Eventually(t, func() bool {
			return len(nodeRep.Reports()) == 1 && len(mergeRep.Reports()) == 1
		}, 2*time.Second, 15*time.Millisecond)
	})

	// Slice 061: a distributed worker that opts in with --allow-host-sandbox must accept host
	// dispatch without --dev mode.
	t.Run("allow-host-sandbox accepts host start_node and merge", func(t *testing.T) {
		t.Parallel()
		svc, nodeRep, mergeRep := newHarness(t, false, true)

		startResp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", startReq())
		require.NoError(t, err)
		assert.True(t, startResp.Accepted)

		mergeResp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", mergeReq())
		require.NoError(t, err)
		assert.True(t, mergeResp.Accepted)

		require.Eventually(t, func() bool {
			return len(nodeRep.Reports()) == 1 && len(mergeRep.Reports()) == 1
		}, 2*time.Second, 15*time.Millisecond)
	})

	t.Run("allow-host-sandbox accepts a host-only qc sandbox next to a container worker sandbox", func(t *testing.T) {
		t.Parallel()
		svc, nodeRep, _ := newHarness(t, false, true)

		req := startReq()
		req.Sandboxes = map[string]sandboxspec.SandboxConfig{
			"go_env":    {Runtime: "podman", Image: "ghcr.io/example/go:1.27"},
			"sec_audit": hostSandbox,
		}

		resp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", req)
		require.NoError(t, err)
		assert.True(t, resp.Accepted)

		require.Eventually(t, func() bool {
			return len(nodeRep.Reports()) == 1
		}, 2*time.Second, 15*time.Millisecond)
	})

	t.Run("rejection reason names the --allow-host-sandbox remedy", func(t *testing.T) {
		t.Parallel()
		svc, _, _ := newHarness(t, false, false)

		_, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", startReq())
		require.Error(t, err)
		assert.Contains(t, err.Error(), `--allow-host-sandbox`)
	})
}

// TestDaemonPropagatesContainerNestingToNodeRequest pins that `container_nesting` survives the
// Dapr service-invocation wire form and reaches the node execution request with no dropped fields,
// so the runner can create the work image store and hand it to the nesting sidecar.
func TestDaemonPropagatesContainerNestingToNodeRequest(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistryClient{}
	nodeRep := &fakeNodeReporter{}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	reqs := make(chan daemon.NodeExecutionRequest, 1)
	d, err := daemon.New(daemon.Options{
		ProcessID:    "proc-nesting-1",
		AppID:        "sofa-worker-proc-nesting-1",
		Registry:     reg,
		BlobStore:    store,
		NodeReporter: nodeRep,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			select {
			case reqs <- req:
			default:
			}
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	startReq := daemon.StartNodeRequest{
		LeaseID:  "lease-nesting-1",
		RunID:    "run-nesting-1",
		NodeAddr: "worker.nesting",
		Epoch:    1,
		RepoURL:  "https://example.com/repo.git",
		Sandboxes: map[string]sandboxspec.SandboxConfig{
			"sandbox.work": {
				Runtime: "podman",
				Image:   "ghcr.io/lonegunmanb/sofa-work:latest",
				ContainerNesting: &sandboxspec.ContainerNestingSpec{
					Runtime:        "podman",
					Image:          sandboxspec.DefaultNestedPodmanImage,
					Privileged:     true,
					StartupTimeout: sandboxspec.DefaultNestingStartupTimeout,
				},
			},
		},
	}

	// Round-trip through JSON exactly like a Dapr service invocation so the wire form is covered.
	raw, err := json.Marshal(startReq)
	require.NoError(t, err)
	var wire daemon.StartNodeRequest
	require.NoError(t, json.Unmarshal(raw, &wire))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", wire)
	require.NoError(t, err)

	select {
	case got := <-reqs:
		sb, ok := got.Sandboxes["sandbox.work"]
		require.True(t, ok, "the work sandbox must reach the node request")
		require.NotNil(t, sb.ContainerNesting, "container_nesting must reach the node execution request")
		assert.Equal(t, "podman", sb.ContainerNesting.Runtime)
		assert.Equal(t, sandboxspec.DefaultNestedPodmanImage, sb.ContainerNesting.Image)
		assert.True(t, sb.ContainerNesting.Privileged)
		assert.Equal(t, sandboxspec.DefaultNestingStartupTimeout, sb.ContainerNesting.StartupTimeout)
	case <-time.After(5 * time.Second):
		t.Fatal("node executor was never invoked")
	}

	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 1
	}, 2*time.Second, 15*time.Millisecond)
}

// ---------------------------------------------------------------------------
// Slice 049d — execute_action
// ---------------------------------------------------------------------------

type fakeActionGitCall struct {
	operation string
	repoURL   string
	branch    string
	commitSHA string
	destDir   string
	leaseSHA  string
}

// fakeActionGitAdapter records every adapter call the built-in action handlers make.
type fakeActionGitAdapter struct {
	mu sync.Mutex

	calls []fakeActionGitCall

	resolveSHA string
	resolveErr error
	prepareErr error
	pushErr    error
}

func (a *fakeActionGitAdapter) record(call fakeActionGitCall) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, call)
}

func (a *fakeActionGitAdapter) Calls() []fakeActionGitCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]fakeActionGitCall{}, a.calls...)
}

func (a *fakeActionGitAdapter) ResolveBranchSHA(_ context.Context, repoURL, branch string, _ nibexecutor.AuthConfig) (string, error) {
	a.record(fakeActionGitCall{operation: "resolve", repoURL: repoURL, branch: branch})
	return a.resolveSHA, a.resolveErr
}

func (a *fakeActionGitAdapter) PrepareWorkspace(_ context.Context, repoURL, fetchBranch, pinSHA, destDir string, _ nibexecutor.AuthConfig) error {
	a.record(fakeActionGitCall{operation: "prepare", repoURL: repoURL, branch: fetchBranch, commitSHA: pinSHA, destDir: destDir})
	return a.prepareErr
}

func (a *fakeActionGitAdapter) HeadSHA(context.Context, string) (string, error) { return "", nil }

func (a *fakeActionGitAdapter) StatusPaths(context.Context, string) ([]nibspec.ChangedPath, error) {
	return nil, nil
}

func (a *fakeActionGitAdapter) RevertPaths(context.Context, string, []string) error { return nil }

func (a *fakeActionGitAdapter) CommitAllAndPush(context.Context, string, string, string, string, nibexecutor.AuthConfig) (string, bool, error) {
	return "", false, nil
}

func (a *fakeActionGitAdapter) PushCommit(_ context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string, _ nibexecutor.AuthConfig) error {
	a.record(fakeActionGitCall{
		operation: "push",
		repoURL:   repoURL,
		branch:    remoteBranch,
		commitSHA: commitSHA,
		destDir:   workspaceDir,
		leaseSHA:  expectedOldRemoteSHA,
	})
	return a.pushErr
}

func (a *fakeActionGitAdapter) BranchContainsSHA(context.Context, string, string, string, nibexecutor.AuthConfig) (string, bool, error) {
	return "", false, nil
}

func (a *fakeActionGitAdapter) SquashCommitsSinceBase(context.Context, string, string, string, string) (string, bool, error) {
	return "", false, nil
}

func (a *fakeActionGitAdapter) DeleteRemoteBranch(context.Context, string, string, nibexecutor.AuthConfig) error {
	return nil
}

func (a *fakeActionGitAdapter) RebaseCandidate(context.Context, string, string, string, string, nibexecutor.AuthConfig) (nibexecutor.RebaseOutcome, error) {
	return nibexecutor.RebaseOutcome{}, nil
}

func (a *fakeActionGitAdapter) IntegrateCandidate(_ context.Context, _, _, _, _ string, _ nibexecutor.MergeStrategy, _ string, _ nibexecutor.AuthConfig) (nibexecutor.RebaseOutcome, error) {
	return nibexecutor.RebaseOutcome{}, nil
}

var _ nibexecutor.GitAdapter = (*fakeActionGitAdapter)(nil)

// withDefaultExecutors fills in the nib executor SPI fakes used by tests that only care about the
// daemon boundary. Concrete sofa action/trap behavior is covered by its internal runtime suites.
func withDefaultExecutors(opts daemon.Options) daemon.Options {
	if opts.ActionExecutor == nil {
		opts.ActionExecutor = fakeActionExecutor{}
	}
	if opts.TrapPoller == nil {
		opts.TrapPoller = fakeTrapPoller{}
	}
	return opts
}

func newActionDaemon(t *testing.T, opts daemon.Options) (*daemon.WorkerDaemon, *fakeService) {
	t.Helper()
	d, err := daemon.New(withDefaultExecutors(opts))
	require.NoError(t, err)
	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))
	return d, svc
}

func actionWireValue(t *testing.T, v cty.Value) daemon.ActionWireValue {
	t.Helper()
	typeJSON, err := ctyjson.MarshalType(v.Type())
	require.NoError(t, err)
	valueJSON, err := ctyjson.Marshal(v, v.Type())
	require.NoError(t, err)
	return daemon.ActionWireValue{TypeJSON: typeJSON, ValueJSON: valueJSON}
}

func decodeActionWire(t *testing.T, w daemon.ActionWireValue) cty.Value {
	t.Helper()
	if len(w.TypeJSON) == 0 {
		if w.Unknown {
			return cty.DynamicVal
		}
		return cty.NilVal
	}
	ty, err := ctyjson.UnmarshalType(w.TypeJSON)
	require.NoError(t, err)
	if w.Unknown || len(w.ValueJSON) == 0 {
		return cty.UnknownVal(ty)
	}
	v, err := ctyjson.Unmarshal(w.ValueJSON, ty)
	require.NoError(t, err)
	return v
}

func actionArgValue(args []string, flag string) string {
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func actionHasArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func actionArgWithSuffix(args []string, suffix string) bool {
	for _, arg := range args {
		if strings.HasSuffix(arg, suffix) {
			return true
		}
	}
	return false
}

func stringPtr(value string) *string { return &value }

func intPtr(value int) *int { return &value }

func hostGreetTool(t *testing.T) plan.ToolSpec {
	t.Helper()
	return plan.ToolSpec{
		ID:         "greet",
		Kind:       "external",
		Program:    []string{"/bin/sh", "-c", `printf '{"echo":"%s"}' "$GREETING"`},
		InputType:  mustMarshalType(t, cty.EmptyObject),
		OutputType: mustMarshalType(t, cty.Object(map[string]cty.Type{"echo": cty.String})),
	}
}

func gitPushConfigWire(t *testing.T, ref, intoURL, fromSHA string) daemon.ActionWireValue {
	t.Helper()
	return actionWireValue(t, cty.ObjectVal(map[string]cty.Value{
		"from": cty.ObjectVal(map[string]cty.Value{
			"kind":        cty.StringVal("worker"),
			"name":        cty.StringVal("caller"),
			"commit_sha":  cty.StringVal(fromSHA),
			"work_branch": cty.StringVal(""),
		}),
		"into": cty.ObjectVal(map[string]cty.Value{
			"kind":    cty.StringVal("source"),
			"address": cty.StringVal("source.repo"),
			"url":     cty.StringVal(intoURL),
			"branch":  cty.StringVal("main"),
		}),
		"ref":              cty.StringVal(ref),
		"force_with_lease": cty.False,
	}))
}

// T001 — host tool in dev mode resolves EnvRefs through the daemon lookup and returns typed output.
func TestWorkerDaemon_ExecuteActionToolHostModeUsesEnvRefs(t *testing.T) {
	const greetingRef = "SOFA_TEST_GREETING"
	var gotGreeting string
	d, svc := newActionDaemon(t, daemon.Options{
		DevMode:    true,
		GitAdapter: &fakeActionGitAdapter{},
		ActionExecutor: fakeActionExecutor{fn: func(_ context.Context, req nibexecutor.ExecuteActionRequest, env nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
			if req.ToolID != "greet" || req.SandboxAddress != "tools" {
				return nibexecutor.ExecuteActionResult{}, fmt.Errorf("unexpected tool binding: %#v", req)
			}
			gotGreeting, _ = env.Lookup(req.EnvRefs["GREETING"])
			return nibexecutor.ExecuteActionResult{
				Output:   cty.ObjectVal(map[string]cty.Value{"echo": cty.StringVal(gotGreeting)}),
				Attempts: 1,
			}, nil
		}},
		ActionLookupEnv: func(key string) (string, bool) {
			if key == greetingRef {
				return "hello", true
			}
			return "", false
		},
		ActionHostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
	})
	_ = d

	req := daemon.ExecuteActionRequest{
		RunID:          "run-1",
		HostNodeAddr:   "build.step",
		Epoch:          4,
		StepIndex:      2,
		Action:         daemon.ActionNodeAddress{Type: "tool", Name: "notify"},
		ToolID:         "greet",
		Tool:           hostGreetTool(t),
		SandboxAddress: "tools",
		Sandbox:        sandboxspec.SandboxConfig{Runtime: "host", Network: "host"},
		EnvRefs:        map[string]string{"GREETING": greetingRef},
		BundleDir:      t.TempDir(),
		WorkspaceDir:   t.TempDir(),
	}

	resp, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	require.Equal(t, 1, resp.Attempts)
	require.Equal(t, "run-1", resp.RunID)
	require.Equal(t, "build.step", resp.HostNodeAddr)
	require.Equal(t, uint64(4), resp.Epoch)
	require.Equal(t, 2, resp.StepIndex)
	assert.Equal(t, "hello", gotGreeting)

	out := decodeActionWire(t, resp.Output)
	require.True(t, out.RawEquals(cty.ObjectVal(map[string]cty.Value{"echo": cty.StringVal("hello")})), "output = %#v", out)
}

// T002 — the daemon enforces the host-sandbox guard for tool actions before any engine runs.
func TestWorkerDaemon_ExecuteActionRejectsHostToolSandboxWhenNotDevMode(t *testing.T) {
	var calls int
	executor := fakeActionExecutor{fn: func(context.Context, nibexecutor.ExecuteActionRequest, nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
		calls++
		return nibexecutor.ExecuteActionResult{Output: cty.ObjectVal(map[string]cty.Value{"echo": cty.StringVal("hello")}), Attempts: 1}, nil
	}}
	_, svc := newActionDaemon(t, daemon.Options{
		GitAdapter:       &fakeActionGitAdapter{},
		ActionExecutor:   executor,
		ActionHostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
	})

	req := daemon.ExecuteActionRequest{
		RunID:          "run-1",
		Action:         daemon.ActionNodeAddress{Type: "tool", Name: "notify"},
		ToolID:         "greet",
		Tool:           hostGreetTool(t),
		SandboxAddress: "tools",
		Sandbox:        sandboxspec.SandboxConfig{Runtime: "host", Network: "host"},
		BundleDir:      t.TempDir(),
		WorkspaceDir:   t.TempDir(),
	}

	_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "action.tool.notify")
	assert.Contains(t, err.Error(), `runtime "host"`)
	assert.Contains(t, err.Error(), "sofa server --dev")
	assert.Zero(t, calls, "the guard must run before the executor is invoked")

	// Slice 061: --allow-host-sandbox on a distributed worker is equivalent to --dev for the
	// tool host gate, so the tool must actually run.
	t.Run("allow-host-sandbox executes the host tool", func(t *testing.T) {
		var allowed int
		allowedExecutor := fakeActionExecutor{fn: func(context.Context, nibexecutor.ExecuteActionRequest, nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
			allowed++
			return nibexecutor.ExecuteActionResult{Output: cty.ObjectVal(map[string]cty.Value{"echo": cty.StringVal("hello")}), Attempts: 1}, nil
		}}
		_, svc := newActionDaemon(t, daemon.Options{
			GitAdapter:       &fakeActionGitAdapter{},
			ActionExecutor:   allowedExecutor,
			ActionHostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
			AllowHostSandbox: true,
		})

		resp, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			RunID:          "run-1",
			Action:         daemon.ActionNodeAddress{Type: "tool", Name: "notify"},
			ToolID:         "greet",
			Tool:           hostGreetTool(t),
			SandboxAddress: "tools",
			Sandbox:        sandboxspec.SandboxConfig{Runtime: "host", Network: "host"},
			BundleDir:      t.TempDir(),
			WorkspaceDir:   t.TempDir(),
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		assert.Equal(t, 1, allowed, "--allow-host-sandbox must let the executor run")
	})

	t.Run("non-tool action with host sandbox is not guard-rejected", func(t *testing.T) {
		fake := &fakeActionGitAdapter{}
		_, svc := newActionDaemon(t, daemon.Options{
			GitAdapter: fake,
			DevMode:    false,
			ActionExecutor: fakeActionExecutor{fn: func(context.Context, nibexecutor.ExecuteActionRequest, nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
				return nibexecutor.ExecuteActionResult{Output: cty.EmptyObjectVal, Attempts: 1, UpdatedBranch: "feat/push"}, nil
			}},
		})
		sha := strings.Repeat("b", 40)

		resp, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			RunID:  "run-1",
			Action: daemon.ActionNodeAddress{Type: "git_push", Name: "push"},
			Config: gitPushConfigWire(t, "feat/push", "https://example.com/repo.git", sha),
			Sandbox: sandboxspec.SandboxConfig{
				Runtime: "host",
				Network: "host",
			},
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.Equal(t, "feat/push", resp.UpdatedBranch)
	})
}

// T003 — the daemon hands the control-plane Git adapter to the injected executor and reports
// every Updated* hand-off field the executor returns.
func TestWorkerDaemon_ExecuteActionDispatchesGitPush(t *testing.T) {
	fake := &fakeActionGitAdapter{}
	sha := strings.Repeat("a", 40)
	repoURL := "https://example.com/repo.git"
	_, svc := newActionDaemon(t, daemon.Options{
		GitAdapter: fake,
		ActionExecutor: fakeActionExecutor{fn: func(ctx context.Context, req nibexecutor.ExecuteActionRequest, env nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
			if env.GitAdapter == nil {
				return nibexecutor.ExecuteActionResult{}, errors.New("git adapter was not forwarded")
			}
			if err := env.GitAdapter.PrepareWorkspace(ctx, repoURL, "main", sha, "/tmp/work", nibexecutor.AuthConfig{}); err != nil {
				return nibexecutor.ExecuteActionResult{}, err
			}
			if err := env.GitAdapter.PushCommit(ctx, "/tmp/work", repoURL, "feat/push", sha, "", nibexecutor.AuthConfig{}); err != nil {
				return nibexecutor.ExecuteActionResult{}, err
			}
			return nibexecutor.ExecuteActionResult{
				Output: cty.ObjectVal(map[string]cty.Value{
					"url":        cty.StringVal(repoURL),
					"ref":        cty.StringVal("feat/push"),
					"commit_sha": cty.StringVal(sha),
				}),
				Attempts:      1,
				UpdatedURL:    repoURL,
				UpdatedBranch: "feat/push",
				UpdatedSHA:    sha,
			}, nil
		}},
	})

	resp, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
		RunID:        "run-1",
		HostNodeAddr: "build.step",
		Epoch:        1,
		StepIndex:    0,
		Action:       daemon.ActionNodeAddress{Type: "git_push", Name: "push"},
		Config:       gitPushConfigWire(t, "feat/push", repoURL, sha),
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	var prepared, pushed bool
	for _, call := range fake.Calls() {
		switch call.operation {
		case "prepare":
			prepared = true
			assert.Equal(t, repoURL, call.repoURL)
			assert.Equal(t, sha, call.commitSHA)
		case "push":
			pushed = true
			assert.Equal(t, "feat/push", call.branch)
			assert.Equal(t, sha, call.commitSHA)
			assert.Equal(t, repoURL, call.repoURL)
		}
	}
	assert.True(t, prepared, "PrepareWorkspace must run")
	assert.True(t, pushed, "PushCommit must run")

	out := decodeActionWire(t, resp.Output)
	require.True(t, out.RawEquals(cty.ObjectVal(map[string]cty.Value{
		"url":        cty.StringVal(repoURL),
		"ref":        cty.StringVal("feat/push"),
		"commit_sha": cty.StringVal(sha),
	})), "output = %#v", out)
	assert.Equal(t, repoURL, resp.UpdatedURL)
	assert.Equal(t, "feat/push", resp.UpdatedBranch)
	assert.Equal(t, sha, resp.UpdatedSHA)
}

// T004 — the daemon forwards the GitHub API base, HTTP client, source credentials and resolver to
// the injected executor, then preserves the typed output and hand-off fields.
func TestWorkerDaemon_ExecuteActionDispatchesGitHubPR(t *testing.T) {
	const secret = "s3cret-token-value"
	sha := strings.Repeat("c", 40)
	fake := &fakeActionGitAdapter{resolveSHA: sha}
	var sawToken bool
	_, svc := newActionDaemon(t, daemon.Options{
		GitAdapter:          fake,
		ActionGitHubAPIBase: "https://api.github.test",
		ActionHTTPClient:    &http.Client{},
		ActionExecutor: fakeActionExecutor{fn: func(_ context.Context, req nibexecutor.ExecuteActionRequest, env nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
			if env.GitAdapter == nil || env.GitHubAPIBase != "https://api.github.test" || env.HTTPClient == nil {
				return nibexecutor.ExecuteActionResult{}, errors.New("github execution env was not forwarded")
			}
			if req.SourceCredentials["source.repo"].TokenRef == nil || *req.SourceCredentials["source.repo"].TokenRef != "GH_TOKEN" {
				return nibexecutor.ExecuteActionResult{}, errors.New("source credential ref was not forwarded")
			}
			value, ok := env.Lookup("GH_TOKEN")
			sawToken = ok && value == secret
			if !ok || value != secret {
				return nibexecutor.ExecuteActionResult{}, errors.New("resolved token was not available to the executor")
			}
			return nibexecutor.ExecuteActionResult{
				Output: cty.ObjectVal(map[string]cty.Value{
					"pr_number":   cty.NumberIntVal(7),
					"pr_url":      cty.StringVal("https://github.com/acme/widget/pull/7"),
					"head_branch": cty.StringVal("feat/x"),
					"base_branch": cty.StringVal("main"),
					"head_sha":    cty.StringVal(sha),
					"token_state": cty.StringVal(env.Redactor.Scrub(value)),
				}),
				Attempts:      1,
				UpdatedBranch: "feat/x",
				UpdatedSHA:    sha,
			}, nil
		}},
		ActionLookupEnv: func(key string) (string, bool) {
			if key == "GH_TOKEN" {
				return secret, true
			}
			return "", false
		},
	})

	config := actionWireValue(t, cty.ObjectVal(map[string]cty.Value{
		"from": cty.ObjectVal(map[string]cty.Value{
			"kind":        cty.StringVal("worker"),
			"name":        cty.StringVal("caller"),
			"commit_sha":  cty.StringVal(sha),
			"work_branch": cty.StringVal("sofa/work/run/caller"),
		}),
		"into": cty.ObjectVal(map[string]cty.Value{
			"kind":    cty.StringVal("source"),
			"address": cty.StringVal("source.repo"),
			"url":     cty.StringVal("https://github.com/acme/widget.git"),
			"branch":  cty.StringVal("main"),
		}),
		"head_branch": cty.StringVal("feat/x"),
		"base_branch": cty.StringVal("main"),
		"title":       cty.StringVal("T"),
		"body":        cty.StringVal("B"),
	}))

	resp, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
		RunID:        "run-1",
		HostNodeAddr: "build.step",
		Epoch:        1,
		StepIndex:    3,
		Action:       daemon.ActionNodeAddress{Type: "github_pr", Name: "open"},
		Config:       config,
		SourceCredentials: map[string]daemon.SourceCredential{
			"source.repo": {TokenRef: stringPtr("GH_TOKEN")},
		},
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.True(t, sawToken, "the daemon resolver must reach the executor")

	out := decodeActionWire(t, resp.Output)
	assert.True(t, cty.NumberIntVal(7).RawEquals(out.GetAttr("pr_number")))
	assert.Equal(t, "feat/x", out.GetAttr("head_branch").AsString())
	assert.Equal(t, "main", out.GetAttr("base_branch").AsString())
	assert.Equal(t, sha, out.GetAttr("head_sha").AsString())
	assert.Equal(t, "[redacted]", out.GetAttr("token_state").AsString())
	assert.Equal(t, "feat/x", resp.UpdatedBranch)
	assert.Equal(t, sha, resp.UpdatedSHA)

	encoded, err := json.Marshal(resp)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), secret, "the resolved token must never appear on the wire")
}

// T005 — deterministic validation order and process ownership.
func TestWorkerDaemon_ExecuteActionValidationAndProcessOwnership(t *testing.T) {
	fake := &fakeActionGitAdapter{}
	d, svc := newActionDaemon(t, daemon.Options{GitAdapter: fake})

	t.Run("missing run_id", func(t *testing.T) {
		_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			Action: daemon.ActionNodeAddress{Type: "git_push", Name: "push"},
		})
		require.EqualError(t, err, "daemon: execute_action requires run_id, action.type, and action.name")
	})

	t.Run("missing action type", func(t *testing.T) {
		_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			RunID:  "run-1",
			Action: daemon.ActionNodeAddress{Name: "push"},
		})
		require.EqualError(t, err, "daemon: execute_action requires run_id, action.type, and action.name")
	})

	t.Run("missing action name", func(t *testing.T) {
		_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			RunID:  "run-1",
			Action: daemon.ActionNodeAddress{Type: "git_push"},
		})
		require.EqualError(t, err, "daemon: execute_action requires run_id, action.type, and action.name")
	})

	t.Run("foreign process id", func(t *testing.T) {
		_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			ProcessID: "someone-else",
			RunID:     "run-1",
			Action:    daemon.ActionNodeAddress{Type: "git_push", Name: "push"},
		})
		require.EqualError(t, err, fmt.Sprintf("daemon: execute_action process_id mismatch: expected %q, active %q", "someone-else", d.ProcessID()))
	})

	assert.Empty(t, fake.Calls(), "validation failures must not reach the git adapter")
}

// T006 — ActionWireValue round-trips cty values and never serializes marks.
func TestActionWireValueRoundTrip(t *testing.T) {
	value := cty.ObjectVal(map[string]cty.Value{
		"name":  cty.StringVal("sofa"),
		"count": cty.NumberIntVal(3),
		"tags":  cty.ListVal([]cty.Value{cty.StringVal("a"), cty.StringVal("b")}),
		"nested": cty.ObjectVal(map[string]cty.Value{
			"flag": cty.True,
		}),
	})

	wire, err := daemon.EncodeActionWireValue(value)
	require.NoError(t, err)
	require.False(t, wire.Unknown)
	require.NotEmpty(t, wire.TypeJSON)
	require.NotEmpty(t, wire.ValueJSON)

	decoded, err := wire.Decode()
	require.NoError(t, err)
	require.True(t, decoded.RawEquals(value))
	assert.JSONEq(t, string(wire.TypeJSON), string(mustMarshalType(t, decoded.Type())))
	assert.JSONEq(t, string(wire.ValueJSON), string(mustMarshalValue(t, decoded)))

	t.Run("marks are stripped on encode", func(t *testing.T) {
		marked := value.Mark(golden.SensitiveMark)
		markedWire, err := daemon.EncodeActionWireValue(marked)
		require.NoError(t, err)
		require.NotEmpty(t, markedWire.ValueJSON)

		unmarked, err := markedWire.Decode()
		require.NoError(t, err)
		require.True(t, unmarked.RawEquals(value))
		assert.False(t, unmarked.IsMarked())
	})

	t.Run("nil sentinel round-trips to DynamicVal", func(t *testing.T) {
		nilWire, err := daemon.EncodeActionWireValue(cty.NilVal)
		require.NoError(t, err)
		assert.True(t, nilWire.Unknown)
		assert.Empty(t, nilWire.TypeJSON)

		decoded, err := nilWire.Decode()
		require.NoError(t, err)
		assert.Equal(t, cty.DynamicVal, decoded, "DynamicVal is the documented absence sentinel")
	})
}

func mustMarshalType(t *testing.T, ty cty.Type) []byte {
	t.Helper()
	out, err := ctyjson.MarshalType(ty)
	require.NoError(t, err)
	return out
}

func mustMarshalValue(t *testing.T, v cty.Value) []byte {
	t.Helper()
	out, err := ctyjson.Marshal(v, v.Type())
	require.NoError(t, err)
	return out
}

// T007 — OneShotContainerRunner builds ephemeral container args through BuildRunArgs.
func TestOneShotContainerRunnerBuildsEphemeralArgs(t *testing.T) {
	var (
		calls      int
		gotRuntime string
		gotArgs    []string
		gotEnv     []string
		gotStdin   []byte
	)
	runner := &daemon.OneShotContainerRunner{Exec: func(_ context.Context, runtimeBin string, args []string, env []string, stdin []byte) (string, string, int, error) {
		calls++
		gotRuntime = runtimeBin
		gotArgs = append([]string{}, args...)
		gotEnv = append([]string{}, env...)
		gotStdin = append([]byte{}, stdin...)
		return "stdout-body", "stderr-body", 7, nil
	}}

	req := nibexecutor.ContainerRunRequest{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "podman",
			Image:   "alpine:latest",
			Network: "none",
		},
		HostWorkspaceDir: t.TempDir(),
		BundleDir:        t.TempDir(),
		ImportsDir:       t.TempDir(),
		ToolsDir:         t.TempDir(),
		Env:              map[string]string{"B_VAR": "2", "A_VAR": "1"},
		Command:          []string{"/bin/tool", "--flag"},
		WorkingDir:       "/workspace/sub",
		Stdin:            []byte(`{"hello":"world"}`),
	}

	first, err := runner.RunOnce(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "podman", gotRuntime)
	assert.Equal(t, "stdout-body", first.Stdout)
	assert.Equal(t, "stderr-body", first.Stderr)
	assert.Equal(t, 7, first.ExitCode)
	assert.Equal(t, []byte(`{"hello":"world"}`), gotStdin)

	require.NotEmpty(t, gotArgs)
	assert.Equal(t, "run", gotArgs[0])
	assert.True(t, actionHasArg(gotArgs, "--rm"))
	assert.True(t, actionHasArg(gotArgs, "--init"))
	assert.Equal(t, "/workspace/sub", actionArgValue(gotArgs, "-w"))
	assert.Equal(t, "/bin/tool", actionArgValue(gotArgs, "--entrypoint"))
	assert.True(t, actionHasArg(gotArgs, "alpine:latest"))
	assert.True(t, actionHasArg(gotArgs, "--flag"))

	name := actionArgValue(gotArgs, "--name")
	require.True(t, strings.HasPrefix(name, "sofa-action-"), "container name = %q", name)
	require.Len(t, strings.TrimPrefix(name, "sofa-action-"), 12)

	assert.True(t, actionArgWithSuffix(gotArgs, ":"+"/.sofa/bundle"+":ro"))
	assert.True(t, actionArgWithSuffix(gotArgs, ":"+"/.sofa/imports"+":ro"))
	assert.True(t, actionArgWithSuffix(gotArgs, ":"+"/.sofa/tools"+":ro"))

	envEntries := []string{}
	for i, arg := range gotArgs {
		if arg == "-e" && i+1 < len(gotArgs) {
			envEntries = append(envEntries, gotArgs[i+1])
		}
	}
	assert.Contains(t, envEntries, "A_VAR=1")
	assert.Contains(t, envEntries, "B_VAR=2")
	assert.Less(t, slices.Index(envEntries, "A_VAR=1"), slices.Index(envEntries, "B_VAR=2"), "env entries must be sorted")

	_, err = runner.RunOnce(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	secondName := actionArgValue(gotArgs, "--name")
	assert.NotEqual(t, name, secondName, "each attempt must use a unique container name")

	t.Run("container nesting is rejected before exec", func(t *testing.T) {
		calls = 0
		nested := req
		nested.Sandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{}
		_, err := runner.RunOnce(context.Background(), nested)
		require.Error(t, err)
		assert.Zero(t, calls, "a nested request must never spawn a container")
	})

	_ = gotEnv
}

// T007b — spawn and cancellation failures keep the original error and still attempt a
// best-effort `<runtime> rm -f <name>` cleanup with no stdin or container env values.
func TestOneShotContainerRunnerCleansUpAfterFailure(t *testing.T) {
	type execCall struct {
		ctxErr  error
		runtime string
		args    []string
		env     []string
		stdin   []byte
	}

	newReq := func() nibexecutor.ContainerRunRequest {
		return nibexecutor.ContainerRunRequest{
			Sandbox: sandboxspec.SandboxConfig{
				Runtime: "podman",
				Image:   "alpine:latest",
				Network: "none",
			},
			HostWorkspaceDir: t.TempDir(),
			BundleDir:        t.TempDir(),
			ImportsDir:       t.TempDir(),
			ToolsDir:         t.TempDir(),
			Env:              map[string]string{"API_TOKEN": "super-secret-value"},
			Command:          []string{"/bin/tool", "--flag"},
			WorkingDir:       "/workspace/sub",
			Stdin:            []byte(`{"hello":"world"}`),
		}
	}

	record := func(calls *[]execCall, runErr error) daemon.ActionContainerExecFunc {
		return func(ctx context.Context, runtimeBin string, args []string, env []string, stdin []byte) (string, string, int, error) {
			*calls = append(*calls, execCall{
				ctxErr:  ctx.Err(),
				runtime: runtimeBin,
				args:    append([]string{}, args...),
				env:     append([]string{}, env...),
				stdin:   append([]byte{}, stdin...),
			})
			if len(*calls) == 1 {
				// Non-empty output and a non-zero exit code make the zero-value assertion
				// meaningful: a leaking implementation cannot pass by accident.
				return "partial-stdout", "partial-stderr", 137, runErr
			}
			return "", "", 0, nil
		}
	}

	// assertCleanup verifies the second invocation is exactly `<runtime> rm -f <name>` using
	// the same runtime binary and container name as the failed run, with nothing else attached.
	assertCleanup := func(t *testing.T, calls []execCall) {
		t.Helper()
		require.Len(t, calls, 2, "the failed run must be followed by one cleanup invocation")
		run, cleanup := calls[0], calls[1]
		assert.Equal(t, "run", run.args[0])
		name := actionArgValue(run.args, "--name")
		require.True(t, strings.HasPrefix(name, "sofa-action-"), "container name = %q", name)
		assert.Equal(t, []string{"rm", "-f", "-v", name}, cleanup.args)
		assert.Equal(t, run.runtime, cleanup.runtime)
		assert.Empty(t, cleanup.env, "cleanup must not receive container env values")
		assert.Empty(t, cleanup.stdin, "cleanup must not receive stdin")
		assert.NoError(t, cleanup.ctxErr, "cleanup must not run under the cancelled parent context")
	}

	t.Run("spawn failure", func(t *testing.T) {
		sentinel := errors.New("fork/exec podman: exec format error")
		var calls []execCall
		runner := &daemon.OneShotContainerRunner{Exec: record(&calls, sentinel)}

		result, err := runner.RunOnce(context.Background(), newReq())
		require.Error(t, err)
		assert.ErrorIs(t, err, sentinel, "the original spawn error must be preserved")
		assert.Equal(t, nibexecutor.ContainerRunResult{}, result, "a failed spawn must not leak output or an exit code")
		assert.Empty(t, result.Stdout)
		assert.Empty(t, result.Stderr)
		assert.Zero(t, result.ExitCode)
		assert.NotContains(t, err.Error(), "super-secret-value")
		assertCleanup(t, calls)
	})

	t.Run("context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var calls []execCall
		runner := &daemon.OneShotContainerRunner{Exec: record(&calls, context.Canceled)}

		result, err := runner.RunOnce(ctx, newReq())
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled, "the cancellation cause must be preserved")
		assert.Equal(t, nibexecutor.ContainerRunResult{}, result)
		assert.Empty(t, result.Stdout)
		assert.Empty(t, result.Stderr)
		assert.Zero(t, result.ExitCode)
		assert.NotContains(t, err.Error(), "super-secret-value")
		assertCleanup(t, calls)
	})
}

// T007d — an isolated-kernel sandbox resolved through ResolveContainerBackend never becomes the
// runtime binary name: katacontainer must dispatch to `nerdctl --runtime io.containerd.kata.v2`.
func TestOneShotContainerRunnerRoutesKataThroughNerdctl(t *testing.T) {
	var (
		calls      int
		gotRuntime string
		gotArgs    []string
	)
	runner := &daemon.OneShotContainerRunner{Exec: func(_ context.Context, runtimeBin string, args []string, env []string, _ []byte) (string, string, int, error) {
		calls++
		gotRuntime = runtimeBin
		gotArgs = append([]string{}, args...)
		return "ok", "", 0, nil
	}}

	req := nibexecutor.ContainerRunRequest{
		Sandbox: sandboxspec.SandboxConfig{
			Runtime: "katacontainer",
			Image:   "alpine:latest",
			Network: "bridge",
		},
		HostWorkspaceDir: t.TempDir(),
		BundleDir:        t.TempDir(),
		ImportsDir:       t.TempDir(),
		ToolsDir:         t.TempDir(),
		Command:          []string{"/bin/tool"},
	}

	result, err := runner.RunOnce(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, "nerdctl", gotRuntime, "katacontainer must never be used as a binary name")
	assert.Equal(t, "ok", result.Stdout)
	assert.Equal(t, "run", gotArgs[0])
	assert.Equal(t, "io.containerd.kata.v2", actionArgValue(gotArgs, "--runtime"))
	// Kata still runs the tool in the foreground of the `run` client.
	assert.False(t, actionHasArg(gotArgs, "-d"), "katacontainer keeps the foreground run path")
	assert.False(t, actionHasArg(gotArgs, "--log-driver=none"), "nerdctl must never be told to drop its log driver")
}

// T007c — the production exec classifies a non-zero exit as a normal result but reports a
// spawn failure or a cancelled context as an error.
func TestActionContainerDefaultExecFailureClassification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture uses a POSIX shell script as the runtime binary")
	}

	t.Run("non-zero exit is a normal result", func(t *testing.T) {
		runtimeBin := filepath.Join(t.TempDir(), "fake-podman")
		script := "#!/bin/sh\nprintf 'out-body'\nprintf 'err-body' >&2\nexit 3\n"
		require.NoError(t, os.WriteFile(runtimeBin, []byte(script), 0o755))

		stdout, stderr, exitCode, err := daemon.DefaultActionContainerExec(context.Background(), runtimeBin, nil, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, "out-body", stdout)
		assert.Equal(t, "err-body", stderr)
		assert.Equal(t, 3, exitCode)
	})

	t.Run("spawn failure is an error", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "no-such-container-runtime")

		stdout, stderr, exitCode, err := daemon.DefaultActionContainerExec(context.Background(), missing, []string{"run"}, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), missing)
		assert.Empty(t, stdout)
		assert.Empty(t, stderr)
		assert.Equal(t, -1, exitCode)
	})

	t.Run("cancelled context preserves the cancellation cause", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, _, _, err := daemon.DefaultActionContainerExec(ctx, "podman", []string{"run"}, nil, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// T008 — tool failures never surface resolved env values.
func TestWorkerDaemon_ExecuteActionToolErrorRedactsEnv(t *testing.T) {
	const (
		secretRef = "SOFA_TEST_TOOL_SECRET"
		secret    = "super-secret-value"
	)

	_, svc := newActionDaemon(t, daemon.Options{
		DevMode:    true,
		GitAdapter: &fakeActionGitAdapter{},
		ActionExecutor: fakeActionExecutor{fn: func(_ context.Context, req nibexecutor.ExecuteActionRequest, env nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
			value, _ := env.Lookup(req.EnvRefs["API_TOKEN"])
			return nibexecutor.ExecuteActionResult{}, errors.New("tool failed with " + value)
		}},
		ActionHostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
		ActionLookupEnv: func(key string) (string, bool) {
			if key == secretRef {
				return secret, true
			}
			return "", false
		},
	})

	_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
		RunID:          "run-1",
		Action:         daemon.ActionNodeAddress{Type: "tool", Name: "notify"},
		ToolID:         "greet",
		Tool:           hostGreetTool(t),
		SandboxAddress: "tools",
		Sandbox:        sandboxspec.SandboxConfig{Runtime: "host", Network: "host"},
		EnvRefs:        map[string]string{"API_TOKEN": secretRef},
		BundleDir:      t.TempDir(),
		WorkspaceDir:   t.TempDir(),
		HasRetry:       true,
		Retry:          daemon.ActionRetry{LifecycleRetries: intPtr(0)},
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret, "the resolved env value must be redacted")
	assert.Contains(t, err.Error(), "[redacted]")
}

// T006 — `poll_trap` runs exactly one probe tool invocation per call and maps the tool's
// `{status, summary}` output to WAITING / PASS without ever holding a worker slot.
func hostProbeTool(t *testing.T, script string) plan.ToolSpec {
	t.Helper()
	return plan.ToolSpec{
		ID:        "probe",
		Kind:      "external",
		Program:   []string{"/bin/sh", "-c", script},
		InputType: mustMarshalType(t, cty.EmptyObject),
		OutputType: mustMarshalType(t, cty.Object(map[string]cty.Type{
			"status":  cty.String,
			"summary": cty.String,
		})),
	}
}

func probeSandboxRef(t *testing.T) daemon.ActionWireValue {
	t.Helper()
	return actionWireValue(t, cty.ObjectVal(map[string]cty.Value{
		"kind":    cty.StringVal("sandbox"),
		"address": cty.StringVal("tools"),
	}))
}

func probeTrapRequest(t *testing.T, tool plan.ToolSpec, script string) daemon.PollTrapRequest {
	t.Helper()
	return daemon.PollTrapRequest{
		RunID:           "run-1",
		HostNodeAddr:    "worker.build",
		Epoch:           7,
		StepIndex:       1,
		Address:         "trap.probe.gate",
		TrapType:        "probe",
		TrapName:        "gate",
		ToolID:          "probe",
		Tool:            tool,
		SandboxAddress:  "tools",
		Sandbox:         sandboxspec.SandboxConfig{Runtime: "host", Network: "host"},
		SandboxRef:      probeSandboxRef(t),
		Input:           actionWireValue(t, cty.EmptyObjectVal),
		PassOn:          []string{"ready"},
		ArmedAtUnixNano: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC).UnixNano(),
	}
}

func TestWorkerDaemon_PollTrapProbeStateMapping(t *testing.T) {
	var calls int
	poller := fakeTrapPoller{fn: func(_ context.Context, req nibexecutor.PollTrapRequest, _ nibexecutor.ExecutionEnv) (nibexecutor.PollTrapResult, error) {
		calls++
		if req.ToolID == "pass" {
			return nibexecutor.PollTrapResult{
				State:  "PASS",
				Output: cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal("ready"), "summary": cty.StringVal("all green")}),
			}, nil
		}
		return nibexecutor.PollTrapResult{
			State:            "WAITING",
			Output:           cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal("pending"), "summary": cty.StringVal("waiting on CI")}),
			PolledAtUnixNano: time.Now().UnixNano(),
		}, nil
	}}

	d, svc := newActionDaemon(t, daemon.Options{
		DevMode:          true,
		ActionHostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
		TrapPoller:       poller,
	})

	req := probeTrapRequest(t, hostProbeTool(t, ""), "")
	req.BundleDir = t.TempDir()
	req.WorkspaceDir = t.TempDir()

	resp, err := invokeFakeHandler[daemon.PollTrapRequest, daemon.PollTrapResponse](t, svc, "poll_trap", req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.Equal(t, "WAITING", resp.State)
	require.Equal(t, int64(7), int64(resp.Epoch))
	assert.Equal(t, 1, resp.StepIndex)
	assert.Equal(t, "run-1", resp.RunID)
	assert.Equal(t, "worker.build", resp.HostNodeAddr)
	assert.NotZero(t, resp.PolledAtUnixNano)
	assert.Equal(t, 1, calls, "exactly one probe invocation per PollTrap call")

	passTool := hostProbeTool(t, "")
	passReq := probeTrapRequest(t, passTool, "")
	passReq.ToolID = "pass"
	passReq.Tool.ID = "pass"
	passReq.BundleDir = t.TempDir()
	passReq.WorkspaceDir = t.TempDir()
	passResp, err := d.PollTrap(context.Background(), passReq)
	require.NoError(t, err)
	assert.Equal(t, "PASS", passResp.State)
	assert.Equal(t, 2, calls)

	out := decodeActionWire(t, passResp.Output)
	require.True(t, out.Type().IsObjectType())
	assert.Equal(t, "ready", out.GetAttr("outcome").AsString())
	assert.Equal(t, "all green", out.GetAttr("summary").AsString())

	assert.Equal(t, 0, d.ActiveTaskCount())
}

// T007 — the `poll_trap` probe path enforces the same host-sandbox guard as `execute_action`.
func TestWorkerDaemon_PollTrapProbeRejectsHostSandboxOutsideDevMode(t *testing.T) {
	t.Run("default worker rejects a host probe sandbox", func(t *testing.T) {
		var calls int
		poller := fakeTrapPoller{fn: func(context.Context, nibexecutor.PollTrapRequest, nibexecutor.ExecutionEnv) (nibexecutor.PollTrapResult, error) {
			calls++
			return nibexecutor.PollTrapResult{State: "PASS"}, nil
		}}

		_, svc := newActionDaemon(t, daemon.Options{
			ActionHostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
			TrapPoller:       poller,
		})

		req := probeTrapRequest(t, hostProbeTool(t, ""), "")
		req.BundleDir = t.TempDir()
		req.WorkspaceDir = t.TempDir()

		_, err := invokeFakeHandler[daemon.PollTrapRequest, daemon.PollTrapResponse](t, svc, "poll_trap", req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "trap.probe.gate")
		assert.Contains(t, err.Error(), "sofa server --dev")
		assert.Contains(t, err.Error(), "--allow-host-sandbox")
		assert.Zero(t, calls, "the guard must run before the poller is invoked")
	})

	// Slice 061: --allow-host-sandbox is an equivalent opt-in for the trap probe gate.
	t.Run("allow-host-sandbox runs the host probe sandbox", func(t *testing.T) {
		var calls int
		poller := fakeTrapPoller{fn: func(context.Context, nibexecutor.PollTrapRequest, nibexecutor.ExecutionEnv) (nibexecutor.PollTrapResult, error) {
			calls++
			return nibexecutor.PollTrapResult{State: "PASS", Output: cty.EmptyObjectVal}, nil
		}}

		_, svc := newActionDaemon(t, daemon.Options{
			ActionHostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
			AllowHostSandbox: true,
			TrapPoller:       poller,
		})

		req := probeTrapRequest(t, hostProbeTool(t, ""), "")
		req.BundleDir = t.TempDir()
		req.WorkspaceDir = t.TempDir()

		resp, err := invokeFakeHandler[daemon.PollTrapRequest, daemon.PollTrapResponse](t, svc, "poll_trap", req)
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		assert.Equal(t, "PASS", resp.State)
		assert.Equal(t, 1, calls, "--allow-host-sandbox must let the poller run")
	})
}

// T008 — `poll_trap` github_pr reads one GitHub API pull request and maps merged/closed.
func TestWorkerDaemon_PollTrapGitHubPRMergedAndClosed(t *testing.T) {
	tokenRef := "GH_TOKEN"
	merged := true
	d, svc := newActionDaemon(t, daemon.Options{
		ActionGitHubAPIBase: "https://api.github.test",
		ActionHTTPClient:    &http.Client{},
		TrapPoller: fakeTrapPoller{fn: func(_ context.Context, _ nibexecutor.PollTrapRequest, env nibexecutor.ExecutionEnv) (nibexecutor.PollTrapResult, error) {
			if env.GitHubAPIBase != "https://api.github.test" || env.HTTPClient == nil {
				return nibexecutor.PollTrapResult{}, errors.New("github poll env was not forwarded")
			}
			if token, ok := env.Lookup(tokenRef); !ok || token != "secret-token" {
				return nibexecutor.PollTrapResult{}, errors.New("github token was not resolvable")
			}
			if merged {
				return nibexecutor.PollTrapResult{
					State: "PASS",
					Output: cty.ObjectVal(map[string]cty.Value{
						"outcome":          cty.StringVal("merged"),
						"merge_commit_sha": cty.StringVal("merge123"),
						"branch":           cty.StringVal("main"),
					}),
					UpdatedURL:    "https://github.com/acme/widgets",
					UpdatedBranch: "main",
					UpdatedSHA:    "merge123",
				}, nil
			}
			return nibexecutor.PollTrapResult{
				State: "PR_CLOSED",
				Details: map[string]string{
					"decision_kind": "trap_pr_closed",
					"pr_number":     "42",
					"options":       "continue_rework,abort_run",
				},
				LastObserved: "closed",
			}, nil
		}},
		ActionLookupEnv: func(key string) (string, bool) {
			if key == tokenRef {
				return "secret-token", true
			}
			return "", false
		},
	})

	baseReq := daemon.PollTrapRequest{
		RunID:        "run-1",
		HostNodeAddr: "merge.publish",
		Epoch:        3,
		StepIndex:    0,
		Address:      "trap.github_pr.pr",
		TrapType:     "github_pr",
		TrapName:     "pr",
		Source: actionWireValue(t, cty.ObjectVal(map[string]cty.Value{
			"kind":    cty.StringVal("source"),
			"address": cty.StringVal("source.repo"),
			"url":     cty.StringVal("https://github.com/acme/widgets"),
		})),
		PRNumber: actionWireValue(t, cty.NumberIntVal(42)),
		PassOn:   []string{"merged"},
		SourceCredentials: map[string]daemon.SourceCredential{
			"source.repo": {TokenRef: stringPtr(tokenRef)},
		},
	}

	resp, err := invokeFakeHandler[daemon.PollTrapRequest, daemon.PollTrapResponse](t, svc, "poll_trap", baseReq)
	require.NoError(t, err)
	assert.Equal(t, "PASS", resp.State)
	assert.Equal(t, "https://github.com/acme/widgets", resp.UpdatedURL, "052b freezes UpdatedURL to the source repository URL")
	assert.Equal(t, "main", resp.UpdatedBranch)
	assert.Equal(t, "merge123", resp.UpdatedSHA)

	out := decodeActionWire(t, resp.Output)
	require.True(t, out.Type().IsObjectType())
	assert.Equal(t, "merged", out.GetAttr("outcome").AsString())
	assert.Equal(t, "merge123", out.GetAttr("merge_commit_sha").AsString())
	assert.Equal(t, "main", out.GetAttr("branch").AsString())

	merged = false
	closedResp, err := d.PollTrap(context.Background(), baseReq)
	require.NoError(t, err)
	assert.Equal(t, "PR_CLOSED", closedResp.State)
	assert.Equal(t, "trap_pr_closed", closedResp.Details["decision_kind"])
	assert.Equal(t, "42", closedResp.Details["pr_number"])
	assert.Equal(t, "continue_rework,abort_run", closedResp.Details["options"])
	assert.Equal(t, "closed", closedResp.LastObserved)
}

// T009 — `poll_trap` validates before any work and never echoes resolved env values.
func TestWorkerDaemon_PollTrapValidationAndProcessOwnership(t *testing.T) {
	const secret = "super-secret-value"
	d, svc := newActionDaemon(t, daemon.Options{
		DevMode: true,
		ActionLookupEnv: func(string) (string, bool) {
			return secret, true
		},
		ActionHostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
	})
	_ = d

	tests := []struct {
		name   string
		mutate func(req *daemon.PollTrapRequest)
		want   string
	}{
		{
			name:   "missing run id",
			mutate: func(req *daemon.PollTrapRequest) { req.RunID = "" },
			want:   "run_id",
		},
		{
			name:   "unknown trap type",
			mutate: func(req *daemon.PollTrapRequest) { req.TrapType = "timer" },
			want:   `unsupported trap type "timer"`,
		},
		{
			name:   "process mismatch",
			mutate: func(req *daemon.PollTrapRequest) { req.ProcessID = "other-process" },
			want:   "process_id mismatch",
		},
		{
			name:   "missing address",
			mutate: func(req *daemon.PollTrapRequest) { req.Address = "" },
			want:   "address and trap_name",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := probeTrapRequest(t, hostProbeTool(t, `printf '{"status":"ready","summary":"ok"}'`), "")
			req.EnvRefs = map[string]string{"GITHUB_TOKEN": "GH_TOKEN"}
			tc.mutate(&req)
			_, err := invokeFakeHandler[daemon.PollTrapRequest, daemon.PollTrapResponse](t, svc, "poll_trap", req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), secret, "error text must never echo a resolved env value")
		})
	}
}

// T010 — the `poll_trap` wire shape is frozen by contracts/poll-trap-endpoint.md, so the JSON
// keys are asserted literally instead of round-tripping the package's own structs.
func TestWorkerDaemon_PollTrapWireJSONShapeIsFrozen(t *testing.T) {
	timeout := int64(600000000000)
	interval := int64(30000000000)
	now := int64(1700000000000000000)

	request, err := json.Marshal(daemon.PollTrapRequest{
		RunID:             "run-1",
		StepIndex:         0,
		Address:           "trap.probe.gate",
		TrapType:          "probe",
		TrapName:          "gate",
		TimeoutNanos:      &timeout,
		PollIntervalNanos: &interval,
		NowNanos:          &now,
	})
	require.NoError(t, err)

	var requestKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(request, &requestKeys))
	for _, key := range []string{"step_index", "timeout_nanos", "poll_interval_nanos", "now_nanos"} {
		assert.Contains(t, requestKeys, key, "request must carry the contract key %q", key)
	}
	for _, key := range []string{"timeout_nanoseconds", "poll_interval_nanoseconds"} {
		assert.NotContains(t, requestKeys, key, "request must not carry the undeclared key %q", key)
	}
	assert.JSONEq(t, "0", string(requestKeys["step_index"]),
		"step_index 0 must still be present on the wire")
	assert.JSONEq(t, "600000000000", string(requestKeys["timeout_nanos"]))
	assert.JSONEq(t, "30000000000", string(requestKeys["poll_interval_nanos"]))

	// The contract shape must decode into the request type unchanged.
	var decoded daemon.PollTrapRequest
	require.NoError(t, json.Unmarshal([]byte(`{"run_id":"run-1","step_index":0,`+
		`"timeout_nanos":600000000000,"poll_interval_nanos":30000000000}`), &decoded))
	require.NotNil(t, decoded.TimeoutNanos)
	assert.Equal(t, timeout, *decoded.TimeoutNanos)
	require.NotNil(t, decoded.PollIntervalNanos)
	assert.Equal(t, interval, *decoded.PollIntervalNanos)
	assert.Equal(t, 0, decoded.StepIndex)

	response, err := json.Marshal(daemon.PollTrapResponse{ProcessID: "daemon-1", RunID: "run-1", StepIndex: 0})
	require.NoError(t, err)
	var responseKeys map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(response, &responseKeys))
	assert.Contains(t, responseKeys, "step_index", "response step_index must never be omitted")
	assert.JSONEq(t, "0", string(responseKeys["step_index"]))
}

// T011 — no resolved env value may cross the `poll_trap` endpoint, on success or on failure.
func TestWorkerDaemon_PollTrapNeverEchoesResolvedEnvValues(t *testing.T) {
	const secret = "ghp-poll-secret-value"
	const ref = "SOFA_TEST_POLL_TOKEN"

	lookup := func(key string) (string, bool) {
		if key == ref {
			return secret, true
		}
		return "", false
	}
	mode := "waiting"
	poller := fakeTrapPoller{fn: func(_ context.Context, req nibexecutor.PollTrapRequest, env nibexecutor.ExecutionEnv) (nibexecutor.PollTrapResult, error) {
		value, _ := env.Lookup(req.EnvRefs["PROBE_TOKEN"])
		switch mode {
		case "pass":
			return nibexecutor.PollTrapResult{
				State:  "PASS",
				Output: cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal("ready"), "summary": cty.StringVal("token=" + value)}),
			}, nil
		case "error":
			return nibexecutor.PollTrapResult{}, fmt.Errorf("%s: tool exploded with %s", req.Address, value)
		default:
			return nibexecutor.PollTrapResult{State: "WAITING", LastObserved: "pending-" + value, Output: cty.EmptyObjectVal}, nil
		}
	}}
	_, svc := newActionDaemon(t, daemon.Options{
		DevMode:          true,
		ActionLookupEnv:  lookup,
		ActionHostEngine: sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{}),
		TrapPoller:       poller,
	})

	probeReq := func() daemon.PollTrapRequest {
		req := probeTrapRequest(t, hostProbeTool(t, ""), "")
		req.BundleDir = t.TempDir()
		req.WorkspaceDir = t.TempDir()
		req.PassOn = []string{"ready"}
		req.EnvRefs = map[string]string{"PROBE_TOKEN": ref}
		return req
	}

	t.Run("waiting", func(t *testing.T) {
		mode = "waiting"
		req := probeReq()
		resp, err := invokeFakeHandler[daemon.PollTrapRequest, daemon.PollTrapResponse](t, svc, "poll_trap", req)
		require.NoError(t, err)
		require.Equal(t, "WAITING", resp.State)
		assert.NotContains(t, resp.LastObserved, secret)

		body, marshalErr := json.Marshal(resp)
		require.NoError(t, marshalErr)
		assert.NotContains(t, string(body), secret, "serialized response must not echo a resolved env value")
	})

	t.Run("pass", func(t *testing.T) {
		mode = "pass"
		req := probeReq()
		resp, err := invokeFakeHandler[daemon.PollTrapRequest, daemon.PollTrapResponse](t, svc, "poll_trap", req)
		require.NoError(t, err)
		require.Equal(t, "PASS", resp.State)

		out := decodeActionWire(t, resp.Output)
		require.True(t, out.Type().IsObjectType(), "typed output must keep its frozen shape")
		assert.Equal(t, "ready", out.GetAttr("outcome").AsString())
		assert.Equal(t, "token=[REDACTED]", out.GetAttr("summary").AsString())

		body, marshalErr := json.Marshal(resp)
		require.NoError(t, marshalErr)
		assert.NotContains(t, string(body), secret, "serialized response must not echo a resolved env value")
	})

	t.Run("runtime error", func(t *testing.T) {
		mode = "error"
		req := probeReq()
		_, err := invokeFakeHandler[daemon.PollTrapRequest, daemon.PollTrapResponse](t, svc, "poll_trap", req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "trap.probe.gate",
			"the failure must come from the executed poll, not from pre-poll validation")
		assert.NotContains(t, err.Error(), secret, "error text must never echo a resolved env value")
	})
}

// assertNoPlaintext fails when any secret still appears verbatim in text.
func assertNoPlaintext(t *testing.T, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(text, secret) {
			t.Errorf("plaintext secret %q leaked into %q", secret, text)
		}
	}
}

// T010 — known secrets must never reach PubSub, the archived JSONL, or the node report, and every
// independent credential source (declared SecretKeys, forced Git auth refs absent from SecretKeys,
// inline provider credentials and provider refs) must be covered.
func TestWorkerDaemon_RedactsSecretsFromNodeLogsAndNodeReport(t *testing.T) {
	const (
		envSecret      = "ghp-managed-node-token-abc123"
		gitToken       = "ghp-forced-git-token-456def"
		sshKey         = "ssh-ed25519-private-blob-789ghi"
		providerKey    = "sk-inline-provider-key-999"
		providerKeyRef = "sk-provider-ref-key-321"
		bearerToken    = "bearer-inline-token-654"
		bearerRefToken = "bearer-ref-token-987"
		publicValue    = "public-non-secret-value"
	)
	gitBasic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + envSecret))

	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	reg := &fakeRegistryClient{}
	pubsub := &fakePubSub{}
	nodeRep := &fakeNodeReporter{}

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-redact-node",
		AppID:             "sofa-worker-proc-redact-node",
		Registry:          reg,
		PubSub:            pubsub,
		BlobStore:         store,
		NodeReporter:      nodeRep,
		HeartbeatInterval: 10 * time.Second,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			require.NotNil(t, env.OnEvent)
			env.OnEvent(harnessruntime.Event{
				EventID: "ev-shell",
				Kind:    harnessruntime.EventToolShellOutput,
				Text: "curl -u x-access-token -H 'Authorization: Basic " + gitBasic +
					"' && export TOKEN=" + envSecret + " while " + publicValue + " stays",
			})
			// The streamed/archived gatekeeper boundary must be covered too.
			env.OnEvent(harnessruntime.Event{
				EventID:      "ev-gatekeeper",
				Kind:         harnessruntime.EventGatekeeperFailure,
				Text:         "gatekeeper command leaked " + gitToken,
				ErrorMessage: "gatekeeper stderr leaked " + sshKey,
			})
			env.OnEvent(harnessruntime.Event{
				EventID:      "ev-provider",
				Kind:         harnessruntime.EventToolExecutionComplete,
				ErrorMessage: "provider accepted " + providerKey + " / " + providerKeyRef + " / " + bearerRefToken,
			})
			env.OnEvent(harnessruntime.Event{
				EventID: "ev-bearer",
				Kind:    harnessruntime.EventToolShellOutput,
				Text:    "using inline bearer " + bearerToken,
			})
			env.OnEvent(harnessruntime.Event{
				EventID:  "ev-ckpt",
				Kind:     harnessruntime.EventToolExecutionComplete,
				ToolName: "sofa_checkpoint",
			})
			return nibexecutor.NodeOutcome{
				Status:         nibexecutor.StatusFailed,
				FailureReason:  "failed with " + envSecret,
				FallbackReason: "fallback " + providerKey,
				PauseReason:    "paused on " + gitBasic,
				ResultJSON:     json.RawMessage(`{"note":"` + envSecret + `","ok":true}`),
			}, errors.New("executor blew up on " + envSecret)
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	gitTokenRef, sshKeyRef := "GIT_TOKEN", "GIT_SSH_KEY"
	providerKeyRefName, bearerRefName := "PROVIDER_KEY_REF", "PROVIDER_BEARER_REF"
	startResp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID: "proc-redact-node",
		LeaseID:   "lease-redact-node",
		RunID:     "run-redact-node",
		NodeAddr:  "worker.build",
		Epoch:     1,
		RepoURL:   "https://example.com/repo.git",
		// Auth refs are deliberately absent from SecretKeys: the daemon must still force them.
		Auth: nibexecutor.AuthConfig{TokenRef: &gitTokenRef, SSHKeyRef: &sshKeyRef},
		ResolvedEnv: map[string]string{
			"MANAGED_TOKEN":       envSecret,
			"PUBLIC_VALUE":        publicValue,
			"GIT_TOKEN":           gitToken,
			"GIT_SSH_KEY":         sshKey,
			"PROVIDER_KEY_REF":    providerKeyRef,
			"PROVIDER_BEARER_REF": bearerRefToken,
		},
		SecretKeys: []string{"MANAGED_TOKEN"},
		ModelProviders: map[string]provider.Config{
			"openai":    {APIKey: stringPtr(providerKey), APIKeyRef: &providerKeyRefName},
			"azure":     {BearerToken: stringPtr(bearerToken), BearerTokenRef: &bearerRefName},
			"anthropic": {APIKeyRef: &providerKeyRefName},
		},
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 1
	}, 5*time.Second, 15*time.Millisecond, "node outcome report must be delivered")

	secrets := []string{envSecret, gitBasic, gitToken, sshKey, providerKey, providerKeyRef, bearerToken, bearerRefToken}

	records := pubsub.Records()
	require.NotEmpty(t, records)
	for _, rec := range records {
		assertNoPlaintext(t, string(rec.Raw), secrets...)
	}
	assert.Contains(t, records[0].Event.Text, "[redacted]", "the streamed text must carry the placeholder")
	assert.Contains(t, records[0].Event.Text, publicValue, "non-secret values must survive redaction")

	var gatekeeper *publishedRecord
	for i := range records {
		if records[i].Event.Kind == "gatekeeper_failure" {
			gatekeeper = &records[i]
			break
		}
	}
	require.NotNil(t, gatekeeper, "the gatekeeper-failure event must be streamed")
	assert.Contains(t, gatekeeper.Event.Text, "[redacted]")
	assert.Contains(t, gatekeeper.Event.Error, "[redacted]")

	logKey := daemon.NodeLogBlobKey("run-redact-node", "worker.build", 1)
	require.Eventually(t, func() bool {
		_, statErr := store.Stat(context.Background(), logKey)
		return statErr == nil
	}, 5*time.Second, 15*time.Millisecond, "checkpoint must flush the JSONL archive")

	rc, _, err := store.Get(context.Background(), logKey, "")
	require.NoError(t, err)
	archived, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assertNoPlaintext(t, string(archived), secrets...)
	assert.Contains(t, string(archived), "[redacted]", "the archived JSONL must carry the placeholder")
	assert.Contains(t, string(archived), "gatekeeper_failure", "the gatekeeper failure must be archived")
	assert.Contains(t, string(archived), publicValue, "non-secret values must survive archiving")

	report := nodeRep.Reports()[0]
	assertNoPlaintext(t, report.Outcome.FailureReason, secrets...)
	assertNoPlaintext(t, report.Outcome.FallbackReason, secrets...)
	assertNoPlaintext(t, report.Outcome.PauseReason, secrets...)
	assertNoPlaintext(t, string(report.Outcome.ResultJSON), secrets...)
	assertNoPlaintext(t, report.ErrMessage, secrets...)
	assert.Contains(t, report.Outcome.FailureReason, "[redacted]")
	assert.Contains(t, report.ErrMessage, "[redacted]")
	assert.True(t, json.Valid([]byte(report.Outcome.ResultJSON)), "redacted ResultJSON must stay valid JSON")
}

// TestWorkerDaemon_RedactsSensitivePlanVarValues proves slice-075 hand-off: sensitive input
// variable values travel as SecretValues (never ResolvedEnv) and are scrubbed from the stream, the
// archived JSONL and the node report, while public values survive.
func TestWorkerDaemon_RedactsSensitivePlanVarValues(t *testing.T) {
	const (
		varSecret   = "sk-plan-var-secret-value-042"
		publicValue = "public-plan-value"
	)

	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	reg := &fakeRegistryClient{}
	pubsub := &fakePubSub{}
	nodeRep := &fakeNodeReporter{}

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-plan-var",
		AppID:             "sofa-worker-proc-plan-var",
		Registry:          reg,
		PubSub:            pubsub,
		BlobStore:         store,
		NodeReporter:      nodeRep,
		HeartbeatInterval: 10 * time.Second,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			require.NotNil(t, env.OnEvent)
			env.OnEvent(harnessruntime.Event{
				EventID: "ev-var",
				Kind:    harnessruntime.EventToolShellOutput,
				Text:    "harness echoed " + varSecret + " while " + publicValue + " stays",
			})
			env.OnEvent(harnessruntime.Event{
				EventID:  "ev-ckpt-var",
				Kind:     harnessruntime.EventToolExecutionComplete,
				ToolName: "sofa_checkpoint",
			})
			return nibexecutor.NodeOutcome{
				Status:        nibexecutor.StatusFailed,
				FailureReason: "failed with " + varSecret,
				PauseReason:   "paused on " + varSecret,
				ResultJSON:    json.RawMessage(`{"note":"` + varSecret + `","ok":true}`),
			}, errors.New("executor blew up on " + varSecret)
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	startResp, err := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:    "proc-plan-var",
		LeaseID:      "lease-plan-var",
		RunID:        "run-plan-var",
		NodeAddr:     "worker.build",
		Epoch:        1,
		RepoURL:      "https://example.com/repo.git",
		ResolvedEnv:  map[string]string{"PUBLIC_VALUE": publicValue},
		SecretValues: []string{varSecret},
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 1
	}, 5*time.Second, 15*time.Millisecond, "node outcome report must be delivered")

	records := pubsub.Records()
	require.NotEmpty(t, records)
	for _, rec := range records {
		assertNoPlaintext(t, string(rec.Raw), varSecret)
	}
	assert.Contains(t, records[0].Event.Text, "[redacted]")
	assert.Contains(t, records[0].Event.Text, publicValue)

	logKey := daemon.NodeLogBlobKey("run-plan-var", "worker.build", 1)
	require.Eventually(t, func() bool {
		_, statErr := store.Stat(context.Background(), logKey)
		return statErr == nil
	}, 5*time.Second, 15*time.Millisecond, "checkpoint must flush the JSONL archive")

	rc, _, err := store.Get(context.Background(), logKey, "")
	require.NoError(t, err)
	archived, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assertNoPlaintext(t, string(archived), varSecret)
	assert.Contains(t, string(archived), "[redacted]", "the archived JSONL must carry the placeholder")

	report := nodeRep.Reports()[0]
	assertNoPlaintext(t, report.Outcome.FailureReason, varSecret)
	assertNoPlaintext(t, report.Outcome.PauseReason, varSecret)
	assertNoPlaintext(t, string(report.Outcome.ResultJSON), varSecret)
	assertNoPlaintext(t, report.ErrMessage, varSecret)
	assert.True(t, json.Valid([]byte(report.Outcome.ResultJSON)), "redacted ResultJSON must stay valid JSON")
}

// T013 — ResultJSON is scrubbed token-wise so non-string tokens stay valid JSON and JSON-escaped
// values are still redacted. Secret-free payloads must round-trip byte-identically.
func TestWorkerDaemon_RedactsResultJSONTokens(t *testing.T) {
	const (
		numericSecret = "31337"
		escapedSecret = `pa"ss\word-99`
	)
	quotedMarker := `pa\"ss\\word-99`

	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	nodeRep := &fakeNodeReporter{}
	resultJSONs := [][]byte{
		[]byte(`{"exit_code":31337,"note":"ok"}`),
		[]byte(`{"note":"` + quotedMarker + `","ok":true}`),
		[]byte(`{"plain":[1,2,3],"text":"nothing secret here"}`),
	}

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-json-redact",
		AppID:             "sofa-worker-proc-json-redact",
		Registry:          &fakeRegistryClient{},
		BlobStore:         store,
		NodeReporter:      nodeRep,
		HeartbeatInterval: 10 * time.Second,
		NodeExecutor: funcNodeExecutor(func(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			idx := req.Epoch - 1
			require.Less(t, int(idx), len(resultJSONs))
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				ResultJSON: json.RawMessage(resultJSONs[idx]),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	start := func(epoch uint64) {
		resp, startErr := invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
			ProcessID:   "proc-json-redact",
			LeaseID:     fmt.Sprintf("lease-json-%d", epoch),
			RunID:       fmt.Sprintf("run-json-%d", epoch),
			NodeAddr:    "worker.build",
			Epoch:       epoch,
			RepoURL:     "https://example.com/repo.git",
			ResolvedEnv: map[string]string{"NUM_TOKEN": numericSecret, "ESCAPED_TOKEN": escapedSecret},
			SecretKeys:  []string{"NUM_TOKEN", "ESCAPED_TOKEN"},
		})
		require.NoError(t, startErr)
		require.True(t, resp.Accepted)
	}

	start(1)
	start(2)
	start(3)
	require.Eventually(t, func() bool {
		return len(nodeRep.Reports()) == 3
	}, 5*time.Second, 15*time.Millisecond, "every node outcome must be delivered")

	var numericReport, escapedReport, plainReport daemon.NodeOutcomeReport
	for _, rep := range nodeRep.Reports() {
		switch rep.RunID {
		case "run-json-1":
			numericReport = rep
		case "run-json-2":
			escapedReport = rep
		case "run-json-3":
			plainReport = rep
		}
	}

	// A numeric token equal to a secret cannot be replaced in place without corrupting the JSON, so
	// it must become the placeholder string and stay valid.
	require.True(t, json.Valid(numericReport.Outcome.ResultJSON), "ResultJSON = %s", numericReport.Outcome.ResultJSON)
	assertNoPlaintext(t, string(numericReport.Outcome.ResultJSON), numericSecret)
	assert.Contains(t, string(numericReport.Outcome.ResultJSON), `"[redacted]"`)
	var numericDoc map[string]any
	require.NoError(t, json.Unmarshal(numericReport.Outcome.ResultJSON, &numericDoc))
	assert.Equal(t, redact.Placeholder, numericDoc["exit_code"])
	assert.Equal(t, "ok", numericDoc["note"])

	// A value carrying quotes/backslashes is JSON-escaped on the wire, so only a token-aware scrub
	// can match it.
	require.True(t, json.Valid(escapedReport.Outcome.ResultJSON), "ResultJSON = %s", escapedReport.Outcome.ResultJSON)
	assertNoPlaintext(t, string(escapedReport.Outcome.ResultJSON), escapedSecret, quotedMarker)
	assert.Contains(t, string(escapedReport.Outcome.ResultJSON), "[redacted]")

	// The secret-free payload is returned byte-identically.
	assert.Equal(t, string(resultJSONs[2]), string(plainReport.Outcome.ResultJSON))

	// The production reporter sends the RawMessage through the Dapr actor client; the report must
	// serialize to valid JSON with no plaintext anywhere.
	for _, rep := range []daemon.NodeOutcomeReport{numericReport, escapedReport, plainReport} {
		encoded, encErr := json.Marshal(rep)
		require.NoError(t, encErr)
		require.True(t, json.Valid(encoded))
		assertNoPlaintext(t, string(encoded), numericSecret, escapedSecret)
	}
}

// T011 — merge reports (failure report, err message and gatekeeper failure) are scrubbed.
func TestWorkerDaemon_RedactsSecretsFromMergeReport(t *testing.T) {
	const envSecret = "ghp-merge-token-xyz789"

	mergeRep := &fakeMergeReporter{}
	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-redact-merge",
		AppID:         "sofa-worker-proc-redact-merge",
		Registry:      &fakeRegistryClient{},
		MergeReporter: mergeRep,
		MergeExecutor: funcMergeExecutor(func(context.Context, daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			return daemon.MergeCandidateResult{
				Status:        nibexecutor.MergeStatusReworkSource,
				FailureReport: "gatekeeper rejected " + envSecret,
				GatekeeperFailure: &sandboxruntime.GatekeeperFailure{
					Name:       "lint-" + envSecret,
					Command:    []string{"sh", "-c", "echo " + envSecret},
					DirtyFiles: []string{"secrets/" + envSecret + ".txt", "README.md"},
					Stdout:     "stdout says " + envSecret,
					Stderr:     "stderr says " + envSecret,
					ExitCode:   1,
				},
			}, errors.New("merge aborted: " + envSecret)
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	resp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:       "proc-redact-merge",
		RequestID:       "mreq-redact",
		LeaseID:         "lease-redact-merge",
		RunID:           "run-redact-merge",
		MergeNodeAddr:   "merge.int",
		Epoch:           1,
		RepoURL:         "https://example.com/repo.git",
		CandidateBranch: "sofa/work/run-redact-merge/w1",
		ResolvedEnv:     map[string]string{"MANAGED_GIT_TOKEN": envSecret},
		SecretKeys:      []string{"MANAGED_GIT_TOKEN"},
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	require.Eventually(t, func() bool {
		return len(mergeRep.Reports()) == 1
	}, 5*time.Second, 15*time.Millisecond, "merge outcome report must be delivered")

	report := mergeRep.Reports()[0]
	assertNoPlaintext(t, report.Result.FailureReport, envSecret)
	assertNoPlaintext(t, report.ErrMessage, envSecret)
	require.NotNil(t, report.Result.GatekeeperFailure)
	gk := report.Result.GatekeeperFailure

	// Exact assertions: an implementation that dropped the list contents would still pass a pure
	// per-element loop, so the lengths and every populated index are pinned.
	assert.Equal(t, "gatekeeper rejected [redacted]", report.Result.FailureReport)
	assert.Contains(t, report.ErrMessage, "[redacted]")
	assert.Equal(t, "lint-[redacted]", gk.Name)
	require.Len(t, gk.Command, 3)
	assert.Equal(t, "sh", gk.Command[0], "non-secret command elements must be preserved")
	assert.Equal(t, "-c", gk.Command[1], "non-secret command elements must be preserved")
	assert.Equal(t, "echo [redacted]", gk.Command[2], "the secret-bearing command element must be redacted")
	require.Len(t, gk.DirtyFiles, 2)
	assert.Equal(t, "secrets/[redacted].txt", gk.DirtyFiles[0])
	assert.Equal(t, "README.md", gk.DirtyFiles[1], "non-secret paths must be preserved")
	assert.Equal(t, "stdout says [redacted]", gk.Stdout)
	assert.Equal(t, "stderr says [redacted]", gk.Stderr)
	assert.Equal(t, 1, gk.ExitCode, "non-string gatekeeper fields must be preserved")
}

// T012 — action failures and hand-off fields never echo a resolved secret.
func TestWorkerDaemon_ExecuteActionRedactsSecretsFromErrorsAndHandOffFields(t *testing.T) {
	const (
		secret = "ghp-action-push-token-4242"
		ref    = "PUSH_TOKEN"
	)
	sha := strings.Repeat("a", 40)

	newOpts := func(fake *fakeActionGitAdapter) daemon.Options {
		return daemon.Options{
			GitAdapter: fake,
			ActionLookupEnv: func(key string) (string, bool) {
				if key == ref {
					return secret, true
				}
				return "", false
			},
		}
	}

	t.Run("push error", func(t *testing.T) {
		fake := &fakeActionGitAdapter{pushErr: errors.New("push failed: " + secret)}
		opts := newOpts(fake)
		opts.ActionExecutor = fakeActionExecutor{fn: func(_ context.Context, req nibexecutor.ExecuteActionRequest, env nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
			value, _ := env.Lookup(req.EnvRefs["API_TOKEN"])
			return nibexecutor.ExecuteActionResult{}, errors.New("push failed: " + value)
		}}
		_, svc := newActionDaemon(t, opts)

		_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			RunID:      "run-1",
			Action:     daemon.ActionNodeAddress{Type: "git_push", Name: "push"},
			Config:     gitPushConfigWire(t, "feat/redact", "https://example.com/repo.git", sha),
			EnvRefs:    map[string]string{"API_TOKEN": ref},
			SecretKeys: []string{ref},
			HasRetry:   true,
			Retry:      daemon.ActionRetry{LifecycleRetries: intPtr(0)},
		})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secret, "the resolved env value must be redacted from executor errors")
		assert.Contains(t, err.Error(), "[redacted]")
	})

	t.Run("hand-off fields", func(t *testing.T) {
		fake := &fakeActionGitAdapter{}
		opts := newOpts(fake)
		opts.ActionExecutor = fakeActionExecutor{fn: func(_ context.Context, req nibexecutor.ExecuteActionRequest, env nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
			value, _ := env.Lookup(req.EnvRefs["API_TOKEN"])
			return nibexecutor.ExecuteActionResult{Output: cty.EmptyObjectVal, Attempts: 1, UpdatedBranch: "feat/" + value, UpdatedSHA: sha}, nil
		}}
		_, svc := newActionDaemon(t, opts)

		resp, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			RunID:      "run-1",
			Action:     daemon.ActionNodeAddress{Type: "git_push", Name: "push"},
			Config:     gitPushConfigWire(t, "feat/"+secret, "https://example.com/repo.git", sha),
			EnvRefs:    map[string]string{"API_TOKEN": ref},
			SecretKeys: []string{ref},
		})
		require.NoError(t, err)
		assert.NotContains(t, resp.UpdatedBranch, secret)
		assert.Contains(t, resp.UpdatedBranch, "[redacted]")
		assert.Equal(t, sha, resp.UpdatedSHA)
	})

	t.Run("source credential error", func(t *testing.T) {
		fake := &fakeActionGitAdapter{resolveErr: errors.New("resolve failed: " + secret)}
		opts := newOpts(fake)
		opts.ActionLookupEnv = func(key string) (string, bool) {
			if key == "PR_TOKEN" {
				return secret, true
			}
			return "", false
		}
		opts.ActionExecutor = fakeActionExecutor{fn: func(_ context.Context, req nibexecutor.ExecuteActionRequest, env nibexecutor.ExecutionEnv) (nibexecutor.ExecuteActionResult, error) {
			ref := req.SourceCredentials["source.repo"].TokenRef
			if ref == nil || *ref != "PR_TOKEN" {
				return nibexecutor.ExecuteActionResult{}, errors.New("source credential ref was not forwarded")
			}
			value, _ := env.Lookup(*ref)
			return nibexecutor.ExecuteActionResult{}, errors.New("resolve failed: " + value)
		}}
		_, svc := newActionDaemon(t, opts)

		_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			RunID:  "run-1",
			Action: daemon.ActionNodeAddress{Type: "github_pr", Name: "open"},
			Config: actionWireValue(t, cty.ObjectVal(map[string]cty.Value{
				"from": cty.ObjectVal(map[string]cty.Value{
					"kind":        cty.StringVal("worker"),
					"name":        cty.StringVal("caller"),
					"commit_sha":  cty.StringVal(sha),
					"work_branch": cty.StringVal("sofa/work/run/caller"),
				}),
				"into": cty.ObjectVal(map[string]cty.Value{
					"kind":    cty.StringVal("source"),
					"address": cty.StringVal("source.repo"),
					"url":     cty.StringVal("https://github.com/acme/widget.git"),
					"branch":  cty.StringVal("main"),
				}),
				"head_branch": cty.StringVal("feat/x"),
				"base_branch": cty.StringVal("main"),
				"title":       cty.StringVal("T"),
				"body":        cty.StringVal("B"),
			})),
			// The only credential source here is the source-credential lookup: no EnvRefs and
			// no SecretKeys, so a green assertion proves SourceCredentials refs are collected.
			SourceCredentials: map[string]daemon.SourceCredential{
				"source.repo": {TokenRef: stringPtr("PR_TOKEN")},
			},
			HasRetry: true,
			Retry:    daemon.ActionRetry{LifecycleRetries: intPtr(0)},
		})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secret, "the source credential value must be redacted from executor errors")
		assert.Contains(t, err.Error(), "[redacted]")
	})

	t.Run("config decode error", func(t *testing.T) {
		fake := &fakeActionGitAdapter{}
		_, svc := newActionDaemon(t, newOpts(fake))

		tyJSON := `["object",{"name":"string"}]`
		_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			RunID:  "run-1",
			Action: daemon.ActionNodeAddress{Type: "git_push", Name: "push"},
			Config: daemon.ActionWireValue{
				TypeJSON:  []byte(tyJSON),
				ValueJSON: []byte(`{"` + secret + `":"x"}`),
			},
			EnvRefs:    map[string]string{"API_TOKEN": ref},
			SecretKeys: []string{ref},
		})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), secret, "request-derived decode diagnostics must be redacted")
		assert.Contains(t, err.Error(), "[redacted]")
	})

	t.Run("secret-free decode error unchanged", func(t *testing.T) {
		fake := &fakeActionGitAdapter{}
		_, svc := newActionDaemon(t, newOpts(fake))

		_, err := invokeFakeHandler[daemon.ExecuteActionRequest, daemon.ExecuteActionResponse](t, svc, "execute_action", daemon.ExecuteActionRequest{
			RunID:  "run-1",
			Action: daemon.ActionNodeAddress{Type: "git_push", Name: "push"},
			Config: daemon.ActionWireValue{
				TypeJSON:  []byte(`["object",{"name":"string"}]`),
				ValueJSON: []byte(`{"harmless":"x"}`),
			},
			EnvRefs:    map[string]string{"API_TOKEN": ref},
			SecretKeys: []string{ref},
		})
		require.Error(t, err)
		assert.Equal(t, `daemon: execute_action decode config: unsupported attribute "harmless"`, err.Error())
		assert.NotContains(t, err.Error(), "[redacted]")
	})
}

// presignedTestRegistry is a stand-in object store: it serves GET/HEAD bodies with the
// sofa digest metadata header and records presigned PUT uploads.
type presignedTestRegistry struct {
	server *httptest.Server

	mu      sync.Mutex
	objects map[string][]byte
	digests map[string]string
	gets    []string
	puts    []presignedPutRecord
}

type presignedPutRecord struct {
	Path       string
	ContentLen int64
	Digest     string
	Body       []byte
}

func newPresignedTestRegistry(t *testing.T) *presignedTestRegistry {
	t.Helper()
	registry := &presignedTestRegistry{objects: map[string][]byte{}, digests: map[string]string{}}
	registry.server = httptest.NewServer(http.HandlerFunc(registry.handle))
	t.Cleanup(registry.server.Close)
	return registry
}

func objectPath(key string) string { return "/objects/" + key }

func (r *presignedTestRegistry) setObject(key string, payload []byte) {
	sum := sha256.Sum256(payload)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.objects[objectPath(key)] = payload
	r.digests[objectPath(key)] = hex.EncodeToString(sum[:])
}

func (r *presignedTestRegistry) urlFor(key string) string { return r.server.URL + objectPath(key) }

func (r *presignedTestRegistry) getCount(key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, path := range r.gets {
		if path == objectPath(key) {
			count++
		}
	}
	return count
}

func (r *presignedTestRegistry) putRecords() []presignedPutRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]presignedPutRecord, len(r.puts))
	copy(out, r.puts)
	return out
}

func (r *presignedTestRegistry) handle(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	defer r.mu.Unlock()
	switch req.Method {
	case http.MethodPut:
		r.puts = append(r.puts, presignedPutRecord{
			Path:       req.URL.Path,
			ContentLen: req.ContentLength,
			Digest:     req.Header.Get("X-Amz-Meta-Sofa-Sha256"),
			Body:       body,
		})
		r.objects[req.URL.Path] = body
		sum := sha256.Sum256(body)
		r.digests[req.URL.Path] = hex.EncodeToString(sum[:])
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		payload, ok := r.objects[req.URL.Path]
		if !ok {
			http.NotFound(w, req)
			return
		}
		r.gets = append(r.gets, req.URL.Path)
		w.Header().Set("X-Amz-Meta-Sofa-Sha256", r.digests[req.URL.Path])
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_, _ = w.Write(payload)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// staticMinter mints GET/PUT URLs pointing at the test registry and counts minting calls.
type staticMinter struct {
	registry *presignedTestRegistry
	getCalls atomic.Int32
	putCalls atomic.Int32
}

func (m *staticMinter) MintGetURL(_ context.Context, key string) (blob.PresignedURL, error) {
	m.getCalls.Add(1)
	return blob.PresignedURL{
		URL:       m.registry.urlFor(key),
		Method:    http.MethodGet,
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}, nil
}

func (m *staticMinter) MintPutURL(_ context.Context, key, sha256Hex string, _ int64) (blob.PresignedURL, error) {
	m.putCalls.Add(1)
	return blob.PresignedURL{
		URL:       m.registry.urlFor(key),
		Method:    http.MethodPut,
		ExpiresAt: time.Now().Add(10 * time.Minute),
		Headers:   map[string]string{"X-Amz-Meta-Sofa-Sha256": sha256Hex},
	}, nil
}

// localStorePlanBytes uploads the standard daemon test plan through a throwaway local
// store so zero-credential tests can serve the exact archive bytes over HTTP.
func localStorePlanBytes(t *testing.T, runID string) ([]byte, string) {
	t.Helper()
	localStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	meta, _ := buildDaemonTestPlanBlob(t, localStore, runID, true)
	rc, _, err := localStore.Get(context.Background(), meta.Key, meta.SHA256)
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	payload, err := io.ReadAll(rc)
	require.NoError(t, err)
	return payload, meta.Key
}

func waitForNodeReports(t *testing.T, reporter *fakeNodeReporter, want int) []daemon.NodeOutcomeReport {
	t.Helper()
	require.Eventually(t, func() bool { return len(reporter.Reports()) == want }, 5*time.Second, 15*time.Millisecond)
	return reporter.Reports()
}

func TestWorkerDaemon_ZeroCredentialNodeTaskUsesPresignedStore(t *testing.T) {
	t.Parallel()

	archive, planKey := localStorePlanBytes(t, "run-zerocred-1")
	registry := newPresignedTestRegistry(t)
	registry.setObject(planKey, archive)
	importKey := "runs/run-zerocred-1/imports/extra.bin"
	importPayload := []byte("imported artifact\n")
	registry.setObject(importKey, importPayload)

	minter := &staticMinter{registry: registry}
	var mintedFor []string
	var mintedMu sync.Mutex

	type runnerObservation struct {
		taskStore    blob.Store
		importBytes  []byte
		unknownErr   error
		ungrantedErr error
		minterGets   int32
	}
	var (
		obsMu sync.Mutex
		obs   []runnerObservation
	)

	var nodeRep = &fakeNodeReporter{}
	workerTempDir := filepath.Join(t.TempDir(), "worker-tmp")

	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-zerocred-1",
		AppID:         "sofa-worker-proc-zerocred-1",
		Registry:      &fakeRegistryClient{},
		BlobStore:     nil, // zero-credential mode: no global S3 store at all
		NodeReporter:  nodeRep,
		MergeReporter: &fakeMergeReporter{},
		TempDir:       workerTempDir,
		TaskBlobURLMinter: func(_ context.Context, runID, nodeAddr string, _ uint64) (presigned.URLMinter, error) {
			mintedMu.Lock()
			mintedFor = append(mintedFor, runID+"/"+nodeAddr)
			mintedMu.Unlock()
			return minter, nil
		},
		NodeExecutor: funcNodeExecutor(func(ctx context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			env.OnEvent(harnessruntime.Event{Kind: harnessruntime.EventAssistantMessage, Text: "zero-cred node finished"})
			store, ok := daemon.TaskBlobStoreFromContext(ctx)
			observation := runnerObservation{taskStore: store}
			if !ok || store == nil {
				observation.unknownErr = errors.New("no per-task blob store in task context")
			} else if rc, _, gErr := store.Get(ctx, importKey, ""); gErr != nil {
				observation.unknownErr = gErr
			} else {
				func() {
					defer func() { _ = rc.Close() }()
					payload, rErr := io.ReadAll(rc)
					observation.importBytes = payload
					observation.unknownErr = rErr
				}()
				// A key the request never granted must fail closed even though a read
				// minter is wired: presigned_get_urls is the only read capability.
				_, _, observation.ungrantedErr = store.Get(ctx, "runs/run-zerocred-1/artifacts/ungranted.zip", "")
				observation.minterGets = minter.getCalls.Load()
			}
			obsMu.Lock()
			obs = append(obs, observation)
			obsMu.Unlock()
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	presignedGet := map[string]string{
		planKey:   registry.urlFor(planKey),
		importKey: registry.urlFor(importKey),
	}
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:        "proc-zerocred-1",
		LeaseID:          "lease-zc-1",
		RunID:            "run-zerocred-1",
		NodeAddr:         "worker.a",
		Epoch:            1,
		RepoURL:          "https://example.com/repo.git",
		PlanBlobKey:      planKey,
		PlanSHA256:       registry.digests[objectPath(planKey)],
		BundlePath:       "config",
		PresignedGetURLs: presignedGet,
	})
	require.NoError(t, err)

	report := waitForNodeReports(t, nodeRep, 1)[0]
	assert.Equal(t, nibexecutor.StatusSucceeded, report.Outcome.Status, report.ErrMessage)

	obsMu.Lock()
	require.Len(t, obs, 1)
	observation := obs[0]
	obsMu.Unlock()
	require.NoError(t, observation.unknownErr)
	assert.Equal(t, importPayload, observation.importBytes)
	assert.ErrorIs(t, observation.ungrantedErr, blob.ErrPresignerUnavailable)
	assert.Contains(t, observation.ungrantedErr.Error(), "zero-credential mode requires presigned_get_urls")
	assert.Equal(t, int32(0), observation.minterGets, "an ungranted key must never mint read capability")
	require.NotNil(t, observation.taskStore, "runner must receive the per-task presigned store, never a global one")
	presignedStore, ok := observation.taskStore.(*presigned.Store)
	require.True(t, ok, "runner must receive a *presigned.Store in zero-credential mode")
	assert.True(t, presignedStore.SupportsPut(), "node tasks must be able to archive logs and checkpoints")

	mintedMu.Lock()
	assert.Contains(t, mintedFor, "run-zerocred-1/worker.a")
	mintedMu.Unlock()
	assert.Equal(t, int32(0), minter.getCalls.Load(), "GETs must be served by the presigned_get_urls seed")
	assert.Equal(t, 1, registry.getCount(planKey))

	bundleGlob, err := filepath.Glob(filepath.Join(workerTempDir, "bundles", "run-zerocred-1", "config", "policy.txt"))
	require.NoError(t, err)
	require.Len(t, bundleGlob, 1)
	content, err := os.ReadFile(bundleGlob[0])
	require.NoError(t, err)
	assert.Equal(t, "Never hallucinate\n", string(content))

	puts := registry.putRecords()
	require.Len(t, puts, 1, "the node log must be archived through the per-task store")
	assert.Equal(t, objectPath(daemon.NodeLogBlobKey("run-zerocred-1", "worker.a", 1)), puts[0].Path)
	assert.NotEmpty(t, puts[0].Digest)
	assert.Equal(t, int64(len(puts[0].Body)), puts[0].ContentLen)
	assert.Contains(t, string(puts[0].Body), "zero-cred node finished")
	assert.Equal(t, int32(1), minter.putCalls.Load())

	// The bundle marker is reused: a second node task of the same run must not re-download.
	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:        "proc-zerocred-1",
		LeaseID:          "lease-zc-2",
		RunID:            "run-zerocred-1",
		NodeAddr:         "worker.b",
		Epoch:            1,
		RepoURL:          "https://example.com/repo.git",
		PlanBlobKey:      planKey,
		PlanSHA256:       registry.digests[objectPath(planKey)],
		BundlePath:       "config",
		PresignedGetURLs: presignedGet,
	})
	require.NoError(t, err)
	report = waitForNodeReports(t, nodeRep, 2)[1]
	assert.Equal(t, nibexecutor.StatusSucceeded, report.Outcome.Status, report.ErrMessage)
	assert.Equal(t, 1, registry.getCount(planKey), "extracted bundle must be reused across node tasks of the same run")
}

func TestWorkerDaemon_ZeroCredentialMergeTaskUsesPresignedStore(t *testing.T) {
	t.Parallel()

	archive, planKey := localStorePlanBytes(t, "run-zerocred-merge")
	registry := newPresignedTestRegistry(t)
	registry.setObject(planKey, archive)

	var (
		mu       sync.Mutex
		mergeReq daemon.MergeCandidateRequest
	)
	mergeRep := &fakeMergeReporter{}

	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-zerocred-merge",
		AppID:         "sofa-worker-proc-zerocred-merge",
		Registry:      &fakeRegistryClient{},
		BlobStore:     nil,
		NodeReporter:  &fakeNodeReporter{},
		MergeReporter: mergeRep,
		TempDir:       filepath.Join(t.TempDir(), "worker-tmp"),
		MergeExecutor: funcMergeExecutor(func(_ context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			mu.Lock()
			mergeReq = req
			mu.Unlock()
			return daemon.MergeCandidateResult{
				Status:          nibexecutor.MergeStatusSucceeded,
				LatestTargetSHA: strings.Repeat("c", 40),
				MergedCommitSHA: strings.Repeat("c", 40),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err = invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
		ProcessID:        "proc-zerocred-merge",
		RequestID:        "mreq-zc-1",
		LeaseID:          "lease-zc-m-1",
		RunID:            "run-zerocred-merge",
		MergeNodeAddr:    "merge.final",
		Epoch:            1,
		RepoURL:          "https://example.com/repo.git",
		CandidateBranch:  "sofa/work/run-zerocred-merge/worker.a",
		PlanBlobKey:      planKey,
		PlanSHA256:       registry.digests[objectPath(planKey)],
		BundlePath:       "config",
		PresignedGetURLs: map[string]string{planKey: registry.urlFor(planKey)},
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(mergeRep.Reports()) == 1 }, 5*time.Second, 15*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, mergeReq.BundleDir)
	content, err := os.ReadFile(filepath.Join(mergeReq.BundleDir, "config", "policy.txt"))
	require.NoError(t, err)
	assert.Equal(t, "Never hallucinate\n", string(content))
	assert.Equal(t, 1, registry.getCount(planKey))
}

func TestWorkerDaemon_ZeroCredentialPlanWithoutPresignedURLsFailsClosed(t *testing.T) {
	t.Parallel()

	nodeRep := &fakeNodeReporter{}
	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-zerocred-missing",
		AppID:         "sofa-worker-proc-zerocred-missing",
		Registry:      &fakeRegistryClient{},
		BlobStore:     nil,
		NodeReporter:  nodeRep,
		MergeReporter: &fakeMergeReporter{},
		TempDir:       filepath.Join(t.TempDir(), "worker-tmp"),
		NodeExecutor: funcNodeExecutor(func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			t.Error("node executor must not run without a plan bundle")
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-zerocred-missing",
		LeaseID:     "lease-zc-missing",
		RunID:       "run-zerocred-missing",
		NodeAddr:    "worker.a",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: "runs/run-zerocred-missing/plan/plan.sofaplan",
		BundlePath:  "config",
	})
	require.NoError(t, err)

	report := waitForNodeReports(t, nodeRep, 1)[0]
	assert.Equal(t, nibexecutor.StatusFailed, report.Outcome.Status)
	assert.Contains(t, report.Outcome.FailureReason, "zero-credential mode requires presigned_get_urls")
	assert.Contains(t, report.ErrMessage, "zero-credential mode requires presigned_get_urls")
}

func TestWorkerDaemon_ZeroCredentialLogUploadWithoutMinterFailsClosed(t *testing.T) {
	t.Parallel()

	registry := newPresignedTestRegistry(t)
	artifactKey := "runs/run-zerocred-nolog/artifacts/in.zip"
	registry.setObject(artifactKey, []byte("payload\n"))

	nodeRep := &fakeNodeReporter{}
	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-zerocred-nolog",
		AppID:         "sofa-worker-proc-zerocred-nolog",
		Registry:      &fakeRegistryClient{},
		BlobStore:     nil,
		NodeReporter:  nodeRep,
		MergeReporter: &fakeMergeReporter{},
		TempDir:       filepath.Join(t.TempDir(), "worker-tmp"),
		NodeExecutor: funcNodeExecutor(func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:        "proc-zerocred-nolog",
		LeaseID:          "lease-zc-nolog",
		RunID:            "run-zerocred-nolog",
		NodeAddr:         "worker.a",
		Epoch:            1,
		RepoURL:          "https://example.com/repo.git",
		PresignedGetURLs: map[string]string{artifactKey: registry.urlFor(artifactKey)},
	})
	require.NoError(t, err)

	report := waitForNodeReports(t, nodeRep, 1)[0]
	assert.Equal(t, nibexecutor.StatusFailed, report.Outcome.Status)
	assert.Contains(t, report.Outcome.FailureReason, "zero-credential mode requires a URL minter for uploads")
	assert.Contains(t, report.Outcome.FailureReason, "blob: presigner unavailable")
}

func TestWorkerDaemon_GlobalBlobStoreStillUsedWithoutPresignedURLs(t *testing.T) {
	t.Parallel()

	localStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	meta, _ := buildDaemonTestPlanBlob(t, localStore, "run-global-1", false)

	var (
		mu      sync.Mutex
		nodeReq capturedNodeExecution
	)

	nodeRep := &fakeNodeReporter{}
	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-global-1",
		AppID:         "sofa-worker-proc-global-1",
		Registry:      &fakeRegistryClient{},
		BlobStore:     localStore,
		NodeReporter:  nodeRep,
		MergeReporter: &fakeMergeReporter{},
		TempDir:       filepath.Join(t.TempDir(), "worker-tmp"),
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			mu.Lock()
			nodeReq = capturedNodeExecution{Req: req, Env: env}
			mu.Unlock()
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-global-1",
		LeaseID:     "lease-global-1",
		RunID:       "run-global-1",
		NodeAddr:    "worker.a",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		BundlePath:  "config",
	})
	require.NoError(t, err)

	report := waitForNodeReports(t, nodeRep, 1)[0]
	assert.Equal(t, nibexecutor.StatusSucceeded, report.Outcome.Status, report.ErrMessage)

	mu.Lock()
	defer mu.Unlock()
	content, err := os.ReadFile(filepath.Join(nodeReq.Env.BundleDir, "config", "policy.txt"))
	require.NoError(t, err)
	assert.Equal(t, "Never hallucinate\n", string(content))
}

// stubNodeControlPlane satisfies runner.NodeControlPlane so RunnerNodeExecutor can be
// constructed without a live Dapr actor client.
type stubNodeControlPlane struct{}

func (stubNodeControlPlane) BootstrapSessionContext(context.Context, uint64) (nibexecutor.SessionBootstrap, error) {
	return nibexecutor.SessionBootstrap{}, nil
}

func (stubNodeControlPlane) PostBoardMessage(context.Context, string) (nibexecutor.BoardPostResult, error) {
	return nibexecutor.BoardPostResult{}, nil
}

func (stubNodeControlPlane) ListConversation(context.Context, uint64) ([]session.ConversationEntry, int, error) {
	return nil, 0, nil
}

func (stubNodeControlPlane) RegisterCheckpointBranch(context.Context, uint64, string, string, string) error {
	return nil
}

func (stubNodeControlPlane) BeginCheckpoint(context.Context, uint64, string, string, session.DiaryInput) (uint64, error) {
	return 0, nil
}

func (stubNodeControlPlane) AppendFinalSHA(context.Context, uint64, uint64, string) error { return nil }

func (stubNodeControlPlane) CompleteCheckpoint(context.Context, uint64, uint64, string, *blob.ObjectMeta) error {
	return nil
}

func (stubNodeControlPlane) ListCheckpoints(context.Context) ([]checkpoint.CheckpointRecord, error) {
	return nil, nil
}

func (stubNodeControlPlane) DrainInterjections(context.Context) ([]session.HumanInterjection, error) {
	return nil, nil
}

func (stubNodeControlPlane) DrainInterjectionsForRole(context.Context, string) ([]session.HumanInterjection, error) {
	return nil, nil
}

func (stubNodeControlPlane) HasPendingInterjections(context.Context) (bool, error) { return false, nil }

func (stubNodeControlPlane) SaveQCLedgerSnapshot(context.Context, uint64, []byte) error { return nil }

func (stubNodeControlPlane) LoadQCLedgerSnapshot(context.Context) ([]byte, error) { return nil, nil }

func (stubNodeControlPlane) RegisterWorkBranch(context.Context, uint64, string, string, string) error {
	return nil
}

func TestWorkerDaemon_ZeroCredentialPlanWithoutPresignedURLsFailsClosedWithMinter(t *testing.T) {
	t.Parallel()

	// Production wiring always injects TaskBlobURLMinter, so the fail-closed guarantee must
	// not depend on the minter seam being absent.
	registry := newPresignedTestRegistry(t)
	planKey := "runs/run-zerocred-noseed/plan/plan.sofaplan"
	registry.setObject(planKey, []byte("unused archive\n"))
	minter := &staticMinter{registry: registry}

	nodeRep := &fakeNodeReporter{}
	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-zerocred-noseed",
		AppID:         "sofa-worker-proc-zerocred-noseed",
		Registry:      &fakeRegistryClient{},
		BlobStore:     nil,
		NodeReporter:  nodeRep,
		MergeReporter: &fakeMergeReporter{},
		TempDir:       filepath.Join(t.TempDir(), "worker-tmp"),
		TaskBlobURLMinter: func(_ context.Context, _, _ string, _ uint64) (presigned.URLMinter, error) {
			return minter, nil
		},
		NodeExecutor: funcNodeExecutor(func(_ context.Context, _ daemon.NodeExecutionRequest, _ daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			t.Error("node executor must not run when the plan bundle was never granted")
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	_, err = invokeFakeHandler[daemon.StartNodeRequest, daemon.StartNodeResponse](t, svc, "start_node", daemon.StartNodeRequest{
		ProcessID:   "proc-zerocred-noseed",
		LeaseID:     "lease-zc-noseed",
		RunID:       "run-zerocred-noseed",
		NodeAddr:    "worker.a",
		Epoch:       1,
		RepoURL:     "https://example.com/repo.git",
		PlanBlobKey: planKey,
		PlanSHA256:  registry.digests[objectPath(planKey)],
		BundlePath:  "config",
	})
	require.NoError(t, err)

	report := waitForNodeReports(t, nodeRep, 1)[0]
	assert.Equal(t, nibexecutor.StatusFailed, report.Outcome.Status)
	assert.Contains(t, report.Outcome.FailureReason, "zero-credential mode requires presigned_get_urls")
	assert.Contains(t, report.ErrMessage, "zero-credential mode requires presigned_get_urls")
	assert.Equal(t, int32(0), minter.getCalls.Load(), "a missing seed must never fall back to MintGetURL")
	assert.Equal(t, 0, registry.getCount(planKey), "no HTTP GET may happen for an ungranted plan bundle")
}

func TestWorkerDaemon_RunMergeCandidateForwardsStrategy(t *testing.T) {
	t.Parallel()

	received := make(chan string, 4)
	d, err := daemon.New(daemon.Options{
		ProcessID:     "proc-merge-strategy",
		AppID:         "sofa-worker-proc-merge-strategy",
		Registry:      &fakeRegistryClient{},
		MergeReporter: &fakeMergeReporter{},
		MergeExecutor: funcMergeExecutor(func(_ context.Context, req daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			received <- req.Strategy
			return daemon.MergeCandidateResult{
				Status:          nibexecutor.MergeStatusSucceeded,
				LatestTargetSHA: strings.Repeat("d", 40),
				MergedCommitSHA: strings.Repeat("d", 40),
			}, nil
		}),
	})
	require.NoError(t, err)

	svc := &fakeService{}
	require.NoError(t, d.RegisterHandlers(svc))

	for i, tc := range []struct{ sent, want string }{
		{sent: "rebase", want: "rebase"},
		{sent: "merge", want: "merge"},
		{sent: "squash", want: "squash"},
		{sent: "", want: "rebase"},
	} {
		resp, err := invokeFakeHandler[daemon.RunMergeCandidateRequest, daemon.RunMergeCandidateResponse](t, svc, "run_merge_candidate", daemon.RunMergeCandidateRequest{
			ProcessID:       "proc-merge-strategy",
			RequestID:       fmt.Sprintf("mreq-strategy-%d", i),
			LeaseID:         fmt.Sprintf("lease-m-strategy-%d", i),
			RunID:           "run-m-strategy",
			MergeNodeAddr:   "merge.int",
			Epoch:           1,
			RepoURL:         "https://example.com/repo.git",
			CandidateBranch: "sofa/work/run-m-strategy/w1",
			Strategy:        tc.sent,
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.Equal(t, tc.want, <-received,
			"daemon must normalize the strategy to one of the canonical values before dispatch")
	}
}

func TestWorkerDaemonRegistrationCarriesCapacityAndAttributes(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistryClient{}
	reg.onHeartbeat = func(req registry.HeartbeatReq) registry.HeartbeatResp {
		if req.ProcessID == "proc-capacity" {
			return registry.HeartbeatResp{Status: registry.StatusDead, FenceRequired: true}
		}
		return registry.HeartbeatResp{Status: registry.StatusHealthy}
	}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	d, err := daemon.New(daemon.Options{
		ProcessID:              "proc-capacity",
		AppID:                  "sofa-worker-proc-capacity",
		MaxConcurrency:         registry.DefaultWorkerMaxConcurrency,
		Arch:                   "linux/amd64",
		Registry:               reg,
		BlobStore:              store,
		TotalMilliCPU:          16000,
		AllocatableMilliCPU:    15000,
		TotalMemoryBytes:       64 << 30,
		AllocatableMemoryBytes: 63 << 30,
		Attributes:             map[string]string{"meta.pool": "gpu-ci", "os": "linux"},
		HeartbeatInterval:      25 * time.Millisecond,
		OnFence:                func(context.Context, string) {},
		NodeExecutor: funcNodeExecutor(func(context.Context, daemon.NodeExecutionRequest, daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
		MergeExecutor: funcMergeExecutor(func(context.Context, daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			return daemon.MergeCandidateResult{Status: nibexecutor.MergeStatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	require.NoError(t, d.Start(runCtx))
	defer func() {
		_ = d.Stop(context.Background())
	}()

	require.Eventually(t, func() bool {
		return len(reg.Registrations()) >= 2
	}, 3*time.Second, 15*time.Millisecond)

	regs := reg.Registrations()
	require.GreaterOrEqual(t, len(regs), 2)
	for i, req := range regs {
		assert.Equal(t, int64(16000), req.TotalMilliCPU, "registration %d total cpu", i)
		assert.Equal(t, int64(15000), req.AllocatableMilliCPU, "registration %d allocatable cpu", i)
		assert.Equal(t, uint64(64<<30), req.TotalMemoryBytes, "registration %d total memory", i)
		assert.Equal(t, uint64(63<<30), req.AllocatableMemoryBytes, "registration %d allocatable memory", i)
		assert.Equal(t, "gpu-ci", req.Attributes["meta.pool"], "registration %d meta label", i)
		assert.Equal(t, "linux", req.Attributes["os"], "registration %d os attribute", i)
	}
	assert.NotEqual(t, regs[0].ProcessID, regs[1].ProcessID,
		"second registration must be the post-fence rotated process id")
}

func TestWorkerDaemonRegistrationCarriesDeviceGroups(t *testing.T) {
	t.Parallel()

	devices := []wontonsched.NodeDeviceGroup{
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA GeForce RTX 4090",
			Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
			Instances:  []wontonsched.DeviceInstance{{ID: "GPU-11111111", Healthy: true}},
		},
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA A100-SXM4-80GB",
			Attributes: map[string]string{"memory": "10737418240", "is_mig": "true"},
			Instances: []wontonsched.DeviceInstance{
				{ID: "MIG-aaaaaaaa", Healthy: true},
				{ID: "MIG-bbbbbbbb", Healthy: false, HealthDesc: "Unknown Error"},
			},
		},
	}

	reg := &fakeRegistryClient{}
	reg.onHeartbeat = func(req registry.HeartbeatReq) registry.HeartbeatResp {
		if req.ProcessID == "proc-devices" {
			return registry.HeartbeatResp{Status: registry.StatusDead, FenceRequired: true}
		}
		return registry.HeartbeatResp{Status: registry.StatusHealthy}
	}
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	d, err := daemon.New(daemon.Options{
		ProcessID:              "proc-devices",
		AppID:                  "sofa-worker-proc-devices",
		MaxConcurrency:         registry.DefaultWorkerMaxConcurrency,
		Arch:                   "linux/amd64",
		Registry:               reg,
		BlobStore:              store,
		TotalMilliCPU:          16000,
		AllocatableMilliCPU:    15000,
		TotalMemoryBytes:       64 << 30,
		AllocatableMemoryBytes: 63 << 30,
		Attributes:             map[string]string{"os": "linux"},
		Devices:                devices,
		HeartbeatInterval:      25 * time.Millisecond,
		OnFence:                func(context.Context, string) {},
		NodeExecutor: funcNodeExecutor(func(context.Context, daemon.NodeExecutionRequest, daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			return nibexecutor.NodeOutcome{Status: nibexecutor.StatusSucceeded}, nil
		}),
		MergeExecutor: funcMergeExecutor(func(context.Context, daemon.MergeCandidateRequest) (daemon.MergeCandidateResult, error) {
			return daemon.MergeCandidateResult{Status: nibexecutor.MergeStatusSucceeded}, nil
		}),
	})
	require.NoError(t, err)

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	require.NoError(t, d.Start(runCtx))
	defer func() {
		_ = d.Stop(context.Background())
	}()

	require.Eventually(t, func() bool {
		return len(reg.Registrations()) >= 2
	}, 3*time.Second, 15*time.Millisecond)

	regs := reg.Registrations()
	require.GreaterOrEqual(t, len(regs), 2)
	for i, req := range regs {
		require.Len(t, req.Devices, 2, "registration %d must carry device groups", i)
		assert.Equal(t, "nvidia", req.Devices[0].Vendor, "registration %d vendor", i)
		assert.Equal(t, "NVIDIA GeForce RTX 4090", req.Devices[0].Model, "registration %d model", i)
		assert.Equal(t, "25757220864", req.Devices[0].Attributes["memory"], "registration %d memory", i)
		assert.Equal(t, "false", req.Devices[0].Attributes["is_mig"], "registration %d is_mig", i)
		require.Len(t, req.Devices[0].Instances, 1, "registration %d instances", i)
		assert.Equal(t, "GPU-11111111", req.Devices[0].Instances[0].ID, "registration %d instance id", i)
		assert.Equal(t, "true", req.Devices[1].Attributes["is_mig"], "registration %d mig flag", i)
		require.Len(t, req.Devices[1].Instances, 2, "registration %d mig instances", i)
		assert.False(t, req.Devices[1].Instances[1].Healthy, "registration %d unhealthy instance", i)
		assert.Equal(t, "Unknown Error", req.Devices[1].Instances[1].HealthDesc, "registration %d health desc", i)
	}
	assert.NotEqual(t, regs[0].ProcessID, regs[1].ProcessID,
		"second registration must be the post-fence rotated process id")
}

func (f *fakeRegistryClient) Heartbeats() []registry.HeartbeatReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]registry.HeartbeatReq, len(f.heartbeats))
	copy(out, f.heartbeats)
	return out
}

func daemonTestDeviceGroup(healthy bool, desc string) []wontonsched.NodeDeviceGroup {
	return []wontonsched.NodeDeviceGroup{{
		Vendor:     "nvidia",
		Type:       "gpu",
		Model:      "NVIDIA L4",
		Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
		Instances: []wontonsched.DeviceInstance{{
			ID:         "GPU-daemon-1",
			Healthy:    healthy,
			HealthDesc: desc,
		}},
	}}
}

func TestDefaultDeviceHealthIntervalIsThirtySeconds(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 30*time.Second, daemon.DefaultDeviceHealthInterval)
}

// TestDaemonDefaultDeviceHealthCadence drives the default resolution path (`DeviceHealthInterval`
// left unset) on virtual time: the production cadence is decided by the `<= 0` branch in
// `daemon.New`, so a test that only reads the exported constant, or that always overrides the
// interval, cannot catch the default branch being changed to another positive duration.
func TestDaemonDefaultDeviceHealthCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := &fakeRegistryClient{}
		var mu sync.Mutex
		var probes []time.Duration
		var probeCalls atomic.Int64
		start := time.Now()

		d, err := daemon.New(daemon.Options{
			ProcessID:         "proc-default-cadence",
			AppID:             "sofa-worker-proc-default-cadence",
			MaxConcurrency:    registry.DefaultWorkerMaxConcurrency,
			Arch:              "linux/amd64",
			Registry:          reg,
			Devices:           daemonTestDeviceGroup(true, ""),
			HeartbeatInterval: 5 * time.Second,
			// DeviceHealthInterval is deliberately left unset: the daemon must apply
			// DefaultDeviceHealthInterval.
			DeviceProbe: func(context.Context) ([]wontonsched.NodeDeviceGroup, error) {
				mu.Lock()
				probes = append(probes, time.Since(start))
				mu.Unlock()
				probeCalls.Add(1)
				return daemonTestDeviceGroup(false, "Unknown Error"), nil
			},
		})
		require.NoError(t, err)
		require.NoError(t, d.Start(context.Background()))
		defer func() { require.NoError(t, d.Stop(context.Background())) }()

		// One tick short of the default period: the probe must not have run yet.
		time.Sleep(daemon.DefaultDeviceHealthInterval - time.Millisecond)
		synctest.Wait()
		assert.Zero(t, probeCalls.Load(),
			"the re-probe must not run before one full DefaultDeviceHealthInterval")

		// Crossing the period runs exactly one probe, at the 30s mark.
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		require.EqualValues(t, 1, probeCalls.Load(),
			"the default cadence must re-probe once per DefaultDeviceHealthInterval")
		mu.Lock()
		firstProbe := probes[0]
		mu.Unlock()
		assert.Equal(t, daemon.DefaultDeviceHealthInterval, firstProbe.Round(time.Second),
			"the first probe must land one default period after start")

		// The loop re-arms on the same period: one tick short of the next deadline nothing new
		// has run, and crossing it runs the second probe exactly one default period later.
		remaining := firstProbe + daemon.DefaultDeviceHealthInterval - time.Since(start)
		require.Positive(t, remaining)
		time.Sleep(remaining - 2*time.Millisecond)
		synctest.Wait()
		require.EqualValues(t, 1, probeCalls.Load(), "the probe must not drift to a shorter cadence")
		time.Sleep(4 * time.Millisecond)
		synctest.Wait()
		require.EqualValues(t, 2, probeCalls.Load(), "the health loop must re-arm on every default period")

		mu.Lock()
		secondProbe := probes[1]
		mu.Unlock()
		assert.Equal(t, daemon.DefaultDeviceHealthInterval, secondProbe-firstProbe,
			"consecutive probes must be exactly one default period apart")

		// The refreshed health reaches the heartbeat payload on the default path too.
		time.Sleep(time.Second)
		synctest.Wait()
		heartbeatCarriesUnhealthy := false
		for _, hb := range reg.Heartbeats() {
			if len(hb.Devices) == 1 && len(hb.Devices[0].Instances) == 1 && !hb.Devices[0].Instances[0].Healthy {
				heartbeatCarriesUnhealthy = true
				break
			}
		}
		assert.True(t, heartbeatCarriesUnhealthy,
			"the refreshed health must reach the heartbeat payload on the default cadence")
	})
}

func TestDaemonRefreshesDeviceSnapshotOnInterval(t *testing.T) {
	reg := &fakeRegistryClient{}

	var probeCalls atomic.Int64
	d, err := daemon.New(daemon.Options{
		ProcessID:            "proc-devices",
		AppID:                "sofa-worker-proc-devices",
		MaxConcurrency:       registry.DefaultWorkerMaxConcurrency,
		Arch:                 "linux/amd64",
		Registry:             reg,
		Devices:              daemonTestDeviceGroup(true, ""),
		HeartbeatInterval:    5 * time.Millisecond,
		DeviceHealthInterval: 10 * time.Millisecond,
		DeviceProbe: func(ctx context.Context) ([]wontonsched.NodeDeviceGroup, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			probeCalls.Add(1)
			return daemonTestDeviceGroup(false, "Unknown Error"), nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, d.Start(context.Background()))
	defer func() {
		require.NoError(t, d.Stop(context.Background()))
	}()

	require.Eventually(t, func() bool {
		snapshot := d.Devices()
		return len(snapshot) == 1 && len(snapshot[0].Instances) == 1 && !snapshot[0].Instances[0].Healthy
	}, 3*time.Second, 5*time.Millisecond, "the 30s tick (shortened here) must refresh the cached device snapshot")

	require.Eventually(t, func() bool {
		for _, hb := range reg.Heartbeats() {
			if len(hb.Devices) == 1 && len(hb.Devices[0].Instances) == 1 && !hb.Devices[0].Instances[0].Healthy {
				return true
			}
		}
		return false
	}, 3*time.Second, 5*time.Millisecond, "heartbeats must carry the refreshed devices")

	regs := reg.Registrations()
	require.NotEmpty(t, regs)
	require.Len(t, regs[0].Devices, 1)
	assert.True(t, regs[0].Devices[0].Instances[0].Healthy, "registration reports the startup snapshot")

	require.Eventually(t, func() bool {
		return probeCalls.Load() >= 2
	}, 3*time.Second, 5*time.Millisecond)
}

func TestDaemonHeartbeatNotBlockedByDeviceProbe(t *testing.T) {
	reg := &fakeRegistryClient{}
	probeStarted := make(chan struct{})
	var once sync.Once

	d, err := daemon.New(daemon.Options{
		ProcessID:            "proc-probe-block",
		AppID:                "sofa-worker-proc-probe-block",
		MaxConcurrency:       registry.DefaultWorkerMaxConcurrency,
		Arch:                 "linux/amd64",
		Registry:             reg,
		HeartbeatInterval:    5 * time.Millisecond,
		DeviceHealthInterval: 5 * time.Millisecond,
		DeviceProbe: func(ctx context.Context) ([]wontonsched.NodeDeviceGroup, error) {
			once.Do(func() { close(probeStarted) })
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	require.NoError(t, err)
	require.NoError(t, d.Start(context.Background()))

	select {
	case <-probeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("device health probe never started")
	}

	require.Eventually(t, func() bool {
		return len(reg.Heartbeats()) >= 3
	}, 3*time.Second, 5*time.Millisecond, "a wedged device probe must not block the heartbeat loop")

	stopped := make(chan struct{})
	go func() {
		_ = d.Stop(context.Background())
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop must cancel the in-flight device probe")
	}
}

func TestDaemonDeviceHealthLoopStopsWithContext(t *testing.T) {
	reg := &fakeRegistryClient{}
	var probeCalls atomic.Int64

	d, err := daemon.New(daemon.Options{
		ProcessID:            "proc-devices-stop",
		AppID:                "sofa-worker-proc-devices-stop",
		MaxConcurrency:       registry.DefaultWorkerMaxConcurrency,
		Arch:                 "linux/amd64",
		Registry:             reg,
		HeartbeatInterval:    time.Hour,
		DeviceHealthInterval: 5 * time.Millisecond,
		DeviceProbe: func(context.Context) ([]wontonsched.NodeDeviceGroup, error) {
			probeCalls.Add(1)
			return daemonTestDeviceGroup(true, ""), nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, d.Start(context.Background()))
	require.Eventually(t, func() bool {
		return probeCalls.Load() >= 2
	}, 3*time.Second, 5*time.Millisecond)

	require.NoError(t, d.Stop(context.Background()))
	after := probeCalls.Load()
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, after, probeCalls.Load(), "the device health goroutine must exit with the daemon context")
}

func TestDaemonProbeFailureKeepsPreviousSnapshot(t *testing.T) {
	reg := &fakeRegistryClient{}
	var probeCalls atomic.Int64

	d, err := daemon.New(daemon.Options{
		ProcessID:            "proc-devices-err",
		AppID:                "sofa-worker-proc-devices-err",
		MaxConcurrency:       registry.DefaultWorkerMaxConcurrency,
		Arch:                 "linux/amd64",
		Registry:             reg,
		HeartbeatInterval:    5 * time.Millisecond,
		DeviceHealthInterval: 5 * time.Millisecond,
		DeviceProbe: func(context.Context) ([]wontonsched.NodeDeviceGroup, error) {
			if probeCalls.Add(1) == 1 {
				return daemonTestDeviceGroup(true, ""), nil
			}
			return nil, errors.New("nvidia-smi: driver hung")
		},
	})
	require.NoError(t, err)
	require.NoError(t, d.Start(context.Background()))
	defer func() {
		require.NoError(t, d.Stop(context.Background()))
	}()

	require.Eventually(t, func() bool {
		return probeCalls.Load() >= 3
	}, 3*time.Second, 5*time.Millisecond)

	snapshot := d.Devices()
	require.Len(t, snapshot, 1, "a failed probe must keep the previous snapshot")
	assert.True(t, snapshot[0].Instances[0].Healthy)
}

func daemonTestTwoCardDevices(healthy1, healthy2 bool) []wontonsched.NodeDeviceGroup {
	return []wontonsched.NodeDeviceGroup{
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA L4",
			Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
			Instances:  []wontonsched.DeviceInstance{{ID: "GPU-card-1", Healthy: healthy1}},
		},
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA L4",
			Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
			Instances:  []wontonsched.DeviceInstance{{ID: "GPU-card-2", Healthy: healthy2}},
		},
	}
}

// TestDaemonPartialProbeDegradationAppliesObservedHealth covers the slice-063 contract that a
// degraded probe returns its parsed groups *together with* the degradation error. Discarding
// that payload would keep a card the driver just reported unhealthy advertised as healthy, so
// the health overlay must still be applied while unreported inventory is preserved.
func TestDaemonPartialProbeDegradationAppliesObservedHealth(t *testing.T) {
	reg := &fakeRegistryClient{}
	var probeCalls atomic.Int64
	var warnMu sync.Mutex
	var warnings []string

	d, err := daemon.New(daemon.Options{
		ProcessID:            "proc-devices-partial",
		AppID:                "sofa-worker-proc-devices-partial",
		MaxConcurrency:       registry.DefaultWorkerMaxConcurrency,
		Arch:                 "linux/amd64",
		Registry:             reg,
		Devices:              daemonTestTwoCardDevices(true, true),
		HeartbeatInterval:    5 * time.Millisecond,
		DeviceHealthInterval: 5 * time.Millisecond,
		Warnf: func(format string, args ...any) {
			warnMu.Lock()
			warnings = append(warnings, fmt.Sprintf(format, args...))
			warnMu.Unlock()
		},
		DeviceProbe: func(context.Context) ([]wontonsched.NodeDeviceGroup, error) {
			probeCalls.Add(1)
			// A partial nvidia-smi degradation: card 0 could not be queried, card 1 came back
			// unhealthy. The groups are still usable.
			partial := daemonTestTwoCardDevices(true, false)[1:]
			partial[0].Instances[0].HealthDesc = "GPU is lost"
			return partial, errors.New("nvidia-smi: query failed for GPU 0")
		},
	})
	require.NoError(t, err)
	require.NoError(t, d.Start(context.Background()))
	defer func() {
		require.NoError(t, d.Stop(context.Background()))
	}()

	require.Eventually(t, func() bool {
		snapshot := d.Devices()
		return len(snapshot) == 2 &&
			snapshot[0].Instances[0].Healthy &&
			!snapshot[1].Instances[0].Healthy
	}, 3*time.Second, 5*time.Millisecond,
		"a usable partial probe result must update the reported health of the cards it covers")

	snapshot := d.Devices()
	require.Len(t, snapshot, 2, "inventory the degraded probe did not report must be preserved")
	assert.Equal(t, "GPU-card-1", snapshot[0].Instances[0].ID)
	assert.True(t, snapshot[0].Instances[0].Healthy, "the unreported card keeps its previous health")
	assert.Equal(t, "GPU-card-2", snapshot[1].Instances[0].ID)
	assert.False(t, snapshot[1].Instances[0].Healthy)
	assert.Equal(t, "GPU is lost", snapshot[1].Instances[0].HealthDesc)

	require.Eventually(t, func() bool {
		for _, hb := range reg.Heartbeats() {
			if len(hb.Devices) != 2 {
				continue
			}
			if !hb.Devices[1].Instances[0].Healthy && hb.Devices[1].Instances[0].HealthDesc == "GPU is lost" {
				return true
			}
		}
		return false
	}, 3*time.Second, 5*time.Millisecond, "the next heartbeat must carry the degraded-probe observation")

	warnMu.Lock()
	defer warnMu.Unlock()
	require.NotEmpty(t, warnings, "a degraded probe must surface a warning instead of failing silently")
	assert.Contains(t, warnings[0], "nvidia-smi: query failed for GPU 0")
}

// TestDaemonDeviceSnapshotIsolation proves the cached snapshot owns its nested state: neither
// the caller's Options.Devices nor a returned snapshot may alias the mutex-guarded cache, or a
// consumer could rewrite the next heartbeat (or race its JSON encoding).
func TestDaemonDeviceSnapshotIsolation(t *testing.T) {
	reg := &fakeRegistryClient{}
	input := daemonTestTwoCardDevices(true, true)

	d, err := daemon.New(daemon.Options{
		ProcessID:         "proc-devices-alias",
		AppID:             "sofa-worker-proc-devices-alias",
		MaxConcurrency:    registry.DefaultWorkerMaxConcurrency,
		Arch:              "linux/amd64",
		Registry:          reg,
		Devices:           input,
		HeartbeatInterval: 5 * time.Millisecond,
	})
	require.NoError(t, err)

	// Mutating the initial options slice must not leak into the daemon's copy.
	input[0].Attributes["memory"] = "mutated-input"
	input[0].Instances[0].Healthy = false

	// Mutating a returned snapshot must not leak either.
	snapshot := d.Devices()
	require.Len(t, snapshot, 2)
	snapshot[0].Attributes["memory"] = "mutated-snapshot"
	snapshot[1].Instances[0].Healthy = false

	cached := d.Devices()
	require.Len(t, cached, 2)
	assert.Equal(t, "25757220864", cached[0].Attributes["memory"], "Devices must return an independent attribute map")
	assert.True(t, cached[0].Instances[0].Healthy, "Devices must return an independent instance slice")
	assert.True(t, cached[1].Instances[0].Healthy)

	require.NoError(t, d.Start(context.Background()))
	defer func() {
		require.NoError(t, d.Stop(context.Background()))
	}()

	require.Eventually(t, func() bool {
		return len(reg.Heartbeats()) >= 2
	}, 3*time.Second, 5*time.Millisecond)

	for i, hb := range reg.Heartbeats() {
		require.Len(t, hb.Devices, 2, "heartbeat %d devices", i)
		assert.Equal(t, "25757220864", hb.Devices[0].Attributes["memory"], "heartbeat %d must not see mutated memory", i)
		assert.True(t, hb.Devices[0].Instances[0].Healthy, "heartbeat %d must not see mutated health", i)
		assert.True(t, hb.Devices[1].Instances[0].Healthy, "heartbeat %d must not see mutated health", i)
	}

	regs := reg.Registrations()
	require.NotEmpty(t, regs)
	assert.Equal(t, "25757220864", regs[0].Devices[0].Attributes["memory"],
		"registration must serialise the daemon's own snapshot")
}

// TestDaemonFenceReRegistersRefreshedDeviceHealth is the end-to-end path this slice exists for:
// refresh -> heartbeat -> self-fence -> registration. The post-fence registration must carry the
// refreshed health, not the startup values.
func TestDaemonFenceReRegistersRefreshedDeviceHealth(t *testing.T) {
	reg := &fakeRegistryClient{}
	var probeCalls atomic.Int64

	d, err := daemon.New(daemon.Options{
		ProcessID:            "proc-fence-devices",
		AppID:                "sofa-worker-proc-fence-devices",
		MaxConcurrency:       registry.DefaultWorkerMaxConcurrency,
		Arch:                 "linux/amd64",
		Registry:             reg,
		Devices:              daemonTestTwoCardDevices(true, true),
		HeartbeatInterval:    5 * time.Millisecond,
		DeviceHealthInterval: 5 * time.Millisecond,
		OnFence:              func(context.Context, string) {},
		DeviceProbe: func(context.Context) ([]wontonsched.NodeDeviceGroup, error) {
			probeCalls.Add(1)
			return daemonTestTwoCardDevices(true, false), nil
		},
	})
	require.NoError(t, err)

	// Fence only once the refreshed, unhealthy observation actually reached a heartbeat.
	reg.onHeartbeat = func(req registry.HeartbeatReq) registry.HeartbeatResp {
		if req.ProcessID != "proc-fence-devices" {
			return registry.HeartbeatResp{Status: registry.StatusHealthy}
		}
		for _, group := range req.Devices {
			for _, instance := range group.Instances {
				if instance.ID == "GPU-card-2" && !instance.Healthy {
					return registry.HeartbeatResp{Status: registry.StatusDead, FenceRequired: true}
				}
			}
		}
		return registry.HeartbeatResp{Status: registry.StatusHealthy}
	}

	require.NoError(t, d.Start(context.Background()))
	defer func() {
		require.NoError(t, d.Stop(context.Background()))
	}()

	require.Eventually(t, func() bool {
		return len(reg.Registrations()) >= 2
	}, 3*time.Second, 5*time.Millisecond)
	require.Greater(t, probeCalls.Load(), int64(0))

	regs := reg.Registrations()
	require.GreaterOrEqual(t, len(regs), 2)
	require.Len(t, regs[0].Devices, 2)
	assert.True(t, regs[0].Devices[0].Instances[0].Healthy, "startup registration carries the startup snapshot")
	assert.True(t, regs[0].Devices[1].Instances[0].Healthy, "startup registration carries the startup snapshot")

	postFence := regs[1]
	assert.NotEqual(t, regs[0].ProcessID, postFence.ProcessID)
	require.Len(t, postFence.Devices, 2)
	assert.True(t, postFence.Devices[0].Instances[0].Healthy)
	assert.False(t, postFence.Devices[1].Instances[0].Healthy,
		"the post-fence registration must re-register the refreshed health, not the startup values")
}

// TestScrubDecisionRequestRedactsEveryField pins the full-field redaction contract of the decision
// protocol: every free-text surface (including option-hint keys, which the naive scrubbing loop
// skipped) leaves the daemon scrubbed, and the caller's request is never mutated in place.
func TestScrubDecisionRequestRedactsEveryField(t *testing.T) {
	const secret = "DecisionLeakTok3n-That-Must-NeverPersist"
	r := redact.New([]string{secret})

	original := session.DecisionRequest{
		Question:          "deploy with " + secret + "?",
		Context:           "the guard cannot resolve " + secret,
		Options:           []string{secret + "-yes", "no"},
		Recommended:       secret,
		Category:          session.DecisionCategorySecurity,
		Tags:              []string{"leak", "safe"},
		RecommendedReason: "because " + secret,
		OptionHints:       map[string]string{secret: secret + "-hint", "no": "plain"},
		WidgetHTML:        "<html>" + secret + "</html>",
		Questions: []session.DecisionQuestion{{
			ID:          secret,
			Question:    "which " + secret + "?",
			Options:     []string{secret + "-a", secret + "-b"},
			OptionHints: map[string]string{secret + "-a": secret + "-a-hint"},
			MultiSelect: true,
		}},
	}
	// Snapshot the maps/slices so in-place mutation of shared state is detectable.
	originalHints := maps.Clone(original.OptionHints)
	originalQuestionHints := maps.Clone(original.Questions[0].OptionHints)

	scrubbed := original.Scrub(r.Scrub)

	assert.Contains(t, scrubbed.Question, redact.Placeholder)
	assert.Contains(t, scrubbed.Context, redact.Placeholder)
	assert.Contains(t, scrubbed.Recommended, redact.Placeholder)
	assert.Contains(t, scrubbed.RecommendedReason, redact.Placeholder)
	assert.Contains(t, scrubbed.WidgetHTML, redact.Placeholder)
	assert.Contains(t, scrubbed.Options[0], redact.Placeholder)
	require.Len(t, scrubbed.OptionHints, 2)
	for key, value := range scrubbed.OptionHints {
		assert.NotContains(t, key, secret, "option-hint keys are user-visible and must be scrubbed")
		assert.NotContains(t, value, secret, "option-hint values must be scrubbed")
	}
	assert.Contains(t, scrubbed.OptionHints[redact.Placeholder], redact.Placeholder)

	require.Len(t, scrubbed.Questions, 1)
	question := scrubbed.Questions[0]
	assert.Contains(t, question.ID, redact.Placeholder)
	assert.Contains(t, question.Question, redact.Placeholder)
	for _, option := range question.Options {
		assert.NotContains(t, option, secret)
	}
	for key, value := range question.OptionHints {
		assert.NotContains(t, key, secret)
		assert.NotContains(t, value, secret)
	}

	// The original value (and its shared maps) must be untouched.
	assert.Contains(t, original.Question, secret)
	assert.Contains(t, original.Context, secret)
	assert.Contains(t, original.WidgetHTML, secret)
	assert.Equal(t, originalHints, original.OptionHints)
	assert.Equal(t, originalQuestionHints, original.Questions[0].OptionHints)
	assert.Contains(t, original.Options[0], secret)

	// A nil scrubbing function is identity but still yields an independent copy.
	copied := original.Scrub(nil)
	assert.Equal(t, original.Question, copied.Question)
	copied.Options[0] = "mutated"
	assert.Contains(t, original.Options[0], secret)
}

// taintAwareRegistry mirrors the slice-145 ProcessRegistryActor taint contract closely enough
// for daemon-level tests: a NEW process adopts RegisterProcessReq.Taints, a live process
// capacity refresh preserves the stored taints, UpdateTaints mutates them, and Heartbeat echoes
// the authoritative snapshot with TaintsKnown separating "empty" from "unknown".
type taintAwareRegistry struct {
	mu            sync.Mutex
	procs         map[string]*taintAwareProcess
	registrations []registry.RegisterProcessReq
	registerHook  func(req registry.RegisterProcessReq) error
	rejected      int
}

type taintAwareProcess struct {
	status registry.ProcessStatus
	taints []string
}

func newTaintAwareRegistry() *taintAwareRegistry {
	return &taintAwareRegistry{procs: make(map[string]*taintAwareProcess)}
}

func (f *taintAwareRegistry) RegisterProcess(_ context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.registrations = append(f.registrations, *req)
	if f.registerHook != nil {
		if err := f.registerHook(*req); err != nil {
			f.rejected++
			return nil, err
		}
	}
	rec, ok := f.procs[req.ProcessID]
	if !ok {
		f.procs[req.ProcessID] = &taintAwareProcess{
			status: registry.StatusHealthy,
			taints: slices.Clone(req.Taints),
		}
		return &registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy}, nil
	}
	if rec.status == registry.StatusDead {
		return &registry.RegisterProcessResp{Registered: false, Status: registry.StatusDead}, nil
	}
	// A same-process capacity refresh keeps the control-plane taint snapshot.
	rec.status = registry.StatusHealthy
	return &registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy}, nil
}

func (f *taintAwareRegistry) Heartbeat(_ context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.procs[req.ProcessID]
	if !ok {
		return &registry.HeartbeatResp{
			Status:        registry.StatusDead,
			FenceRequired: true,
			TaintsKnown:   false,
		}, nil
	}
	if rec.status == registry.StatusDead {
		return &registry.HeartbeatResp{
			Status:        registry.StatusDead,
			FenceRequired: true,
			TaintsKnown:   true,
			Taints:        slices.Clone(rec.taints),
		}, nil
	}
	return &registry.HeartbeatResp{
		Status:      registry.StatusHealthy,
		TaintsKnown: true,
		Taints:      slices.Clone(rec.taints),
	}, nil
}

func (f *taintAwareRegistry) ReleaseSlot(_ context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return &registry.ReleaseSlotResp{Released: true}, nil
}

func (f *taintAwareRegistry) updateTaints(t *testing.T, pid string, taints []string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.procs[pid]
	require.True(t, ok, "updateTaints for unknown process %q", pid)
	rec.taints = slices.Clone(taints)
}

func (f *taintAwareRegistry) markDead(t *testing.T, pid string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.procs[pid]
	require.True(t, ok, "markDead for unknown process %q", pid)
	rec.status = registry.StatusDead
}

func (f *taintAwareRegistry) taints(pid string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.procs[pid]
	if !ok {
		return nil
	}
	return slices.Clone(rec.taints)
}

func (f *taintAwareRegistry) registrationsFor(pid string) []registry.RegisterProcessReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []registry.RegisterProcessReq
	for _, req := range f.registrations {
		if req.ProcessID == pid {
			out = append(out, req)
		}
	}
	return out
}

// TestWorkerDaemonStartupTaintsRegisterOnFirstHeartbeatWindow pins that InitialTaints are sent
// atomically on the first RegisterProcess and that a genuine process restart (a brand-new
// WorkerDaemon with no InitialTaints) never inherits the previous process's dynamic taints.
func TestWorkerDaemonStartupTaintsRestartClearsDynamicTaints(t *testing.T) {
	t.Parallel()

	reg := newTaintAwareRegistry()
	first, err := daemon.New(daemon.Options{
		ProcessID:         "pid-boot-1",
		DevMode:           true,
		Registry:          reg,
		HeartbeatInterval: time.Hour,
	})
	require.NoError(t, err)
	require.NoError(t, first.Start(context.Background()))
	assert.Empty(t, reg.taints("pid-boot-1"), "a worker started without taints must register none")
	require.NoError(t, first.Stop(context.Background()))

	// An operator taints the worker dynamically and only then the OS process is killed.
	reg.updateTaints(t, "pid-boot-1", []string{"upgrading"})

	// A real restart allocates a fresh process_id and declares no startup taints.
	second, err := daemon.New(daemon.Options{
		ProcessID:         "pid-boot-2",
		DevMode:           true,
		Registry:          reg,
		HeartbeatInterval: time.Hour,
	})
	require.NoError(t, err)
	require.NoError(t, second.Start(context.Background()))
	t.Cleanup(func() { _ = second.Stop(context.Background()) })

	assert.Empty(t, reg.taints("pid-boot-2"), "a restarted worker without --taint must never resurrect disk-persisted taints")
	regs := reg.registrationsFor("pid-boot-2")
	require.Len(t, regs, 1)
	assert.Empty(t, regs[0].Taints)
}

// TestWorkerDaemonSelfFenceInheritsDynamicTaints covers the network-partition self-heal path:
// a taint applied while the worker was unreachable (even after the control plane marked it DEAD)
// must be carried onto the rotated process_id because the OS process never restarted.
func TestWorkerDaemonSelfFenceInheritsDynamicTaints(t *testing.T) {
	t.Parallel()

	reg := newTaintAwareRegistry()
	d, err := daemon.New(daemon.Options{
		ProcessID:         "pid-live",
		DevMode:           true,
		Registry:          reg,
		HeartbeatInterval: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, d.Start(context.Background()))
	t.Cleanup(func() { _ = d.Stop(context.Background()) })

	// The operator taints the worker during the partition; the DEAD heartbeat response is the
	// first authoritative snapshot the daemon sees, and it must be synced BEFORE rotating.
	reg.updateTaints(t, "pid-live", []string{"upgrading"})
	reg.markDead(t, "pid-live")

	require.Eventually(t, func() bool {
		rotated := d.ProcessID()
		return rotated != "pid-live" && len(reg.taints(rotated)) == 1
	}, 3*time.Second, 5*time.Millisecond)

	rotated := d.ProcessID()
	assert.NotEqual(t, "pid-live", rotated)
	assert.Equal(t, []string{"upgrading"}, reg.taints(rotated), "selfFenceAndRotate must preserve operator-applied taints")
	regs := reg.registrationsFor(rotated)
	require.NotEmpty(t, regs)
	assert.Equal(t, []string{"upgrading"}, regs[len(regs)-1].Taints)
}

// TestWorkerDaemonSelfFencePreservesTaintsAcrossUnknownReRegistration covers the first
// re-registration timing out: the next heartbeat for the rotated (unknown) process_id reports
// TaintsKnown=false, which must NEVER clear the in-memory snapshot.
func TestWorkerDaemonSelfFencePreservesTaintsAcrossUnknownReRegistration(t *testing.T) {
	t.Parallel()

	reg := newTaintAwareRegistry()
	var failedOnce atomic.Bool
	reg.registerHook = func(req registry.RegisterProcessReq) error {
		if req.ProcessID != "pid-resilient" && failedOnce.CompareAndSwap(false, true) {
			return errors.New("transient register timeout")
		}
		return nil
	}

	d, err := daemon.New(daemon.Options{
		ProcessID:         "pid-resilient",
		DevMode:           true,
		Registry:          reg,
		HeartbeatInterval: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, d.Start(context.Background()))
	t.Cleanup(func() { _ = d.Stop(context.Background()) })

	reg.updateTaints(t, "pid-resilient", []string{"upgrading"})
	reg.markDead(t, "pid-resilient")

	require.Eventually(t, func() bool {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		if reg.rejected == 0 {
			return false
		}
		for pid, rec := range reg.procs {
			if pid != "pid-resilient" && rec.status == registry.StatusHealthy && len(rec.taints) == 1 {
				return true
			}
		}
		return false
	}, 3*time.Second, 5*time.Millisecond)

	rotated := d.ProcessID()
	assert.NotEqual(t, "pid-resilient", rotated)
	assert.Equal(t, []string{"upgrading"}, reg.taints(rotated),
		"a TaintsKnown=false heartbeat must not wipe the preserved taint snapshot")
}

// TestWorkerDaemonSelfFenceInheritsClearedStartupTaints pins the reverse direction: a boot taint
// the operator removed at runtime must stay removed after a rotation.
func TestWorkerDaemonSelfFenceInheritsClearedStartupTaints(t *testing.T) {
	t.Parallel()

	reg := newTaintAwareRegistry()
	d, err := daemon.New(daemon.Options{
		ProcessID:         "pid-boot-taint",
		DevMode:           true,
		InitialTaints:     []string{"boot-taint"},
		Registry:          reg,
		HeartbeatInterval: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, d.Start(context.Background()))
	t.Cleanup(func() { _ = d.Stop(context.Background()) })

	assert.Equal(t, []string{"boot-taint"}, reg.taints("pid-boot-taint"),
		"startup taints must be registered atomically on the first RegisterProcess")

	// The operator clears all taints while the worker is alive.
	reg.updateTaints(t, "pid-boot-taint", []string{})
	reg.markDead(t, "pid-boot-taint")

	require.Eventually(t, func() bool {
		return d.ProcessID() != "pid-boot-taint"
	}, 3*time.Second, 5*time.Millisecond)

	rotated := d.ProcessID()
	assert.Empty(t, reg.taints(rotated), "a cleared boot taint must never resurrect after selfFenceAndRotate")
}
