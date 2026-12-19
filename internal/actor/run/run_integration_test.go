//go:build integration

package run_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lonegunmanb/sofa/internal/legacybridge"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	"github.com/dapr/go-sdk/actor/runtime"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/go-chi/chi/v5"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type itHTTPServer struct {
	port    int
	svc     common.Service
	errCh   chan error
	stopped atomic.Bool
}

func reserveITPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func startITHTTPService(t *testing.T, srv *itHTTPServer) {
	t.Helper()
	go func() {
		err := srv.svc.Start()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			srv.errCh <- err
		}
		close(srv.errCh)
	}()
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", srv.port), 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 5*time.Second, 15*time.Millisecond)
}

func (s *itHTTPServer) stop(t *testing.T) {
	t.Helper()
	if s.stopped.Swap(true) {
		return
	}
	if s.svc != nil {
		_ = s.svc.Stop()
	}
	select {
	case err := <-s.errCh:
		if err != nil {
			t.Logf("callback server exited with: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for callback server shutdown")
	}
}

func runGitCLI(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

// itBareRevParse resolves a ref inside a bare repository. Recent git releases default
// safe.bareRepository to "explicit", which rejects implicit -C/bare-dir invocations.
func itBareRevParse(t *testing.T, bareDir, ref string) string {
	t.Helper()
	return runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "rev-parse", "--verify", ref)
}

func initBareRepoForRunIT(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "remote.git")
	seedDir := filepath.Join(root, "seed")

	runGitCLI(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	runGitCLI(t, seedDir, "init")
	runGitCLI(t, seedDir, "config", "user.name", "seed")
	runGitCLI(t, seedDir, "config", "user.email", "seed@sofa.local")
	runGitCLI(t, seedDir, "config", "commit.gpgsign", "false")

	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "allowed"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "allowed", "base.txt"), []byte("base\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "initial")
	runGitCLI(t, seedDir, "branch", "-M", "main")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	baseSHA := runGitCLI(t, seedDir, "rev-parse", "HEAD")
	return bareDir, baseSHA
}

type itSandboxEngine struct{}

func (e *itSandboxEngine) DetectPlatform(_ context.Context) (sandboxruntime.Platform, error) {
	return harnessinstaller.Platform{OS: "linux", Arch: "amd64"}, nil
}

func (e *itSandboxEngine) Exec(_ context.Context, _, _ string, _ []string, _ map[string]string, _ io.Reader) (sandboxruntime.ExecResult, error) {
	return sandboxruntime.ExecResult{}, nil
}

func (e *itSandboxEngine) RunGatekeepers(_ context.Context, _ sandboxruntime.GatekeeperRunSpec, _ []workerspec.GatekeeperConfig) (*sandboxruntime.GatekeeperFailure, error) {
	return nil, nil
}

func (e *itSandboxEngine) StartNodeContainer(_ context.Context, _ sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
	return sandboxruntime.NodeContainerHandle{}, errors.New("node containers are not supported by the fake integration engine")
}

func (e *itSandboxEngine) ReapProcesses(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}

func (e *itSandboxEngine) StopNodeContainer(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}

type itSessionHandle struct {
	opener harnessruntime.Opener
}

func (h *itSessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *itSessionHandle) ContainerID() string           { return "it-run-ctr" }
func (h *itSessionHandle) Close() error                  { return nil }

type itSessionLauncherFunc func(ctx context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error)

func (f itSessionLauncherFunc) Launch(ctx context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	return f(ctx, req)
}

type itFakeOpener struct {
	onOpen func(cfg harnessruntime.SessionConfig) harnessruntime.Session
}

func (o *itFakeOpener) Capabilities(_ context.Context) (harnessruntime.Capabilities, error) {
	return harnessruntime.Capabilities{HarnessName: "copilot", SupportsSessionResume: true}, nil
}

func (o *itFakeOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	return o.onOpen(cfg), nil
}

type itFakeSession struct {
	id     string
	cfg    harnessruntime.SessionConfig
	onTurn func(prompt string, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error)
}

func (s *itFakeSession) ID() string { return s.id }
func (s *itFakeSession) RunTurn(_ context.Context, prompt string, _ func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	return s.onTurn(prompt, s.cfg)
}
func (s *itFakeSession) Abort(_ context.Context) error  { return nil }
func (s *itFakeSession) Resume(_ context.Context) error { return nil }
func (s *itFakeSession) ReadMCPResource(_ context.Context, _, _ string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}
func (s *itFakeSession) Close(_ context.Context) error { return nil }

func invokeITToolJSON(t *testing.T, cfg harnessruntime.SessionConfig, name string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	h := cfg.ToolHandlers[name]
	require.NotNil(t, h, "expected host tool %q", name)
	out, err := h(context.Background(), harnessruntime.ToolInvocation{
		ToolCallID:    "tc-" + name,
		ToolName:      name,
		ArgumentsJSON: raw,
	})
	require.NoError(t, err)
	require.Empty(t, out.HandlerError, "tool %s error: %s", name, out.TextResultForLLM)
}

type itNodeOutcomeReporter struct {
	client daprclient.Client
	killed *atomic.Bool
}

// stageITGoTools mirrors the go_tool compile+stage step of HostSessionLauncher, which the
// fake session launcher otherwise replaces.
func stageITGoTools(launchReq runner.SessionLaunchRequest) error {
	if len(launchReq.GoTools) == 0 || launchReq.MountLayout.ToolsDir == "" {
		return nil
	}
	comp := toolruntime.NewCompiler(toolruntime.CompilerOptions{
		CacheDir:   filepath.Join(os.TempDir(), "sofa-it-tool-cache"),
		TargetOS:   "linux",
		TargetArch: "amd64",
	})
	compiled := make([]toolruntime.CompiledTool, 0, len(launchReq.GoTools))
	for _, toolSpec := range launchReq.GoTools {
		ct, err := comp.Compile(context.Background(), toolSpec)
		if err != nil {
			return fmt.Errorf("compile go_tool %q: %w", toolSpec.ID, err)
		}
		compiled = append(compiled, ct)
	}
	if err := toolruntime.StageToolsDir(context.Background(), launchReq.MountLayout.ToolsDir, compiled); err != nil {
		return fmt.Errorf("stage tools dir: %w", err)
	}
	return nil
}

func (r *itNodeOutcomeReporter) ReportNodeOutcome(ctx context.Context, report runner.NodeOutcomeReport) error {
	if r.killed != nil && r.killed.Load() {
		return context.Canceled
	}
	stub, err := run.NewClientStubForNode(report.RunID, report.NodeAddr, r.client)
	if err != nil {
		return err
	}
	_, err = stub.ReportNodeOutcome(ctx, &report)
	return err
}

type itMergeResultReporter struct {
	client daprclient.Client
}

func (r *itMergeResultReporter) ReportCandidateResult(ctx context.Context, report runner.MergeOutcomeReport) error {
	stub := merge.NewClientStub(report.MergeActorID, r.client)
	_, err := stub.ReportCandidateResult(ctx, &report)
	return err
}

func TestOperatorAndRunActor_RealDaprRestartRecoveryAcrossEpochTakeover(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	rootDir := t.TempDir()
	cpStateDir := filepath.Join(rootDir, "cp-state")
	nrDBPath := filepath.Join(rootDir, "nameresolution.db")
	blobStore, err := blob.NewLocalStore(filepath.Join(rootDir, "blobs"))
	require.NoError(t, err)

	bareDir, _ := initBareRepoForRunIT(t)
	runID := "run-it-028-recovery"

	// 1. Build and upload real 2-node .sofaplan archive (worker.step1 -> worker.step2).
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

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    ctx,
		Directory:  configDir,
		BundlePath: "config",
	})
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

	// Shared dynamic provider for Control Plane actors across Phase 1 -> Phase 2 restart.
	var cpClientRef atomic.Pointer[daprclient.Client]
	cpClientProvider := func() daprclient.Client {
		c := cpClientRef.Load()
		if c == nil {
			return nil
		}
		return *c
	}

	startControlPlane := func(registerFactories bool) (*itHTTPServer, *atomic.Value, *daprhost.Manager, daprclient.Client) {
		port := reserveITPort(t)
		var tok atomic.Value
		tok.Store("")
		router := chi.NewRouter()
		router.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				want, _ := tok.Load().(string)
				if want == "" || r.Header.Get(common.APITokenKey) != want {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		svc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", port), router)
		if registerFactories {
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
				return legacybridge.NewNodeActor(legacybridge.NodeOptions{
					ClientProvider:    cpClientProvider,
					SlotRetryInterval: 150 * time.Millisecond,
					Hooks:             sofahooks.New(),
					Domain:            sofahooks.New(),
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return genmerge.NewMergeActor(genmerge.Options{
					ClientProvider:    cpClientProvider,
					SlotRetryInterval: 150 * time.Millisecond,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return run.NewOperatorActor(run.OperatorOptions{
					ClientProvider: cpClientProvider,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return run.NewRunActor(run.RunOptions{
					ClientProvider:    cpClientProvider,
					BlobStore:         blobStore,
					BundleCacheRoot:   filepath.Join(rootDir, "bundle-cache"),
					ReconcileInterval: 300 * time.Millisecond,
				})
			})
		}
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
		return srv, &tok, mgr, client
	}

	// ---- Phase 1: Start Control Plane #1 & Worker #1 ----
	cpSrv1, _, mgrCP1, cpClient1 := startControlPlane(true)
	defer func() {
		_ = mgrCP1.Stop(context.Background())
		cpSrv1.stop(t)
	}()

	w1Port := reserveITPort(t)
	var w1Token atomic.Value
	w1Token.Store("")
	w1Router := chi.NewRouter()
	w1Router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want, _ := w1Token.Load().(string)
			if want == "" || r.Header.Get(common.APITokenKey) != want {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if r.URL.Path == "/dapr/config" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"entities":[]}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	w1Svc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", w1Port), w1Router)
	w1Srv := &itHTTPServer{port: w1Port, svc: w1Svc, errCh: make(chan error, 1)}
	startITHTTPService(t, w1Srv)
	defer w1Srv.stop(t)

	mgrW1, err := daprhost.NewManager(daprhost.Options{
		StateDir:              filepath.Join(rootDir, "w1-state"),
		AppID:                 "sofa-worker-it-1",
		AppPort:               w1Port,
		ExternalSchedulerAddr: mgrCP1.SchedulerAddress(),
		NameResolutionDBPath:  nrDBPath,
	})
	require.NoError(t, err)
	w1Token.Store(mgrW1.AppAPIToken())
	w1Client, err := mgrW1.Start(ctx)
	require.NoError(t, err)
	defer func() {
		_ = mgrW1.Stop(context.Background())
	}()

	step2CheckpointedCh := make(chan struct{})
	var step2CheckpointedOnce sync.Once
	step2ReleaseCh := make(chan struct{})
	var worker1Killed atomic.Bool

	wd1, err := legacybridge.NewWorkerDaemon(legacybridge.WorkerDaemonOptions{
		ProcessID:         "proc-run-it-1",
		AppID:             "sofa-worker-it-1",
		FixedAppID:        "sofa-worker-it-1",
		MaxConcurrency:    2,
		Arch:              "linux/amd64",
		Registry:          runner.NewDaprRegistryClient(w1Client),
		PubSub:            runner.NewDaprPubSubPublisher(w1Client),
		BlobStore:         blobStore,
		NodeReporter:      &itNodeOutcomeReporter{client: w1Client, killed: &worker1Killed},
		HeartbeatInterval: 150 * time.Millisecond,
		TempDir:           filepath.Join(rootDir, "worker1-tmp"),
		NodeExecutor: &runner.SofaNodeExecutor{
			BlobStore: blobStore,
			DepsProvider: func(_ context.Context, req runner.NodeExecutionRequest) (runner.WorkerRunnerDeps, error) {
				remoteCP, cpErr := run.NewRemoteNodeControlPlaneForNode(w1Client, req.RunID, req.NodeAddr, req.Epoch)
				if cpErr != nil {
					return runner.WorkerRunnerDeps{}, cpErr
				}
				return runner.WorkerRunnerDeps{
					ControlPlane:  remoteCP,
					GitAdapter:    git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv}),
					BlobStore:     blobStore,
					SandboxEngine: &itSandboxEngine{},
					SessionLauncher: itSessionLauncherFunc(func(_ context.Context, launchReq runner.SessionLaunchRequest) (runner.SessionHandle, error) {
						wsDir := launchReq.MountLayout.HostWorkspaceDir
						opener := &itFakeOpener{
							onOpen: func(cfg harnessruntime.SessionConfig) harnessruntime.Session {
								return &itFakeSession{
									id:  fmt.Sprintf("w1-%s-e%d", req.NodeAddr, req.Epoch),
									cfg: cfg,
									onTurn: func(_ string, scfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
										if req.NodeAddr == "worker.step1" {
											require.NoError(t, os.WriteFile(filepath.Join(wsDir, "allowed", "step1.txt"), []byte("from-step1\n"), 0o644))
											invokeITToolJSON(t, scfg, session.ToolSofaCompleteWork, map[string]string{"summary": "step1 done"})
											return harnessruntime.TurnSummary{}, nil
										}
										// worker.step2 epoch 1: write checkpoint & block mid-RUNNING!
										require.NoError(t, os.WriteFile(filepath.Join(wsDir, "allowed", "step2_e1.txt"), []byte("ckpt-e1\n"), 0o644))
										invokeITToolJSON(t, scfg, session.ToolSofaCheckpoint, session.DiaryInput{
											Completed: []string{"wrote allowed/step2_e1.txt"},
											NextSteps: []string{"finish step2"},
										})
										step2CheckpointedOnce.Do(func() { close(step2CheckpointedCh) })
										<-step2ReleaseCh
										return harnessruntime.TurnSummary{}, context.Canceled
									},
								}
							},
						}
						return &itSessionHandle{opener: opener}, nil
					}),
				}, nil
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, wd1.RegisterHandlers(w1Svc))
	require.NoError(t, wd1.Start(ctx))

	// Submit StartRun via real Dapr RunClient.
	runClient1, err := run.NewDaprRunClient(runID, cpClient1)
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

	// Wait until worker.step1 succeeded and worker.step2 persisted checkpoint e1 while still RUNNING.
	select {
	case <-step2CheckpointedCh:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for worker.step2 epoch 1 checkpoint")
	}
	if regBefore, rErr := cpClient1.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: registry.ActorType, ActorID: registry.GlobalActorID, Method: "ListProcesses", Data: []byte(`{}`),
	}); rErr == nil && regBefore != nil {
		t.Logf("registry before Phase 1 stop: %s", string(regBefore.Data))
	}

	// Simulate abrupt host shutdown mid-execution: freeze worker1 callbacks and stop Control Plane
	// first so proc-run-it-1's active lease remains persisted until Phase 2 recovery.
	worker1Killed.Store(true)
	close(step2ReleaseCh)

	step1ActorID, err := run.EncodeNodeActorID(runID, "worker.step1")
	require.NoError(t, err)
	step2ActorID, err := run.EncodeNodeActorID(runID, "worker.step2")
	require.NoError(t, err)
	_ = runtime.GetActorRuntimeInstanceContext().Deactivate(ctx, run.OperatorActorType, run.GlobalOperatorActorID)
	_ = runtime.GetActorRuntimeInstanceContext().Deactivate(ctx, run.RunActorType, runID)
	_ = runtime.GetActorRuntimeInstanceContext().Deactivate(ctx, actorcfg.ActorType, actorcfg.GlobalActorID)
	_ = runtime.GetActorRuntimeInstanceContext().Deactivate(ctx, registry.ActorType, registry.GlobalActorID)
	_ = runtime.GetActorRuntimeInstanceContext().Deactivate(ctx, run.ActorType, step1ActorID)
	_ = runtime.GetActorRuntimeInstanceContext().Deactivate(ctx, run.ActorType, step2ActorID)

	cpClientRef.Store(nil)
	require.NoError(t, mgrCP1.Stop(ctx))
	cpSrv1.stop(t)

	_ = wd1.Stop(context.Background())
	require.NoError(t, mgrW1.Stop(ctx))
	w1Srv.stop(t)

	// ---- Phase 2: Restart Control Plane #2 on SAME cpStateDir + start Worker #2 ----
	cpSrv2, _, mgrCP2, cpClient2 := startControlPlane(true)
	defer func() {
		_ = mgrCP2.Stop(context.Background())
		cpSrv2.stop(t)
	}()

	w2Port := reserveITPort(t)
	var w2Token atomic.Value
	w2Token.Store("")
	w2Router := chi.NewRouter()
	w2Router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want, _ := w2Token.Load().(string)
			if want == "" || r.Header.Get(common.APITokenKey) != want {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if r.URL.Path == "/dapr/config" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"entities":[]}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	w2Svc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", w2Port), w2Router)
	w2Srv := &itHTTPServer{port: w2Port, svc: w2Svc, errCh: make(chan error, 1)}
	startITHTTPService(t, w2Srv)
	defer w2Srv.stop(t)

	mgrW2, err := daprhost.NewManager(daprhost.Options{
		StateDir:              filepath.Join(rootDir, "w2-state"),
		AppID:                 "sofa-worker-it-2",
		AppPort:               w2Port,
		ExternalSchedulerAddr: mgrCP2.SchedulerAddress(),
		NameResolutionDBPath:  nrDBPath,
	})
	require.NoError(t, err)
	w2Token.Store(mgrW2.AppAPIToken())
	w2Client, err := mgrW2.Start(ctx)
	require.NoError(t, err)
	defer func() {
		_ = mgrW2.Stop(context.Background())
	}()

	var (
		w2Mu              sync.Mutex
		step2Epoch2Seen   bool
		step2E1FileRestor bool
		step1ReranOnW2    bool
	)

	wd2, err := legacybridge.NewWorkerDaemon(legacybridge.WorkerDaemonOptions{
		ProcessID:         "proc-run-it-2",
		AppID:             "sofa-worker-it-2",
		FixedAppID:        "sofa-worker-it-2",
		MaxConcurrency:    2,
		Arch:              "linux/amd64",
		Registry:          runner.NewDaprRegistryClient(w2Client),
		PubSub:            runner.NewDaprPubSubPublisher(w2Client),
		BlobStore:         blobStore,
		SandboxEngine:     &itSandboxEngine{},
		NodeReporter:      &itNodeOutcomeReporter{client: w2Client},
		MergeReporter:     &itMergeResultReporter{client: w2Client},
		HeartbeatInterval: 150 * time.Millisecond,
		TempDir:           filepath.Join(rootDir, "worker2-tmp"),
		NodeExecutor: &runner.SofaNodeExecutor{
			BlobStore: blobStore,
			DepsProvider: func(_ context.Context, req runner.NodeExecutionRequest) (runner.WorkerRunnerDeps, error) {
				remoteCP, cpErr := run.NewRemoteNodeControlPlaneForNode(w2Client, req.RunID, req.NodeAddr, req.Epoch)
				if cpErr != nil {
					return runner.WorkerRunnerDeps{}, cpErr
				}
				return runner.WorkerRunnerDeps{
					ControlPlane:  remoteCP,
					GitAdapter:    git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv}),
					BlobStore:     blobStore,
					SandboxEngine: &itSandboxEngine{},
					SessionLauncher: itSessionLauncherFunc(func(_ context.Context, launchReq runner.SessionLaunchRequest) (runner.SessionHandle, error) {
						wsDir := launchReq.MountLayout.HostWorkspaceDir
						opener := &itFakeOpener{
							onOpen: func(cfg harnessruntime.SessionConfig) harnessruntime.Session {
								return &itFakeSession{
									id:  fmt.Sprintf("w2-%s-e%d", req.NodeAddr, req.Epoch),
									cfg: cfg,
									onTurn: func(_ string, scfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
										t.Logf("worker2 session turn start node=%s epoch=%d", req.NodeAddr, req.Epoch)
										if req.NodeAddr == "worker.step1" {
											w2Mu.Lock()
											step1ReranOnW2 = true
											w2Mu.Unlock()
										}
										_, statE1 := os.Stat(filepath.Join(wsDir, "allowed", "step2_e1.txt"))
										w2Mu.Lock()
										if req.Epoch >= 2 {
											step2Epoch2Seen = true
										}
										step2E1FileRestor = statE1 == nil
										w2Mu.Unlock()

										require.NoError(t, os.WriteFile(filepath.Join(wsDir, "allowed", "step2_final.txt"), []byte("done-in-e2\n"), 0o644))
										invokeITToolJSON(t, scfg, session.ToolSofaCompleteWork, map[string]string{"summary": "step2 done in epoch 2"})
										return harnessruntime.TurnSummary{}, nil
									},
								}
							},
						}
						return &itSessionHandle{opener: opener}, nil
					}),
				}, nil
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, wd2.RegisterHandlers(w2Svc))
	require.NoError(t, wd2.Start(ctx))
	defer func() {
		_ = wd2.Stop(context.Background())
	}()

	// Trigger OperatorActor recovery on restarted control plane!
	opStub2 := run.NewOperatorClientStub(cpClient2)
	recResp, err := opStub2.RecoverActiveRuns(ctx, &run.RecoverActiveRunsReq{Reason: "control-plane-restart"})
	require.NoError(t, err)
	assert.Contains(t, recResp.RecoveredRunIDs, runID)

	// Wait for ProcessRegistryActor to detect proc-run-it-1 DEAD, NodeActor(step2) to advance to epoch >= 2,
	// WorkerDaemon #2 to complete step2 from the recovered e1 checkpoint, and RunActor to reach SUCCEEDED!
	runClient2, err := run.NewDaprRunClient(runID, cpClient2)
	require.NoError(t, err)

	var finalState *run.GetRunStateResp
	ok := assert.Eventually(t, func() bool {
		st, gErr := runClient2.GetRunState(ctx, &run.GetRunStateReq{})
		if gErr != nil || st == nil {
			return false
		}
		finalState = st
		return st.Status == run.RunStatusSucceeded
	}, 20*time.Second, 200*time.Millisecond)
	if !ok {
		ns2, _ := run.NewClientStub(step2ActorID, cpClient2).GetState(ctx, &run.GetNodeStateReq{})
		regResp, _ := cpClient2.InvokeActor(ctx, &daprclient.InvokeActorRequest{
			ActorType: registry.ActorType, ActorID: registry.GlobalActorID, Method: "ListProcesses", Data: []byte(`{}`),
		})
		var regData string
		if regResp != nil {
			regData = string(regResp.Data)
		}
		t.Fatalf("expected recovered Run to reach SUCCEEDED; runState=%+v nodeStep2=%+v registry=%s", finalState, ns2, regData)
	}

	w2Mu.Lock()
	assert.False(t, step1ReranOnW2, "completed worker.step1 must not be re-dispatched after restart")
	assert.True(t, step2Epoch2Seen, "worker.step2 must execute at epoch >= 2 on recovery worker")
	assert.True(t, step2E1FileRestor, "worker.step2 epoch 2 must restore e1 checkpoint workspace file")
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
	assert.GreaterOrEqual(t, step2Summary.CurrentEpoch, uint64(2))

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

	// Clean explicit stop of Worker #2 & Control Plane #2 so zero orphan daprd/scheduler remain.
	require.NoError(t, wd2.Stop(ctx))
	require.NoError(t, mgrW2.Stop(ctx))
	w2Srv.stop(t)
	require.NoError(t, mgrCP2.Stop(ctx))
	cpSrv2.stop(t)
}

// itDaprRuntimeAvailable reports whether a daprd binary the actor host manager can start
// exists, so the after-chain cases can skip instead of failing on a runner without Dapr.
func itDaprRuntimeAvailable() bool {
	if _, err := exec.LookPath("daprd"); err == nil {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	bin := "daprd"
	if goruntime.GOOS == "windows" {
		bin = "daprd.exe"
	}
	_, statErr := os.Stat(filepath.Join(home, ".dapr", "bin", bin))
	return statErr == nil
}

// requireAfterChainITRuntime skips when a real Dapr sidecar or the git CLI is unavailable.
func requireAfterChainITRuntime(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required for the after-chain integration boundary")
	}
	if !itDaprRuntimeAvailable() {
		t.Skip("daprd is required for the after-chain integration boundary; install Dapr or skip")
	}
}

// itDaprTokenMiddleware enforces the manager-issued daprd app-API token on every callback of
// the control plane app, which lets the go-sdk service answer /dapr/config itself so its actors
// register with placement.
func itDaprTokenMiddleware(tok *atomic.Value) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want, _ := tok.Load().(string)
			if want == "" || r.Header.Get(common.APITokenKey) != want {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// itWorkerTokenMiddleware enforces the app-API token and reports zero actor entities, because a
// worker app only serves daemon routes.
func itWorkerTokenMiddleware(tok *atomic.Value) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want, _ := tok.Load().(string)
			if want == "" || r.Header.Get(common.APITokenKey) != want {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if r.URL.Path == "/dapr/config" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"entities":[]}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// itAfterChainEnv is one real control plane + one real worker daemon + one real bare git
// remote, wired through real daprd sidecars so the after-chain dispatch/callback path runs
// across the production HTTP actor boundary instead of Tier-1 fakes.
type itAfterChainEnv struct {
	runID     string
	bareDir   string
	runClient run.RunClient
	cpClient  daprclient.Client
}

// startAfterChainITEnv boots the whole stack for one HCL document. hook, when non-nil, runs
// for every real `execute_action` invocation before the daemon handles it, which lets a test
// deterministically observe/block the in-flight after step without faking the boundary.
func startAfterChainITEnv(
	t *testing.T,
	ctx context.Context,
	runID string,
	hclBody string,
	bareDir string,
	hook func(runner.ExecuteActionRequest),
) *itAfterChainEnv {
	t.Helper()
	return startAfterChainITEnvWithOptions(t, ctx, runID, hclBody, bareDir, itAfterChainOptions{hook: hook})
}

// itAfterChainOptions tunes the shared after-chain stack. Every zero value reproduces the
// original behaviour: no observation hooks and no host sandbox on the worker daemon.
type itAfterChainOptions struct {
	// hook runs for every real `execute_action` invocation before the daemon handles it.
	hook func(runner.ExecuteActionRequest)
	// onPoll runs for every real `poll_trap` invocation before the daemon handles it, so a
	// poll-counting test observes the exact number of polls the RunActor dispatched.
	onPoll func(runner.PollTrapRequest)
	// devMode allows `sandbox { runtime = "host" }` steps, which a `trap "probe"` needs when
	// the probe tool must run without a container runtime.
	devMode bool
	// onTurn replaces the default fake session turn body so a test can drive per-node
	// workspace behaviour, for example reading a file published by an earlier slice. When it
	// returns an error the host tool completion is skipped and the node fails instead.
	onTurn func(nodeAddr, wsDir string, scfg harnessruntime.SessionConfig) error
	// ownsCompletion reports whether onTurn already completed the round through the node's
	// custom terminate tool. `sofa_complete_work` is not mounted for such a worker, so the
	// shared fake turn must not invoke it.
	ownsCompletion func(nodeAddr string) bool
	// actionGitHubAPIBase and actionHTTPClient point the real `action "github_pr"`/`trap
	// "github_pr"` handlers at an in-process REST double instead of api.github.com.
	actionGitHubAPIBase string
	actionHTTPClient    *http.Client
	// newGitAdapter decorates the real CLI git adapter, which lets a test rewrite a
	// GitHub-shaped remote URL onto a local bare repository without mocking the adapter.
	newGitAdapter func(git.Adapter) git.Adapter
	// runOverrides travels on StartRun as run-scoped config overrides. A fresh ConfigActor
	// resolves nothing but these overrides and stored configuration, and RunActor rejects a
	// source whose `token_ref` cannot be resolved, so a fixture that declares source
	// credentials must supply them here.
	runOverrides map[string]string
}

func startAfterChainITEnvWithOptions(
	t *testing.T,
	ctx context.Context,
	runID string,
	hclBody string,
	bareDir string,
	opts itAfterChainOptions,
) *itAfterChainEnv {
	t.Helper()
	hook := opts.hook

	decorateGitAdapter := func(base git.Adapter) git.Adapter {
		if opts.newGitAdapter == nil {
			return base
		}
		return opts.newGitAdapter(base)
	}

	rootDir := t.TempDir()
	cpStateDir := filepath.Join(rootDir, "cp-state")
	nrDBPath := filepath.Join(rootDir, "nameresolution.db")
	blobStore, err := blob.NewLocalStore(filepath.Join(rootDir, "blobs"))
	require.NoError(t, err)

	configDir := filepath.Join(rootDir, "hcl-cfg")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(configDir, "main.sofa.hcl"),
		[]byte(strings.TrimLeft(hclBody, "\n")),
		0o600,
	))

	loadedCtx, diags, err := appcfg.LoadDirectoryContext(ctx, configDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    ctx,
		Directory:  configDir,
		BundlePath: "config",
	})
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

	// ---- Control plane: real Config/Registry/Node/Merge/Operator/Run actors ----
	cpPort := reserveITPort(t)
	var cpTok atomic.Value
	cpTok.Store("")
	cpRouter := chi.NewRouter()
	cpRouter.Use(itDaprTokenMiddleware(&cpTok))
	cpSvc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", cpPort), cpRouter)
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return actorcfg.NewConfigActor(cpClientProvider)
	})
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
		return legacybridge.NewNodeActor(legacybridge.NodeOptions{
			ClientProvider:    cpClientProvider,
			SlotRetryInterval: 150 * time.Millisecond,
			Hooks:             sofahooks.New(),
			Domain:            sofahooks.New(),
		})
	})
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genmerge.NewMergeActor(genmerge.Options{
			ClientProvider:    cpClientProvider,
			SlotRetryInterval: 150 * time.Millisecond,
		})
	})
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return run.NewOperatorActor(run.OperatorOptions{ClientProvider: cpClientProvider})
	})
	cpSvc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return run.NewRunActor(run.RunOptions{
			ClientProvider:    cpClientProvider,
			BlobStore:         blobStore,
			BundleCacheRoot:   filepath.Join(rootDir, "bundle-cache"),
			ReconcileInterval: 300 * time.Millisecond,
			// The control plane resolves every source at startup, so it needs the same URL
			// rewrite the workers get; without it the run would contact the fake remote.
			GitAdapter: decorateGitAdapter(git.NewCLIAdapter(git.CLIAdapterOptions{})),
		})
	})
	cpSrv := &itHTTPServer{port: cpPort, svc: cpSvc, errCh: make(chan error, 1)}
	startITHTTPService(t, cpSrv)

	cpMgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:             cpStateDir,
		AppID:                "sofa-cp-after-chain-it",
		AppPort:              cpPort,
		NameResolutionDBPath: nrDBPath,
	})
	require.NoError(t, err)
	cpTok.Store(cpMgr.AppAPIToken())
	cpClient, err := cpMgr.Start(ctx)
	require.NoError(t, err)
	cpClientRef.Store(&cpClient)
	t.Cleanup(func() {
		_ = cpMgr.Stop(context.Background())
		cpSrv.stop(t)
	})

	// ---- Worker app: real daemon handlers, optionally fronted by the observation hook ----
	workerAppID := "sofa-worker-after-chain-it"
	wPort := reserveITPort(t)
	var wTok atomic.Value
	wTok.Store("")
	wRouter := chi.NewRouter()
	wRouter.Use(itWorkerTokenMiddleware(&wTok))
	if hook != nil {
		wRouter.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/execute_action" {
					next.ServeHTTP(w, r)
					return
				}
				raw, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					http.Error(w, "read execute_action body: "+readErr.Error(), http.StatusInternalServerError)
					return
				}
				var actionReq runner.ExecuteActionRequest
				if unmarshalErr := json.Unmarshal(raw, &actionReq); unmarshalErr != nil {
					http.Error(w, "decode execute_action body: "+unmarshalErr.Error(), http.StatusBadRequest)
					return
				}
				hook(actionReq)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				next.ServeHTTP(w, r)
			})
		})
	}
	if opts.onPoll != nil {
		wRouter.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/poll_trap" {
					next.ServeHTTP(w, r)
					return
				}
				raw, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					http.Error(w, "read poll_trap body: "+readErr.Error(), http.StatusInternalServerError)
					return
				}
				var pollReq runner.PollTrapRequest
				if unmarshalErr := json.Unmarshal(raw, &pollReq); unmarshalErr != nil {
					http.Error(w, "decode poll_trap body: "+unmarshalErr.Error(), http.StatusBadRequest)
					return
				}
				opts.onPoll(pollReq)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				next.ServeHTTP(w, r)
			})
		})
	}
	wSvc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", wPort), wRouter)
	wSrv := &itHTTPServer{port: wPort, svc: wSvc, errCh: make(chan error, 1)}
	startITHTTPService(t, wSrv)

	wMgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:              filepath.Join(rootDir, "worker-state"),
		AppID:                 workerAppID,
		AppPort:               wPort,
		ExternalSchedulerAddr: cpMgr.SchedulerAddress(),
		NameResolutionDBPath:  nrDBPath,
	})
	require.NoError(t, err)
	wTok.Store(wMgr.AppAPIToken())
	wClient, err := wMgr.Start(ctx)
	require.NoError(t, err)

	wd, err := legacybridge.NewWorkerDaemon(legacybridge.WorkerDaemonOptions{
		ProcessID:           "proc-after-chain-it",
		AppID:               workerAppID,
		FixedAppID:          workerAppID,
		DevMode:             opts.devMode,
		MaxConcurrency:      2,
		Arch:                "linux/amd64",
		Registry:            runner.NewDaprRegistryClient(wClient),
		PubSub:              runner.NewDaprPubSubPublisher(wClient),
		BlobStore:           blobStore,
		GitAdapter:          decorateGitAdapter(git.NewCLIAdapter(git.CLIAdapterOptions{})),
		ActionGitHubAPIBase: opts.actionGitHubAPIBase,
		ActionHTTPClient:    opts.actionHTTPClient,
		SandboxEngine:       &itSandboxEngine{},
		NodeReporter:        &itNodeOutcomeReporter{client: wClient},
		MergeReporter:       &itMergeResultReporter{client: wClient},
		HeartbeatInterval:   150 * time.Millisecond,
		TempDir:             filepath.Join(rootDir, "worker-tmp"),
		NodeExecutor: &runner.SofaNodeExecutor{
			BlobStore: blobStore,
			DepsProvider: func(_ context.Context, req runner.NodeExecutionRequest) (runner.WorkerRunnerDeps, error) {
				remoteCP, cpErr := run.NewRemoteNodeControlPlaneForNode(wClient, req.RunID, req.NodeAddr, req.Epoch)
				if cpErr != nil {
					return runner.WorkerRunnerDeps{}, cpErr
				}
				return runner.WorkerRunnerDeps{
					ControlPlane:  remoteCP,
					GitAdapter:    decorateGitAdapter(git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv})),
					BlobStore:     blobStore,
					SandboxEngine: &itSandboxEngine{},
					SessionLauncher: itSessionLauncherFunc(func(_ context.Context, launchReq runner.SessionLaunchRequest) (runner.SessionHandle, error) {
						wsDir := launchReq.MountLayout.HostWorkspaceDir
						// The fake launcher replaces HostSessionLauncher, so it owns the go_tool
						// compile+stage step that the real host launcher performs.
						if err := stageITGoTools(launchReq); err != nil {
							return nil, err
						}
						opener := &itFakeOpener{
							onOpen: func(sessionCfg harnessruntime.SessionConfig) harnessruntime.Session {
								return &itFakeSession{
									id:  fmt.Sprintf("it-%s-e%d", req.NodeAddr, req.Epoch),
									cfg: sessionCfg,
									onTurn: func(_ string, scfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
										if opts.onTurn != nil {
											if turnErr := opts.onTurn(req.NodeAddr, wsDir, scfg); turnErr != nil {
												return harnessruntime.TurnSummary{}, turnErr
											}
										} else {
											require.NoError(t, os.WriteFile(
												filepath.Join(wsDir, "allowed", "after_chain.txt"),
												[]byte("after-chain\n"),
												0o644,
											))
										}
										if opts.ownsCompletion != nil && opts.ownsCompletion(req.NodeAddr) {
											return harnessruntime.TurnSummary{}, nil
										}
										invokeITToolJSON(t, scfg, session.ToolSofaCompleteWork, map[string]string{"summary": "done"})
										return harnessruntime.TurnSummary{}, nil
									},
								}
							},
						}
						return &itSessionHandle{opener: opener}, nil
					}),
				}, nil
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, wd.RegisterHandlers(wSvc))
	require.NoError(t, wd.Start(ctx))
	t.Cleanup(func() {
		_ = wd.Stop(context.Background())
		_ = wMgr.Stop(context.Background())
		wSrv.stop(t)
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

// itAfterChainHostSummary returns the RunActor-owned record for one canonical host address.
func itAfterChainHostSummary(t *testing.T, env *itAfterChainEnv, canon string) run.NodeRunSummary {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	state, err := env.runClient.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	for _, summary := range state.Nodes {
		if summary.CanonicalAddress == canon {
			return summary
		}
	}
	t.Fatalf("node %q missing from run state %+v", canon, state.Nodes)
	return run.NodeRunSummary{}
}

// TestIntegration_AfterChain_WorkerGitPushCompletes drives a real worker through a real
// `git_push` after step: the RunActor dispatches `execute_action` to the healthy worker over
// daprd, the worker daemon pushes into the bare remote, the callback lands back in the
// RunActor, and the host adopts the pushed branch/SHA before the run may reach SUCCEEDED.
func TestIntegration_AfterChain_WorkerGitPushCompletes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	requireAfterChainITRuntime(t)
	runID := "run-it-050b-git-push"
	// The bare path is only known after the remote exists, so the helper receives the HCL
	// with a placeholder that initBareRepoForRunIT's directory is substituted into here.
	hclBody := `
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

action "git_push" "release" {
  config {
    from = caller
    into = source.project
    ref  = "after-chain/release"
  }
}

worker "step1" {
  upstream       = source.project
  model          = "fake-model"
  system_prompt  = "After chain host"
  writable_paths = ["allowed/**"]
  after          = [action.git_push.release]
}

output "pushed_branch" {
  value = worker.step1.work_branch
}

output "pushed_sha" {
  value = worker.step1.commit_sha
}
`

	env := startAfterChainITEnvWithRepoURL(t, ctx, runID, hclBody, nil)

	var finalState *run.GetRunStateResp
	require.Eventually(t, func() bool {
		state, err := env.runClient.GetRunState(ctx, &run.GetRunStateReq{})
		if err != nil || state == nil {
			return false
		}
		finalState = state
		return state.Status == run.RunStatusSucceeded
	}, 60*time.Second, 250*time.Millisecond,
		"worker %q never finished its after chain", "worker.step1")

	host := itAfterChainHostSummary(t, env, "worker.step1")
	require.Len(t, host.AfterSteps, 1, "the after chain must be persisted on the host record")
	step := host.AfterSteps[0]
	assert.Equal(t, 0, step.Index)
	assert.Equal(t, "action.git_push.release", step.Address)
	assert.Equal(t, run.StatusSucceeded, step.Status)
	assert.Equal(t, "after-chain/release", step.UpdatedBranch)
	assert.NotEmpty(t, step.UpdatedSHA)
	require.NotNil(t, step.Output, "a successful step must persist its evaluated output")
	assert.Equal(t, run.StatusSucceeded, host.Status)
	assert.Equal(t, "after-chain/release", host.WorkBranch)
	assert.Equal(t, step.UpdatedSHA, host.CommitSHA)

	// The push really landed in the bare remote at the host's adopted commit.
	pushedSHA := itBareRevParse(t, env.bareDir, "refs/heads/after-chain/release")
	assert.Equal(t, step.UpdatedSHA, pushedSHA)
	workerBranchSHA := itBareRevParse(t, env.bareDir, "refs/heads/"+git.WorkBranchName(runID, "worker.step1"))
	assert.Equal(t, workerBranchSHA, pushedSHA, "git_push must publish the worker's own commit")

	// Downstream evaluation only observes the host after the chain promoted it.
	pushedBranchOut, ok := finalState.Outputs["pushed_branch"]
	require.True(t, ok)
	branchVal, err := pushedBranchOut.DecodeValue()
	require.NoError(t, err)
	assert.Equal(t, "after-chain/release", branchVal.AsString())

	// `action` blocks stay declarative: no RunActor node record and no NodeActor entity.
	for _, summary := range finalState.Nodes {
		assert.False(t, strings.HasPrefix(summary.CanonicalAddress, "action."),
			"action blocks must never become run nodes, found %q", summary.CanonicalAddress)
	}

	// The read-model mirror on the worker's NodeActor reflects the authoritative chain.
	nodeActorID, err := run.EncodeNodeActorID(runID, "worker.step1")
	require.NoError(t, err)
	nodeState, err := run.NewClientStub(nodeActorID, env.cpClient).GetState(ctx, &run.GetNodeStateReq{})
	require.NoError(t, err)
	require.Len(t, nodeState.AfterSteps, 1, "the NodeActor read model must mirror after_steps")
	assert.Equal(t, "action.git_push.release", nodeState.AfterSteps[0].Address)
	assert.Equal(t, run.StatusSucceeded, nodeState.AfterSteps[0].Status)
	assert.Equal(t, "after-chain/release", nodeState.AfterSteps[0].UpdatedBranch)
}

// TestIntegration_AfterChain_PauseResume pauses a run while a real after step is executing
// across the daprd boundary, then resumes and proves the remaining step is dispatched exactly
// once. The delaying hook only parks the app-side handler; every hop in between (RunActor ->
// daprd -> worker app -> daemon -> git -> callback) stays real.
func TestIntegration_AfterChain_PauseResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	requireAfterChainITRuntime(t)
	runID := "run-it-050b-pause-resume"
	hclBody := `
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

action "git_push" "first" {
  config {
    from = caller
    into = source.project
    ref  = "after-chain/first"
  }
}

action "git_push" "second" {
  config {
    from = caller
    into = source.project
    ref  = "after-chain/second"
  }
}

worker "step1" {
  upstream       = source.project
  model          = "fake-model"
  system_prompt  = "Pause/resume host"
  writable_paths = ["allowed/**"]
  after          = [action.git_push.first, action.git_push.second]
}
`

	firstStarted := make(chan struct{})
	release := make(chan struct{})
	var firstOnce sync.Once
	var invocationMu sync.Mutex
	var stepOrder []int

	hook := func(req runner.ExecuteActionRequest) {
		invocationMu.Lock()
		stepOrder = append(stepOrder, req.StepIndex)
		invocationMu.Unlock()
		if req.StepIndex != 0 {
			return
		}
		firstOnce.Do(func() { close(firstStarted) })
		<-release
	}

	env := startAfterChainITEnvWithRepoURL(t, ctx, runID, hclBody, hook)

	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatalf("first after step was never dispatched across daprd")
	}

	pauseResp, err := env.runClient.PauseRun(ctx, &run.PauseRunReq{Reason: "integration"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, pauseResp.Status,
		"an in-flight after step must hold the run in PAUSING")

	close(release)

	var pausedWhileCompleted atomic.Bool
	require.Eventually(t, func() bool {
		state, err := env.runClient.GetRunState(ctx, &run.GetRunStateReq{})
		if err != nil || state == nil {
			return false
		}
		if state.Status == run.RunStatusSucceeded {
			pausedWhileCompleted.Store(true)
			return false
		}
		return state.Status == run.RunStatusPaused
	}, 30*time.Second, 100*time.Millisecond, "the settled callback must park the run in PAUSED")
	assert.False(t, pausedWhileCompleted.Load(), "a paused run must not complete")

	pausedHost := itAfterChainHostSummary(t, env, "worker.step1")
	require.Len(t, pausedHost.AfterSteps, 2)
	assert.Equal(t, run.StatusSucceeded, pausedHost.AfterSteps[0].Status,
		"a completed step must survive the pause")
	assert.Equal(t, run.StatusPending, pausedHost.AfterSteps[1].Status,
		"the not-yet-dispatched step must stay PENDING")

	// No new step may be dispatched while the run is parked.
	assert.NotEmpty(t, itBareRevParse(t, env.bareDir, "refs/heads/after-chain/first"))
	missing := exec.Command("git", "rev-parse", "--verify", "refs/heads/after-chain/second")
	missing.Dir = env.bareDir
	missing.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	assert.Error(t, missing.Run(), "the second step must not run while the run is paused")

	resumeResp, err := env.runClient.ResumeRun(ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.True(t, resumeResp.Resumed)

	require.Eventually(t, func() bool {
		state, err := env.runClient.GetRunState(ctx, &run.GetRunStateReq{})
		return err == nil && state != nil && state.Status == run.RunStatusSucceeded
	}, 60*time.Second, 250*time.Millisecond, "resumed run never completed its remaining after step")

	resumedHost := itAfterChainHostSummary(t, env, "worker.step1")
	require.Len(t, resumedHost.AfterSteps, 2)
	assert.Equal(t, run.StatusSucceeded, resumedHost.AfterSteps[0].Status)
	assert.Equal(t, run.StatusSucceeded, resumedHost.AfterSteps[1].Status)
	assert.Equal(t, "after-chain/second", resumedHost.WorkBranch,
		"the last non-empty (branch, sha) pair must win")
	assert.Equal(t, itBareRevParse(t, env.bareDir, "refs/heads/after-chain/second"), resumedHost.CommitSHA)

	invocationMu.Lock()
	defer invocationMu.Unlock()
	assert.Equal(t, []int{0, 1}, stepOrder, "each after step must be invoked exactly once, in order")
}

// startAfterChainITEnvWithRepoURL creates the bare remote first and then starts the stack, so
// the HCL document can interpolate the real repository path into `source`.
// TestIntegration_AfterChain_ProbeTrapPolledByRealReminder proves the 052c polling contract
// across the production boundary instead of the Tier-1 fakes: the RunActor arms a
// `trap "probe"` after step, polls it once at t=0 through a real daprd service invocation to a
// real worker daemon, and a real Dapr actor reminder (`poll_interval`) then drives the follow-up
// poll that observes PASS and lets the run finish. The probe tool runs in a host sandbox so no
// container runtime is required.
func TestIntegration_AfterChain_ProbeTrapPolledByRealReminder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	requireAfterChainITRuntime(t)
	runID := "run-it-052c-probe-trap-poll"
	bareDir, _ := initBareRepoForRunIT(t)

	// The probe tool reports "pending" until this marker exists, which lets the test decide
	// when the WAITING trap may flip to PASS without ever touching the actor.
	markerPath := filepath.Join(t.TempDir(), "ready")
	script := fmt.Sprintf(
		`if [ -f %s ]; then printf '{"status":"ready","summary":"all green"}'; `+
			`else printf '{"status":"pending","summary":"not yet"}'; fi`,
		markerPath,
	)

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

sandbox "host_dev" {
  runtime = "host"
}

harness "copilot" {}

external_tool "gate" {
  description = "Marker file gate"
  program     = ["/bin/sh", "-c", %q]
  input_type  = object({})
  output_type = object({ status = string, summary = string })
}

trap "probe" "ready" {
  tool          = external_tool.gate.id
  sandbox       = sandbox.host_dev
  pass_on       = ["ready"]
  poll_interval = "2s"
}

worker "step1" {
  upstream       = source.project
  sandbox        = sandbox.local_env
  model          = "fake-model"
  system_prompt  = "Trap poll host"
  writable_paths = ["allowed/**"]
  after          = [trap.probe.ready]
}

output "trap_host_branch" {
  value = worker.step1.work_branch
}
`, bareDir, script)

	var pollMu sync.Mutex
	var pollTimes []time.Time
	env := startAfterChainITEnvWithOptions(t, ctx, runID, hclBody, bareDir, itAfterChainOptions{
		devMode: true,
		onPoll: func(req runner.PollTrapRequest) {
			pollMu.Lock()
			defer pollMu.Unlock()
			pollTimes = append(pollTimes, time.Now())
			_ = req
		},
	})

	afterStep := func() (run.AfterStepRecord, bool) {
		state, err := env.runClient.GetRunState(ctx, &run.GetRunStateReq{})
		if err != nil || state == nil {
			return run.AfterStepRecord{}, false
		}
		for _, summary := range state.Nodes {
			if summary.CanonicalAddress != "worker.step1" || len(summary.AfterSteps) == 0 {
				continue
			}
			return summary.AfterSteps[0], true
		}
		return run.AfterStepRecord{}, false
	}

	// t=0: the arm poll really crossed daprd, ran the probe tool once and parked the step.
	require.Eventually(t, func() bool {
		step, ok := afterStep()
		return ok && step.Status == run.StatusArmed && step.LastObserved == "pending"
	}, 90*time.Second, 200*time.Millisecond,
		"the arm poll must park the trap as ARMED with a WAITING observation")

	armed, ok := afterStep()
	require.True(t, ok)
	assert.Equal(t, "trap.probe.ready", armed.Address)
	assert.Equal(t, "probe", armed.TrapType)
	assert.Equal(t, 2*time.Second, armed.PollInterval)
	assert.NotEmpty(t, armed.PollReminderName, "a polling step must record its periodic reminder")
	assert.False(t, armed.PollInFlight, "an applied poll must clear the outstanding dispatch token")

	pollMu.Lock()
	armedPolls := len(pollTimes)
	pollMu.Unlock()
	require.GreaterOrEqual(t, armedPolls, 1, "arming must dispatch exactly one t=0 poll")

	// A WAITING probe keeps the step armed and the run unfinished; only the reminder may poll.
	require.Never(t, func() bool {
		step, found := afterStep()
		return found && step.Status != run.StatusArmed
	}, 2*time.Second, 200*time.Millisecond, "a WAITING probe must never settle the step")

	require.NoError(t, os.WriteFile(markerPath, []byte("ready\n"), 0o644))

	require.Eventually(t, func() bool {
		step, found := afterStep()
		return found && step.Status == run.StatusSucceeded
	}, 60*time.Second, 200*time.Millisecond,
		"a real periodic reminder must poll again and adopt the PASS")

	finalState := &run.GetRunStateResp{}
	require.Eventually(t, func() bool {
		state, err := env.runClient.GetRunState(ctx, &run.GetRunStateReq{})
		if err != nil || state == nil {
			return false
		}
		*finalState = *state
		return state.Status == run.RunStatusSucceeded
	}, 60*time.Second, 200*time.Millisecond, "the run must succeed once the trap passes")

	settled, ok := afterStep()
	require.True(t, ok)
	assert.Equal(t, run.StatusSucceeded, settled.Status)
	assert.Equal(t, "ready", settled.LastObserved)

	pollMu.Lock()
	polls := append([]time.Time(nil), pollTimes...)
	pollMu.Unlock()
	require.GreaterOrEqual(t, len(polls), 2, "the periodic reminder must dispatch a follow-up poll")
	assert.GreaterOrEqual(t, polls[1].Sub(polls[0]), time.Second,
		"the follow-up poll must be driven by the periodic reminder, not an immediate re-poll")
}

func startAfterChainITEnvWithRepoURL(
	t *testing.T,
	ctx context.Context,
	runID string,
	hclTemplate string,
	hook func(runner.ExecuteActionRequest),
) *itAfterChainEnv {
	t.Helper()
	bareDir, _ := initBareRepoForRunIT(t)
	return startAfterChainITEnv(t, ctx, runID, fmt.Sprintf(hclTemplate, bareDir), bareDir, hook)
}

// TestIntegration_SerializedWorkerSequentialGitChaining proves the strict rolling chain across
// the real daprd boundary against a real bare git remote: slice 0 publishes `pkg/foo/foo.go`,
// slice 1 is only dispatched after slice 0 (and its whole record) reached SUCCEEDED, seeds its
// workspace from slice 0's published commit rather than re-resolving a branch, must be able to
// read the file slice 0 wrote, and the chain's final commit therefore contains both files.
func TestIntegration_SerializedWorkerSequentialGitChaining(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	requireAfterChainITRuntime(t)
	runID := "run-it-054b-serialized-chain"
	slice0 := "serialized_worker.impl[slice-0]"
	slice1 := "serialized_worker.impl[slice-1]"

	hclBody := `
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

serialized_worker "impl" {
  upstream = source.project

  workers = [
    {
      name           = "slice-0"
      model          = "fake-model"
      system_prompt  = "Create pkg/foo/foo.go"
      writable_paths = ["pkg/**"]
    },
    {
      name           = "slice-1"
      model          = "fake-model"
      system_prompt  = "Read pkg/foo/foo.go, then create pkg/foo/bar.go"
      writable_paths = ["pkg/**"]
    },
  ]
}

output "final_branch" {
  value = serialized_worker.impl.work_branch
}

output "final_commit" {
  value = serialized_worker.impl.commit_sha
}
`

	var mu sync.Mutex
	var startOrder []string
	slice1SawSlice0File := false

	onTurn := func(nodeAddr, wsDir string, _ harnessruntime.SessionConfig) error {
		switch nodeAddr {
		case slice0:
			mu.Lock()
			startOrder = append(startOrder, nodeAddr)
			mu.Unlock()
			dir := filepath.Join(wsDir, "pkg", "foo")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "foo.go"), []byte("package foo\n"), 0o644)
		case slice1:
			mu.Lock()
			startOrder = append(startOrder, nodeAddr)
			mu.Unlock()
			if _, err := os.ReadFile(filepath.Join(wsDir, "pkg", "foo", "foo.go")); err != nil {
				// Failing the turn fails the node, so the run can never claim success when the
				// chained baseline was not really seeded from slice 0's published commit.
				return fmt.Errorf("slice-1 workspace is missing slice-0 output: %w", err)
			}
			mu.Lock()
			slice1SawSlice0File = true
			mu.Unlock()
			dir := filepath.Join(wsDir, "pkg", "foo")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "bar.go"), []byte("package foo\n\nconst Bar = 1\n"), 0o644)
		}
		return fmt.Errorf("unexpected serialized_worker slice %q", nodeAddr)
	}

	bareDir, _ := initBareRepoForRunIT(t)
	env := startAfterChainITEnvWithOptions(
		t, ctx, runID, fmt.Sprintf(hclBody, bareDir), bareDir, itAfterChainOptions{onTurn: onTurn},
	)

	require.Eventually(t, func() bool {
		state, err := env.runClient.GetRunState(ctx, &run.GetRunStateReq{})
		return err == nil && state != nil && state.Status == run.RunStatusSucceeded
	}, 90*time.Second, 250*time.Millisecond, "the serialized_worker rolling chain never finished")

	parent := itAfterChainHostSummary(t, env, "serialized_worker.impl")
	require.Equal(t, run.StatusSucceeded, parent.Status, "the coordinator must succeed once the last slice did")
	require.Len(t, parent.Slices, 2, "both slices must be reported on the coordinator record")

	mu.Lock()
	order := append([]string(nil), startOrder...)
	sawFile := slice1SawSlice0File
	mu.Unlock()
	assert.Equal(t, []string{slice0, slice1}, order,
		"slice-0 must fully precede slice-1; the chain never dispatches a later slice early")
	require.True(t, sawFile, "slice-1 must read the file published by slice-0")

	first, second := parent.Slices[0], parent.Slices[1]
	assert.Equal(t, run.StatusSucceeded, first.Status)
	assert.Equal(t, run.StatusSucceeded, second.Status)
	require.NotEmpty(t, first.CommitSHA, "slice-0 must publish a commit")
	assert.Equal(t, first.CommitSHA, second.BaseSHA,
		"slice-1 must be dispatched from slice-0's published commit, never an independently resolved branch tip")
	assert.Equal(t, first.WorkBranch, second.BasedSource,
		"slice-1's baseline source is slice-0's published work branch")
	assert.NotEqual(t, first.WorkBranch, second.WorkBranch,
		"every slice owns a distinct work branch")
	assert.Equal(t, []string{first.WorkBranch, second.WorkBranch}, parent.WorkBranches)
	assert.Equal(t, second.WorkBranch, parent.WorkBranch)
	assert.Equal(t, second.CommitSHA, parent.CommitSHA, "the coordinator adopts the last slice's published pair")

	// The chain's final tree must really contain both slices' edits, read straight from the bare
	// remote so the assertion never trusts actor state.
	tree := runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "ls-tree", "-r", "--name-only", parent.CommitSHA)
	assert.Contains(t, strings.Split(tree, "\n"), "pkg/foo/foo.go")
	assert.Contains(t, strings.Split(tree, "\n"), "pkg/foo/bar.go")
	barContent := runGitCLI(t, bareDir, "-c", "safe.bareRepository=all", "cat-file", "-p", parent.CommitSHA+":pkg/foo/bar.go")
	assert.Contains(t, barContent, "const Bar = 1")
}
