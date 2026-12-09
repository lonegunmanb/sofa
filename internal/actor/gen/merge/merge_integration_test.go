//go:build integration

package merge_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	genregistry "github.com/lonegunmanb/sofa/internal/actor/gen/registry"
	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/daprhost"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

// itMergeDaprAvailable reports whether the actor host manager can start a real
// daprd sidecar, so the Tier 2 lease tests skip instead of failing on a machine
// without Dapr installed.
func itMergeDaprAvailable() bool {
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

type itMergeHTTPServer struct {
	port  int
	svc   common.Service
	errCh chan error
}

func itReservePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func itStartHTTPService(t *testing.T, srv *itMergeHTTPServer) {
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

func (s *itMergeHTTPServer) stop(t *testing.T) {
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

// itControlPlaneEnv hosts the generated MergeActor next to the real ConfigActor
// and ProcessRegistryActor behind real daprd sidecars, so the slot lease the
// rollback paths must release is a genuine cross-actor registry lease instead of
// the in-memory fake the Tier 1 suite uses.
type itControlPlaneEnv struct {
	client    daprclient.Client
	mergeStub *genmerge.ClientStub
	registry  *registry.ClientStub
	repoURL   string
	runID     string
	nodeAddr  string
	branch    string
}

func itMergeTestActorOptions(
	clientProvider func() daprclient.Client,
	dispatcher mergetypes.MergeWorkerDispatcher,
	notifier mergetypes.RunMergeNotifier,
) genmerge.Options {
	return genmerge.Options{
		ClientProvider:   clientProvider,
		WorkerDispatcher: dispatcher,
		RunNotifier:      notifier,
		SlotManager:      nil, // nil keeps the daprSlotManager => real ProcessRegistryActor
		// A long slot retry interval keeps the requeue-after-reject reminder from
		// firing during the test, so the observed registry ledger is deterministic.
		SlotRetryInterval: 30 * time.Minute,
	}
}

// startITControlPlane boots one real control plane. It returns after daprd is
// serving the actor endpoints so callers can drive the actor through the real
// HTTP actor boundary.
func startITControlPlane(
	t *testing.T,
	ctx context.Context,
	dispatcher mergetypes.MergeWorkerDispatcher,
	notifier mergetypes.RunMergeNotifier,
) *itControlPlaneEnv {
	t.Helper()
	if !itMergeDaprAvailable() {
		t.Skip("daprd is required for the merge lease integration boundary; install Dapr or skip")
	}

	rootDir := t.TempDir()
	nrDBPath := filepath.Join(rootDir, "nameresolution.db")
	repoURL := filepath.Join(rootDir, "remote.git")
	runID := "run-it-129c"
	nodeAddr := "merge.integrate"
	branch, err := mergetypes.EffectiveTargetBranch(runID, nodeAddr)
	require.NoError(t, err)

	var clientRef atomic.Pointer[daprclient.Client]
	clientProvider := func() daprclient.Client {
		c := clientRef.Load()
		if c == nil {
			return nil
		}
		return *c
	}

	port := itReservePort(t)
	var expectedToken atomic.Value
	expectedToken.Store("")
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want, _ := expectedToken.Load().(string)
			if want == "" || r.Header.Get(common.APITokenKey) != want {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	svc := daprhttp.NewServiceWithMux(fmt.Sprintf("127.0.0.1:%d", port), router)
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return config.NewConfigActor(clientProvider)
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genregistry.NewProcessRegistryActor(genregistry.Options{ClientProvider: clientProvider})
	})
	svc.RegisterActorImplFactoryContext(func() actor.ServerContext {
		return genmerge.NewMergeActor(itMergeTestActorOptions(clientProvider, dispatcher, notifier))
	})
	srv := &itMergeHTTPServer{port: port, svc: svc, errCh: make(chan error, 1)}
	itStartHTTPService(t, srv)
	t.Cleanup(func() { srv.stop(t) })

	mgr, err := daprhost.NewManager(daprhost.Options{
		StateDir:             filepath.Join(rootDir, "cp"),
		AppID:                "sofa-merge-it-129c",
		AppPort:              port,
		NameResolutionDBPath: nrDBPath,
	})
	require.NoError(t, err)
	expectedToken.Store(mgr.AppAPIToken())
	client, err := mgr.Start(ctx)
	require.NoError(t, err)
	clientRef.Store(&client)
	t.Cleanup(func() { _ = mgr.Stop(context.Background()) })

	mergeStub, err := genmerge.NewClientStubForTarget(repoURL, branch, client)
	require.NoError(t, err)

	regStub := registry.NewClientStub(client)
	_, err = regStub.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:              "proc-merge-it",
		AppID:                  "sofa-worker-it-merge",
		MaxConcurrency:         2,
		Arch:                   "linux/amd64",
		TotalMilliCPU:          2000,
		AllocatableMilliCPU:    2000,
		TotalMemoryBytes:       2 << 30,
		AllocatableMemoryBytes: 2 << 30,
	})
	require.NoError(t, err)

	return &itControlPlaneEnv{
		client:    client,
		mergeStub: mergeStub,
		registry:  regStub,
		repoURL:   repoURL,
		runID:     runID,
		nodeAddr:  nodeAddr,
		branch:    branch,
	}
}

