package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

func TestSlice269QCCompletionBeforeConfirm(t *testing.T) {
	t.Run("pausing_retries_until_paused", func(t *testing.T) {
		reg := newEvac269Registry(t)
		ref := evac269Claim(t, reg, evac269Task, "arm64", evac269Process)
		evac269MarkShuttingDown(t, reg)
		released, err := reg.ReleaseSlot(t.Context(), &registry.ReleaseSlotReq{LeaseID: ref.LeaseID, LeaseKey: ref.LeaseKey})
		require.NoError(t, err)
		require.True(t, released.Released)
		states := evac269RecoveryStates()
		paused := states[evac269Task]
		states[evac269Task] = bytes.Replace(paused, []byte(`PAUSED`), []byte(`PAUSING`), 1)
		rpc := &evac269RPC{states: states}
		srv, d := newEvac269Server(t, reg, rpc)
		done := evac269Payload(t, registry.WorkerEventShutdownCompleted, ref)
		requireEvac269Ack(t, evac269Callback(srv, t.Context(), done), common.SubscriptionResponseStatusRetry)
		requireEvac269Archived(t, reg)
		require.Empty(t, rpc.writes(), "PAUSING release confirmation must not resume yet")
		require.Empty(t, d.tracked)
		require.Empty(t, d.wakeChannel())
		states[evac269Task] = paused
		requireEvac269Ack(t, evac269Callback(srv, t.Context(), done), common.SubscriptionResponseStatusSuccess)
		requireEvac269Resume(t, rpc, d)
	})

	t.Run("non_matching_pausing_not_retried", func(t *testing.T) {
		reg := newEvac269Registry(t)
		evac269MarkShuttingDown(t, reg)
		states := map[string]json.RawMessage{
			"manual-pausing":  json.RawMessage(`{"found":true,"status":"PAUSING","generation":17,"manual_paused":true,"pause_source":"manual"}`),
			"foreign-pausing": json.RawMessage(`{"found":true,"status":"PAUSING","generation":17,"pause_source":"evacuation","evacuation_process_id":"replacement-process"}`),
			"estop-pausing":   json.RawMessage(`{"found":true,"status":"PAUSING","generation":17,"manual_paused":true,"estop_generation":4,"pause_source":"estop"}`),
			"terminal":        json.RawMessage(`{"found":true,"status":"SUCCEEDED","generation":17,"pause_source":"evacuation","evacuation_process_id":"draining-process"}`),
			"wrong-gen":       json.RawMessage(`{"found":true,"status":"PAUSING","generation":16,"pause_source":"evacuation","evacuation_process_id":"draining-process"}`),
		}
		rpc := &evac269RPC{states: states}
		srv, d := newEvac269Server(t, reg, rpc)
		refs := make([]registry.ShutdownTaskRef, 0, 6)
		for _, id := range []string{"manual-pausing", "foreign-pausing", "estop-pausing", "terminal", "wrong-gen", "missing"} {
			refs = append(refs, evac269RecoveryRef(id))
		}
		done := evac269Payload(t, registry.WorkerEventShutdownCompleted, refs...)
		requireEvac269Ack(t, evac269Callback(srv, t.Context(), done), common.SubscriptionResponseStatusSuccess)
		requireEvac269Archived(t, reg)
		require.Empty(t, rpc.writes())
		require.Empty(t, d.tracked)
		require.Empty(t, d.wakeChannel())
	})
}

type qc269ListGate struct {
	ShutdownRegistryClient
	entered, release chan struct{}
}

func (g qc269ListGate) ListProcesses(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	close(g.entered)
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return g.ShutdownRegistryClient.ListProcesses(ctx, req)
}

func TestSlice269QCStoppingIntake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := make(chan evac269WorkerCall, 1)
		f := newEvac269PauseRig(t, func(_ context.Context, call evac269WorkerCall) ([]byte, error) {
			calls <- call
			return nil, fmt.Errorf("unexpected worker call after Stop")
		})
		gate := qc269ListGate{f.reg, make(chan struct{}), make(chan struct{})}
		f.srv.evacuation.registry = gate
		ack := beginEvac269Callback(t.Context(), f)
		awaitEvac269(t, gate.entered)
		require.NoError(t, f.srv.Stop(t.Context()))
		close(gate.release)
		requireEvac269Ack(t, awaitEvac269(t, ack), common.SubscriptionResponseStatusRetry)
		synctest.Wait()
		require.Empty(t, calls, "late admission after Stop must not invoke the worker")
		require.Empty(t, f.rpc.writes(), "late admission after Stop must not write task state")
	})
}

type qc269WireRPC struct {
	daprclient.Client
	err        error
	mu         sync.Mutex
	otherCalls []string
}

func (r *qc269WireRPC) InvokeActor(_ context.Context, req *daprclient.InvokeActorRequest) (*daprclient.InvokeActorResponse, error) {
	if req.ActorType == registry.ActorType && req.Method == "UpdateTaints" {
		return nil, r.err
	}
	r.mu.Lock()
	r.otherCalls = append(r.otherCalls, req.ActorType+"/"+req.Method)
	r.mu.Unlock()
	return nil, status.Error(codes.Unimplemented, "unexpected actor call")
}

func (r *qc269WireRPC) InvokeMethodWithContent(_ context.Context, app, method, _ string, _ *daprclient.DataContent) ([]byte, error) {
	r.mu.Lock()
	r.otherCalls = append(r.otherCalls, app+"/"+method)
	r.mu.Unlock()
	return nil, status.Error(codes.Unimplemented, "unexpected worker call")
}

func (r *qc269WireRPC) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.otherCalls))
	copy(out, r.otherCalls)
	return out
}

func TestSlice269QCStaleRequestWire(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want common.SubscriptionResponseStatus
	}{
		{
			name: "worker_not_found",
			err:  status.Error(codes.Internal, "error invoking actor method: registry: worker not found"),
			want: common.SubscriptionResponseStatusSuccess,
		},
		{
			name: "worker_dead",
			err:  status.Error(codes.Internal, "error invoking actor method: registry: worker is DEAD"),
			want: common.SubscriptionResponseStatusSuccess,
		},
		{
			name: "unavailable_retries",
			err:  status.Error(codes.Unavailable, "error invoking actor method: registry unavailable"),
			want: common.SubscriptionResponseStatusRetry,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rpc := &qc269WireRPC{err: tc.err}
			provider := func() daprclient.Client { return rpc }
			srv, err := New(Config{
				DevMode: true, AppAPIToken: evac269Token, InternalAddr: "127.0.0.1:19001",
				Registry:   DaprRegistryClient{ClientProvider: provider},
				Tasks:      DaprTaskClient{ClientProvider: provider},
				Workers:    DaprWorkerInvoker{ClientProvider: provider},
				Dispatcher: &Dispatcher{},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
			event := evac269Payload(t, registry.WorkerEventShutdownRequested)
			requireEvac269Ack(t, evac269Callback(srv, t.Context(), event), tc.want)
			require.Empty(t, rpc.calls(), "stale request classification must not schedule worker or task writes")
		})
	}
}
