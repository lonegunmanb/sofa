//go:build formal

package specgen_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/tlcrunner"
	"github.com/stretchr/testify/require"
)

func TestFormalRegistryShutdown_NegativeControls(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	require.NoError(t, err)
	tla, cfg := renderProcessRegistryFormalModel(t, root)
	model := string(tla)
	hasShutdown := strings.Contains(model, "worker_shutting_down :")
	taintProjection := "worker_shutting_down"
	if !hasShutdown {
		// Exercise mutation construction against the existing model too. The
		// old model has only the generic taint bit and cannot check these faults.
		taintProjection = "worker_tainted"
	}
	for _, tc := range []struct {
		action, badStatus, guard, invariant string
	}{
		{action: "MutantArchiveBusyWorker", badStatus: "NONE",
			guard:     `(state.worker_slots[w] > 0 \/ HasLiveShutdownClaim(w))`,
			invariant: "Inv_NoLiveLeaseOnArchivedWorker"},
		{action: "MutantMarkIdleShutdownDead", badStatus: "DEAD",
			guard:     `(state.worker_slots[w] = 0 /\ ~HasLiveShutdownClaim(w))`,
			invariant: "Inv_ShutdownIdleNeverDead"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			mutant := injectShutdownMutation(t, model, tc.action, tc.badStatus, tc.guard, taintProjection)
			require.True(t, hasShutdown, "shutdown projection is missing from StateSet")
			require.Contains(t, model, tc.invariant+" ==")
			require.Contains(t, strings.Fields(string(cfg)), tc.invariant, "the real invariant must be enabled in TLC")
			result := runProcessRegistryFormalModel(t, root, []byte(mutant), cfg)
			require.NotZero(t, result.ExitCode, "TLC accepted %s", tc.action)
			output := result.Stdout + result.Stderr
			require.Contains(t, output, "Invariant "+tc.invariant+" is violated")
			require.Regexp(t, `(?m)^State [0-9]+: <`+regexp.QuoteMeta(tc.action)+`(?: |>)`, output,
				"the counterexample must include a step taken by the injected action")
		})
	}
}

// Add only the faulty transition to Next. Init, real transitions, and the
// invariant definitions and configuration all come from the production spec.
// The faulty step must be reached from a real registration/claim/taint path.
func injectShutdownMutation(t *testing.T, model, action, status, guard, taintProjection string) string {
	t.Helper()
	const nextHeader = "\nNext ==\n"
	require.Contains(t, model, "\nSpec == Init")
	require.Contains(t, model, taintProjection+" :")
	require.Contains(t, model, "claim_held :")
	require.Contains(t, model, "claim_worker :")
	require.Contains(t, model, "worker_slots :")
	require.NotContains(t, model, action+" ==")
	fault := fmt.Sprintf(`
HasLiveShutdownClaim(w) ==
  \E key \in LeaseKeys : state.claim_held[key] /\ state.claim_worker[key] = w

%s ==
  \E w \in Workers :
    /\ state.%s[w]
    /\ state.worker_status[w] \in {"HEALTHY", "SUSPECT"}
    /\ %s
    /\ state' = [state EXCEPT
        !.worker_status[w] = %q,
        !.worker_slots[w] = 0,
        !.ready_workers = @ \ {w},
        !.suspect_workers = @ \ {w}]
    /\ UNCHANGED <<outbox, network, reminders, probes>>
`, action, taintProjection, guard, status)
	replacement := fault + nextHeader + `  \/ ` + action + "\n"
	return replaceProcessRegistryText(t, model, nextHeader, replacement, 1)
}

// Disable only the eligibility guard. The real retirement still clears the
// live shutdown bit, releases leases and resets slots in the same step.
func TestFormalRegistryShutdown_NegativeControlFailedProbeGuard(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	require.NoError(t, err)
	tla, cfg := renderProcessRegistryFormalModel(t, root)
	const guard = `(~(state.worker_shutting_down[proj_worker_id]) \/ (state.worker_slots[proj_worker_id] > 0))`
	model := string(tla)
	before, probe, found := strings.Cut(model, "\nReportProbeResults ==\n")
	require.True(t, found)
	probe, after, found := strings.Cut(probe, "\n\n")
	require.True(t, found)
	require.Contains(t, probe, guard)
	mutant := before + "\nReportProbeResults ==\n" + strings.ReplaceAll(probe, guard, "TRUE") + "\n\n" + after
	result := runProcessRegistryFormalModel(t, root, []byte(mutant), cfg)
	require.NotZero(t, result.ExitCode, "TLC accepted idle shutdown retirement")
	output := result.Stdout + result.Stderr
	require.Contains(t, output, "Invariant Inv_ShutdownIdleNeverDead is violated")
	require.Regexp(t, `(?m)^State [0-9]+: <RegisterProcess `, output)
	require.Regexp(t, `(?m)^State [0-9]+: <UpdateTaints `, output)
	require.Regexp(t, `(?m)^State [0-9]+: <ReportProbeResults `, output)
	steps := regexp.MustCompile(`(?m)^State [0-9]+: `).Split(output, -1)
	require.GreaterOrEqual(t, len(steps), 3)
	prev, last := steps[len(steps)-2], steps[len(steps)-1]
	require.True(t, strings.HasPrefix(last, "<ReportProbeResults "), last)
	require.Contains(t, last, "idle_shutdown_retired |-> TRUE")
	// Either worker can be first in the breadth-first counterexample.
	dead := regexp.MustCompile(`worker_status \|-> \[[^\]]*?(w[12]) \|-> "DEAD"`).FindStringSubmatch(last)
	require.Len(t, dead, 2, last)
	for field, value := range map[string]string{
		"worker_status": `"SUSPECT"`, "worker_shutting_down": "TRUE", "worker_slots": "0",
	} {
		require.Regexp(t, field+` \|-> \[[^\]]*?`+dead[1]+` \|-> `+value, prev)
	}
}

func TestFormalRegistryShutdown_NegativeControlPrerequisiteErrors(t *testing.T) {
	// Exercise the same fatal path as the mutation tests. A skipped child
	// exits successfully and must fail this regression.
	const rootEnv = "NIB_TEST_SHUTDOWN_TLC_ROOT"
	if root := os.Getenv(rootEnv); root != "" {
		runProcessRegistryFormalModel(t, root, nil, nil)
		return
	}
	binary, err := os.Executable()
	require.NoError(t, err)
	root := t.TempDir()
	t.Setenv(rootEnv, root)
	t.Setenv(tlcrunner.RuntimeEnv, "java")
	t.Setenv("TLA2TOOLS_JAR", "")
	t.Setenv("PATH", t.TempDir())
	requireFailure := func(message string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestFormalRegistryShutdown_NegativeControlPrerequisiteErrors$")
		output, err := cmd.CombinedOutput()
		require.Error(t, err)
		require.Contains(t, string(output), "TLC runner for ProcessRegistry:")
		require.Contains(t, string(output), message)
	}
	requireFailure("scripts/fetch-tla2tools")
	jar := filepath.Join(root, tlcrunner.JarRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(jar), 0o700))
	require.NoError(t, os.WriteFile(jar, nil, 0o600))
	requireFailure("none of java is available on PATH")
}
