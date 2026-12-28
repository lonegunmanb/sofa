//go:build formal

package tla

import (
	"os"
	"strings"
	"testing"
)

const (
	issue191ReadyNodeDispatch = "Live_ReadyNodeDispatch"
	issue191DropAction        = "DropInitialDispatch"
)

// The production model must check liveness after DropInitialDispatch while the
// run remains eligible, w1 stays SUCCEEDED, and w2 stays PENDING. The mutant
// disables only the reminder's fresh w2 dispatch. It retains the loss transition,
// reminder fairness, invariant checks, and liveness obligation.
func TestFormal_Issue191DroppedInitialDispatchNegativeControl(t *testing.T) {
	t.Parallel()
	root, model, cfg := renderIssue165RunInterventionGit(t)
	mutant := issue191OmitReadyDispatch(t, model)

	// PENDING_IMPL: model DropInitialDispatch and enable Live_ReadyNodeDispatch in TLC.
	if os.Getenv("SOFA_TEST_ISSUE191") != "1" {
		t.Skip("pending implementation in next worker")
	}
	for _, name := range []string{issue191DropAction, issue191ReadyNodeDispatch} {
		if !strings.Contains(string(model), "\n"+name+" ==") {
			t.Fatalf("generated %s must define %s", issue165ModelName, name)
		}
	}
	cfg = issue165SingleTemporalCfg(t, cfg, issue191ReadyNodeDispatch)
	requireStage13Prereqs(t)
	baseline := runStage13TLC(t, root, issue165ModelName, model, cfg)
	if baseline.ExitCode != 0 || !strings.Contains(baseline.Stdout+baseline.Stderr, "No error has been found") {
		t.Fatalf("unmutated model did not satisfy %s (exit %d):\n%s%s", issue191ReadyNodeDispatch, baseline.ExitCode, baseline.Stdout, baseline.Stderr)
	}
	result := runStage13TLC(t, root, issue165ModelName, mutant, cfg)
	trace := assertStage13Violated(t, result, "Temporal properties were violated")
	assertStage13TraceContains(t, trace, ": <"+issue191DropAction)
	if !strings.Contains(trace, "Stuttering") && !strings.Contains(trace, "Back to state") {
		t.Fatalf("missing infinite starvation suffix in TLC trace:\n%s", trace)
	}
}

// Suppress fresh w2 admission while retaining the accepted-resume path.
func issue191OmitReadyDispatch(t *testing.T, model []byte) []byte {
	t.Helper()
	const w2Status = `!.node_status = [state.node_status EXCEPT !["w2"] = `
	return mutateIssue165Action(t, model, "Reconcile", func(body string) string {
		return mutateIssue165Guards(body, func(guards, update string) string {
			startsW2 := strings.Contains(update, w2Status+`"RUNNING"]`) ||
				strings.Contains(update, w2Status+`"QUEUED_SLOT"]`)
			if startsW2 && !strings.Contains(update, `!.resume_state = `) {
				return guards + `/\ FALSE` + "\n     "
			}
			return guards
		})
	})
}
