package run_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/stretchr/testify/require"
)

func TestQCStage16ResumeLatchRecovery(t *testing.T) {
	f := newStage16EvacuationRig(t, false)
	var puts atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && puts.Add(1) == 2 {
			http.Error(w, "temporary registry outage", http.StatusServiceUnavailable)
			return
		}
		f.server.PublicHandler().ServeHTTP(w, r)
	}))
	t.Cleanup(endpoint.Close)
	opts := run.OperatorOptions{Clock: realNibNow, NibClient: nibclient.New(endpoint.URL, f.client.Token)}
	state := newMemoryStateManager()
	op := run.NewOperatorActor(opts)
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(state)
	paused, err := op.SystemPause(t.Context(), &run.SystemPauseReq{})
	require.NoError(t, err)
	require.True(t, paused.Paused)
	_, _ = op.SystemResume(t.Context(), &run.SystemResumeReq{})
	require.GreaterOrEqual(t, puts.Load(), int32(2))
	restarted := run.NewOperatorActor(opts)
	restarted.SetID(run.GlobalOperatorActorID)
	restarted.SetStateManager(state)
	_, err = restarted.RecoverActiveRuns(t.Context(), &run.RecoverActiveRunsReq{})
	require.NoError(t, err)
	status, err := restarted.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
	require.NoError(t, err)
	latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.Equal(t, status.Paused, latch.Blocked, "recovery leaves the evacuation gate stuck after the control plane resumed")
}
