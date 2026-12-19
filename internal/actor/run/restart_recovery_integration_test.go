//go:build integration

package run_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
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
	"github.com/lonegunmanb/sofa/internal/cli"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireQC215cDaprRuntime skips only when a real Dapr sidecar or the git CLI is unavailable.
func requireQC215cDaprRuntime(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the real-Dapr integration boundary")
	}
	if !itDaprRuntimeAvailable() {
		t.Skip("daprd is required for the real-Dapr integration boundary; install Dapr or skip")
	}
}

type itCPInstance struct {
	srv      *itHTTPServer
	mgr      *daprhost.Manager
	client   daprclient.Client
	nibSrv   *nibserver.Server
	cancel   context.CancelFunc
	stopOnce sync.Once
}

func (c *itCPInstance) stop(t *testing.T) {
	c.stopOnce.Do(func() {
		c.cancel()
		_ = c.nibSrv.Stop(context.Background())
		_ = c.mgr.Stop(context.Background())
		c.srv.stop(t)
	})
}

type itWorkerInstance struct {
	srv      *itHTTPServer
	mgr      *daprhost.Manager
	worker   *nibworker.TaskWorker
	cancel   context.CancelFunc
	done     chan error
	stopOnce sync.Once
}

func (w *itWorkerInstance) stop(t *testing.T) {
	w.stopOnce.Do(func() {
		w.worker.Stop()
		w.cancel()
		_ = w.mgr.Stop(context.Background())
		w.srv.stop(t)
	})
}

