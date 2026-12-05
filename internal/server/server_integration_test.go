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
	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actor/relay"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/daprhost"
	"github.com/lonegunmanb/sofa/internal/git"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/protocol"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func (e *itSandboxEngine) StartNodeContainer(_ context.Context, spec sandboxruntime.NodeContainerSpec) (sandboxruntime.NodeContainerHandle, error) {
	return sandboxruntime.NodeContainerHandle{ContainerName: spec.ContainerName}, nil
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
	return harnessruntime.Capabilities{HarnessName: "copilot", SupportsSessionResume: true}, nil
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
func (a *dynamicCPAdapter) ReportNodeOutcome(ctx context.Context, report daemon.NodeOutcomeReport) error {
	stub, err := node.NewClientStubForNode(report.RunID, report.NodeAddr, a.provider())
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

	cpAdapter := &dynamicCPAdapter{provider: cpClientProvider}
	wd, err := daemon.New(daemon.Options{
		ProcessID:         "proc-srv-it-1",
		AppID:             "sofa-cp-server-it",
		FixedAppID:        "sofa-cp-server-it",
		DevMode:           true,
		MaxConcurrency:    2,
		Arch:              "linux/amd64",
		Registry:          cpAdapter,
		PubSub:            cpAdapter,
		BlobStore:         blobStore,
		NodeReporter:      cpAdapter,
		HeartbeatInterval: 200 * time.Millisecond,
		TempDir:           filepath.Join(rootDir, "worker-tmp"),
		NodeRunnerDepsProvider: func(_ context.Context, req runner.NodeExecutionRequest) (runner.WorkerRunnerDeps, error) {
			c := cpClientProvider()
			remoteCP, cpErr := node.NewRemoteNodeControlPlaneForNode(c, req.RunID, req.NodeAddr, req.Epoch)
			if cpErr != nil {
				return runner.WorkerRunnerDeps{}, cpErr
			}
			return runner.WorkerRunnerDeps{
				ControlPlane:  remoteCP,
				GitAdapter:    git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv}),
				BlobStore:     blobStore,
				SandboxEngine: &itSandboxEngine{},
				SessionLauncher: itLauncherFunc(func(_ context.Context, launchReq runner.SessionLaunchRequest) (runner.SessionHandle, error) {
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
				}),
			}, nil
		},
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
		RunDefaults: server.RunStartDefaults{
			RequiredArch: "linux/amd64",
		},
		RegisterInternal: func(svc common.Service) error {
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return actorcfg.NewConfigActor(cpClientProvider)
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return registry.NewProcessRegistryActor(registry.Options{
					ClientProvider: cpClientProvider,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return node.NewNodeActor(node.Options{
					ClientProvider:    cpClientProvider,
					SlotRetryInterval: 150 * time.Millisecond,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return merge.NewMergeActor(merge.Options{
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
					ReconcileInterval: 250 * time.Millisecond,
				})
			})
			return wd.RegisterHandlers(svc)
		},
	})
	require.NoError(t, err)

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

	require.NoError(t, wd.Start(ctx))
	defer func() {
		_ = wd.Stop(context.Background())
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
		if runDetail.Status != run.RunStatusSucceeded {
			t.Logf("existing IT: status=%q err=%q nodes=%d", runDetail.Status, runDetail.ErrorMessage, len(runDetail.Nodes))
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
			if ev.Topic == daemon.EventsTopic && strings.Contains(string(ev.Payload), "building html report") {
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
	dReq, _ := http.NewRequest(http.MethodDelete, publicBase+"/api/v1/runs/"+runID, nil)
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
	require.NoError(t, wd.Stop(ctx))
	require.NoError(t, mgrCP.Stop(ctx))
	require.NoError(t, srv.Stop(ctx))
}

// itActorInvoker adapts the real Dapr client to relay.ActorInvoker inside the integration harness.
type itActorInvoker struct {
	provider func() daprclient.Client
}

func (i *itActorInvoker) InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	client := i.provider()
	if client == nil {
		return nil, errors.New("integration: dapr client is not ready")
	}
	resp, err := client.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: actorType,
		ActorID:   actorID,
		Method:    method,
		Data:      payload,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	return resp.Data, nil
}

// recordingRelayBus wraps the real relay bus so the test can observe how many outbox/wake
// envelopes were published and consumed. It delegates every call unchanged.
type recordingRelayBus struct {
	bus *relay.DaprRelayBus

	outboxPubs atomic.Int64
	wakePubs   atomic.Int64
	outboxRecv atomic.Int64
	wakeRecv   atomic.Int64
	mu         sync.Mutex
	errs       []string
}

func (r *recordingRelayBus) errf(format string, args ...any) {
	r.mu.Lock()
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
	r.mu.Unlock()
}

func (r *recordingRelayBus) recordErr(prefix string, err error) error {
	if err != nil {
		r.errf("%s: %v", prefix, err)
	}
	return err
}

func (r *recordingRelayBus) Errors() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.errs...)
}

