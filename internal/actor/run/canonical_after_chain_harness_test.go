//go:build integration

package run_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/go-chi/chi/v5"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibredact "github.com/lonegunmanb/sofa/nib/redact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

type itSignalRegistryClient struct {
	nibworker.DaprRegistryClient
	once       sync.Once
	registered chan struct{}
}

func (c *itSignalRegistryClient) RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	resp, err := c.DaprRegistryClient.RegisterProcess(ctx, req)
	if err == nil {
		c.once.Do(func() { close(c.registered) })
	}
	return resp, err
}

type itDaprRunCallbackInvoker struct {
	provider func() daprclient.Client
}

func (i *itDaprRunCallbackInvoker) stub(runID string) (*run.RunClientStub, error) {
	c := i.provider()
	if c == nil {
		return nil, fmt.Errorf("it: dapr client unavailable for run callback %q", runID)
	}
	return run.NewRunClientStub(runID, c), nil
}

func (i *itDaprRunCallbackInvoker) InvokeOnGitTaskResult(ctx context.Context, runID string, req *run.GitTaskResultReq) (*run.GitTaskResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		return nil, err
	}
	return stub.OnGitTaskResult(ctx, req)
}

func (i *itDaprRunCallbackInvoker) InvokeOnAfterStepResult(ctx context.Context, runID string, req *run.AfterStepResultNotification) (*run.OnAfterStepResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		return nil, err
	}
	return stub.OnAfterStepResult(ctx, req)
}

func (i *itDaprRunCallbackInvoker) InvokeOnTrapPollResult(ctx context.Context, runID string, req *run.TrapPollResultReq) (*run.TrapPollResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		return nil, err
	}
	return stub.OnTrapPollResult(ctx, req)
}

type itCanonicalWorkerRoutes struct {
	worker        *nibworker.TaskWorker
	blobStore     blob.Store
	gitAdapter    git.Adapter
	hook          func(runner.ExecuteActionRequest)
	onPoll        func(runner.PollTrapRequest)
	allowHost     bool
	githubAPIBase string
	httpClient    *http.Client
}

func (h *itCanonicalWorkerRoutes) executionEnv(runID, nodeAddr string, epoch uint64) runner.ExecutionEnv {
	hostEngine := sandboxruntime.NewHostEngine(sandboxruntime.HostEngineOptions{})
	return runner.ExecutionEnv{
		RunID:         runID,
		NodeAddr:      nodeAddr,
		Epoch:         epoch,
		BlobStore:     h.blobStore,
		Redactor:      nibredact.New(nil),
		GitAdapter:    h.gitAdapter,
		SandboxEngine: &itSandboxEngine{},
		HostEngineFor: func([]sandboxspec.AllocatedDevice) *sandboxruntime.HostEngine {
			return hostEngine
		},
		LookupEnv:     os.LookupEnv,
		AllowHost:     h.allowHost,
		GitHubAPIBase: h.githubAPIBase,
		HTTPClient:    h.httpClient,
	}
}

func (h *itCanonicalWorkerRoutes) mount(router *chi.Mux) {
	mux := h.worker.Mux()
	for _, route := range []string{"/ping", "/start_task", "/abort_task", "/pause_task", "/sidecar_ask", "/sidecar_get", "/sidecar_reset"} {
		router.Post(route, mux.ServeHTTP)
	}
	router.Post("/execute_action", h.handleExecuteAction)
	router.Post("/poll_trap", h.handlePollTrap)
}

func (h *itCanonicalWorkerRoutes) handleExecuteAction(w http.ResponseWriter, r *http.Request) {
	var req runner.ExecuteActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "decode execute_action: "+err.Error(), http.StatusBadRequest)
		return
	}
	if h.hook != nil {
		h.hook(req)
	}
	result, err := runner.NewSofaActionExecutor().ExecuteAction(r.Context(), req, h.executionEnv(req.RunID, req.HostNodeAddr, req.Epoch))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	output, err := runner.EncodeActionWireValue(result.Output)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp := runner.ExecuteActionResponse{
		ProcessID:     h.worker.ProcessID(),
		RunID:         req.RunID,
		HostNodeAddr:  req.HostNodeAddr,
		Epoch:         req.Epoch,
		StepIndex:     req.StepIndex,
		Accepted:      true,
		Output:        output,
		Attempts:      result.Attempts,
		DurationNanos: result.DurationNanos,
		UpdatedURL:    result.UpdatedURL,
		UpdatedBranch: result.UpdatedBranch,
		UpdatedSHA:    result.UpdatedSHA,
	}
	writeITJSON(w, http.StatusOK, resp)
}

