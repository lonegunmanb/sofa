package run_test

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type blockingBlobStore struct {
	inner    blob.Store
	blockKey string
	entered  chan struct{}
	release  chan struct{}
	mu       sync.Mutex
	blocked  bool
}

func (s *blockingBlobStore) Put(ctx context.Context, key string, r io.Reader, expected string) (blob.ObjectMeta, error) {
	return s.inner.Put(ctx, key, r, expected)
}

func (s *blockingBlobStore) Get(ctx context.Context, key, expected string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.mu.Lock()
	if key == s.blockKey && !s.blocked {
		s.blocked = true
		s.mu.Unlock()
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, blob.ObjectMeta{}, ctx.Err()
		}
	} else {
		s.mu.Unlock()
	}
	return s.inner.Get(ctx, key, expected)
}

func (s *blockingBlobStore) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	return s.inner.Stat(ctx, key)
}

func (s *blockingBlobStore) Delete(ctx context.Context, key string) error {
	return s.inner.Delete(ctx, key)
}

func (s *blockingBlobStore) DeletePrefix(ctx context.Context, prefix string) error {
	return s.inner.DeletePrefix(ctx, prefix)
}

func TestIssue158ForceSucceedPauseCommittedDuringLookupFencesMutation(t *testing.T) {
	fake := newIssue157NibClient()
	wrapped := &blockingBlobStore{entered: make(chan struct{}), release: make(chan struct{})}
	var gate *gatedOperatorAdapter
	h := newRunHarnessTunedWithDeps(t, "run-158-pause-race", nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.BlobStore = wrapped
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
		gate = &gatedOperatorAdapter{inner: opts.OperatorIndex}
		opts.OperatorIndex = gate
	})
	require.NotNil(t, gate)
	wrapped.inner = h.blobStore
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": issue157ThreeWorkerPlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)
	failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")

	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	recordKey := issue158PutCheckpoint(t, h, fake, qcNodeSummary(t, h, "worker.w1").TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	_ = recordKey
	wrapped.blockKey = issue158BlobKey(h.runID, "worker.w1", seq)

	eventMark := len(h.events.eventsSnapshot())
	type result struct {
		resp *run.ForceSucceedNodeResp
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, callErr := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
			NodeAddr: "worker.w1", Reason: issue158Reason,
		})
		done <- result{resp: resp, err: callErr}
	}()
	select {
	case <-wrapped.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("checkpoint blob lookup never started")
	}
	// Another operator commits a global pause while the lookup is in flight.
	gate.setPaused(true, 1)
	close(wrapped.release)

	out := <-done
	require.NoError(t, out.err)
	require.NotNil(t, out.resp)
	assert.False(t, out.resp.Succeeded, "pause committed during lookup must fence force-succeed")
	assert.Equal(t, run.ErrCodeSystemPaused, out.resp.ErrorCode, "msg=%s key=%s block=%s", out.resp.ErrorMessage, recordKey, wrapped.blockKey)
	assert.Equal(t, run.StatusFailed, qcNodeSummary(t, h, "worker.w1").Status)
	assert.Equal(t, run.RunStatusFailed, qcRunStatus(t, h))
	assert.False(t, hasEventSince(h.events.eventsSnapshot(), eventMark, func(p map[string]any) bool {
		return p["kind"] == "node_force_accepted"
	}))
}
