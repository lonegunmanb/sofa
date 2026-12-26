package cli_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/cli"
)

const shutdown272Taint = "nib.system/shutting-down"
const shutdown272StatusColumn = 3 // PROCESS_ID, HOST/OS, IP, STATUS

func TestSlice272WorkersListShutdownStatus(t *testing.T) {
	fleet := shutdown272Fleet(t)
	code, stdout, stderr := runFleetCLI(t, fleet, "", "workers", "list")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	require.Equal(t, 1, fleet.snapshotCount(), "fetch the real workers endpoint once")
	busy := shutdown272Row(t, stdout, "shutdown-busy")
	idle := shutdown272Row(t, stdout, "shutdown-idle")
	manual := shutdown272Row(t, stdout, "manual-maintenance")
	clean := shutdown272Row(t, stdout, "clean-worker")
	require.Equal(t, "STATUS", shutdown272Row(t, stdout, "PROCESS_ID")[shutdown272StatusColumn])
	require.Contains(t, busy, shutdown272Taint+",upgrading")
	require.Contains(t, idle, shutdown272Taint)
	require.Contains(t, manual, shutdown272Taint+"-manual")
	require.Equal(t, "HEALTHY", manual[shutdown272StatusColumn], manual[0])
	require.Equal(t, "HEALTHY", clean[shutdown272StatusColumn], clean[0])
	require.NotContains(t, manual, "SHUTTING_DOWN")
	require.NotContains(t, clean, "SHUTTING_DOWN")

	require.Equal(t, "SHUTTING_DOWN", busy[shutdown272StatusColumn], busy[0])
	require.Equal(t, "SHUTTING_DOWN", idle[shutdown272StatusColumn], idle[0])
}

func TestQC272ShutdownCLIStillReportsDeadWorker(t *testing.T) {
	fleet := newFleetFake(t,
		fleetWorker{ProcessID: "died-draining", Status: "DEAD", Taints: []string{shutdown272Taint}},
		fleetWorker{ProcessID: "live-draining", Taints: []string{shutdown272Taint}},
	)
	code, stdout, stderr := runFleetCLI(t, fleet, "", "workers", "list", "--all")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	dead := shutdown272Row(t, stdout, "died-draining")
	live := shutdown272Row(t, stdout, "live-draining")
	require.Equal(t, "DEAD", dead[shutdown272StatusColumn], dead[0])
	require.Equal(t, "SHUTTING_DOWN", live[shutdown272StatusColumn], live[0])
	require.Contains(t, strings.Join(dead, " "), shutdown272Taint)
	require.Contains(t, strings.Join(live, " "), shutdown272Taint)

	code, stdout, stderr = runFleetCLI(t, fleet, "", "workers", "list", "--all", "--json")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	var snapshot struct {
		Workers []struct {
			ProcessID string   `json:"process_id"`
			Status    string   `json:"status"`
			Taints    []string `json:"taints"`
		} `json:"workers"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &snapshot))
	statuses := make(map[string]string, len(snapshot.Workers))
	for _, worker := range snapshot.Workers {
		statuses[worker.ProcessID] = worker.Status
	}
	require.Equal(t, "DEAD", statuses["died-draining"])
	require.Equal(t, "HEALTHY", statuses["live-draining"])
}

func TestSlice272WorkersListJSONPreservesWireStatus(t *testing.T) {
	fleet := shutdown272Fleet(t)
	code, stdout, stderr := runFleetCLI(t, fleet, "", "workers", "list", "--json")
	require.Equal(t, cli.ExitSuccess, code, stderr)
	var snapshot struct {
		Workers []struct {
			ProcessID string   `json:"process_id"`
			Status    string   `json:"status"`
			Taints    []string `json:"taints"`
		} `json:"workers"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &snapshot))
	require.Len(t, snapshot.Workers, 4)
	indexed := make(map[string][]string, len(snapshot.Workers))
	for _, worker := range snapshot.Workers {
		require.Equal(t, "HEALTHY", worker.Status, worker.ProcessID)
		indexed[worker.ProcessID] = worker.Taints
	}
	require.Equal(t, map[string][]string{
		"shutdown-busy":      {shutdown272Taint, "upgrading"},
		"shutdown-idle":      {shutdown272Taint},
		"manual-maintenance": {shutdown272Taint + "-manual"},
		"clean-worker":       {},
	}, indexed)
}

func shutdown272Fleet(t *testing.T) *fleetFake {
	t.Helper()
	return newFleetFake(t,
		fleetWorker{ProcessID: "shutdown-busy", Taints: []string{shutdown272Taint, "upgrading"}, ActiveSlots: 1},
		fleetWorker{ProcessID: "shutdown-idle", Taints: []string{shutdown272Taint}},
		fleetWorker{ProcessID: "manual-maintenance", Taints: []string{shutdown272Taint + "-manual"}},
		fleetWorker{ProcessID: "clean-worker"},
	)
}

func shutdown272Row(t *testing.T, output, process string) []string {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == process {
			require.Greater(t, len(fields), shutdown272StatusColumn, "workers list row has no STATUS field: %s", line)
			return fields
		}
	}
	t.Fatalf("workers list omitted %q:\n%s", process, output)
	return nil
}
