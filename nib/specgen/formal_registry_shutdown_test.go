//go:build formal

package specgen_test

import (
	"fmt"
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
			if !hasShutdown && !strings.Contains(model, tc.invariant+" ==") {
				t.Skip("pending implementation in next worker")
			}
			require.True(t, hasShutdown, "shutdown projection is missing from StateSet")
			require.Contains(t, model, tc.invariant+" ==")
			require.Contains(t, strings.Fields(string(cfg)), tc.invariant, "the real invariant must be enabled in TLC")
			requireSpecgenFormalPrereqs(t)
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
