//go:build integration

package server_test

import (
	"context"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/go-chi/chi/v5"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

type itServerSignalRegistryClient struct {
	nibworker.DaprRegistryClient
	once       sync.Once
	registered chan struct{}
}

func (c *itServerSignalRegistryClient) RegisterProcess(ctx context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	resp, err := c.DaprRegistryClient.RegisterProcess(ctx, req)
	if err == nil {
		c.once.Do(func() { close(c.registered) })
	}
	return resp, err
}

type itServerPayloadCtxKey struct{}

type itServerSofaExecutor struct {
	inner *runner.SofaWorkerExecutor
}

func (e *itServerSofaExecutor) Execute(ctx context.Context, task nibexecutor.AssignedTask, rt nibexecutor.Runtime) (nibexecutor.Outcome, error) {
	payload, err := runner.DecodeSofaWorkerTaskPayload(task.Spec.Payload)
	if err != nil {
		return e.inner.Execute(ctx, task, rt)
	}
	ctx = context.WithValue(ctx, itServerPayloadCtxKey{}, payload)
	return e.inner.Execute(ctx, task, rt)
}

func itServerPayloadFromCtx(ctx context.Context) runner.SofaWorkerTaskPayload {
	payload, _ := ctx.Value(itServerPayloadCtxKey{}).(runner.SofaWorkerTaskPayload)
	return payload
}

func mountServerITNibWorkerRoutes(t *testing.T, handler http.Handler, worker *nibworker.TaskWorker) {
	t.Helper()
	router, ok := handler.(*chi.Mux)
	require.True(t, ok, "internal handler must be *chi.Mux")
	mux := worker.Mux()
	err := chi.Walk(mux, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		router.Method(method, route, mux)
		return nil
	})
	require.NoError(t, err)
}

type itServerNibPlane struct {
	server     *nibserver.Server
	dispatcher *nibserver.Dispatcher
	client     *nibclient.Client
}

func startServerITNibPlane(
	t *testing.T,
	ctx context.Context,
	cpClientProvider func() daprclient.Client,
	blobStore blob.Store,
	clock func() time.Time,
) *itServerNibPlane {
	t.Helper()
	const token = "it-server-nib-token"
	dispatcher := &nibserver.Dispatcher{Interval: 150 * time.Millisecond, Clock: clock}
	srv, err := nibserver.New(nibserver.Config{
		PublicAddr: "127.0.0.1:0",
		APIToken:   token,
		DevMode:    true,
		Tasks:      nibserver.DaprTaskClient{ClientProvider: cpClientProvider},
		Registry:   nibserver.DaprRegistryClient{ClientProvider: cpClientProvider},
		Workers:    nibserver.DaprWorkerInvoker{ClientProvider: cpClientProvider},
		Dispatcher: dispatcher,
		BlobStore:  blobStore,
		Clock:      clock,
	})
	require.NoError(t, err)
	require.NoError(t, srv.StartPublic(ctx))
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	return &itServerNibPlane{
		server:     srv,
		dispatcher: dispatcher,
		client:     nibclient.New("http://"+srv.PublicAddr(), token),
	}
}

func newServerITExecutors(
	t *testing.T,
	blobStore blob.Store,
	gitAdapter git.Adapter,
	launcher runner.SessionLauncher,
) *nibexecutor.BuiltinExecutor {
	t.Helper()
	executors := nibexecutor.NewBuiltinExecutor()
	workerExecutor := &itServerSofaExecutor{inner: &runner.SofaWorkerExecutor{
		BlobStore:       blobStore,
		GitAdapter:      gitAdapter,
		SandboxEngine:   &itSandboxEngine{},
		SessionLauncher: launcher,
		LookupEnv:       os.LookupEnv,
	}}
	require.NoError(t, executors.Register(runner.SofaWorkerExecutorName, workerExecutor))
	mergeExecutor := &runner.SofaMergeTaskExecutor{
		BlobStore:     blobStore,
		GitAdapter:    gitAdapter,
		SandboxEngine: &itSandboxEngine{},
	}
	require.NoError(t, executors.Register(runner.SofaMergeExecutorName, mergeExecutor))
	return executors
}

func waitServerITWorkerRegistered(
	t *testing.T,
	worker *nibworker.TaskWorker,
	reg *itServerSignalRegistryClient,
	ctx context.Context,
	dispatcher *nibserver.Dispatcher,
) context.CancelFunc {
	t.Helper()
	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- worker.Start(workerCtx) }()
	select {
	case <-reg.registered:
		go dispatcher.Run(workerCtx)
	case err := <-done:
		cancel()
		require.NoError(t, err, "worker exited before registration")
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatal("timed out waiting for canonical TaskWorker registration")
	}
	return cancel
}
