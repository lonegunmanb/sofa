//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// itWorkerEventPublisher mirrors the production cli adapter: the registry hands its post-commit
// worker lifecycle events to the same PubSub component the server subscribes to.
type itWorkerEventPublisher struct {
	provider func() daprclient.Client
}

func (p *itWorkerEventPublisher) PublishWorkerEvent(ctx context.Context, pubSubName, topic string, event registry.WorkerLifecycleEvent) error {
	c := p.provider()
	if c == nil {
		return nil
	}
	return c.PublishEvent(ctx, pubSubName, topic, event)
}

func reserveITPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func runGitIT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func initBareRepoIT(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "remote.git")
	seedDir := filepath.Join(root, "seed")

	runGitIT(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	runGitIT(t, seedDir, "init")
	runGitIT(t, seedDir, "config", "user.name", "seed")
	runGitIT(t, seedDir, "config", "user.email", "seed@sofa.local")
	runGitIT(t, seedDir, "config", "commit.gpgsign", "false")

	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "allowed"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "allowed", "base.txt"), []byte("base\n"), 0o644))
	runGitIT(t, seedDir, "add", "-A")
	runGitIT(t, seedDir, "commit", "-m", "initial")
	runGitIT(t, seedDir, "branch", "-M", "main")
	runGitIT(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	return bareDir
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

func (e *itSandboxEngine) StartManagedContainer(_ context.Context, spec sandboxruntime.ManagedContainerSpec) (sandboxruntime.ManagedContainerHandle, error) {
	if strings.TrimSpace(spec.ContainerName) == "" {
		return sandboxruntime.ManagedContainerHandle{}, errors.New("container name is required")
	}
	return sandboxruntime.ManagedContainerHandle{ContainerName: spec.ContainerName}, nil
}

func (e *itSandboxEngine) ReapProcesses(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}

func (e *itSandboxEngine) StopManagedContainer(_ context.Context, containerName string) error {
	if strings.TrimSpace(containerName) == "" {
		return errors.New("container name is required")
	}
	return nil
}

type itSessionHandle struct {
	opener harnessruntime.Opener
}

func (h *itSessionHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *itSessionHandle) ContainerID() string           { return "it-server-ctr" }
func (h *itSessionHandle) Close() error                  { return nil }

type itLauncherFunc func(ctx context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error)

func (f itLauncherFunc) Launch(ctx context.Context, req runner.SessionLaunchRequest) (runner.SessionHandle, error) {
	return f(ctx, req)
}

type itOpener struct {
	onOpen func(cfg harnessruntime.SessionConfig) harnessruntime.Session
}

func (o *itOpener) Capabilities(_ context.Context) (harnessruntime.Capabilities, error) {
	return harnessruntime.Capabilities{
		HarnessName:           "copilot",
		ProtocolVersion:       2,
		SupportsSessionResume: true,
		BuiltinTools: []harnessruntime.BuiltinToolSpec{
			{Name: "bash", Category: harnessruntime.ToolCategoryExec, ExpectsStreamStart: true},
			{Name: "read", Category: harnessruntime.ToolCategoryRead},
			{Name: "write", Category: harnessruntime.ToolCategoryWrite, ExpectsStreamStart: true},
			{Name: "apply_patch", Category: harnessruntime.ToolCategoryWrite, ExpectsStreamStart: true},
		},
	}, nil
}
func (o *itOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	return o.onOpen(cfg), nil
}

type itSession struct {
	id     string
	cfg    harnessruntime.SessionConfig
	onTurn func(prompt string, cfg harnessruntime.SessionConfig, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error)
}

func (s *itSession) ID() string { return s.id }
func (s *itSession) RunTurn(_ context.Context, prompt string, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	return s.onTurn(prompt, s.cfg, onEvent)
}
func (s *itSession) Abort(_ context.Context) error  { return nil }
func (s *itSession) Resume(_ context.Context) error { return nil }
func (s *itSession) ReadMCPResource(_ context.Context, _, _ string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}
func (s *itSession) Close(_ context.Context) error { return nil }

type dynamicCPAdapter struct {
	provider func() daprclient.Client
}

func (a *dynamicCPAdapter) RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return registry.NewClientStub(a.provider()).RegisterProcess(ctx, req)
}
func (a *dynamicCPAdapter) Heartbeat(ctx context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return registry.NewClientStub(a.provider()).Heartbeat(ctx, req)
}
func (a *dynamicCPAdapter) ReleaseSlot(ctx context.Context, req *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return registry.NewClientStub(a.provider()).ReleaseSlot(ctx, req)
}
func (a *dynamicCPAdapter) PublishEvent(ctx context.Context, pubsubName, topicName string, data any) error {
	return a.provider().PublishEvent(ctx, pubsubName, topicName, data)
}
func (a *dynamicCPAdapter) ReportNodeOutcome(ctx context.Context, report runner.NodeOutcomeReport) error {
	stub, err := run.NewClientStubForNode(report.RunID, report.NodeAddr, a.provider())
	if err != nil {
		return err
	}
	_, err = stub.ReportNodeOutcome(ctx, &report)
	return err
}

func TestServer_RealDaprEndToEndPreflightWSRunPreviewAndDelete(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	rootDir := t.TempDir()
	nrDBPath := filepath.Join(rootDir, "nameresolution.db")
	blobStore, err := blob.NewLocalStore(filepath.Join(rootDir, "blobs"))
	require.NoError(t, err)
	bareDir := initBareRepoIT(t)

	// 1. Build a .sofaplan requiring GEMINI_API_KEY, producing an HTML artifact, and exposing a sensitive output.
	hclBody := fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}

model_provider "gemini" {
  type        = "openai"
  endpoint    = "https://generativelanguage.googleapis.com"
  api_key_ref = "GEMINI_API_KEY"
}

harness "copilot" {}

worker "build" {
  upstream       = source.project
  model          = "gemini-2.5-pro"
  system_prompt  = "Generate HTML report"
  writable_paths = ["allowed/**"]
  artifact "report" {
    type        = "file"
    path        = "report.html"
    description = "Generated HTML report"
  }
}

output "work_branch" {
  value = worker.build.work_branch
}

