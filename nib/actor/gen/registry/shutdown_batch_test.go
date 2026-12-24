package registry

import (
	"testing"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/stretchr/testify/require"
)

func TestShutdownArchive_BatchWorkerSets(t *testing.T) {
	t.Parallel()
	previous := RegistryCtrl{
		WorkerStatus: map[string]string{"gone": "SUSPECT", "busy": "HEALTHY", "z": "HEALTHY", "a": "SUSPECT"},
		ReadyWorkers: []string{"busy", "z"}, SuspectWorkers: []string{"a", "gone"},
		WorkerShuttingDown: map[string]bool{"gone": true, "busy": true},
		WorkerSlots:        map[string]int{"busy": 1},
	}
	env := actorrt.PersistedEnvelope[RegistryCtrl, RegistryDomain]{Control: cloneRegistryCtrl(previous)}
	env.Domain.Processes = map[string]regtypes.ProcessRecord{
		"busy": {Status: regtypes.StatusDead, Taints: []string{regtypes.TaintShuttingDown}},
		"a":    {Status: regtypes.StatusHealthy}, "b": {Status: regtypes.StatusHealthy},
		"z": {Status: regtypes.StatusSuspect}, "c": {Status: regtypes.StatusSuspect},
	}
	require.NoError(t, projectWorkerBatch(t.Context(), &env))
	require.Equal(t, []string{"a", "b"}, env.Control.ReadyWorkers)
	require.Equal(t, []string{"c", "z"}, env.Control.SuspectWorkers)
	require.Empty(t, env.Control.WorkerShuttingDown)
	require.NotContains(t, env.Control.WorkerStatus, "gone")
	require.Zero(t, env.Control.WorkerSlots["busy"])
	require.Equal(t, "SUSPECT", previous.WorkerStatus["gone"])
	require.Equal(t, 1, previous.WorkerSlots["busy"])
	require.Equal(t, []string{"busy", "z"}, previous.ReadyWorkers)
}
