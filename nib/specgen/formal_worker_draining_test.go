//go:build formal

package specgen_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/specgen"
	"github.com/lonegunmanb/sofa/nib/tlcrunner"
)

func TestFormalWorkerDraining_ReserveWhileDraining(t *testing.T) {
	root, model, cfg := stage16RenderWorkerModel(t)
	implemented := strings.Contains(model, "\nOnBeginShutdown ==\n")
	mutant := stage16MutateWorkerAction(t, model, "OnBeginReserve", `state.active_count + 1`, func(branch string) string {
		if !implemented {
			// The legacy model has no draining guard. Check mutation placement
			// with its existing capacity guard in the same accepting branch.
			return strings.Replace(branch, `state.active_count < state.max_concurrency`, `state.active_count < MaxActiveCount`, 1)
		}
		guard := regexp.MustCompile(`~\(state\.draining\)|~state\.draining|\(state\.draining = FALSE\)`)
		require.Len(t, guard.FindAllString(branch, -1), 1, "reservation acceptance guard")
		return guard.ReplaceAllString(branch, "TRUE")
	})
	result := stage16RunWorkerMutant(t, root, mutant, cfg, !implemented)
	if !implemented {
		t.Skip("pending implementation in next worker")
	}
	stage16RequireWorkerViolation(t, cfg, result, "Inv_NoNewReserveWhileDraining", "OnBeginReserve")
}

func TestFormalWorkerDraining_ShutdownAbortsRunningSlot(t *testing.T) {
	root, model, cfg := stage16RenderWorkerModel(t)
	implemented := strings.Contains(model, "\nOnBeginShutdown ==\n")
	action, write := "OnBeginShutdown", "!.draining = TRUE"
	if !implemented {
		// Exercise the insertion against the legacy running transition while
		// the actual shutdown action and its invariant are still absent.
		action, write = "OnCommitLaunch", "ClampMaxSlotPhase(2)"
	}
	mutant := stage16MutateWorkerAction(t, model, action, write, func(branch string) string {
		const stateWrite = `state' = CanonicalizeState([state EXCEPT `
		const abortRunning = `!.slot_aborted = [k \in Keys |-> IF state.slot_phase[k] = 2 THEN TRUE ELSE state.slot_aborted[k]], `
		require.Equal(t, 1, strings.Count(branch, stateWrite))
		require.NotContains(t, branch, "!.slot_aborted =")
		return strings.Replace(branch, stateWrite, stateWrite+abortRunning, 1)
	})
	result := stage16RunWorkerMutant(t, root, mutant, cfg, !implemented)
	if !implemented {
		t.Skip("pending implementation in next worker")
	}
	stage16RequireWorkerViolation(t, cfg, result, "Inv_DrainingPreservesRunningForPause", "OnBeginShutdown")
}

func stage16RenderWorkerModel(t *testing.T) (root, model string, cfg []byte) {
	t.Helper()
	root, err := tlcrunner.FindRepoRoot()
	require.NoError(t, err)
	ir, issues, err := specgen.Check(filepath.Join(root, "nib", "contracts", "workerstate"))
	require.NoError(t, err)
	require.Empty(t, issues)
	tla, cfg, err := specgen.GenerateTLA(ir)
	require.NoError(t, err)
	return root, string(tla), cfg
}

// Edit the state-changing branch only. Init, the other actions and the TLC
// config come from the real spec. In particular, a stuttering rejection branch
// must never be the only branch changed by a reserve mutation.
func stage16MutateWorkerAction(t *testing.T, model, action, marker string, mutate func(string) string) string {
	t.Helper()
	header := "\n" + action + " ==\n"
	before, rest, found := strings.Cut(model, header)
	require.True(t, found, "action %s missing", action)
	body, after, found := strings.Cut(rest, "\n\n")
	require.True(t, found, "action %s must have a trailing separator", action)
	const disjunct = "\n  \\/ "
	branches := strings.Split(body, disjunct)
	require.Equal(t, 1, strings.Count(body, marker), "expected one changing branch in %s", action)
	for index, branch := range branches {
		if strings.Contains(branch, marker) {
			branches[index] = mutate(branch)
			require.NotEqual(t, branch, branches[index], "mutation must change %s", action)
		}
	}
	return before + header + strings.Join(branches, disjunct) + "\n\n" + after
}