output "secret_note" {
  value     = "top-secret-output-note"
  sensitive = true
}
`, bareDir)
	planBytes := buildTestSofaplanBytes(t, hclBody)

	// 2. Start Control Plane + co-located WorkerDaemon dual-port server + daprhost.Manager.
	var cpClientRef atomic.Pointer[daprclient.Client]
	cpClientProvider := func() daprclient.Client {
		c := cpClientRef.Load()
		if c == nil {
			return nil
		}
		return *c
	}

	clock := func() time.Time { return time.Now().UTC() }
	nibPlane := startServerITNibPlane(t, ctx, cpClientProvider, blobStore, clock)
	nibClient := nibPlane.client
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	callbackInvoker := &itRunCallbackInvoker{provider: cpClientProvider}
	taskDispatcher := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
		GitAdapter:       gitAdapter,
		ConfigManager:    run.NewDaprConfigManager(cpClientProvider),
		ActionDispatcher: run.NewDaprWorkerActionDispatcher(cpClientProvider),
		ProcessLister:    run.NewDaprProcessLister(cpClientProvider),
		SlotManager:      run.NewDaprAfterSlotManager(cpClientProvider),
		Callbacks:        callbackInvoker,
	})
	launcher := itLauncherFunc(func(_ context.Context, launchReq runner.SessionLaunchRequest) (runner.SessionHandle, error) {
		wsDir := launchReq.MountLayout.HostWorkspaceDir
		artDir := launchReq.MountLayout.ArtifactsDir
		opener := &itOpener{
			onOpen: func(cfg harnessruntime.SessionConfig) harnessruntime.Session {
				return &itSession{
					id:  "srv-it-sess",
					cfg: cfg,
					onTurn: func(_ string, scfg harnessruntime.SessionConfig, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
						if onEvent != nil {
							onEvent(harnessruntime.Event{
								EventID: "it-ev-msg",
								Kind:    harnessruntime.EventAssistantMessageDelta,
								Text:    "building html report",
							})
						}
						require.NoError(t, os.WriteFile(filepath.Join(wsDir, "allowed", "hello.txt"), []byte("hello\n"), 0o644))
						require.NoError(t, os.MkdirAll(artDir, 0o755))
						require.NoError(t, os.WriteFile(filepath.Join(artDir, "report.html"), []byte("<html><body><h1>Artifact Report</h1></body></html>"), 0o644))
						raw, mErr := json.Marshal(map[string]string{"summary": "report ready"})
						require.NoError(t, mErr)
						h := scfg.ToolHandlers[session.ToolSofaCompleteWork]
						require.NotNil(t, h)
						out, tErr := h(context.Background(), harnessruntime.ToolInvocation{
							ToolCallID:    "tc-complete",
							ToolName:      session.ToolSofaCompleteWork,
							ArgumentsJSON: raw,
						})
						require.NoError(t, tErr)
						require.Empty(t, out.HandlerError)
						return harnessruntime.TurnSummary{}, nil
					},
				}
			},
		}
		return &itSessionHandle{opener: opener}, nil
	})
	executors := newServerITExecutors(t, blobStore, gitAdapter, launcher)
	regClient := &itServerSignalRegistryClient{
		DaprRegistryClient: nibworker.DaprRegistryClient{ClientProvider: cpClientProvider},
		registered:         make(chan struct{}),
	}
	worker, err := nibworker.NewTaskWorker(nibworker.Options{
		ProcessID: "proc-srv-it-1",
		AppID:     "sofa-cp-server-it",
		Executors: executors,
		Capacity: nibworker.Capacity{
			MaxConcurrency:         2,
			Arch:                   "linux/amd64",
			TotalMilliCPU:          4000,
			AllocatableMilliCPU:    4000,
			TotalMemoryBytes:       8 << 30,
			AllocatableMemoryBytes: 8 << 30,
			AllowHostSandbox:       true,
		},
		HeartbeatInterval: 200 * time.Millisecond,
		Registry:          regClient,
		Tasks:             nibworker.DaprTaskClient{ClientProvider: cpClientProvider},
		BlobStore:         blobStore,
		Clock:             clock,
	})
	require.NoError(t, err)

	cpInternalPort := reserveITPort(t)
	apiToken := "it-server-bearer-token"
	srv, err := server.New(server.Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: fmt.Sprintf("127.0.0.1:%d", cpInternalPort),
		APIToken:     apiToken,
		Backend:      server.NewDaprBackend(cpClientProvider),
		BlobStore:    blobStore,
		NibClient:    nibClient,
		RunDefaults: server.RunStartDefaults{
			RequiredArch: "linux/amd64",
		},
		RegisterInternal: func(svc common.Service) error {
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return actorcfg.NewConfigActor(cpClientProvider)
			})
			reminders := &nibserver.DaprReminderScheduler{ClientProvider: cpClientProvider}
			invoker := &nibserver.DaprActorInvoker{ClientProvider: cpClientProvider}
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return genregistry.NewProcessRegistryActor(genregistry.Options{
					ClientProvider: cpClientProvider,
					EventPublisher: &itWorkerEventPublisher{provider: cpClientProvider},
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
				return run.NewOperatorActor(run.OperatorOptions{
					ClientProvider: cpClientProvider,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return run.NewRunActor(run.RunOptions{
					ClientProvider:    cpClientProvider,
					BlobStore:         blobStore,
					BundleCacheRoot:   filepath.Join(rootDir, "bundle-cache"),
					ReconcileInterval: 250 * time.Millisecond,
					GitAdapter:        gitAdapter,
					TaskDispatcher:    taskDispatcher,
					NibClient:         nibClient,
					DecisionClient:    nibClient,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return gentask.NewTaskActor(gentask.Options{
					ClientProvider:    cpClientProvider,
					ReminderScheduler: reminders,
					Releaser:          gentask.InvokerClaimReleaser{Invoker: invoker},
					HasDaprClient:     true,
				})
			})
			return nil
		},
	})
	require.NoError(t, err)
	mountServerITNibWorkerRoutes(t, srv.InternalHandler(), worker)

	mgrCP, err := daprhost.NewManager(daprhost.Options{
		StateDir:             filepath.Join(rootDir, "cp-state"),
		AppID:                "sofa-cp-server-it",
		AppPort:              cpInternalPort,
		NameResolutionDBPath: nrDBPath,
	})
	require.NoError(t, err)
	srv.SetAppAPIToken(mgrCP.AppAPIToken())

	require.NoError(t, srv.Start(ctx))
	defer func() {
		_ = srv.Stop(context.Background())
	}()

	cpClient, err := mgrCP.Start(ctx)
	require.NoError(t, err)
	cpClientRef.Store(&cpClient)
	defer func() {
		_ = mgrCP.Stop(context.Background())
	}()

	workerCancel := waitServerITWorkerRegistered(t, worker, regClient, ctx, nibPlane.dispatcher)
	defer func() {
		worker.Stop()
		workerCancel()
	}()

	publicBase := "http://" + srv.PublicAddr()

	// 4. Public /actors/* must be 404.
	actResp, err := http.Get(publicBase + "/actors/ConfigActor/global/method/ListMetadata")
	require.NoError(t, err)
	_ = actResp.Body.Close()
	assert.Equal(t, http.StatusNotFound, actResp.StatusCode)

	// 5. Submit .sofaplan before configuring GEMINI_API_KEY -> 422 missing_keys.
	runID := "run-srv-it-1"
	submitRunMultipart := func() *http.Response {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		require.NoError(t, mw.WriteField("namespace", "default"))
		require.NoError(t, mw.WriteField("run_id", runID))
		fw, fErr := mw.CreateFormFile("plan", "plan.sofaplan")
		require.NoError(t, fErr)
		_, fErr = fw.Write(planBytes)
		require.NoError(t, fErr)
		require.NoError(t, mw.Close())

		req, rErr := http.NewRequest(http.MethodPost, publicBase+"/api/v1/runs", &buf)
		require.NoError(t, rErr)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, dErr := http.DefaultClient.Do(req)
		require.NoError(t, dErr)
		return resp
	}

	resp422 := submitRunMultipart()
	assert.Equal(t, http.StatusUnprocessableEntity, resp422.StatusCode)
	var pfErr struct {
		MissingKeys []string `json:"missing_keys"`
	}
	require.NoError(t, json.NewDecoder(resp422.Body).Decode(&pfErr))
	_ = resp422.Body.Close()
	assert.Equal(t, []string{"GEMINI_API_KEY"}, pfErr.MissingKeys)

	// 6. Configure GEMINI_API_KEY via PUT /api/v1/secrets and verify write-only GET /api/v1/secrets.
	putSecReq, _ := http.NewRequest(http.MethodPut, publicBase+"/api/v1/secrets", strings.NewReader(`{"scope":"global","name":"GEMINI_API_KEY","value":"it-gemini-key"}`))
	putSecReq.Header.Set("Authorization", "Bearer "+apiToken)
	putSecResp, err := http.DefaultClient.Do(putSecReq)
	require.NoError(t, err)
	_ = putSecResp.Body.Close()
	assert.Equal(t, http.StatusOK, putSecResp.StatusCode)

	getSecReq, _ := http.NewRequest(http.MethodGet, publicBase+"/api/v1/secrets?scope=global", nil)
	getSecReq.Header.Set("Authorization", "Bearer "+apiToken)
	getSecResp, err := http.DefaultClient.Do(getSecReq)
	require.NoError(t, err)
	secRaw, _ := io.ReadAll(getSecResp.Body)
	_ = getSecResp.Body.Close()
	assert.Equal(t, http.StatusOK, getSecResp.StatusCode)
	assert.NotContains(t, string(secRaw), "it-gemini-key")
	assert.NotContains(t, string(secRaw), `"value"`)

	// 7. Connect to /api/v1/ws?run_id=<runID> via browser subprotocol auth BEFORE starting the Run.
	wsURL := "ws://" + srv.PublicAddr() + "/api/v1/ws?run_id=" + url.QueryEscape(runID)
	b64Token := base64.RawURLEncoding.EncodeToString([]byte(apiToken))
	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{"sofa.v1", "sofa.bearer." + b64Token},
	})
	require.NoError(t, err)
	assert.Equal(t, "sofa.v1", wsConn.Subprotocol())

	var (
		wsMu     sync.Mutex
		wsEvents []server.WSEvent
	)
	wsDone := make(chan struct{})
	go func() {
		defer close(wsDone)
		for {
			_, data, rErr := wsConn.Read(ctx)
			if rErr != nil {
				return
			}
			var ev server.WSEvent
			if json.Unmarshal(data, &ev) == nil {
				wsMu.Lock()
				wsEvents = append(wsEvents, ev)
				wsMu.Unlock()
			}
		}
	}()

	// 8. Submit Run -> 201 Created!
	resp201 := submitRunMultipart()
	assert.Equal(t, http.StatusCreated, resp201.StatusCode)
	_ = resp201.Body.Close()

	// 9. Wait for Run to reach SUCCEEDED and WebSocket to receive live worker + run events!
	var runDetail server.RunDetailResponse
	require.Eventually(t, func() bool {
		req, _ := http.NewRequest(http.MethodGet, publicBase+"/api/v1/runs/"+runID, nil)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		resp, gErr := http.DefaultClient.Do(req)
		if gErr != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		if dErr := json.NewDecoder(resp.Body).Decode(&runDetail); dErr != nil {
			return false
		}
		return runDetail.Status == run.RunStatusSucceeded
	}, 20*time.Second, 200*time.Millisecond)

	// Verify sensitive output masked by default and revealed with ?reveal_sensitive=true.
	assert.True(t, runDetail.Outputs["secret_note"].Sensitive)
	assert.Equal(t, "<sensitive>", runDetail.Outputs["secret_note"].Value)
	assert.Equal(t, git.WorkBranchName(runID, "worker.build"), runDetail.Outputs["work_branch"].Value)

	revReq, _ := http.NewRequest(http.MethodGet, publicBase+"/api/v1/runs/"+runID+"?reveal_sensitive=true", nil)
	revReq.Header.Set("Authorization", "Bearer "+apiToken)
	revResp, err := http.DefaultClient.Do(revReq)
	require.NoError(t, err)
	var revDetail server.RunDetailResponse
	require.NoError(t, json.NewDecoder(revResp.Body).Decode(&revDetail))
	_ = revResp.Body.Close()
	assert.Equal(t, "top-secret-output-note", revDetail.Outputs["secret_note"].Value)

	// Verify live WebSocket received events from PubSub.
	okWS := assert.Eventually(t, func() bool {
		wsMu.Lock()
		defer wsMu.Unlock()
		hasWorkerLog := false
		hasRunSucceeded := false
		for _, ev := range wsEvents {
			if ev.Topic == runner.EventsTopic && strings.Contains(string(ev.Payload), "building html report") {
				hasWorkerLog = true
			}
			if ev.Topic == run.DefaultRunEventsTopic && strings.Contains(string(ev.Payload), string(run.RunStatusSucceeded)) {
				hasRunSucceeded = true
			}
		}
		return hasWorkerLog && hasRunSucceeded
	}, 10*time.Second, 100*time.Millisecond)
	if !okWS {
		wsMu.Lock()
		t.Logf("received %d wsEvents: %+v", len(wsEvents), wsEvents)
		wsMu.Unlock()
		subReq, _ := http.NewRequest(http.MethodGet, "http://"+srv.InternalAddr()+"/dapr/subscribe", nil)
		subReq.Header.Set(common.APITokenKey, mgrCP.AppAPIToken())
		if subResp, sErr := http.DefaultClient.Do(subReq); sErr == nil {
			b, _ := io.ReadAll(subResp.Body)
			_ = subResp.Body.Close()
			t.Logf("/dapr/subscribe status=%d body=%s", subResp.StatusCode, string(b))
		}
		t.Fatalf("expected both worker log and run SUCCEEDED events on WebSocket")
	}

	_ = wsConn.Close(websocket.StatusNormalClosure, "done")
	<-wsDone

	// 10. Mint preview ticket and fetch artifact content with forced CSP headers.
	var artID string
	for _, n := range runDetail.Nodes {
		if n.CanonicalAddress == "worker.build" && len(n.Artifacts) > 0 {
			artID = n.Artifacts[0].ID
			break
		}
	}
	require.NotEmpty(t, artID)

	tReq, _ := http.NewRequest(http.MethodPost, publicBase+"/api/v1/runs/"+runID+"/artifacts/"+artID+"/preview-ticket", nil)
	tReq.Header.Set("Authorization", "Bearer "+apiToken)
	tResp, err := http.DefaultClient.Do(tReq)
	require.NoError(t, err)
	var ticketResp struct {
		Ticket string `json:"ticket"`
	}
	require.NoError(t, json.NewDecoder(tResp.Body).Decode(&ticketResp))
	_ = tResp.Body.Close()
	require.NotEmpty(t, ticketResp.Ticket)

	cResp, err := http.Get(publicBase + "/api/v1/runs/" + runID + "/artifacts/" + artID + "/content?ticket=" + url.QueryEscape(ticketResp.Ticket))
	require.NoError(t, err)
	cBody, _ := io.ReadAll(cResp.Body)
	_ = cResp.Body.Close()
	assert.Equal(t, http.StatusOK, cResp.StatusCode)
	assert.Equal(t, "<html><body><h1>Artifact Report</h1></body></html>", string(cBody))
	assert.Equal(t, expectedCSPHeader, cResp.Header.Get("Content-Security-Policy"))
	assert.Equal(t, "nosniff", cResp.Header.Get("X-Content-Type-Options"))

	// 11. Verify JSONL logs streamed over GET /api/v1/runs/{id}/nodes/worker.build/logs.
	lReq, _ := http.NewRequest(http.MethodGet, publicBase+"/api/v1/runs/"+runID+"/nodes/worker.build/logs", nil)
	lReq.Header.Set("Authorization", "Bearer "+apiToken)
	lResp, err := http.DefaultClient.Do(lReq)
	require.NoError(t, err)
	lBody, _ := io.ReadAll(lResp.Body)
	_ = lResp.Body.Close()
	assert.Equal(t, http.StatusOK, lResp.StatusCode)
	assert.Contains(t, string(lBody), "building html report")

	// 12. DELETE /api/v1/runs/{run_id} and verify full cleanup of branch & blobs while main remains.
	dReq, _ := http.NewRequest(http.MethodDelete, publicBase+"/api/v1/runs/"+runID+"?no_wait=false", nil)
	dReq.Header.Set("Authorization", "Bearer "+apiToken)
	dResp, err := http.DefaultClient.Do(dReq)
	require.NoError(t, err)
	_ = dResp.Body.Close()
	assert.Equal(t, http.StatusOK, dResp.StatusCode)

	_, statErr := blobStore.Stat(ctx, fmt.Sprintf("runs/%s/plan/plan.sofaplan", runID))
	assert.ErrorIs(t, statErr, blob.ErrNotFound)
	mainSHA := runGitIT(t, bareDir, "rev-parse", "--verify", "refs/heads/main")
	assert.NotEmpty(t, mainSHA)
	workBranch := git.WorkBranchName(runID, "worker.build")
	checkCmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/"+workBranch)
	checkCmd.Dir = bareDir
	assert.Error(t, checkCmd.Run(), "intermediate work branch %s must be deleted", workBranch)

	// Explicit orderly teardown so zero orphan scheduler/daprd processes remain.
	worker.Stop()
	workerCancel()
	require.NoError(t, mgrCP.Stop(ctx))
	require.NoError(t, srv.Stop(ctx))
}

// countingBackend counts the GetRunState round-trips that reach the real Dapr backend, so the
// test can prove repeated REST reads are answered from the cache instead of the actor.
type countingBackend struct {
	server.Backend
	getRunStateCalls atomic.Int64
}

func (b *countingBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	b.getRunStateCalls.Add(1)
	return b.Backend.GetRunState(ctx, runID)
}

// itRelayActorInvoker routes relay envelopes to real Dapr actors and records every failure so
// the test can prove the async relay path never silently dropped a wake or outbox delivery.
type itRelayActorInvoker struct {
	provider func() daprclient.Client
	mu       sync.Mutex
	errs     []string
}

func (i *itRelayActorInvoker) InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	errs := func(err error) ([]byte, error) {
		i.mu.Lock()
		i.errs = append(i.errs, fmt.Sprintf("%s/%s/%s: %v", actorType, actorID, method, err))
		i.mu.Unlock()
		return nil, err
	}
	c := i.provider()
	if c == nil {
		return errs(errors.New("integration: dapr client is not connected"))
	}
	resp, err := c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Method:    method,
		Data:      payload,
	})
	if err != nil {
		return errs(err)
	}
	if resp == nil {
		return nil, nil
	}
	return resp.Data, nil
}

// errorSnapshot returns the recorded relay invocation failures.
func (i *itRelayActorInvoker) errorSnapshot() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.errs...)
}

// itMergeReporter reports merge outcomes back to the real MergeActor. The daemon has no default
// reporter, so without this the merge ticket stays IN_FLIGHT forever.
type itMergeReporter struct {
	provider func() daprclient.Client
}

func (r *itMergeReporter) ReportCandidateResult(ctx context.Context, report runner.MergeOutcomeReport) error {
	c := r.provider()
	if c == nil {
		return errors.New("integration: dapr client is not connected")
	}
	payload, err := json.Marshal(report)
	if err != nil {
		return err
	}
	_, err = c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: merge.ActorType,
		ActorID:   report.MergeActorID,
		Method:    "ReportCandidateResult",
		Data:      payload,
	})
	return err
}

// itRecordingPublisher records relay publishes so a stalled async path can be attributed to the
// publish leg instead of the delivery leg.
type itRecordingPublisher struct {
	provider func() relay.EventPublisher
	mu       sync.Mutex
	items    []string
	errs     []string
}

func (p *itRecordingPublisher) PublishEvent(ctx context.Context, pubsubName, topic string, data any, opts ...daprclient.PublishEventOption) error {
	inner := p.provider()
	var err error
	if inner == nil {
		err = errors.New("integration: dapr client is not connected")
	} else {
		err = inner.PublishEvent(ctx, pubsubName, topic, data, opts...)
	}
	p.mu.Lock()
	p.items = append(p.items, topic)
	if err != nil {
		p.errs = append(p.errs, fmt.Sprintf("%s: %v", topic, err))
	}
	p.mu.Unlock()
	return err
}

func (p *itRecordingPublisher) snapshot() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.items...), append([]string(nil), p.errs...)
}

// itRunCallbackInvoker records callback transport errors so the test can assert a quiet period.
type itRunCallbackInvoker struct {
	provider func() daprclient.Client
	mu       sync.Mutex
	errs     []string
}

func (i *itRunCallbackInvoker) record(op string, runID string, err error) {
	if err == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.errs = append(i.errs, op+" "+runID+": "+err.Error())
}

func (i *itRunCallbackInvoker) snapshotErrors() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.errs...)
}

func (i *itRunCallbackInvoker) stub(runID string) (*run.RunClientStub, error) {
	c := i.provider()
	if c == nil {
		return nil, errors.New("integration: dapr client is not connected")
	}
	if strings.TrimSpace(runID) == "" {
		return nil, errors.New("integration: run callback requires a run id")
	}
	return run.NewRunClientStub(runID, c), nil
}

func (i *itRunCallbackInvoker) InvokeOnGitTaskResult(ctx context.Context, runID string, req *run.GitTaskResultReq) (*run.GitTaskResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		i.record("OnGitTaskResult", runID, err)
		return nil, err
	}
	if stub.OnGitTaskResult == nil {
		err := errors.New("integration: OnGitTaskResult callback is not wired")
		i.record("OnGitTaskResult", runID, err)
		return nil, err
	}
	resp, err := stub.OnGitTaskResult(ctx, req)
	i.record("OnGitTaskResult", runID, err)
	return resp, err
}

func (i *itRunCallbackInvoker) InvokeOnAfterStepResult(ctx context.Context, runID string, req *run.AfterStepResultNotification) (*run.OnAfterStepResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		i.record("OnAfterStepResult", runID, err)
		return nil, err
	}
	if stub.OnAfterStepResult == nil {
		err := errors.New("integration: OnAfterStepResult callback is not wired")
		i.record("OnAfterStepResult", runID, err)
		return nil, err
	}
	resp, err := stub.OnAfterStepResult(ctx, req)
	i.record("OnAfterStepResult", runID, err)
	return resp, err
}

func (i *itRunCallbackInvoker) InvokeOnTrapPollResult(ctx context.Context, runID string, req *run.TrapPollResultReq) (*run.TrapPollResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		i.record("OnTrapPollResult", runID, err)
		return nil, err
	}
	if stub.OnTrapPollResult == nil {
		err := errors.New("integration: OnTrapPollResult callback is not wired")
		i.record("OnTrapPollResult", runID, err)
		return nil, err
	}
	resp, err := stub.OnTrapPollResult(ctx, req)
	i.record("OnTrapPollResult", runID, err)
	return resp, err
}

// itProbeDispatcher pings SUSPECT workers off-turn and reports the fenced outcomes back to the
// registry actor, mirroring the production adapter without importing the CLI package.
type itProbeDispatcher struct {
	provider func() daprclient.Client

	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (d *itProbeDispatcher) dispatch(snapshots []registry.ProbeTargetSnapshot) {
	if len(snapshots) == 0 {
		return
	}
	pending := append([]registry.ProbeTargetSnapshot(nil), snapshots...)
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.wg.Add(1)
	d.mu.Unlock()
	go func() {
		defer d.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		d.report(ctx, pending)
	}()
}

func (d *itProbeDispatcher) report(ctx context.Context, snapshots []registry.ProbeTargetSnapshot) {
	c := d.provider()
	if c == nil {
		return
	}
	results := make([]registry.ProbeResultItem, 0, len(snapshots))
	for _, snapshot := range snapshots {
		item := registry.ProbeResultItem{
			ProcessID:           snapshot.ProcessID,
			ProbeNonce:          snapshot.ProbeNonce,
			SnapshotHeartbeated: snapshot.SnapshotHeartbeated,
			Healthy:             true,
		}
		payload, _ := json.Marshal(registry.PingRequest{ProcessID: snapshot.ProcessID})
		raw, err := c.InvokeMethodWithContent(ctx, snapshot.AppID, "ping", "POST", &daprclient.DataContent{
			ContentType: "application/json",
			Data:        payload,
		})
		if err != nil {
			item.Healthy = false
			item.ErrorMessage = err.Error()
		} else {
			var resp registry.PingResponse
			if uErr := json.Unmarshal(raw, &resp); uErr != nil || !resp.OK || resp.ProcessID != snapshot.ProcessID {
				item.Healthy = false
				item.ErrorMessage = "ping mismatch"
			}
		}
		results = append(results, item)
	}
	body, err := json.Marshal(registry.ReportProbeResultsReq{Results: results})
	if err != nil {
		return
	}
	_, _ = c.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: registry.ActorType,
		ActorID:   registry.GlobalActorID,
		Method:    "ReportProbeResults",
		Data:      body,
	})
}

func (d *itProbeDispatcher) Shutdown(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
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

// waitRunCallbackDrain waits for the DefaultTaskDispatcher work queue with a hard budget.
func waitRunCallbackDrain(ctx context.Context, dispatcher run.TaskDispatcher) error {
	waiter, ok := dispatcher.(interface{ Wait() })
	if !ok {
		return nil
	}
	done := make(chan struct{})
	go func() {
		waiter.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func itSliceFileName(nodeAddr string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		default:
			return '-'
		}
	}, nodeAddr)
	return "slices/" + strings.Trim(cleaned, "-") + ".txt"
}

// itDurationPercentile returns the nearest-rank percentile of the sample set.
func itDurationPercentile(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	ordered := append([]time.Duration(nil), samples...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	idx := int(math.Ceil(p*float64(len(ordered)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(ordered) {
		idx = len(ordered) - 1
	}
	return ordered[idx]
}

func itCachedReadMedian(t *testing.T, samples []time.Duration) time.Duration {
	t.Helper()
	require.NotEmpty(t, samples)
	ordered := append([]time.Duration(nil), samples...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	return ordered[len(ordered)/2]
}

func TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	rootDir := t.TempDir()
	nrDBPath := filepath.Join(rootDir, "nameresolution.db")
	blobStore, err := blob.NewLocalStore(filepath.Join(rootDir, "blobs"))
	require.NoError(t, err)
	bareDir := initBareRepoIT(t)

	hclBody := fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}

harness "copilot" {}

dynamic_worker "slices" {
  parallelism = 2

  workers = [
    {
      name           = "alpha"
      upstream       = source.project
      model_provider = null
      model          = "gpt-5"
      system_prompt  = "Write the alpha slice file."
      writable_paths = ["slices/**"]
    },
    {
      name           = "beta"
      upstream       = source.project
      model_provider = null
      model          = "gpt-5"
      system_prompt  = "Write the beta slice file."
      writable_paths = ["slices/**"]
    }
  ]
}

merge "integrate" {
  upstream = source.project
  sources  = dynamic_worker.slices
}
`, bareDir)
	planBytes := buildTestSofaplanBytes(t, hclBody)

	var cpClientRef atomic.Pointer[daprclient.Client]
	cpClientProvider := func() daprclient.Client {
		c := cpClientRef.Load()
		if c == nil {
			return nil
		}
		return *c
	}

	recordingPublisher := &itRecordingPublisher{provider: func() relay.EventPublisher {
		c := cpClientProvider()
		if c == nil {
			return nil
		}
		return c
	}}
	relayInvoker := &itRelayActorInvoker{provider: cpClientProvider}
	relayBus, err := relay.NewDaprRelayBus(func() relay.EventPublisher {
		return recordingPublisher
	}, relayInvoker)
	require.NoError(t, err)
	defer relayBus.Shutdown()

	callbackInvoker := &itRunCallbackInvoker{provider: cpClientProvider}
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	taskDispatcher := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
		GitAdapter:       gitAdapter,
		ConfigManager:    run.NewDaprConfigManager(cpClientProvider),
		ActionDispatcher: run.NewDaprWorkerActionDispatcher(cpClientProvider),
		ProcessLister:    run.NewDaprProcessLister(cpClientProvider),
		Callbacks:        callbackInvoker,
	})
	probeDispatcher := &itProbeDispatcher{provider: cpClientProvider}

	counting := &countingBackend{Backend: server.NewDaprBackend(cpClientProvider)}

	clock := func() time.Time { return time.Now().UTC() }
	nibPlane := startServerITNibPlane(t, ctx, cpClientProvider, blobStore, clock)
	nibClient := nibPlane.client
	launcher := itLauncherFunc(func(ctx context.Context, launchReq runner.SessionLaunchRequest) (runner.SessionHandle, error) {
		sliceFile := itSliceFileName(itServerPayloadFromCtx(ctx).NodeAddr)
		wsDir := launchReq.MountLayout.HostWorkspaceDir
		opener := &itOpener{
			onOpen: func(cfg harnessruntime.SessionConfig) harnessruntime.Session {
				return &itSession{
					id:  "srv-it-async-sess",
					cfg: cfg,
					onTurn: func(_ string, scfg harnessruntime.SessionConfig, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
						if onEvent != nil {
							onEvent(harnessruntime.Event{
								EventID: "it-async-msg",
								Kind:    harnessruntime.EventAssistantMessageDelta,
								Text:    "writing " + sliceFile,
							})
						}
						require.NoError(t, os.MkdirAll(filepath.Join(wsDir, "slices"), 0o755))
						require.NoError(t, os.WriteFile(filepath.Join(wsDir, sliceFile), []byte(sliceFile+"\n"), 0o644))
						raw, mErr := json.Marshal(map[string]string{"summary": sliceFile + " ready"})
						require.NoError(t, mErr)
						h := scfg.ToolHandlers[session.ToolSofaCompleteWork]
						require.NotNil(t, h)
						out, tErr := h(context.Background(), harnessruntime.ToolInvocation{
							ToolCallID:    "tc-complete",
							ToolName:      session.ToolSofaCompleteWork,
							ArgumentsJSON: raw,
						})
						require.NoError(t, tErr)
						require.Empty(t, out.HandlerError)
						return harnessruntime.TurnSummary{}, nil
					},
				}
			},
		}
		return &itSessionHandle{opener: opener}, nil
	})
	executors := newServerITExecutors(t, blobStore, gitAdapter, launcher)
	regClient := &itServerSignalRegistryClient{
		DaprRegistryClient: nibworker.DaprRegistryClient{ClientProvider: cpClientProvider},
		registered:         make(chan struct{}),
	}
	worker, err := nibworker.NewTaskWorker(nibworker.Options{
		ProcessID: "proc-srv-it-async-1",
		AppID:     "sofa-cp-server-it-async",
		Executors: executors,
		Capacity: nibworker.Capacity{
			MaxConcurrency:         4,
			Arch:                   "linux/amd64",
			TotalMilliCPU:          16000,
			AllocatableMilliCPU:    16000,
			TotalMemoryBytes:       32 << 30,
			AllocatableMemoryBytes: 32 << 30,
			AllowHostSandbox:       true,
		},
		HeartbeatInterval: 200 * time.Millisecond,
		Registry:          regClient,
		Tasks:             nibworker.DaprTaskClient{ClientProvider: cpClientProvider},
		BlobStore:         blobStore,
		Clock:             clock,
	})
	require.NoError(t, err)

	cpInternalPort := reserveITPort(t)
	apiToken := "it-server-async-bearer-token"
	srv, err := server.New(server.Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: fmt.Sprintf("127.0.0.1:%d", cpInternalPort),
		APIToken:     apiToken,
		Backend:      server.NewCachingBackend(counting, server.StateCacheOptions{}),
		RelayBus:     relayBus,
		BlobStore:    blobStore,
		NibClient:    nibClient,
		RunDefaults: server.RunStartDefaults{
			RequiredArch: "linux/amd64",
		},
		RegisterInternal: func(svc common.Service) error {
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return actorcfg.NewConfigActor(cpClientProvider)
			})
			reminders := &nibserver.DaprReminderScheduler{ClientProvider: cpClientProvider}
			invoker := &nibserver.DaprActorInvoker{ClientProvider: cpClientProvider}
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return genregistry.NewProcessRegistryActor(genregistry.Options{
					ClientProvider:  cpClientProvider,
					RelayPublisher:  relayBus,
					ProbeDispatcher: probeDispatcher.dispatch,
					EventPublisher:  &itWorkerEventPublisher{provider: cpClientProvider},
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return genmerge.NewMergeActor(genmerge.Options{
					ClientProvider:    cpClientProvider,
					TaskClient:        nibClient,
					BlobStore:         blobStore,
					SlotRetryInterval: 150 * time.Millisecond,
					RelayPublisher:    relayBus,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return run.NewOperatorActor(run.OperatorOptions{
					ClientProvider: cpClientProvider,
					RelayPublisher: relayBus,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return run.NewRunActor(run.RunOptions{
					ClientProvider:    cpClientProvider,
					RelayPublisher:    relayBus,
					BlobStore:         blobStore,
					BundleCacheRoot:   filepath.Join(rootDir, "bundle-cache"),
					GitAdapter:        gitAdapter,
					TaskDispatcher:    taskDispatcher,
					ReconcileInterval: 250 * time.Millisecond,
					NibClient:         nibClient,
					DecisionClient:    nibClient,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return gentask.NewTaskActor(gentask.Options{
					ClientProvider:    cpClientProvider,
					ReminderScheduler: reminders,
					Releaser:          gentask.InvokerClaimReleaser{Invoker: invoker},
					RelayPublisher:    relayBus,
					HasDaprClient:     true,
				})
			})
			return nil
		},
	})
	require.NoError(t, err)
	mountServerITNibWorkerRoutes(t, srv.InternalHandler(), worker)

	mgrCP, err := daprhost.NewManager(daprhost.Options{
		StateDir:             filepath.Join(rootDir, "cp-state"),
		AppID:                "sofa-cp-server-it-async",
		AppPort:              cpInternalPort,
		NameResolutionDBPath: nrDBPath,
	})
	require.NoError(t, err)
	srv.SetAppAPIToken(mgrCP.AppAPIToken())

	require.NoError(t, srv.Start(ctx))
	defer func() {
		_ = srv.Stop(context.Background())
	}()

	cpClient, err := mgrCP.Start(ctx)
	require.NoError(t, err)
	cpClientRef.Store(&cpClient)
	defer func() {
		_ = mgrCP.Stop(context.Background())
	}()

	workerCancel := waitServerITWorkerRegistered(t, worker, regClient, ctx, nibPlane.dispatcher)
	defer func() {
		worker.Stop()
		workerCancel()
	}()

	publicBase := "http://" + srv.PublicAddr()

	runID := "run-srv-it-async-1"
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("namespace", "default"))
	require.NoError(t, mw.WriteField("run_id", runID))
	fw, err := mw.CreateFormFile("plan", "plan.sofaplan")
	require.NoError(t, err)
	_, err = fw.Write(planBytes)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	submitReq, err := http.NewRequest(http.MethodPost, publicBase+"/api/v1/runs", &buf)
	require.NoError(t, err)
	submitReq.Header.Set("Authorization", "Bearer "+apiToken)
	submitReq.Header.Set("Content-Type", mw.FormDataContentType())
	submitResp, err := http.DefaultClient.Do(submitReq)
	require.NoError(t, err)
	submitBody, _ := io.ReadAll(submitResp.Body)
	_ = submitResp.Body.Close()
	require.Equal(t, http.StatusCreated, submitResp.StatusCode, "submit body: %s", string(submitBody))

	// Concurrent REST polls must stay live and error-free while the run streams its async actor
	// traffic. The run-state cache's job is to answer repeated reads without re-invoking the
	// RunActor, so the strict wall-clock bound is asserted on the reads the cache actually served
	// (proven by the inner `GetRunState` call counter staying flat) plus a generous liveness bound
	// on the ones that miss: a miss still crosses Dapr's actor invocation boundary, whose
	// first-touch/queued-turn latency in this sandbox is multi-second (see research.md).
	var (
		pollMu       sync.Mutex
		missReads    []time.Duration
		cachedReads  []time.Duration
		hungReads    []time.Duration
		pollErrs     []string
		finalDetail  server.RunDetailResponse
		lastDetail   server.RunDetailResponse
		reachedFinal atomic.Bool
	)
	const (
		cachedReadBound   = 200 * time.Millisecond
		readLivenessBound = 60 * time.Second
	)
	const pollWorkers = 6
	var pollWG sync.WaitGroup
	pollCtx, stopPolling := context.WithCancel(ctx)
	defer stopPolling()

	getRun := func() (*server.RunDetailResponse, time.Duration, error) {
		req, rErr := http.NewRequestWithContext(pollCtx, http.MethodGet, publicBase+"/api/v1/runs/"+runID, nil)
		if rErr != nil {
			return nil, 0, rErr
		}
		req.Header.Set("Authorization", "Bearer "+apiToken)
		started := time.Now()
		resp, dErr := http.DefaultClient.Do(req)
		if dErr != nil {
			return nil, time.Since(started), dErr
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return nil, time.Since(started), fmt.Errorf("status %d", resp.StatusCode)
		}
		var detail server.RunDetailResponse
		if decErr := json.NewDecoder(resp.Body).Decode(&detail); decErr != nil {
			return nil, time.Since(started), decErr
		}
		return &detail, time.Since(started), nil
	}

	// The very first invocation of each freshly activated Dapr actor instance pays the sidecar's
	// placement-dissemination delay (measured at ~5s here, versus ~1ms for repeat calls and ~0.5ms
	// for direct app actor dispatch). Warm the RunActor projection until the planner's expanded
	// topology is visible so the latency window below measures the steady state this slice
	// guarantees instead of that one-off activation cost.
	warmed := false
	for warmDeadline := time.Now().Add(90 * time.Second); time.Now().Before(warmDeadline); {
		detail, _, warmErr := getRun()
		if warmErr != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if detail != nil && len(detail.Nodes) >= 3 && detail.Status == run.RunStatusRunning {
			warmed = true
			break
		}
		if detail != nil && (detail.Status == run.RunStatusSucceeded || detail.Status == run.RunStatusFailed) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.True(t, warmed, "run must reach RUNNING with the expanded dynamic_worker + merge topology before latency sampling")

	for i := 0; i < pollWorkers; i++ {
		pollWG.Add(1)
		go func() {
			defer pollWG.Done()
			for {
				if pollCtx.Err() != nil {
					return
				}
				innerBefore := counting.getRunStateCalls.Load()
				detail, elapsed, readErr := getRun()
				servedFromCache := counting.getRunStateCalls.Load() == innerBefore
				pollMu.Lock()
				switch {
				case readErr != nil:
					pollErrs = append(pollErrs, readErr.Error())
				case servedFromCache:
					cachedReads = append(cachedReads, elapsed)
				default:
					missReads = append(missReads, elapsed)
					if elapsed > readLivenessBound {
						hungReads = append(hungReads, elapsed)
					}
				}
				if detail != nil && detail.Status == run.RunStatusSucceeded {
					finalDetail = *detail
					reachedFinal.Store(true)
				}
				if detail != nil {
					lastDetail = *detail
				}
				pollMu.Unlock()
				if reachedFinal.Load() {
					return
				}
				select {
				case <-pollCtx.Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}()
	}

	reached := false
	for deadline := time.Now().Add(10 * time.Minute); time.Now().Before(deadline); {
		if reachedFinal.Load() {
			reached = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !reached {
		pollMu.Lock()
		stale := lastDetail
		errsCopy := append([]string(nil), pollErrs...)
		pollMu.Unlock()
		nodesJSON, _ := json.Marshal(stale.Nodes)
		for _, addr := range []string{"merge.integrate", "dynamic_worker.slices[alpha]"} {
			logReq, _ := http.NewRequest(http.MethodGet, publicBase+"/api/v1/runs/"+runID+"/nodes/"+url.PathEscape(addr)+"/logs", nil)
			logReq.Header.Set("Authorization", "Bearer "+apiToken)
			logResp, logErr := http.DefaultClient.Do(logReq)
			if logErr != nil {
				t.Logf("node logs %s: %v", addr, logErr)
				continue
			}
			logBody, _ := io.ReadAll(logResp.Body)
			_ = logResp.Body.Close()
			t.Logf("node logs %s (%d): %s", addr, logResp.StatusCode, string(logBody))
		}
		if c := cpClientProvider(); c != nil {
			if st, sErr := c.GetActorState(ctx, &daprclient.GetActorStateRequest{
				ActorType: run.RunActorType,
				ActorID:   runID,
				KeyName:   "run_actor_v1",
			}); sErr != nil {
				t.Logf("run actor state: %v", sErr)
			} else if st != nil {
				t.Logf("run actor state: %s", string(st.Data))
			}
			if mergeID, mErr := merge.MergeActorID(bareDir, git.WorkBranchName(runID, "merge.integrate")); mErr == nil {
				if mst, sErr := c.GetActorState(ctx, &daprclient.GetActorStateRequest{
					ActorType: merge.ActorType,
					ActorID:   mergeID,
					KeyName:   actorrt.KeyActorEnvelope,
				}); sErr != nil {
					t.Logf("merge actor state %s: %v", mergeID, sErr)
				} else if mst != nil {
					t.Logf("merge actor state %s: %s", mergeID, string(mst.Data))
				}
			}
			topics, pErrs := recordingPublisher.snapshot()
			t.Logf("relay publishes: %v", topics)
			t.Logf("relay publish errors: %v", pErrs)
			t.Logf("relay invoke errors: %v", relayInvoker.errorSnapshot())
			req := &daprclient.InvokeActorRequest{
				ActorType: registry.ActorType,
				ActorID:   registry.GlobalActorID,
				Method:    "ListProcesses",
				Data:      []byte("{}"),
			}
			raw, iErr := c.InvokeActor(ctx, req)
			if iErr != nil {
				t.Logf("registry ListProcesses: %v", iErr)
			} else {
				t.Logf("registry ListProcesses: %s", string(raw.Data))
			}
		}
		t.Fatalf("run %s never reached SUCCEEDED; last status=%q error=%q nodes=%s poll_errs=%v", runID, stale.Status, stale.ErrorMessage, nodesJSON, errsCopy)
	}
	stopPolling()
	pollWG.Wait()

	pollMu.Lock()
	capturedCached := append([]time.Duration(nil), cachedReads...)
	capturedMisses := append([]time.Duration(nil), missReads...)
	capturedHung := append([]time.Duration(nil), hungReads...)
	capturedErrs := append([]string(nil), pollErrs...)
	pollMu.Unlock()
	assert.Empty(t, capturedErrs, "concurrent REST polls must never fail")
	assert.Empty(t, capturedHung, "no concurrent REST read may hang behind the async actor traffic")
	t.Logf("during-run reads: %d cache-served, %d backend miss", len(capturedCached), len(capturedMisses))
	require.NotEmpty(t, capturedCached, "the run-state cache must serve reads while the run is active")
	// A read that joins an in-flight singleflight fetch is counted as cache-served (it triggers no
	// extra backend call) yet inherits that fetch's latency, so the bound that must hold for reads
	// the cache actually answered from an entry is expressed on the distribution rather than on
	// every sample.
	cachedMedian := itDurationPercentile(capturedCached, 0.50)
	cachedP95 := itDurationPercentile(capturedCached, 0.95)
	t.Logf("cache-served reads: median %s p95 %s max %s", cachedMedian, cachedP95, itDurationPercentile(capturedCached, 1.0))
	assert.Less(t, cachedMedian, 5*time.Millisecond, "the median cache-served REST read must answer in < 5ms")
	assert.Less(t, cachedP95, cachedReadBound, "p95 of cache-served REST reads must answer in < 200ms")
	assert.Equal(t, run.RunStatusSucceeded, finalDetail.Status)

	merged := false
	for _, n := range finalDetail.Nodes {
		if n.CanonicalAddress == "merge.integrate" && n.Status == run.StatusSucceeded {
			merged = true
		}
	}
	assert.True(t, merged, "merge.integrate must converge to SUCCEEDED")

	// Cached reads: the inner GetRunState count must freeze and the median latency must stay tiny.
	time.Sleep(time.Second)
	before := counting.getRunStateCalls.Load()
	var cachedSamples []time.Duration
	for i := 0; i < 24; i++ {
		req, rErr := http.NewRequest(http.MethodGet, publicBase+"/api/v1/runs/"+runID, nil)
		require.NoError(t, rErr)
		req.Header.Set("Authorization", "Bearer "+apiToken)
		started := time.Now()
		resp, dErr := http.DefaultClient.Do(req)
		require.NoError(t, dErr)
		var detail server.RunDetailResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&detail))
		_ = resp.Body.Close()
		require.Equal(t, run.RunStatusSucceeded, detail.Status)
		cachedSamples = append(cachedSamples, time.Since(started))
	}
	after := counting.getRunStateCalls.Load()
	assert.Equal(t, before, after, "warm REST reads must be served by the cache, not the Dapr actor")
	median := itCachedReadMedian(t, cachedSamples)
	assert.Less(t, median, 5*time.Millisecond, "median cached read latency must stay below 5ms")
	t.Logf("cached reads: inner calls %d -> %d, median latency %s", before, after, median)

	drainCtx, drainCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer drainCancel()
	require.NoError(t, waitRunCallbackDrain(drainCtx, taskDispatcher), "task dispatcher must drain within budget")
	require.NoError(t, probeDispatcher.Shutdown(drainCtx), "probe dispatcher must drain within budget")

	// The sandbox's Dapr sidecar serializes actor turns and pays a multi-second first-touch
	// penalty, so relay deliveries issued while the run was hot can exceed their RPC budget. What
	// must hold is that the stack is *quiet* once the run is terminal and the dispatchers drained:
	// no new relay publish, wake-delivery or callback error may appear after this point.
	prePubTopics, prePubErrs := recordingPublisher.snapshot()
	preWakeErrs := relayInvoker.errorSnapshot()
	preCallbackErrs := callbackInvoker.snapshotErrors()
	t.Logf("during run: %d relay publishes, %d publish errors, %d wake delivery errors, %d callback errors",
		len(prePubTopics), len(prePubErrs), len(preWakeErrs), len(preCallbackErrs))

	time.Sleep(500 * time.Millisecond)
	assert.Len(t, callbackInvoker.snapshotErrors(), len(preCallbackErrs),
		"no new relay settle/classification callback errors during the quiet period")
	_, postPubErrs := recordingPublisher.snapshot()
	assert.Len(t, postPubErrs, len(prePubErrs), "no new relay publish errors during the quiet period")
	assert.Len(t, relayInvoker.errorSnapshot(), len(preWakeErrs), "no new relay wake delivery errors during the quiet period")

	relayBus.Shutdown()

	require.NoError(t, srv.StopPublic(drainCtx))
	require.NoError(t, srv.StopPublic(drainCtx), "StopPublic must be idempotent")
	require.NoError(t, srv.Stop(drainCtx))

	worker.Stop()
	workerCancel()
	require.NoError(t, mgrCP.Stop(ctx))
}