func (h *itCanonicalWorkerRoutes) handlePollTrap(w http.ResponseWriter, r *http.Request) {
	var req runner.PollTrapRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "decode poll_trap: "+err.Error(), http.StatusBadRequest)
		return
	}
	if h.onPoll != nil {
		h.onPoll(req)
	}
	result, err := runner.NewSofaTrapPoller().PollTrap(r.Context(), req, h.executionEnv(req.RunID, req.HostNodeAddr, req.Epoch))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	output, err := runner.EncodeActionWireValue(result.Output)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp := runner.PollTrapResponse{
		ProcessID:        h.worker.ProcessID(),
		RunID:            req.RunID,
		HostNodeAddr:     req.HostNodeAddr,
		Epoch:            req.Epoch,
		StepIndex:        req.StepIndex,
		Accepted:         true,
		State:            result.State,
		Output:           output,
		Summary:          result.Summary,
		ReworkName:       result.ReworkName,
		ReworkOn:         result.ReworkOn,
		LastObserved:     result.LastObserved,
		Details:          result.Details,
		UpdatedURL:       result.UpdatedURL,
		UpdatedBranch:    result.UpdatedBranch,
		UpdatedSHA:       result.UpdatedSHA,
		ExpectedHeadSHA:  req.ExpectedHeadSHA,
		ArmedAtUnixNano:  req.ArmedAtUnixNano,
		PolledAtUnixNano: result.PolledAtUnixNano,
	}
	writeITJSON(w, http.StatusOK, resp)
}