func (r *recordingRelayBus) PublishOutbox(ctx context.Context, env protocol.OutboxEnvelope) error {
	r.outboxPubs.Add(1)
	return r.recordErr("PublishOutbox", r.bus.PublishOutbox(ctx, env))
}

func (r *recordingRelayBus) PublishWake(ctx context.Context, env protocol.WakeEnvelope) error {
	r.wakePubs.Add(1)
	return r.recordErr("PublishWake", r.bus.PublishWake(ctx, env))
}

func (r *recordingRelayBus) HandleOutboxEvent(ctx context.Context, e *common.TopicEvent) (bool, error) {
	r.outboxRecv.Add(1)
	retry, err := r.bus.HandleOutboxEvent(ctx, e)
	return retry, r.recordErr("HandleOutboxEvent", err)
}

func (r *recordingRelayBus) HandleWakeEvent(ctx context.Context, e *common.TopicEvent) (bool, error) {
	r.wakeRecv.Add(1)
	retry, err := r.bus.HandleWakeEvent(ctx, e)
	return retry, r.recordErr("HandleWakeEvent", err)
}

// itRunCallbackInvoker records every task-dispatch callback failure so the test can assert that no
// relay settle/classification error surfaced during the quiet period.
type itRunCallbackInvoker struct {
	provider func() daprclient.Client

	mu   sync.Mutex
	errs []string
}

func (i *itRunCallbackInvoker) stub(runID string) (*run.RunClientStub, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, errors.New("integration: run callback is missing a run_id")
	}
	client := i.provider()
	if client == nil {
		return nil, errors.New("integration: dapr client is not ready for run callbacks")
	}
	return run.NewRunClientStub(runID, client), nil
}

func (i *itRunCallbackInvoker) record(format string, args ...any) {
	if i == nil {
		return
	}
	i.mu.Lock()
	i.errs = append(i.errs, fmt.Sprintf(format, args...))
	i.mu.Unlock()
}

func (i *itRunCallbackInvoker) InvokeOnGitTaskResult(ctx context.Context, runID string, req *run.GitTaskResultReq) (*run.GitTaskResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		i.record("OnGitTaskResult: %v", err)
		return nil, err
	}
	if stub.OnGitTaskResult == nil {
		err := fmt.Errorf("run %q stub has no OnGitTaskResult callback", runID)
		i.record("%v", err)
		return nil, err
	}
	resp, err := stub.OnGitTaskResult(ctx, req)
	if err != nil {
		i.record("OnGitTaskResult: %v", err)
	}
	return resp, err
}

