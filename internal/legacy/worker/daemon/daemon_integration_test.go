//go:build integration

package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/go-chi/chi/v5"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"io"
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
)

// MockNodeActor receives OnWorkerDead callbacks from ProcessRegistryActor over real Dapr Actor RPC.
type MockNodeActor struct {
	actor.ServerImplBaseCtx
	onDead func(actorID string, notice registry.WorkerDeadNotification)
}

func (a *MockNodeActor) Type() string { return "NodeActor" }

func (a *MockNodeActor) OnWorkerDead(_ context.Context, notice *registry.WorkerDeadNotification) (*struct{}, error) {
	if notice != nil && a.onDead != nil {
		a.onDead(a.ID(), *notice)
	}
	return &struct{}{}, nil
}

type itHTTPServer struct {
	port        int
	svc         common.Service
	errCh       chan error
	validTokens atomic.Int64
	badTokens   atomic.Int64
}

func reservePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func startControlPlaneCallbackServer(
	t *testing.T,
	clientRef *atomic.Pointer[daprclient.Client],
	onDead func(actorID string, notice registry.WorkerDeadNotification),
) (*itHTTPServer, *atomic.Value) {
	t.Helper()
	port := reservePort(t)
	var expectedToken atomic.Value
	expectedToken.Store("")

	srv := &itHTTPServer{port: port, errCh: make(chan error, 1)}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want, _ := expectedToken.Load().(string)
			if want == "" || r.Header.Get(common.APITokenKey) != want {
				srv.badTokens.Add(1)
				http.Error(w, "unauthorized dapr-api-token", http.StatusUnauthorized)
				return
			}
			srv.validTokens.Add(1)
			next.ServeHTTP(w, r)
		})
	})

	svc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", port), router)
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genregistry.NewProcessRegistryActor(genregistry.Options{
			ClientProvider: func() daprclient.Client {
				c := clientRef.Load()
				if c == nil {
					return nil
				}
				return *c
			},
			SuspectTimeout: 400 * time.Millisecond,
			ProbeInterval:  150 * time.Millisecond,
			DeadThreshold:  3,
			PingTimeout:    250 * time.Millisecond,
		})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return &MockNodeActor{onDead: onDead}
	})
	srv.svc = svc
	startHTTPService(t, srv, port)
	return srv, &expectedToken
}