func startCanonicalAfterChainITEnv(
	t *testing.T,
	ctx context.Context,
	runID string,
	hclBody string,
	bareDir string,
	opts itAfterChainOptions,
	decorateGitAdapter func(git.Adapter) git.Adapter,
) *itAfterChainEnv {
	t.Helper()
	rootDir := t.TempDir()
	cpStateDir := filepath.Join(rootDir, "cp-state")
	nrDBPath := filepath.Join(rootDir, "nameresolution.db")
	blobStore, err := blob.NewLocalStore(filepath.Join(rootDir, "blobs"))
	require.NoError(t, err)

	configDir := filepath.Join(rootDir, "hcl-cfg")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "main.sofa.hcl"), []byte(strings.TrimLeft(hclBody, "\n")), 0o600))

	loadedCtx, diags, err := appcfg.LoadDirectoryContext(ctx, configDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())
	cfg := planner.NewSofaConfig(planner.ConfigArgs{Context: ctx, Directory: configDir, BundlePath: "config"})
	require.NoError(t, cfg.Init(loadedCtx.Blocks))
	require.NoError(t, cfg.RunPlan())
	planned, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)
	archivePath := filepath.Join(rootDir, "plan.sofaplan")
	require.NoError(t, plan.SaveArchive(archivePath, planned, plan.ArchiveSource{ConfigDir: configDir}))
	pf, err := os.Open(archivePath)
	require.NoError(t, err)
	meta, err := blobStore.Put(ctx, fmt.Sprintf("runs/%s/plan/plan.sofaplan", runID), pf, "")
	require.NoError(t, pf.Close())
	require.NoError(t, err)

	var cpClientRef atomic.Pointer[daprclient.Client]
	cpClientProvider := func() daprclient.Client {
		if c := cpClientRef.Load(); c != nil {
			return *c
		}
		return nil
	}
	gitAdapter := decorateGitAdapter(git.NewCLIAdapter(git.CLIAdapterOptions{}))

	cpPort := reserveITPort(t)
	var cpTok atomic.Value
	cpTok.Store("")
	cpRouter := chi.NewRouter()
	cpRouter.Use(itDaprTokenMiddleware(&cpTok))
	cpSvc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", cpPort), cpRouter)

	var nibClient *nibclient.Client
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext { return actorcfg.NewConfigActor(cpClientProvider) })
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genregistry.NewProcessRegistryActor(genregistry.Options{
			ClientProvider: cpClientProvider,
			SuspectTimeout: 500 * time.Millisecond,
			ProbeInterval:  150 * time.Millisecond,
			DeadThreshold:  1,
			PingTimeout:    200 * time.Millisecond,
		})
	})
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genmerge.NewMergeActor(genmerge.Options{
			ClientProvider:    cpClientProvider,
			TaskClient:        nibClient,
			BlobStore:         blobStore,
			SlotRetryInterval: 150 * time.Millisecond,
		})
	})
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return run.NewOperatorActor(run.OperatorOptions{ClientProvider: cpClientProvider})
	})
	taskDispatcher := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
		GitAdapter:       gitAdapter,
		ConfigManager:    run.NewDaprConfigManager(cpClientProvider),
		ActionDispatcher: run.NewDaprWorkerActionDispatcher(cpClientProvider),
		ProcessLister:    run.NewDaprProcessLister(cpClientProvider),
		SlotManager:      run.NewDaprAfterSlotManager(cpClientProvider),
		Callbacks:        &itDaprRunCallbackInvoker{provider: cpClientProvider},
	})
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return run.NewRunActor(run.RunOptions{
			ClientProvider:    cpClientProvider,
			BlobStore:         blobStore,
			BundleCacheRoot:   filepath.Join(rootDir, "bundle-cache"),
			ReconcileInterval: 300 * time.Millisecond,
			GitAdapter:        gitAdapter,
			TaskDispatcher:    taskDispatcher,
			NibClient:         nibClient,
			DecisionClient:    nibClient,
		})
	})
	reminders := &nibserver.DaprReminderScheduler{ClientProvider: cpClientProvider}
	invoker := &nibserver.DaprActorInvoker{ClientProvider: cpClientProvider}
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return gentask.NewTaskActor(gentask.Options{
			ClientProvider:    cpClientProvider,
			ReminderScheduler: reminders,
			Releaser:          gentask.InvokerClaimReleaser{Invoker: invoker},
			HasDaprClient:     true,
		})
	})

	clock := func() time.Time { return time.Now().UTC() }
	dispatcher := &nibserver.Dispatcher{Interval: 150 * time.Millisecond, Clock: clock}
	nibSrv, err := nibserver.New(nibserver.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   "it-token",
		DevMode:    true,
		Tasks:      nibserver.DaprTaskClient{ClientProvider: cpClientProvider},
		Registry:   nibserver.DaprRegistryClient{ClientProvider: cpClientProvider},
		Workers:    nibserver.DaprWorkerInvoker{ClientProvider: cpClientProvider},
		Dispatcher: dispatcher,
		BlobStore:  blobStore,
		Clock:      clock,
	})
	require.NoError(t, err)
	require.NoError(t, nibSrv.StartPublic(ctx))
	t.Cleanup(func() { _ = nibSrv.Stop(context.Background()) })
	nibClient = nibclient.New("http://"+nibSrv.PublicAddr(), "it-token")

	executors := nibexecutor.NewBuiltinExecutor()
	workerExecutor := &itCanonicalSofaExecutor{inner: &runner.SofaWorkerExecutor{
		BlobStore:       blobStore,
		GitAdapter:      gitAdapter,
		SandboxEngine:   &itSandboxEngine{},
		LookupEnv:       os.LookupEnv,
		SessionLauncher: itAfterChainSessionLauncher(t, opts),
	}}
	require.NoError(t, executors.Register(runner.SofaWorkerExecutorName, workerExecutor))
	require.NoError(t, executors.Register(runner.SofaMergeExecutorName, &runner.SofaMergeTaskExecutor{SandboxEngine: &itSandboxEngine{}}))

	cpAppID := "sofa-cp-after-chain-it"
	regClient := &itSignalRegistryClient{
		DaprRegistryClient: nibworker.DaprRegistryClient{ClientProvider: cpClientProvider},
		registered:         make(chan struct{}),
	}
	worker, err := nibworker.NewTaskWorker(nibworker.Options{
		ProcessID: "proc-after-chain-it",
		AppID:     cpAppID,
		Executors: executors,
		Capacity: nibworker.Capacity{
			MaxConcurrency:         2,
			Arch:                   "linux/amd64",
			TotalMilliCPU:          4000,
			AllocatableMilliCPU:    4000,
			TotalMemoryBytes:       8 << 30,
			AllocatableMemoryBytes: 8 << 30,
			AllowHostSandbox:       opts.devMode,
		},
		HeartbeatInterval: 150 * time.Millisecond,
		Registry:          regClient,
		Tasks:             nibworker.DaprTaskClient{ClientProvider: cpClientProvider},
		BlobStore:         blobStore,
		Clock:             clock,
	})
	require.NoError(t, err)

	routes := &itCanonicalWorkerRoutes{
		worker:        worker,
		blobStore:     blobStore,
		gitAdapter:    gitAdapter,
		hook:          opts.hook,
		onPoll:        opts.onPoll,
		allowHost:     opts.devMode,
		githubAPIBase: opts.actionGitHubAPIBase,
		httpClient:    opts.actionHTTPClient,
	}
	routes.mount(cpRouter)

	cpSrv := &itHTTPServer{port: cpPort, svc: cpSvc, errCh: make(chan error, 1)}
	startITHTTPService(t, cpSrv)
	cpMgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:             cpStateDir,
		AppID:                cpAppID,
		AppPort:              cpPort,
		NameResolutionDBPath: nrDBPath,
	})
	require.NoError(t, err)
	cpTok.Store(cpMgr.AppAPIToken())
	cpClient, err := cpMgr.Start(ctx)
	require.NoError(t, err)
	cpClientRef.Store(&cpClient)

	bgCtx, cancel := context.WithCancel(ctx)
	workerDone := make(chan error, 1)
	go func() { workerDone <- worker.Start(bgCtx) }()
	select {
	case <-regClient.registered:
		go dispatcher.Run(bgCtx)
	case err := <-workerDone:
		cancel()
		require.NoError(t, err, "worker exited before registration")
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatal("timed out waiting for canonical TaskWorker registration")
	}
	t.Cleanup(func() {
		worker.Stop()
		cancel()
		_ = cpMgr.Stop(context.Background())
		cpSrv.stop(t)
	})

	runClient, err := run.NewDaprRunClient(runID, cpClient)
	require.NoError(t, err)
	startResp, err := runClient.StartRun(ctx, &run.StartRunReq{
		RunID:        runID,
		Namespace:    "default",
		PlanBlobKey:  meta.Key,
		PlanSHA256:   meta.SHA256,
		RequiredArch: "linux/amd64",
		RunOverrides: maps.Clone(opts.runOverrides),
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)
	return &itAfterChainEnv{runID: runID, bareDir: bareDir, runClient: runClient, cpClient: cpClient}
}