func stage16RunWorkerMutant(t *testing.T, root, model string, cfg []byte, pending bool) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath, cfgPath := filepath.Join(dir, "TaskWorker.tla"), filepath.Join(dir, "TaskWorker.cfg")
	require.NoError(t, os.WriteFile(tlaPath, []byte(model), 0o600))
	require.NoError(t, os.WriteFile(cfgPath, cfg, 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), workerStateFormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{Name: "TaskWorker", Dir: dir})
	if pending && os.IsNotExist(checkStage16TLCJar(root)) {
		t.Logf("TLC fixture written, runner reports %v", err)
		return result
	}
	require.NoError(t, err)
	require.Positive(t, result.DistinctStates, "TLC did not explore the mutant:\n%s%s", result.Stdout, result.Stderr)
	return result
}

func checkStage16TLCJar(root string) error {
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(tlcrunner.JarRelPath)))
	return err
}

func stage16RequireWorkerViolation(t *testing.T, cfg []byte, result tlcrunner.Result, invariant, mutatedAction string) {
	t.Helper()
	require.Contains(t, strings.Fields(string(cfg)), invariant, "the production TLC config must check this invariant")
	require.NotZero(t, result.ExitCode, "TLC accepted the mutant")
	output := result.Stdout + result.Stderr
	_, trace, violated := strings.Cut(output, "Invariant "+invariant+" is violated.")
	require.True(t, violated, "TLC did not report %s:\n%s", invariant, output)
	require.NoError(t, stage16CheckWorkerWitness(trace, mutatedAction), "%s", output)
}

var stage16TLCStateHeader = regexp.MustCompile(`(?m)^State [0-9]+:[ \t]*<?([[:alnum:]_]+)[^\r\n]*`)

func stage16CheckWorkerWitness(trace, mutatedAction string) error {
	states := stage16TLCStateHeader.FindAllStringSubmatchIndex(trace, -1)
	if len(states) < 2 {
		return fmt.Errorf("TLC trace needs a predecessor and violating state for %s", mutatedAction)
	}
	prev, last := states[len(states)-2], states[len(states)-1]
	if action := trace[last[2]:last[3]]; action != mutatedAction {
		return fmt.Errorf("final TLC action is %s, want %s", action, mutatedAction)
	}
	before, after := trace[prev[1]:last[0]], trace[last[1]:]
	if stage16WorkerWitnessChanged(mutatedAction, before, after) {
		return nil
	}
	return fmt.Errorf("%s did not make the expected drain state change", mutatedAction)
}

var (
	stage16DrainingField  = regexp.MustCompile(`\bdraining\s*\|->\s*(TRUE|FALSE)\b`)
	stage16SlotPhaseField = regexp.MustCompile(`\bslot_phase\s*\|->\s*\[([^\]]*)\]`)
	stage16SlotAbortField = regexp.MustCompile(`\bslot_aborted\s*\|->\s*\[([^\]]*)\]`)
	stage16SlotEntry      = regexp.MustCompile(`([[:alnum:]_]+)\s*\|->\s*([[:alnum:]_]+)`)
)

func stage16WorkerWitnessChanged(action, before, after string) bool {
	preDrain, postDrain := stage16DrainingField.FindStringSubmatch(before), stage16DrainingField.FindStringSubmatch(after)
	if len(preDrain) == 0 || len(postDrain) == 0 || postDrain[1] != "TRUE" {
		return false
	}
	prePhase, postPhase := stage16WorkerSlots(stage16SlotPhaseField, before), stage16WorkerSlots(stage16SlotPhaseField, after)
	switch action {
	case "OnBeginReserve":
		if preDrain[1] == "TRUE" {
			for slot, phase := range prePhase {
				if phase == "0" && postPhase[slot] == "1" {
					return true
				}
			}
		}
	case "OnBeginShutdown":
		if preDrain[1] == "FALSE" {
			preAbort, postAbort := stage16WorkerSlots(stage16SlotAbortField, before), stage16WorkerSlots(stage16SlotAbortField, after)
			for slot, phase := range prePhase {
				if phase == "2" && postPhase[slot] == "2" && preAbort[slot] == "FALSE" && postAbort[slot] == "TRUE" {
					return true
				}
			}
		}
	}
	return false
}

