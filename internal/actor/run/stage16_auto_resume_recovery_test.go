package run_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQCStage16LatchRecovery(t *testing.T) {
	for _, leased := range []bool{false, true} {
		name := "fresh_pause_recovery"
		if leased {
			name = "deferred_pause_finalization"
		}
		t.Run(name, func(t *testing.T) {
			f := newStage16EvacuationRig(t, false)
			var rejected atomic.Bool
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && !rejected.Swap(true) {
					http.Error(w, "temporary registry outage", http.StatusServiceUnavailable)
					return
				}
				f.server.PublicHandler().ServeHTTP(w, r)
			}))
			t.Cleanup(endpoint.Close)
			opts := run.OperatorOptions{Clock: realNibNow, ReminderScheduler: newFakeReminderScheduler(), NibClient: nibclient.New(endpoint.URL, f.client.Token)}
			state := newMemoryStateManager()
			op := run.NewOperatorActor(opts)
			op.SetID(run.GlobalOperatorActorID)
			op.SetStateManager(state)
			f.begin(t)
			var lease *run.BeginSchedulingAdmissionResp
			if leased {
				var err error
				lease, err = op.BeginSchedulingAdmission(t.Context(), &run.BeginSchedulingAdmissionReq{RunID: "admitting-run"})
				require.NoError(t, err)
				require.True(t, lease.Granted)
			}
			_, _ = op.SystemPause(t.Context(), &run.SystemPauseReq{Reason: "pause all during drain"})
			require.True(t, rejected.Load(), "fixture must reject the first latch write")
			if leased {
				end, err := op.EndSchedulingAdmission(t.Context(), &run.EndSchedulingAdmissionReq{LeaseID: lease.LeaseID})
				require.NoError(t, err)
				require.True(t, end.Finalized)
			}
			restarted := run.NewOperatorActor(opts)
			restarted.SetID(run.GlobalOperatorActorID)
			restarted.SetStateManager(state)
			status, err := restarted.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
			require.NoError(t, err)
			f.finishPause(t)
			f.deliver(t, registry.WorkerShutdownEventCompleted)
			if status.Paused {
				assert.Equal(t, model.TaskStatusPaused, f.store.snapshot(f.ref.TaskID).Status)
				assert.Empty(t, f.store.resumesCopy(), "a durable global pause must not outlive its missing work-plane latch")
			}
		})
	}
}