func TestOperatorAndRunActor_RealDaprRestartRecoveryAcrossEpochTakeover(t *testing.T) {
	requireQC215cDaprRuntime(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	rootDir := t.TempDir()
	cpStateDir := filepath.Join(rootDir, "cp-state")
	nrDBPath := filepath.Join(rootDir, "nameresolution.db")
	blobStore, err := blob.NewLocalStore(filepath.Join(rootDir, "blobs"))
	require.NoError(t, err)

	bareDir, _ := initBareRepoForRunIT(t)
	runID := "run-it-028-recovery"

	configDir := filepath.Join(rootDir, "hcl-cfg")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	hclBody := fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "local_env" {
  runtime = "podman"
  image   = "alpine:latest"
  network = "bridge"
}

harness "copilot" {}

worker "step1" {
  upstream       = source.project
  model          = "fake-model"
  system_prompt  = "Step 1"
  writable_paths = ["allowed/**"]
}

worker "step2" {
  upstream       = worker.step1
  model          = "fake-model"
  system_prompt  = "Step 2"
  writable_paths = ["allowed/**"]
}

merge "final" {
  upstream     = source.project
  sources      = [worker.step2]
}

output "final_branch" {
  value = merge.final.work_branch
}
`, bareDir)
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
	clock := func() time.Time { return time.Now().UTC() }
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: os.LookupEnv})

	startControlPlane := func() *itCPInstance {
		port := reserveITPort(t)
		var tok atomic.Value
		tok.Store("")
		router := chi.NewRouter()
		router.Use(itDaprTokenMiddleware(&tok))
		svc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", port), router)
		var nibClient *nibclient.Client

		svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
			return actorcfg.NewConfigActor(cpClientProvider)
		})
		svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
			return genregistry.NewProcessRegistryActor(genregistry.Options{
				ClientProvider: cpClientProvider,
				SuspectTimeout: 500 * time.Millisecond,
				ProbeInterval:  150 * time.Millisecond,
				DeadThreshold:  1,
				PingTimeout:    200 * time.Millisecond,
			})
		})
		svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
			return genmerge.NewMergeActor(genmerge.Options{
				ClientProvider:    cpClientProvider,
				TaskClient:        nibClient,
				BlobStore:         blobStore,
				SlotRetryInterval: 150 * time.Millisecond,
			})
		})
		svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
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
		svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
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
		svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
			return gentask.NewTaskActor(gentask.Options{
				ClientProvider:    cpClientProvider,
				ReminderScheduler: reminders,
				Releaser:          gentask.InvokerClaimReleaser{Invoker: invoker},
				HasDaprClient:     true,
			})
		})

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
		bgCtx, cpCancel := context.WithCancel(ctx)
		require.NoError(t, nibSrv.StartPublic(bgCtx))
		nibClient = nibclient.New("http://"+nibSrv.PublicAddr(), "it-token")

		srv := &itHTTPServer{port: port, svc: svc, errCh: make(chan error, 1)}
		startITHTTPService(t, srv)
		mgr, err := daprhost.NewManager(daprhost.Options{
			StateDir:             cpStateDir,
			AppID:                "sofa-cp-run-it",
			AppPort:              port,
			NameResolutionDBPath: nrDBPath,
		})
		require.NoError(t, err)
		tok.Store(mgr.AppAPIToken())
		client, err := mgr.Start(ctx)
		require.NoError(t, err)
		cpClientRef.Store(&client)
		go dispatcher.Run(bgCtx)

		return &itCPInstance{srv: srv, mgr: mgr, client: client, nibSrv: nibSrv, cancel: cpCancel}
	}

	workerTurn := func(
		payload runner.SofaWorkerTaskPayload,
		wsDir string,
		scfg harnessruntime.SessionConfig,
		onStep1 func(payload runner.SofaWorkerTaskPayload) error,
		onStep2 func(payload runner.SofaWorkerTaskPayload, wsDir string, scfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error),
	) (harnessruntime.TurnSummary, error) {
		if payload.NodeAddr == "worker.step1" {
			if onStep1 != nil {
				if err := onStep1(payload); err != nil {
					return harnessruntime.TurnSummary{}, err
				}
			}
			require.NoError(t, os.WriteFile(filepath.Join(wsDir, "allowed", "step1.txt"), []byte("from-step1\n"), 0o644))
			invokeITToolJSON(t, scfg, session.ToolSofaCompleteWork, map[string]string{"summary": "step1 done"})
			return harnessruntime.TurnSummary{}, nil
		}
		return onStep2(payload, wsDir, scfg)
	}

	startWorker := func(
		appID, processID, stateDir, schedulerAddr string,
		onStep1 func(payload runner.SofaWorkerTaskPayload) error,
		onStep2 func(payload runner.SofaWorkerTaskPayload, wsDir string, scfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error),
	) *itWorkerInstance {
		port := reserveITPort(t)
		var tok atomic.Value
		tok.Store("")
		router := chi.NewRouter()
		router.Use(itWorkerTokenMiddleware(&tok))

		var clientRef atomic.Pointer[daprclient.Client]
		clientProvider := func() daprclient.Client {
			if c := clientRef.Load(); c != nil {
				return *c
			}
			return nil
		}
		executors := nibexecutor.NewBuiltinExecutor()
		workerExec := &itCanonicalSofaExecutor{inner: &runner.SofaWorkerExecutor{
			BlobStore:     blobStore,
			GitAdapter:    gitAdapter,
			SandboxEngine: &itSandboxEngine{},
			LookupEnv:     os.LookupEnv,
			SessionLauncher: itSessionLauncherFunc(func(ctx context.Context, launchReq runner.SessionLaunchRequest) (runner.SessionHandle, error) {
				payload := itSofaPayloadFromCtx(ctx)
				wsDir := launchReq.MountLayout.HostWorkspaceDir
				if err := stageITGoTools(launchReq); err != nil {
					return nil, err
				}
				opener := &itFakeOpener{
					onOpen: func(cfg harnessruntime.SessionConfig) harnessruntime.Session {
						return &itFakeSession{
							id:  fmt.Sprintf("%s-%s", processID, payload.NodeAddr),
							cfg: cfg,
							onTurn: func(_ string, scfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
								return workerTurn(payload, wsDir, scfg, onStep1, onStep2)
							},
						}
					},
				}
				return &itSessionHandle{opener: opener}, nil
			}),
		}}
		require.NoError(t, executors.Register(runner.SofaWorkerExecutorName, workerExec))
		require.NoError(t, executors.Register(runner.SofaMergeExecutorName, &runner.SofaMergeTaskExecutor{
			GitAdapter:    gitAdapter,
			BlobStore:     blobStore,
			SandboxEngine: &itSandboxEngine{},
		}))

		regCh := make(chan struct{})
		regClient := &itSignalRegistryClient{
			DaprRegistryClient: nibworker.DaprRegistryClient{ClientProvider: clientProvider},
			registered:         regCh,
		}
		worker, err := nibworker.NewTaskWorker(nibworker.Options{
			ProcessID: processID,
			AppID:     appID,
			Executors: executors,
			Capacity: nibworker.Capacity{
				MaxConcurrency:         2,
				Arch:                   "linux/amd64",
				TotalMilliCPU:          4000,
				AllocatableMilliCPU:    4000,
				TotalMemoryBytes:       8 << 30,
				AllocatableMemoryBytes: 8 << 30,
			},
			HeartbeatInterval: 150 * time.Millisecond,
			Registry:          regClient,
			Tasks:             nibworker.DaprTaskClient{ClientProvider: clientProvider},
			BlobStore:         blobStore,
			Clock:             clock,
		})
		require.NoError(t, err)
		cli.RegisterCanonicalWorkerRoutes(worker, cli.WorkerRuntimeOptions{
			BlobStore:     blobStore,
			SandboxEngine: &itSandboxEngine{},
			Registry:      regClient,
		})
		routes := &itCanonicalWorkerRoutes{worker: worker}
		routes.mount(router)

		svc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", port), router)
		srv := &itHTTPServer{port: port, svc: svc, errCh: make(chan error, 1)}
		startITHTTPService(t, srv)
		mgr, err := daprhost.NewManager(daprhost.Options{
			StateDir:              stateDir,
			AppID:                 appID,
			AppPort:               port,
			ExternalSchedulerAddr: schedulerAddr,
			NameResolutionDBPath:  nrDBPath,
		})
		require.NoError(t, err)
		tok.Store(mgr.AppAPIToken())
		client, err := mgr.Start(ctx)
		require.NoError(t, err)
		clientRef.Store(&client)

		bgCtx, workerCancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- worker.Start(bgCtx) }()
		select {
		case <-regCh:
		case err := <-done:
			workerCancel()
			require.NoError(t, err, "worker exited before registration")
		case <-time.After(20 * time.Second):
			workerCancel()
			t.Fatal("timed out waiting for canonical TaskWorker registration")
		}
		return &itWorkerInstance{srv: srv, mgr: mgr, worker: worker, cancel: workerCancel, done: done}
	}

	// ---- Phase 1: Control Plane #1 & Worker #1 ----
	cp1 := startControlPlane()
	w1Stop := func() {
		cpClientRef.Store(nil)
		cp1.stop(t)
	}
	defer w1Stop()

	step2CheckpointedCh := make(chan struct{})
	var step2CheckpointedOnce sync.Once
	step2ReleaseCh := make(chan struct{})
	w1 := startWorker(
		"sofa-worker-it-1", "proc-run-it-1", filepath.Join(rootDir, "w1-state"), cp1.mgr.SchedulerAddress(),
		nil,
		func(payload runner.SofaWorkerTaskPayload, wsDir string, scfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
			require.NoError(t, os.WriteFile(filepath.Join(wsDir, "allowed", "step2_e1.txt"), []byte("ckpt-e1\n"), 0o644))
			invokeITToolJSON(t, scfg, session.ToolSofaCheckpoint, session.DiaryInput{
				Completed: []string{"wrote allowed/step2_e1.txt"},
				NextSteps: []string{"finish step2"},
			})
			step2CheckpointedOnce.Do(func() { close(step2CheckpointedCh) })
			<-step2ReleaseCh
			return harnessruntime.TurnSummary{}, context.Canceled
		},
	)
	defer func() {
		w1.stop(t)
	}()

	runClient1, err := run.NewDaprRunClient(runID, cp1.client)
	require.NoError(t, err)
	startResp, err := runClient1.StartRun(ctx, &run.StartRunReq{
		RunID:        runID,
		Namespace:    "default",
		PlanBlobKey:  meta.Key,
		PlanSHA256:   meta.SHA256,
		RequiredArch: "linux/amd64",
	})
	require.NoError(t, err)
	assert.True(t, startResp.Accepted)

	select {
	case <-step2CheckpointedCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for worker.step2 epoch 1 checkpoint")
	}

	// Abrupt shutdown mid-execution: freeze worker #1 and stop CP #1 while step2 is RUNNING.
	w1.worker.Stop()
	w1.cancel()
	close(step2ReleaseCh)
	select {
	case <-w1.done:
	case <-time.After(10 * time.Second):
		t.Fatal("worker #1 did not exit after shutdown")
	}
	cpClientRef.Store(nil)
	cp1.stop(t)
	require.NoError(t, w1.mgr.Stop(context.Background()))
	w1.srv.stop(t)

	// ---- Phase 2: Restart Control Plane #2 on SAME cpStateDir & start Worker #2 ----
	cp2 := startControlPlane()
	defer cp2.stop(t)

	var (
		w2Mu                sync.Mutex
		step2ResumeEpoch    uint64
		step2ResumeAttempts int
		step2E1FileRestored bool
		step1ReranOnW2      bool
	)
	w2 := startWorker(
		"sofa-worker-it-2", "proc-run-it-2", filepath.Join(rootDir, "w2-state"), cp2.mgr.SchedulerAddress(),
		func(_ runner.SofaWorkerTaskPayload) error {
			w2Mu.Lock()
			step1ReranOnW2 = true
			w2Mu.Unlock()
			return nil
		},
		func(payload runner.SofaWorkerTaskPayload, wsDir string, scfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
			_, statErr := os.Stat(filepath.Join(wsDir, "allowed", "step2_e1.txt"))
			w2Mu.Lock()
			step2ResumeEpoch = payload.Epoch
			step2ResumeAttempts++
			step2E1FileRestored = statErr == nil
			w2Mu.Unlock()
			require.NoError(t, os.WriteFile(filepath.Join(wsDir, "allowed", "step2_final.txt"), []byte("done-in-e2\n"), 0o644))
			invokeITToolJSON(t, scfg, session.ToolSofaCompleteWork, map[string]string{"summary": "step2 done on recovery worker"})
			return harnessruntime.TurnSummary{}, nil
		},
	)
	defer w2.stop(t)

	opStub2 := run.NewOperatorClientStub(cp2.client)
	recResp, err := opStub2.RecoverActiveRuns(ctx, &run.RecoverActiveRunsReq{Reason: "control-plane-restart"})
	require.NoError(t, err)
	assert.Contains(t, recResp.RecoveredRunIDs, runID)

	runClient2, err := run.NewDaprRunClient(runID, cp2.client)
	require.NoError(t, err)
	var finalState *run.GetRunStateResp
	ok := assert.Eventually(t, func() bool {
		st, gErr := runClient2.GetRunState(ctx, &run.GetRunStateReq{})
		if gErr != nil || st == nil {
			return false
		}
		finalState = st
		return st.Status == run.RunStatusSucceeded
	}, 30*time.Second, 200*time.Millisecond)
	require.True(t, ok, "expected recovered Run to reach SUCCEEDED; runState=%+v", finalState)

	w2Mu.Lock()
	assert.False(t, step1ReranOnW2, "completed worker.step1 must not be re-dispatched after restart")
	assert.GreaterOrEqual(t, step2ResumeEpoch, uint64(1), "worker.step2 must be dispatched on recovery worker")
	assert.Equal(t, 1, step2ResumeAttempts, "worker.step2 must execute exactly once on recovery worker")
	assert.True(t, step2E1FileRestored, "worker.step2 recovery must restore e1 checkpoint workspace file")
	w2Mu.Unlock()

	var step2Summary *run.NodeRunSummary
	var mergeSummary *run.NodeRunSummary
	for i := range finalState.Nodes {
		switch finalState.Nodes[i].CanonicalAddress {
		case "worker.step2":
			step2Summary = &finalState.Nodes[i]
		case "merge.final":
			mergeSummary = &finalState.Nodes[i]
		}
	}
	require.NotNil(t, step2Summary)
	assert.Equal(t, run.StatusSucceeded, step2Summary.Status)

	require.NotNil(t, mergeSummary)
	assert.Equal(t, run.StatusSucceeded, mergeSummary.Status)
	assert.Equal(t, git.WorkBranchName(runID, "merge.final"), mergeSummary.WorkBranch)

	finalOut, ok := finalState.Outputs["final_branch"]
	require.True(t, ok)
	outVal, err := finalOut.DecodeValue()
	require.NoError(t, err)
	expectedMergeBranch := git.WorkBranchName(runID, "merge.final")
	assert.Equal(t, expectedMergeBranch, outVal.AsString())
	mergedSHA := runGitCLI(t, bareDir, "rev-parse", "--verify", "refs/heads/"+expectedMergeBranch)
	assert.NotEmpty(t, mergedSHA)

	w2.stop(t)
	cp2.stop(t)
}