func stage16WorkerSlots(field *regexp.Regexp, state string) map[string]string {
	values := make(map[string]string)
	if match := field.FindStringSubmatch(state); len(match) != 0 {
		for _, slot := range stage16SlotEntry.FindAllStringSubmatch(match[1], -1) {
			values[slot[1]] = slot[2]
		}
	}
	return values
}

func TestFormalWorkerDraining_TraceWitness(t *testing.T) {
	t.Parallel()
	const (
		initialized = `State 1: <OnInit line 53, col 6 to line 59, col 25 of module TaskWorker>
/\ state = [draining |-> FALSE, slot_phase |-> [a1 |-> 0, a2 |-> 0], slot_aborted |-> [a1 |-> FALSE, a2 |-> FALSE]]
`
		reserving = `State 2: <OnBeginReserve line 91, col 6 to line 96, col 25 of module TaskWorker>
/\ state = [draining |-> FALSE, slot_phase |-> [a1 |-> 1, a2 |-> 0], slot_aborted |-> [a1 |-> FALSE, a2 |-> FALSE]]
`
		running = `State 3: <OnCommitLaunch line 116, col 6 to line 121, col 25 of module TaskWorker>
/\ state = [draining |-> FALSE, slot_phase |-> [a1 |-> 2, a2 |-> 0], slot_aborted |-> [a1 |-> FALSE, a2 |-> FALSE]]
`
		transition = "State %d: <%s line 90, col 6 to line 96, col 25 of module TaskWorker>\n" +
			`/\ state = [draining |-> TRUE, slot_phase |-> [a1 |-> %d, a2 |-> 0], slot_aborted |-> [a1 |-> %s, a2 |-> %s]]` + "\n"
		reserve  = "OnBeginReserve"
		shutdown = "OnBeginShutdown"
	)
	emptyDrain := fmt.Sprintf(transition, 2, shutdown, 0, "FALSE", "FALSE")
	runningDrain := fmt.Sprintf(transition, 4, shutdown, 2, "FALSE", "FALSE")
	for _, tc := range []struct {
		name, action, trace string
		wantError           string
	}{
		{"reservation added after shutdown", reserve, initialized + emptyDrain + fmt.Sprintf(transition, 3, reserve, 1, "FALSE", "FALSE"), ""},
		{"reserve only before shutdown", reserve, initialized + reserving + fmt.Sprintf(transition, 3, shutdown, 1, "FALSE", "FALSE"), "final TLC action"},
		{"no slot reserved by final action", reserve, initialized + emptyDrain + fmt.Sprintf(transition, 3, reserve, 0, "FALSE", "FALSE"), "expected drain state change"},
		{"shutdown aborts a running slot", shutdown, initialized + reserving + running + fmt.Sprintf(transition, 4, shutdown, 2, "TRUE", "FALSE"), ""},
		{"explicit abort after shutdown", shutdown, initialized + reserving + running + runningDrain + fmt.Sprintf(transition, 5, "OnRequestAbort", 2, "TRUE", "FALSE"), "final TLC action"},
		{"shutdown aborts a different slot", shutdown, initialized + reserving + running + fmt.Sprintf(transition, 4, shutdown, 2, "FALSE", "TRUE"), "expected drain state change"},
		{"running slot was already aborted", shutdown, initialized + reserving + strings.Replace(running, "slot_aborted |-> [a1 |-> FALSE", "slot_aborted |-> [a1 |-> TRUE", 1) + fmt.Sprintf(transition, 4, shutdown, 2, "TRUE", "FALSE"), "expected drain state change"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := stage16CheckWorkerWitness(tc.trace, tc.action)
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}