func startWorkerCallbackServer(
	t *testing.T,
	blockPing *atomic.Bool,
	setup func(svc common.Service),
) (*itHTTPServer, *atomic.Value) {
	t.Helper()
	port := reservePort(t)
	var expectedToken atomic.Value
	expectedToken.Store("")

	srv := &itHTTPServer{port: port, errCh: make(chan error, 1)}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want, _ := expectedToken.Load().(string)
			if want == "" || r.Header.Get(common.APITokenKey) != want {
				srv.badTokens.Add(1)
				http.Error(w, "unauthorized dapr-api-token", http.StatusUnauthorized)
				return
			}
			srv.validTokens.Add(1)

			// Worker callback servers in this shared-process test must NOT advertise the process-global
			// Actor runtime's entities to their worker daprd sidecars.
			if r.URL.Path == "/dapr/config" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"entities":[]}`))
				return
			}
			if blockPing != nil && blockPing.Load() && r.URL.Path == "/ping" {
				http.Error(w, "simulated worker outage", http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	svc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", port), router)
	if setup != nil {
		setup(svc)
	}
	srv.svc = svc
	startHTTPService(t, srv, port)
	return srv, &expectedToken
}

func startHTTPService(t *testing.T, srv *itHTTPServer, port int) {
	t.Helper()
	go func() {
		err := srv.svc.Start()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			srv.errCh <- err
		}
		close(srv.errCh)
	}()

	require.Eventually(t, func() bool {
		conn, dialErr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
		if dialErr != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 5*time.Second, 15*time.Millisecond)
}

func (s *itHTTPServer) stop(t *testing.T) {
	t.Helper()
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

func TestProcessRegistryAndWorkerDaemon_MultiDaprdSchedulingAndReminderFailover(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	rootDir := t.TempDir()
	nrDBPath := filepath.Join(rootDir, "nameresolution.db")
	blobStore, err := blob.NewLocalStore(filepath.Join(rootDir, "blobs"))
	require.NoError(t, err)

	var cpClientRef atomic.Pointer[daprclient.Client]

	var deadMu sync.Mutex
	type deadNoticeEntry struct {
		ActorID string
		Notice  registry.WorkerDeadNotification
	}
	var deadNotices []deadNoticeEntry

	cpSrv, cpTok := startControlPlaneCallbackServer(t, &cpClientRef, func(actorID string, notice registry.WorkerDeadNotification) {
		deadMu.Lock()
		defer deadMu.Unlock()
		deadNotices = append(deadNotices, deadNoticeEntry{ActorID: actorID, Notice: notice})
	})
	defer cpSrv.stop(t)

	mgrCP, err := daprhost.NewManager(daprhost.Options{
		StateDir:             filepath.Join(rootDir, "cp"),
		AppID:                "sofa-control-plane",
		AppPort:              cpSrv.port,
		NameResolutionDBPath: nrDBPath,
	})
	require.NoError(t, err)
	cpTok.Store(mgrCP.AppAPIToken())

	cpClient, err := mgrCP.Start(ctx)
	require.NoError(t, err)
	cpClientRef.Store(&cpClient)
	defer func() {
		_ = mgrCP.Stop(context.Background())
	}()

	// Worker 1 (healthy worker executing start_node + PubSub + BlobStore archival)
	var (
		w1BlockPing atomic.Bool
		pubMu       sync.Mutex
		pubEvents   []daemon.LogEvent
	)
	var w1Daemon *daemon.WorkerDaemon
	w1Srv, w1Tok := startWorkerCallbackServer(t, &w1BlockPing, func(svc common.Service) {
		require.NoError(t, svc.AddTopicEventHandler(&common.Subscription{
			PubsubName: daemon.PubSubComponentName,
			Topic:      daemon.EventsTopic,
			Route:      "/events/sofa",
		}, func(_ context.Context, e *common.TopicEvent) (bool, error) {
			var ev daemon.LogEvent
			if uErr := json.Unmarshal(e.RawData, &ev); uErr == nil {
				pubMu.Lock()
				pubEvents = append(pubEvents, ev)
				pubMu.Unlock()
			}
			return false, nil
		}))
	})
	defer w1Srv.stop(t)

	mgrW1, err := daprhost.NewManager(daprhost.Options{
		StateDir:              filepath.Join(rootDir, "w1"),
		AppID:                 "sofa-worker-it-1",
		AppPort:               w1Srv.port,
		ExternalSchedulerAddr: mgrCP.SchedulerAddress(),
		NameResolutionDBPath:  nrDBPath,
	})
	require.NoError(t, err)
	w1Tok.Store(mgrW1.AppAPIToken())

	w1Client, err := mgrW1.Start(ctx)
	require.NoError(t, err)
	defer func() {
		_ = mgrW1.Stop(context.Background())
	}()

	var outcomeMu sync.Mutex
	var nodeOutcomes []daemon.NodeOutcomeReport
	w1Daemon, err = daemon.New(daemon.Options{
		ProcessID:         "proc-w1",
		AppID:             "sofa-worker-it-1",
		FixedAppID:        "sofa-worker-it-1",
		MaxConcurrency:    4,
		Arch:              "linux/amd64",
		Registry:          daemon.NewDaprRegistryClient(w1Client),
		PubSub:            daemon.NewDaprPubSubPublisher(w1Client),
		BlobStore:         blobStore,
		HeartbeatInterval: 200 * time.Millisecond,
		NodeExecutor: funcNodeExecutor(func(_ context.Context, req daemon.NodeExecutionRequest, env daemon.ExecutionEnv) (nibexecutor.NodeOutcome, error) {
			if env.OnEvent != nil {
				env.OnEvent(harnessruntime.Event{
					EventID: "it-ev-1",
					Kind:    harnessruntime.EventAssistantMessageDelta,
					Text:    "integration worker event",
				})
				env.OnEvent(harnessruntime.Event{
					EventID:  "it-ev-2",
					Kind:     harnessruntime.EventToolExecutionComplete,
					ToolName: "sofa_checkpoint",
				})
			}
			return nibexecutor.NodeOutcome{
				Status:     nibexecutor.StatusSucceeded,
				WorkBranch: "sofa/work/run-it/step1",
				CommitSHA:  strings.Repeat("c", 40),
			}, nil
		}),
		NodeReporter: nodeReporterFunc(func(_ context.Context, r daemon.NodeOutcomeReport) error {
			outcomeMu.Lock()
			defer outcomeMu.Unlock()
			nodeOutcomes = append(nodeOutcomes, r)
			return nil
		}),
	})
	require.NoError(t, err)
	require.NoError(t, w1Daemon.RegisterHandlers(w1Srv.svc))
	require.NoError(t, w1Daemon.Start(ctx))
	defer func() {
		_ = w1Daemon.Stop(context.Background())
	}()

	// Worker 2 (will later fail ping and transition HEALTHY -> SUSPECT -> DEAD via real Dapr Reminder)
	var w2BlockPing atomic.Bool
	w2Srv, w2Tok := startWorkerCallbackServer(t, &w2BlockPing, nil)
	defer w2Srv.stop(t)

	mgrW2, err := daprhost.NewManager(daprhost.Options{
		StateDir:              filepath.Join(rootDir, "w2"),
		AppID:                 "sofa-worker-it-2",
		AppPort:               w2Srv.port,
		ExternalSchedulerAddr: mgrCP.SchedulerAddress(),
		NameResolutionDBPath:  nrDBPath,
	})
	require.NoError(t, err)
	w2Tok.Store(mgrW2.AppAPIToken())

	w2Client, err := mgrW2.Start(ctx)
	require.NoError(t, err)
	defer func() {
		_ = mgrW2.Stop(context.Background())
	}()

	w2Daemon, err := daemon.New(daemon.Options{
		ProcessID:         "proc-w2",
		AppID:             "sofa-worker-it-2",
		FixedAppID:        "sofa-worker-it-2",
		MaxConcurrency:    4,
		Arch:              "linux/amd64",
		Registry:          daemon.NewDaprRegistryClient(w2Client),
		BlobStore:         blobStore,
		HeartbeatInterval: 10 * time.Second, // silent long enough for SuspectTimeout=400ms to fire
	})
	require.NoError(t, err)
	require.NoError(t, w2Daemon.RegisterHandlers(w2Srv.svc))
	require.NoError(t, w2Daemon.Start(ctx))
	defer func() {
		_ = w2Daemon.Stop(context.Background())
	}()

	regStub := registry.NewClientStub(cpClient)

	// Load w1 with 2 slots so w2 has 0/4 utilization (strictly lower than w1's 2/4),
	// OR first claim 2 slots on w1? Wait: both start at 0/4; let's claim 1 on each, then release w2's?
	// Simpler: claim 3 slots total; first verify both workers are registered, then claim a slot for w1 execution.
	listResp, err := regStub.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, listResp.Processes, 2)

	// Claim slot on least-loaded worker (both 0/4 -> p1 lexicographically "proc-w1").
	slot1, err := regStub.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-it/worker.step1/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-it__step1",
		RequiredArch:   "linux/amd64",
	})
	require.NoError(t, err)
	require.True(t, slot1.Granted)
	require.Equal(t, "proc-w1", slot1.ProcessID)

	// Dispatch start_node across real Dapr Service Invocation (mgrCP -> mgrW1 via SQLite name resolution)!
	startPayload, err := json.Marshal(daemon.StartNodeRequest{
		ProcessID: slot1.ProcessID,
		LeaseID:   slot1.LeaseID,
		LeaseKey:  slot1.LeaseKey,
		RunID:     "run-it",
		NodeAddr:  "worker.step1",
		Epoch:     1,
		RepoURL:   "https://example.com/repo.git",
	})
	require.NoError(t, err)

	rawStartResp, err := cpClient.InvokeMethodWithContent(ctx, slot1.AppID, "start_node", "POST", &daprclient.DataContent{
		ContentType: "application/json",
		Data:        startPayload,
	})
	require.NoError(t, err)
	var startResp daemon.StartNodeResponse
	require.NoError(t, json.Unmarshal(rawStartResp, &startResp))
	assert.True(t, startResp.Accepted)

	// Verify async completion, slot release, PubSub event delivery, and BlobStore JSONL log archival.
	require.Eventually(t, func() bool {
		outcomeMu.Lock()
		defer outcomeMu.Unlock()
		return len(nodeOutcomes) == 1
	}, 10*time.Second, 25*time.Millisecond)
	assert.Equal(t, nibexecutor.StatusSucceeded, nodeOutcomes[0].Outcome.Status)

	logKey := daemon.NodeLogBlobKey("run-it", "worker.step1", 1)
	require.Eventually(t, func() bool {
		_, statErr := blobStore.Stat(ctx, logKey)
		return statErr == nil
	}, 5*time.Second, 25*time.Millisecond)

	rc, _, err := blobStore.Get(ctx, logKey, "")
	require.NoError(t, err)
	logBytes, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Contains(t, string(logBytes), "integration worker event")

	require.Eventually(t, func() bool {
		pubMu.Lock()
		defer pubMu.Unlock()
		return len(pubEvents) >= 2
	}, 5*time.Second, 25*time.Millisecond, "expected Dapr PubSub delivery of worker log events")

	// Wait until w1's slot is released so w1=0/4 and w2=0/4, then keep w1 busy with 1 slot so next ClaimSlot picks w2!
	require.Eventually(t, func() bool {
		lr, lErr := regStub.ListProcesses(ctx, &registry.ListProcessesReq{})
		if lErr != nil {
			return false
		}
		for _, p := range lr.Processes {
			if p.ProcessID == "proc-w1" {
				return p.ActiveSlots == 0
			}
		}
		return false
	}, 5*time.Second, 25*time.Millisecond)

	busyW1, err := regStub.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-it/busy-w1/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-it__busy-w1",
	})
	require.NoError(t, err)
	require.True(t, busyW1.Granted)
	require.Equal(t, "proc-w1", busyW1.ProcessID)

	// Next ClaimSlot must select proc-w2 (0/4 < 1/4)!
	slotW2, err := regStub.ClaimSlot(ctx, &registry.ClaimSlotReq{
		LeaseKey:       "run-it/victim-w2/e1",
		OwnerActorType: "NodeActor",
		OwnerActorID:   "run-it__victim-w2",
	})
	require.NoError(t, err)
	require.True(t, slotW2.Granted)
	require.Equal(t, "proc-w2", slotW2.ProcessID)

	// Block w2's ping endpoint (and stop w2's heartbeat) -> Dapr ReminderCall drives proc-w2:
	// HEALTHY -> SUSPECT (400ms) -> 3 failed cross-daprd pings (150ms each) -> DEAD + OnWorkerDead to NodeActor!
	w2BlockPing.Store(true)
	require.NoError(t, w2Daemon.Stop(ctx))

	require.Eventually(t, func() bool {
		deadMu.Lock()
		defer deadMu.Unlock()
		return len(deadNotices) >= 1
	}, 15*time.Second, 50*time.Millisecond, "expected real Dapr Reminder to drive proc-w2 DEAD and invoke NodeActor.OnWorkerDead")

	deadMu.Lock()
	gotDead := deadNotices
	deadMu.Unlock()
	assert.Equal(t, "run-it__victim-w2", gotDead[0].ActorID)
	assert.Equal(t, slotW2.LeaseID, gotDead[0].Notice.LeaseID)
	assert.Equal(t, slotW2.LeaseKey, gotDead[0].Notice.LeaseKey)
	assert.Equal(t, "proc-w2", gotDead[0].Notice.ProcessID)

	// Verify proc-w2 is persisted as DEAD with ActiveSlots=0.
	finalList, err := regStub.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	for _, p := range finalList.Processes {
		if p.ProcessID == "proc-w2" {
			assert.Equal(t, registry.StatusDead, p.Status)
			assert.Equal(t, 0, p.ActiveSlots)
		}
	}
}

type nodeReporterFunc func(ctx context.Context, report daemon.NodeOutcomeReport) error

func (f nodeReporterFunc) ReportNodeOutcome(ctx context.Context, report daemon.NodeOutcomeReport) error {
	return f(ctx, report)
}

// pollTrapDaprAvailable mirrors the after-chain integration gate: the endpoint test needs a
// real daprd sidecar and skips deterministically when the runtime is not installed.
func pollTrapDaprAvailable() bool {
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

// TestWorkerDaemon_PollTrapOverRealDapr invokes the `poll_trap` route through a real daprd
// sidecar: it asserts the frozen wire keys on both directions (always-present `step_index`,
// `timeout_nanos` / `poll_interval_nanos`), one probe invocation per call, and the
// WAITING -> PASS transition crossing the Dapr boundary instead of a fake handler.
func TestWorkerDaemon_PollTrapOverRealDapr(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("host tool fixture requires a POSIX shell")
	}
	if !pollTrapDaprAvailable() {
		t.Skip("daprd is required for the poll_trap transport boundary; install Dapr or skip")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	appID := "sofa-worker-poll-it"
	srv, tok := startWorkerCallbackServer(t, nil, nil)
	defer srv.stop(t)

	// The probe tool runs in host mode in dev mode: the sandbox program is a POSIX shell that
	// reports `pending` until a marker file exists, then `ready`.
	markerPath := filepath.Join(t.TempDir(), "ready")
	counterPath := filepath.Join(t.TempDir(), "invocations")
	tool := hostProbeTool(t,
		`printf 'x' >> `+counterPath+`; if [ -f `+markerPath+` ]; then `+
			`printf '{"status":"ready","summary":"all green"}'; else `+
			`printf '{"status":"pending","summary":"waiting on CI"}'; fi`)

	d, err := daemon.New(daemon.Options{
		ProcessID:      "proc-poll-it",
		AppID:          appID,
		FixedAppID:     appID,
		DevMode:        true,
		MaxConcurrency: 1,
		Arch:           "linux/amd64",
	})
	require.NoError(t, err)
	require.NoError(t, d.RegisterHandlers(srv.svc))
	require.NoError(t, d.Start(ctx))
	defer func() {
		_ = d.Stop(context.Background())
	}()

	mgr, err := daprhost.NewManager(daprhost.Options{
		StateDir: filepath.Join(t.TempDir(), "worker"),
		AppID:    appID,
		AppPort:  srv.port,
	})
	require.NoError(t, err)
	tok.Store(mgr.AppAPIToken())

	client, err := mgr.Start(ctx)
	require.NoError(t, err)
	defer func() {
		_ = mgr.Stop(context.Background())
	}()

	req := probeTrapRequest(t, tool, "")
	req.ProcessID = "proc-poll-it"
	req.BundleDir = t.TempDir()
	req.WorkspaceDir = t.TempDir()
	timeoutNanos := int64(time.Minute)
	pollIntervalNanos := int64(time.Second)
	req.TimeoutNanos = &timeoutNanos
	req.PollIntervalNanos = &pollIntervalNanos

	body, err := json.Marshal(req)
	require.NoError(t, err)
	require.Contains(t, string(body), `"step_index":1`, "the step index must stay on the wire")
	require.Contains(t, string(body), `"timeout_nanos":`, "the frozen timeout key must be on the wire")
	require.Contains(t, string(body), `"poll_interval_nanos":`, "the frozen poll interval key must be on the wire")

	zeroStepBody, err := json.Marshal(func() daemon.PollTrapRequest {
		clone := req
		clone.StepIndex = 0
		return clone
	}())
	require.NoError(t, err)
	require.Contains(t, string(zeroStepBody), `"step_index":0`,
		"step index zero must still be serialized, not omitted")

	invoke := func(payload []byte) []byte {
		raw, invokeErr := client.InvokeMethodWithContent(ctx, appID, "poll_trap", "POST",
			&daprclient.DataContent{ContentType: "application/json", Data: payload})
		require.NoError(t, invokeErr, "poll_trap must be reachable over the Dapr service invocation API")
		return raw
	}

	firstRaw := invoke(body)
	require.Contains(t, string(firstRaw), `"step_index":1`)
	require.Contains(t, string(firstRaw), `"accepted":true`)
	require.Contains(t, string(firstRaw), `"state":"WAITING"`)
	var first daemon.PollTrapResponse
	require.NoError(t, json.Unmarshal(firstRaw, &first))
	assert.Equal(t, "WAITING", first.State)
	assert.Equal(t, "pending", first.LastObserved)
	assert.Equal(t, "worker.build", first.HostNodeAddr)
	assert.Equal(t, "proc-poll-it", first.ProcessID)
	assert.Equal(t, 7, first.StepIndex)

	require.NoError(t, os.WriteFile(markerPath, []byte("ready\n"), 0o644))
	secondRaw := invoke(body)
	var second daemon.PollTrapResponse
	require.NoError(t, json.Unmarshal(secondRaw, &second))
	assert.Equal(t, "PASS", second.State, "the marker must flip the poll to PASS over the wire")
	assert.Equal(t, "ready", second.LastObserved)
	assert.NotEmpty(t, second.Output.TypeJSON, "a PASS must carry its typed outcome")
	out := decodeActionWire(t, second.Output)
	require.True(t, out.Type().IsObjectType())
	assert.Equal(t, "ready", out.GetAttr("outcome").AsString())

	counted, readErr := os.ReadFile(counterPath)
	require.NoError(t, readErr)
	assert.Equal(t, "xx", string(counted), "each poll_trap call runs the probe tool exactly once")
	assert.Equal(t, 0, d.ActiveTaskCount(), "polling never holds a worker slot")
}
