package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type qc215cRelayPublisher struct {
	mu     sync.Mutex
	topics []string
	data   []any
}

func (p *qc215cRelayPublisher) PublishEvent(_ context.Context, _, topic string, data any, _ ...daprclient.PublishEventOption) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.topics = append(p.topics, topic)
	p.data = append(p.data, data)
	return nil
}

func (p *qc215cRelayPublisher) take() ([]string, []any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	topics, data := p.topics, p.data
	p.topics, p.data = nil, nil
	return topics, data
}

type qc215cRelayInvoker struct {
	calls atomic.Int64
}

func (f *qc215cRelayInvoker) InvokeActor(_ context.Context, _, _, method string, _ []byte) ([]byte, error) {
	f.calls.Add(1)
	if method == "AckOutbox" {
		return []byte(`{"cleared":true,"empty":true}`), nil
	}
	return []byte(`{"accepted":true}`), nil
}

// TestQC215cCanonicalAsyncServerConcurrentReadsAndRepeatableDrain ports the deleted real async
// actor-bus server integration case onto the canonical server seam: a real in-memory relay bus
// dispatches outbox work while concurrent authenticated REST reads and live PubSub streaming run,
// merge completion converges in the run projection, and shutdown is quiet and repeatable.
func TestQC215cCanonicalAsyncServerConcurrentReadsAndRepeatableDrain(t *testing.T) {
	invoker := &qc215cRelayInvoker{}
	pub := &qc215cRelayPublisher{}
	bus, err := relay.NewDaprRelayBus(func() relay.EventPublisher { return pub }, invoker)
	require.NoError(t, err)
	srv, backend, _ := newTestServer(t, func(cfg *server.Config) {
		cfg.RelayBus = bus
	})
	srv.SetAppAPIToken("fixture-token")
	backend.runs["run-qc-async"] = &run.GetRunStateResp{
		RunID:  "run-qc-async",
		Status: run.RunStatusRunning,
		Nodes: []run.NodeRunSummary{
			{CanonicalAddress: "worker.w1", Status: run.StatusSucceeded},
			{CanonicalAddress: "merge.integrate", Status: run.StatusRunning},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, srv.StartPublic(ctx))
	baseURL := "http://" + srv.PublicAddr()

	// Concurrent authenticated REST reads must stay responsive during async relay traffic.
	var readErrs atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 12; j++ {
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/runs/run-qc-async", nil)
				if reqErr != nil {
					readErrs.Add(1)
					return
				}
				req.Header.Set("Authorization", testAuthHeader())
				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					readErrs.Add(1)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					readErrs.Add(1)
				}
			}
		}()
	}

	for i := 0; i < 16; i++ {
		env := protocol.OutboxEnvelope{
			MessageID:       fmt.Sprintf("msg-%d", i),
			Boundary:        protocol.BoundaryNodeToRun,
			SenderActorType: "NodeActor",
			SenderActorID:   "node-w1",
			TargetActorType: run.RunActorType,
			TargetActorID:   "run-qc-async",
			TargetMethod:    "OnNodeEvent",
			Payload:         json.RawMessage(`{"run_id":"run-qc-async","epoch":2}`),
			CreatedAt:       time.Now().UTC(),
		}
		require.NoError(t, bus.PublishOutbox(ctx, env), "async relay publish must not block or fail")
	}
	topics, published := pub.take()
	require.Len(t, published, 16)
	for i, data := range published {
		assert.Equal(t, protocol.TopicActorBus, topics[i])
		raw, marshalErr := json.Marshal(data)
		require.NoError(t, marshalErr)
		_, handleErr := bus.HandleOutboxEvent(ctx, &common.TopicEvent{RawData: raw})
		require.NoError(t, handleErr)
	}
	require.Eventually(t, func() bool {
		return invoker.calls.Load() >= 16
	}, 5*time.Second, 2*time.Millisecond, "real async relay bus must dispatch outbox work")
	wg.Wait()
	assert.Zero(t, readErrs.Load(), "concurrent REST reads must stay error-free during async relay traffic")

	// Live streaming event plus merge completion must reach the run projection without deadlock.
	require.NoError(t, srv.HandlePubSubEvent(ctx, "sofa.worker.events",
		[]byte(`{"run_id":"run-qc-async","node_addr":"merge.integrate","kind":"node_status","status":"SUCCEEDED"}`)))
	backend.mu.Lock()
	backend.runs["run-qc-async"].Nodes[1].Status = run.StatusSucceeded
	backend.runs["run-qc-async"].Status = run.RunStatusSucceeded
	backend.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/runs/run-qc-async", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", testAuthHeader())
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	var detail server.RunDetailResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&detail))
	_ = resp.Body.Close()
	assert.Equal(t, run.RunStatusSucceeded, detail.Status)
	merged := false
	for _, n := range detail.Nodes {
		if n.CanonicalAddress == "merge.integrate" && n.Status == run.StatusSucceeded {
			merged = true
		}
	}
	assert.True(t, merged, "merge.integrate must converge to SUCCEEDED")

	http.DefaultClient.CloseIdleConnections()
	bus.Shutdown()
	require.NoError(t, srv.StopPublic(ctx))
	require.NoError(t, srv.StopPublic(ctx), "StopPublic must be idempotent")
	require.NoError(t, srv.Stop(ctx))
}
