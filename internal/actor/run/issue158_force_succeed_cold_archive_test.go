package run_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingPlanBlobStore struct {
	inner    blob.Store
	mu       sync.Mutex
	failKey  string
	failErr  error
	fail     bool
	failures int
}

func (s *failingPlanBlobStore) Put(ctx context.Context, key string, r io.Reader, expected string) (blob.ObjectMeta, error) {
	return s.inner.Put(ctx, key, r, expected)
}

func (s *failingPlanBlobStore) Get(ctx context.Context, key, expected string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.mu.Lock()
	if s.fail && key == s.failKey {
		s.failures++
		err := s.failErr
		s.mu.Unlock()
		return nil, blob.ObjectMeta{}, err
	}
	s.mu.Unlock()
	return s.inner.Get(ctx, key, expected)
}

func (s *failingPlanBlobStore) Stat(ctx context.Context, key string) (blob.ObjectMeta, error) {
	return s.inner.Stat(ctx, key)
}

func (s *failingPlanBlobStore) Delete(ctx context.Context, key string) error {
	return s.inner.Delete(ctx, key)
}

func (s *failingPlanBlobStore) DeletePrefix(ctx context.Context, prefix string) error {
	return s.inner.DeletePrefix(ctx, prefix)
}

func (s *failingPlanBlobStore) setFail(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = fail
}

func (s *failingPlanBlobStore) failureCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failures
}

type forceSucceedCallResult struct {
	resp     *run.ForceSucceedNodeResp
	err      error
	panicVal any
	timedOut bool
}

func callForceSucceedWithRecover(actor *run.RunActor, ctx context.Context, req *run.ForceSucceedNodeReq) forceSucceedCallResult {
	done := make(chan forceSucceedCallResult, 1)
	go func() {
		var out forceSucceedCallResult
		defer func() {
			if r := recover(); r != nil {
				out.panicVal = r
			}
			done <- out
		}()
		resp, err := actor.ForceSucceedNode(ctx, req)
		out.resp = resp
		out.err = err
	}()
	select {
	case out := <-done:
		return out
	case <-time.After(5 * time.Second):
		return forceSucceedCallResult{timedOut: true}
	}
}

func TestIssue158ForceSucceedColdArchiveFailurePreservesActorLock(t *testing.T) {
	fake := newIssue157NibClient()
	wrapped := &failingPlanBlobStore{failErr: errors.New("object storage timeout")}
	h := newRunHarnessTunedWithDeps(t, "run-158-cold-archive", nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.BlobStore = wrapped
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
	})
	wrapped.inner = h.blobStore
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": issue157ThreeWorkerPlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)
	w1 := failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutCheckpoint(t, h, fake, w1.TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)

	planKey, _ := loadPersistedRunStateMap(t, h.runSM)["plan_blob_key"].(string)
	require.NotEmpty(t, planKey)
	wrapped.failKey = planKey
	wrapped.setFail(true)

	fresh := run.NewRunActor(run.RunOptions{
		BlobStore:         wrapped,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "cold-archive-bundles"),
		NodeController:    nil,
		NibBridge:         run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() }),
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	})
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)

	req := &run.ForceSucceedNodeReq{NodeAddr: "worker.w1", Reason: issue158Reason}
	first := callForceSucceedWithRecover(fresh, h.ctx, req)
	require.False(t, first.timedOut, "cold archive failure left the actor mutex locked")
	require.Nil(t, first.panicVal, "cold archive failure must not double-unlock the actor mutex")
	require.Error(t, first.err)
	assert.Contains(t, first.err.Error(), "object storage timeout")
	assert.Nil(t, first.resp)
	assert.Equal(t, 1, wrapped.failureCount())

	wrapped.setFail(false)
	second := callForceSucceedWithRecover(fresh, h.ctx, req)
	require.False(t, second.timedOut, "actor must remain responsive after cold archive failure")
	require.Nil(t, second.panicVal)
	require.NoError(t, second.err)
	require.NotNil(t, second.resp)
	require.True(t, second.resp.Succeeded || second.resp.Pending, "retry must be accepted after lock recovery: succeeded=%v pending=%v errcode=%s msg=%s", second.resp.Succeeded, second.resp.Pending, second.resp.ErrorCode, second.resp.ErrorMessage)
}