type itNodeAddrCtxKey struct{}

type itSofaPayloadCtxKey struct{}

type itCanonicalSofaExecutor struct {
	inner *runner.SofaWorkerExecutor
}

func (e *itCanonicalSofaExecutor) Execute(ctx context.Context, task nibexecutor.AssignedTask, rt nibexecutor.Runtime) (nibexecutor.Outcome, error) {
	payload, err := runner.DecodeSofaWorkerTaskPayload(task.Spec.Payload)
	if err != nil {
		return e.inner.Execute(ctx, task, rt)
	}
	ctx = context.WithValue(ctx, itNodeAddrCtxKey{}, payload.NodeAddr)
	ctx = context.WithValue(ctx, itSofaPayloadCtxKey{}, payload)
	return e.inner.Execute(ctx, task, rt)
}

func itSofaPayloadFromCtx(ctx context.Context) runner.SofaWorkerTaskPayload {
	payload, _ := ctx.Value(itSofaPayloadCtxKey{}).(runner.SofaWorkerTaskPayload)
	return payload
}

func itAfterChainSessionLauncher(t *testing.T, opts itAfterChainOptions) runner.SessionLauncher {
	t.Helper()
	return itSessionLauncherFunc(func(ctx context.Context, launchReq runner.SessionLaunchRequest) (runner.SessionHandle, error) {
		nodeAddr, _ := ctx.Value(itNodeAddrCtxKey{}).(string)
		wsDir := launchReq.MountLayout.HostWorkspaceDir
		if err := stageITGoTools(launchReq); err != nil {
			return nil, err
		}
		opener := &itFakeOpener{
			onOpen: func(sessionCfg harnessruntime.SessionConfig) harnessruntime.Session {
				return &itFakeSession{
					id:  fmt.Sprintf("it-%s", nodeAddr),
					cfg: sessionCfg,
					onTurn: func(_ string, scfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
						if opts.onTurn != nil {
							if turnErr := opts.onTurn(nodeAddr, wsDir, scfg); turnErr != nil {
								return harnessruntime.TurnSummary{}, turnErr
							}
						} else {
							require.NoError(t, os.WriteFile(filepath.Join(wsDir, "allowed", "after_chain.txt"), []byte("after-chain\n"), 0o644))
						}
						if opts.ownsCompletion != nil && opts.ownsCompletion(nodeAddr) {
							return harnessruntime.TurnSummary{}, nil
						}
						invokeITToolJSON(t, scfg, session.ToolSofaCompleteWork, map[string]string{"summary": "done"})
						return harnessruntime.TurnSummary{}, nil
					},
				}
			},
		}
		return &itSessionHandle{opener: opener}, nil
	})
}