// itEnqueueCandidate submits one candidate through the real actor boundary. Async
// hosts register the managed branch upward first, so every enqueue arrives
// pre-registered exactly like the production RunActor does.
func itEnqueueCandidate(t *testing.T, env *itControlPlaneEnv, source, candidateBranch string) *mergetypes.EnqueueCandidateResp {
	t.Helper()
	ctx := context.Background()
	resp, err := env.mergeStub.EnqueueCandidate(ctx, &mergetypes.EnqueueCandidateReq{
		RunID:               env.runID,
		MergeNodeAddr:       env.nodeAddr,
		MergeEpoch:          1,
		SourceNodeAddr:      source,
		SourceEpoch:         1,
		RepoURL:             env.repoURL,
		BasedSource:         "main",
		BaseSHA:             mergeTestSHA,
		BranchPreRegistered: true,
		CandidateBranch:     candidateBranch,
		RequiredArch:        "linux/amd64",
		Sandbox:             sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	return resp
}

// itActiveLeaseKeys returns the lease keys the real registry currently holds.
func itActiveLeaseKeys(t *testing.T, env *itControlPlaneEnv) []string {
	t.Helper()
	list, err := env.registry.ListProcesses(context.Background(), &registry.ListProcessesReq{})
	require.NoError(t, err)
	keys := make([]string, 0, len(list.Leases))
	for _, lease := range list.Leases {
		keys = append(keys, lease.LeaseKey)
	}
	return keys
}

// itActiveSlots returns the registry's own view of the busy slots of the worker
// process the test registered.
func itActiveSlots(t *testing.T, env *itControlPlaneEnv) int {
	t.Helper()
	list, err := env.registry.ListProcesses(context.Background(), &registry.ListProcessesReq{})
	require.NoError(t, err)
	for _, proc := range list.Processes {
		if proc.ProcessID == "proc-merge-it" {
			return proc.ActiveSlots
		}
	}
	t.Fatalf("registered worker process disappeared from the registry")
	return 0
}

// TestGeneratedMergeActor_RealDaprLaunchRejectReleasesLease pins the lease-leak
// fix end to end: a dispatch the worker refuses must return the slot to the real
// ProcessRegistryActor instead of leaving it leased forever.
func TestGeneratedMergeActor_RealDaprLaunchRejectReleasesLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dispatcher := &fakeMergeWorkerDispatcher{startErr: errors.New("worker refused the merge candidate")}
	env := startITControlPlane(t, ctx, dispatcher, &fakeRunMergeNotifier{})

	itEnqueueCandidate(t, env, "worker.w1", "sofa/work/run-it-129c/w1")

	// The rejected launch is compensated by the durable pending-release sweep,
	// which runs inside the same actor turn, so the registry must end up clean.
	require.Eventually(t, func() bool {
		return len(itActiveLeaseKeys(t, env)) == 0 && itActiveSlots(t, env) == 0
	}, 30*time.Second, 100*time.Millisecond, "rejected launch must not leak the registry slot lease")

	require.Len(t, dispatcher.Started(), 1)

	state, err := env.mergeStub.GetState(context.Background(), &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Nil(t, state.InFlight)
	require.Len(t, state.Queue, 1, "a rejected launch keeps the ticket queued for a later attempt")
}

// TestGeneratedMergeActor_RealDaprCancelReleasesLease pins the cancel path: a
// candidate cancelled while it is running must hand its slot back to the real
// registry, not just drop its own in-memory bookkeeping.
func TestGeneratedMergeActor_RealDaprCancelReleasesLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dispatcher := &fakeMergeWorkerDispatcher{}
	notifier := &fakeRunMergeNotifier{}
	env := startITControlPlane(t, ctx, dispatcher, notifier)

	itEnqueueCandidate(t, env, "worker.w1", "sofa/work/run-it-129c/w1")

	// A synchronous host fans the launch out inside the enqueue turn, so the
	// ticket is already RUNNING and holding exactly one real registry lease.
	require.Eventually(t, func() bool {
		state, err := env.mergeStub.GetState(context.Background(), &mergetypes.GetMergeStateReq{})
		if err != nil || state.InFlight == nil {
			return false
		}
		return true
	}, 30*time.Second, 100*time.Millisecond)
	require.Equal(t, 1, itActiveSlots(t, env))

	cancelled, err := env.mergeStub.CancelByRun(context.Background(), &mergetypes.CancelByRunReq{RunID: env.runID})
	require.NoError(t, err)
	assert.True(t, cancelled.CancelledInFlight)
	assert.True(t, cancelled.AbortedWorker)

	require.Eventually(t, func() bool {
		return len(itActiveLeaseKeys(t, env)) == 0 && itActiveSlots(t, env) == 0
	}, 30*time.Second, 100*time.Millisecond, "cancelling a running ticket must release its registry slot lease")

	require.Eventually(t, func() bool {
		return len(dispatcher.Aborted()) == 1
	}, 30*time.Second, 100*time.Millisecond, "the cancel path must abort the running worker")

	state, err := env.mergeStub.GetState(context.Background(), &mergetypes.GetMergeStateReq{})
	require.NoError(t, err)
	assert.Nil(t, state.InFlight)
	assert.Empty(t, state.Queue)
}