func (i *itRunCallbackInvoker) InvokeOnAfterStepResult(ctx context.Context, runID string, req *run.AfterStepResultNotification) (*run.OnAfterStepResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		i.record("OnAfterStepResult: %v", err)
		return nil, err
	}
	if stub.OnAfterStepResult == nil {
		err := fmt.Errorf("run %q stub has no OnAfterStepResult callback", runID)
		i.record("%v", err)
		return nil, err
	}
	resp, err := stub.OnAfterStepResult(ctx, req)
	if err != nil {
		i.record("OnAfterStepResult: %v", err)
	}
	return resp, err
}

func (i *itRunCallbackInvoker) InvokeOnTrapPollResult(ctx context.Context, runID string, req *run.TrapPollResultReq) (*run.TrapPollResultResp, error) {
	stub, err := i.stub(runID)
	if err != nil {
		i.record("OnTrapPollResult: %v", err)
		return nil, err
	}
	if stub.OnTrapPollResult == nil {
		err := fmt.Errorf("run %q stub has no OnTrapPollResult callback", runID)
		i.record("%v", err)
		return nil, err
	}
	resp, err := stub.OnTrapPollResult(ctx, req)
	if err != nil {
		i.record("OnTrapPollResult: %v", err)
	}
	return resp, err
}

func (i *itRunCallbackInvoker) Errors() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.errs...)
}

// itProbeDispatcher proves the out-of-turn SUSPECT probe path is wired: it pings every snapshot and
// reports the outcomes back through a direct ReportProbeResults actor invocation.
// itMergeReporter forwards worker merge outcomes to the merge actor exactly as
// cli.daprControlPlaneAdapter does in production. Without it the daemon silently drops the
// outcome and the merge ticket stays IN_FLIGHT forever.
type itMergeReporter struct {
	provider func() daprclient.Client

	mu      sync.Mutex
	reports []daemon.MergeOutcomeReport
	errs    []error
}

func (r *itMergeReporter) ReportCandidateResult(ctx context.Context, report daemon.MergeOutcomeReport) error {
	client := r.provider()
	if client == nil {
		return fmt.Errorf("integration: dapr client unavailable for merge report")
	}
	stub := merge.NewClientStub(report.MergeActorID, client)
	_, err := stub.ReportCandidateResult(ctx, &report)
	r.mu.Lock()
	r.reports = append(r.reports, report)
	if err != nil {
		r.errs = append(r.errs, err)
	}
	r.mu.Unlock()
	return err
}

func (r *itMergeReporter) Reports() []daemon.MergeOutcomeReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]daemon.MergeOutcomeReport, len(r.reports))
	copy(out, r.reports)
	return out
}

func (r *itMergeReporter) Errors() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]error, len(r.errs))
	copy(out, r.errs)
	return out
}

type itProbeDispatcher struct {
	provider func() daprclient.Client

	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
	calls  atomic.Int64
}

func (d *itProbeDispatcher) dispatch(targets []registry.ProbeTargetSnapshot) {
	snapshot := make([]registry.ProbeTargetSnapshot, len(targets))
	copy(snapshot, targets)

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.wg.Add(1)
	d.calls.Add(1)
	d.mu.Unlock()

	go func() {
		defer d.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		d.report(ctx, snapshot)
	}()
}

func (d *itProbeDispatcher) report(ctx context.Context, targets []registry.ProbeTargetSnapshot) {
	client := d.provider()
	if client == nil {
		return
	}
	results := make([]registry.ProbeResultItem, 0, len(targets))
	for _, target := range targets {
		item := registry.ProbeResultItem{
			ProcessID:           target.ProcessID,
			ProbeNonce:          target.ProbeNonce,
			SnapshotHeartbeated: target.SnapshotHeartbeated,
		}
		if err := d.ping(ctx, client, target); err != nil {
			item.ErrorMessage = err.Error()
		} else {
			item.Healthy = true
		}
		results = append(results, item)
	}
	payload, err := json.Marshal(registry.ReportProbeResultsReq{Results: results})
	if err != nil {
		return
	}
	_, _ = client.InvokeActor(ctx, &daprclient.InvokeActorRequest{
		ActorType: registry.ActorType,
		ActorID:   registry.GlobalActorID,
		Method:    "ReportProbeResults",
		Data:      payload,
	})
}

