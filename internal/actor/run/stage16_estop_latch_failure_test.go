package run_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/require"
)

func TestQCStage16EstopLatchFailure(t *testing.T) {
	f := newStage16EvacuationRig(t, false)
	var rejected atomic.Bool
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && !rejected.Swap(true) {
			http.Error(w, "temporary outage", http.StatusServiceUnavailable)
			return
		}
		f.server.PublicHandler().ServeHTTP(w, r)
	}))
	defer endpoint.Close()
	op, _ := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{})
	f.begin(t)
	f.finishPause(t)
	_, err := op.SystemEmergencyStop(t.Context(), &run.SystemEmergencyStopReq{Reason: "test estop"})
	require.NoError(t, err)
	f.deliver(t, registry.WorkerShutdownEventCompleted)
	require.Empty(t, f.store.resumesCopy(), "committed E-Stop must fence worker evacuation even when latch PUT fails")
}