func (d *itProbeDispatcher) ping(ctx context.Context, client daprclient.Client, target registry.ProbeTargetSnapshot) error {
	payload, err := json.Marshal(registry.PingRequest{ProcessID: target.ProcessID})
	if err != nil {
		return err
	}
	raw, err := client.InvokeMethodWithContent(ctx, target.AppID, "ping", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        payload,
	})
	if err != nil {
		return err
	}
	var resp registry.PingResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("decode ping response from %s: %w", target.AppID, err)
	}
	if !resp.OK || resp.ProcessID != target.ProcessID {
		return fmt.Errorf("ping mismatch from %s: ok=%v got_process_id=%q want=%q",
			target.AppID, resp.OK, resp.ProcessID, target.ProcessID)
	}
	return nil
}

func (d *itProbeDispatcher) Shutdown(ctx context.Context) error {
	d.mu.Lock()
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
		return fmt.Errorf("integration: probe dispatcher shutdown: %w", ctx.Err())
	}
}

// itDrainableDispatcher fences new dispatches and joins the real task dispatcher, mirroring the
// production drainableTaskDispatcher without touching the actor package.
type itDrainableDispatcher struct {
	inner *run.DefaultTaskDispatcher

	mu     sync.RWMutex
	closed bool
	wg     sync.WaitGroup

	dispatched atomic.Int64
}

func (d *itDrainableDispatcher) admit() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return false
	}
	d.wg.Add(1)
	d.dispatched.Add(1)
	return true
}

func (d *itDrainableDispatcher) DispatchGitOp(ctx context.Context, req run.GitTaskRequest) {
	if !d.admit() {
		return
	}
	defer d.wg.Done()
	d.inner.DispatchGitOp(ctx, req)
}

func (d *itDrainableDispatcher) DispatchAfterStep(ctx context.Context, req run.AfterStepTaskRequest) {
	if !d.admit() {
		return
	}
	defer d.wg.Done()
	d.inner.DispatchAfterStep(ctx, req)
}

func (d *itDrainableDispatcher) DispatchTrapPoll(ctx context.Context, req run.TrapPollTaskRequest) {
	if !d.admit() {
		return
	}
	defer d.wg.Done()
	d.inner.DispatchTrapPoll(ctx, req)
}

func (d *itDrainableDispatcher) Shutdown(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.mu.Unlock()

	admitted := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(admitted)
	}()
	select {
	case <-admitted:
	case <-ctx.Done():
		return fmt.Errorf("integration: task dispatcher admission drain: %w", ctx.Err())
	}

	drained := make(chan struct{})
	go func() {
		d.inner.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("integration: task dispatcher work drain: %w", ctx.Err())
	}
}

// countingBackend decorates the real Dapr backend so the test can prove cached reads stop reaching it.
type countingBackend struct {
	server.Backend
	getRunStateCalls atomic.Int64
	slowLog          *testing.T
}

func (b *countingBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	b.getRunStateCalls.Add(1)
	start := time.Now()
	resp, err := b.Backend.GetRunState(ctx, runID)
	if b.slowLog != nil {
		if d := time.Since(start); d > 150*time.Millisecond {
			b.slowLog.Logf("DIAG inner GetRunState took %s (err=%v)", d, err)
		}
	}
	return resp, err
}

// TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads drives a dynamic_worker +
// merge run through the real production async stack (RelayBus, TaskDispatcher, ProbeDispatcher,
// CachingBackend) against a real daprd, asserting stale-free fast reads, merge convergence,
// zero deadlock and a clean ordered shutdown.
//
// There is no public outbox-introspection API, so the observable substitutes are: the run reaching
// SUCCEEDED with merged output, the drained dispatchers, the recorded task-callback errors (which
// would surface any relay settle/classification failure), and a quiet period in which the run state
// and the inner GetRunState call count stay stable.
func TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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

model_provider "gemini" {
  type     = "openai"
  endpoint = "https://generativelanguage.googleapis.com"
  api_key  = "it-async-gemini-key"
}

harness "copilot" {}

dynamic_worker "slices" {
  parallelism = 2

  workers = [
    {
      name           = "alpha"
      upstream       = source.project
      model          = "gemini-2.5-pro"
      system_prompt  = "Write the alpha slice file"
      writable_paths = ["allowed/**"]
    },
    {
      name           = "beta"
      upstream       = source.project
      model          = "gemini-2.5-pro"
      system_prompt  = "Write the beta slice file"
      writable_paths = ["allowed/**"]
    },
  ]
}

merge "integrate" {
  upstream = source.project
  sources  = dynamic_worker.slices
}

output "merged_branch" {
  value = merge.integrate.work_branch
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
	cpAdapter := &dynamicCPAdapter{provider: cpClientProvider}

	// The real async stack, wired exactly as the CLI does in production.
	relayBus, err := relay.NewDaprRelayBus(func() relay.EventPublisher {
		client := cpClientProvider()
		if client == nil {
			return nil
		}
		return client
	}, &itActorInvoker{provider: cpClientProvider})
	require.NoError(t, err)
	recorder := &recordingRelayBus{bus: relayBus}

	callbacks := &itRunCallbackInvoker{provider: cpClientProvider}
	tasks := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
		GitAdapter:       git.NewCLIAdapter(git.CLIAdapterOptions{}),
		ConfigManager:    run.NewDaprConfigManager(cpClientProvider),
		ActionDispatcher: run.NewDaprWorkerActionDispatcher(cpClientProvider),
		ProcessLister:    run.NewDaprProcessLister(cpClientProvider),
		Callbacks:        callbacks,
	})
	drainable := &itDrainableDispatcher{inner: tasks}
	probes := &itProbeDispatcher{provider: cpClientProvider}

	mergeReporter := &itMergeReporter{provider: cpClientProvider}
	var sliceSeq atomic.Int64
	wd, err := daemon.New(daemon.Options{
		ProcessID:         "proc-srv-async-it-1",
		AppID:             "sofa-cp-async-it",
		FixedAppID:        "sofa-cp-async-it",
		DevMode:           true,
		MaxConcurrency:    2,
		Arch:              "linux/amd64",
		Registry:          cpAdapter,
		PubSub:            cpAdapter,
		BlobStore:         blobStore,
		NodeReporter:      cpAdapter,
		MergeReporter:     mergeReporter,
		HeartbeatInterval: 200 * time.Millisecond,
		TempDir:           filepath.Join(rootDir, "worker-tmp"),
		NodeRunnerDepsProvider: func(_ context.Context, req runner.NodeExecutionRequest) (runner.WorkerRunnerDeps, error) {
			c := cpClientProvider()
			remoteCP, cpErr := node.NewRemoteNodeControlPlaneForNode(c, req.RunID, req.NodeAddr, req.Epoch)
			if cpErr != nil {
				return runner.WorkerRunnerDeps{}, cpErr
			}
			return runner.WorkerRunnerDeps{
				ControlPlane:  remoteCP,
				GitAdapter:    git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv}),
				BlobStore:     blobStore,
				SandboxEngine: &itSandboxEngine{},
				SessionLauncher: itLauncherFunc(func(_ context.Context, launchReq runner.SessionLaunchRequest) (runner.SessionHandle, error) {
					wsDir := launchReq.MountLayout.HostWorkspaceDir
					sliceName := fmt.Sprintf("slice-%02d", sliceSeq.Add(1))
					opener := &itOpener{
						onOpen: func(cfg harnessruntime.SessionConfig) harnessruntime.Session {
							return &itSession{
								id:  "async-it-sess-" + sliceName,
								cfg: cfg,
								onTurn: func(_ string, scfg harnessruntime.SessionConfig, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
									if onEvent != nil {
										onEvent(harnessruntime.Event{
											EventID: "async-it-ev-" + sliceName,
											Kind:    harnessruntime.EventAssistantMessageDelta,
											Text:    "writing " + sliceName,
										})
									}
									require.NoError(t, os.MkdirAll(filepath.Join(wsDir, "allowed"), 0o755))
									require.NoError(t, os.WriteFile(filepath.Join(wsDir, "allowed", sliceName+".txt"), []byte(sliceName+"\n"), 0o644))
									raw, mErr := json.Marshal(map[string]string{"summary": sliceName + " ready"})
									require.NoError(t, mErr)
									h := scfg.ToolHandlers[session.ToolSofaCompleteWork]
									require.NotNil(t, h)
									out, tErr := h(context.Background(), harnessruntime.ToolInvocation{
										ToolCallID:    "tc-complete-" + sliceName,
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
				}),
			}, nil
		},
	})
	require.NoError(t, err)

	counting := &countingBackend{Backend: server.NewDaprBackend(cpClientProvider), slowLog: t}
	caching := server.NewCachingBackend(counting, server.StateCacheOptions{})

	cpInternalPort := reserveITPort(t)
	apiToken := "it-async-bearer-token"
	srv, err := server.New(server.Config{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: fmt.Sprintf("127.0.0.1:%d", cpInternalPort),
		APIToken:     apiToken,
		Backend:      caching,
		RelayBus:     recorder,
		BlobStore:    blobStore,
		RunDefaults: server.RunStartDefaults{
			RequiredArch: "linux/amd64",
		},
		RegisterInternal: func(svc common.Service) error {
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return actorcfg.NewConfigActor(cpClientProvider)
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return registry.NewProcessRegistryActor(registry.Options{
					ClientProvider:  cpClientProvider,
					RelayPublisher:  recorder,
					ProbeDispatcher: probes.dispatch,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return node.NewNodeActor(node.Options{
					ClientProvider:    cpClientProvider,
					RelayPublisher:    recorder,
					SlotRetryInterval: 150 * time.Millisecond,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return merge.NewMergeActor(merge.Options{
					ClientProvider:    cpClientProvider,
					RelayPublisher:    recorder,
					SlotRetryInterval: 150 * time.Millisecond,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return run.NewOperatorActor(run.OperatorOptions{
					ClientProvider: cpClientProvider,
					RelayPublisher: recorder,
				})
			})
			svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
				return run.NewRunActor(run.RunOptions{
					ClientProvider:    cpClientProvider,
					BlobStore:         blobStore,
					BundleCacheRoot:   filepath.Join(rootDir, "bundle-cache"),
					RelayPublisher:    recorder,
					TaskDispatcher:    drainable,
					ReconcileInterval: 250 * time.Millisecond,
				})
			})
			return wd.RegisterHandlers(svc)
		},
	})
	require.NoError(t, err)

	mgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:             filepath.Join(rootDir, "cp-state"),
		AppID:                "sofa-cp-async-it",
		AppPort:              cpInternalPort,
		NameResolutionDBPath: nrDBPath,
	})
	require.NoError(t, err)
	srv.SetAppAPIToken(mgr.AppAPIToken())

	require.NoError(t, srv.Start(ctx))

	cpClient, err := mgr.Start(ctx)
	require.NoError(t, err)
	cpClientRef.Store(&cpClient)
	require.NoError(t, wd.Start(ctx))

	publicBase := "http://" + srv.PublicAddr()
	authGet := func(path string) (*http.Response, error) {
		req, rErr := http.NewRequest(http.MethodGet, publicBase+path, nil)
		if rErr != nil {
			return nil, rErr
		}
		req.Header.Set("Authorization", "Bearer "+apiToken)
		return http.DefaultClient.Do(req)
	}

	runID := "run-srv-async-it-1"
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	require.NoError(t, mw.WriteField("namespace", "default"))
	require.NoError(t, mw.WriteField("run_id", runID))
	fw, err := mw.CreateFormFile("plan", "plan.sofaplan")
	require.NoError(t, err)
	_, err = fw.Write(planBytes)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	subReq, _ := http.NewRequest(http.MethodPost, publicBase+"/api/v1/runs", &buf)
	subReq.Header.Set("Authorization", "Bearer "+apiToken)
	subReq.Header.Set("Content-Type", mw.FormDataContentType())
	subResp, err := http.DefaultClient.Do(subReq)
	require.NoError(t, err)
	_ = subResp.Body.Close()
	require.Equal(t, http.StatusCreated, subResp.StatusCode)

	// Fast, stale-free concurrent reads while the run is live.
	var (
		latMu     sync.Mutex
		latencies []time.Duration
		slowDiag  []string
		pollReads atomic.Int64
	)
	stopPoll := make(chan struct{})
	var pollWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		pollWG.Add(1)
		go func() {
			defer pollWG.Done()
			for {
				select {
				case <-stopPoll:
					return
				case <-ctx.Done():
					return
				default:
				}
				start := time.Now()
				resp, rErr := authGet("/api/v1/runs/" + runID)
				status := ""
				if rErr == nil {
					var body struct {
						Status string `json:"status"`
					}
					_ = json.NewDecoder(resp.Body).Decode(&body)
					_ = resp.Body.Close()
					status = body.Status
				}
				elapsed := time.Since(start)
				pollReads.Add(1)
				latMu.Lock()
				latencies = append(latencies, elapsed)
				if elapsed > 200*time.Millisecond {
					slowDiag = append(slowDiag, fmt.Sprintf("%s status=%q err=%v at %s", elapsed, status, rErr, time.Now().Format("15:04:05.000")))
				}
				latMu.Unlock()
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}

	var runDetail server.RunDetailResponse
	{
		deadline := time.Now().Add(4 * time.Minute)
		lastStatus := ""
		loggedErrs := 0
		nextMergeDump := time.Now()
		for {
			resp, gErr := authGet("/api/v1/runs/" + runID)
			if gErr == nil {
				if resp.StatusCode == http.StatusOK {
					_ = json.NewDecoder(resp.Body).Decode(&runDetail)
				} else {
					body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
					t.Logf("GET /api/v1/runs/%s returned %d: %s", runID, resp.StatusCode, string(body))
				}
				_ = resp.Body.Close()
			}
			if string(runDetail.Status) != lastStatus {
				t.Logf("run %s status -> %q (err=%q)", runID, runDetail.Status, runDetail.ErrorMessage)
				lastStatus = string(runDetail.Status)
			}
			if runDetail.Status == run.RunStatusSucceeded {
				break
			}
			if time.Now().After(nextMergeDump) {
				nextMergeDump = time.Now().Add(5 * time.Second)
				if mStub, mErr := merge.NewClientStubForTarget(bareDir, git.WorkBranchName(runID, "merge.integrate"), cpClientProvider()); mErr == nil {
					if mState, gErr := mStub.GetState(ctx, &merge.GetMergeStateReq{}); gErr == nil && mState != nil {
						t.Logf("merge state: target=%q latest=%q in_flight=%+v queue=%d history=%d", mState.TargetBranch, mState.LatestTargetSHA, mState.InFlight, len(mState.Queue), len(mState.History))
					} else if gErr != nil {
						t.Logf("merge state error: %v", gErr)
					}
				}
			}
			if errs := callbacks.Errors(); len(errs) > 0 && len(errs) != loggedErrs {
				loggedErrs = len(errs)
				t.Logf("task-dispatch errors so far: %v", errs)
			}
			if time.Now().After(deadline) {
				var sb strings.Builder
				for _, n := range runDetail.Nodes {
					fmt.Fprintf(&sb, "%s=%s ", n.CanonicalAddress, n.Status)
				}
				t.Fatalf("run must reach SUCCEEDED through the async relay bus; last status=%q err=%q nodes=[%s] relay: outbox_pub=%d wake_pub=%d outbox_recv=%d wake_recv=%d errs=%v",
					runDetail.Status, runDetail.ErrorMessage, sb.String(),
					recorder.outboxPubs.Load(), recorder.wakePubs.Load(),
					recorder.outboxRecv.Load(), recorder.wakeRecv.Load(), recorder.Errors())
			}
			time.Sleep(200 * time.Millisecond)
		}
	}

	close(stopPoll)
	pollWG.Wait()

	latMu.Lock()
	collected := append([]time.Duration(nil), latencies...)
	diag := append([]string(nil), slowDiag...)
	latMu.Unlock()
	t.Logf("DIAG poll: reads=%d inner=%d slow=%d", pollReads.Load(), counting.getRunStateCalls.Load(), len(diag))
	for _, d := range diag {
		t.Logf("DIAG slow: %s", d)
	}
	require.NotEmpty(t, collected)
	for _, d := range collected {
		assert.Less(t, d, 200*time.Millisecond, "concurrent GET /api/v1/runs/{id} must stay under 200ms")
	}

	// The merge node must have converged, and the run must report the merged branch.
	assert.Equal(t, git.WorkBranchName(runID, "merge.integrate"), runDetail.Outputs["merged_branch"].Value)
	var mergedNode *run.NodeRunSummary
	for i := range runDetail.Nodes {
		if runDetail.Nodes[i].CanonicalAddress == "merge.integrate" {
			mergedNode = &runDetail.Nodes[i]
			break
		}
	}
	require.NotNil(t, mergedNode, "merge.integrate node must appear in the run detail")
	assert.Equal(t, node.StatusSucceeded, mergedNode.Status)

	// Cached reads: repeat many sequential reads and prove the inner Dapr backend stops being hit
	// while staying fast.
	beforeCalls := counting.getRunStateCalls.Load()
	cachedLatencies := make([]time.Duration, 0, 25)
	for i := 0; i < 25; i++ {
		start := time.Now()
		resp, rErr := authGet("/api/v1/runs/" + runID)
		require.NoError(t, rErr)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		cachedLatencies = append(cachedLatencies, time.Since(start))
	}
	afterCalls := counting.getRunStateCalls.Load()
	assert.Equal(t, beforeCalls, afterCalls, "25 repeated reads must be served by the run-state cache")
	sorted := append([]time.Duration(nil), cachedLatencies...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	assert.Less(t, sorted[len(sorted)/2], 5*time.Millisecond, "median cached read latency must stay under 5ms")

	// Quiet period: the terminal snapshot must not flap and no relay settle/classification error
	// may surface.
	time.Sleep(1500 * time.Millisecond)
	quietResp, err := authGet("/api/v1/runs/" + runID)
	require.NoError(t, err)
	var quietDetail server.RunDetailResponse
	require.NoError(t, json.NewDecoder(quietResp.Body).Decode(&quietDetail))
	_ = quietResp.Body.Close()
	assert.Equal(t, run.RunStatusSucceeded, quietDetail.Status)
	assert.Empty(t, callbacks.Errors(), "no task-dispatch or relay classification error may surface")

	// Ordered, lossless shutdown.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer shutCancel()

	require.NoError(t, drainable.Shutdown(shutCtx))
	require.NoError(t, probes.Shutdown(shutCtx))
	relayBus.Shutdown()

	require.NoError(t, srv.StopPublic(shutCtx))
	require.NoError(t, srv.StopPublic(shutCtx), "StopPublic must be idempotent")

	require.NoError(t, wd.Stop(shutCtx))
	require.NoError(t, srv.Stop(shutCtx))
	require.NoError(t, mgr.Stop(shutCtx))
}
