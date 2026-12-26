//go:build formal

package specgen_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/specgen"
	"github.com/lonegunmanb/sofa/nib/tlcrunner"
)

func TestFormalWorkerDraining_NegativeControlReserveWhileDraining(t *testing.T) {
	root, model, cfg := stage16RenderWorkerModel(t)
	mutant := stage16MutateWorkerAction(t, model, "OnBeginReserve", `state.active_count + 1`, func(branch string) string {
		guard := regexp.MustCompile(`~\(state\.draining\)|~state\.draining|\(state\.draining = FALSE\)`)
		require.Len(t, guard.FindAllString(branch, -1), 1, "reservation acceptance guard")
		return guard.ReplaceAllString(branch, "TRUE")
	})
	result := stage16RunWorkerModel(t, root, mutant, cfg)
	stage16RequireWorkerViolation(t, cfg, result, "Inv_NoNewReserveWhileDraining", "OnBeginReserve")
}

func TestFormalWorkerDraining_NegativeControlShutdownAbortsRunningSlot(t *testing.T) {
	root, model, cfg := stage16RenderWorkerModel(t)
	mutant := stage16MutateWorkerAction(t, model, "OnBeginShutdown", "!.draining = TRUE", func(branch string) string {
		const stateWrite = `state' = CanonicalizeState([state EXCEPT `
		const abortRunning = `!.slot_aborted = [k \in Keys |-> IF state.slot_phase[k] = 2 THEN TRUE ELSE state.slot_aborted[k]], `
		require.Equal(t, 1, strings.Count(branch, stateWrite))
		require.NotContains(t, branch, "!.slot_aborted =")
		return strings.Replace(branch, stateWrite, stateWrite+abortRunning, 1)
	})
	result := stage16RunWorkerModel(t, root, mutant, cfg)
	stage16RequireWorkerViolation(t, cfg, result, "Inv_DrainingPreservesRunningForPause", "OnBeginShutdown")
}

// TestFormalWorkerDraining_DrainWithReservationWitness proves the positive
// shutdown interleaving: a worker may enter drain while a slot is RESERVING,
// and that preserved reservation may subsequently commit or roll back without
// violating any declared invariant.
func TestFormalWorkerDraining_DrainWithReservationWitness(t *testing.T) {
	t.Parallel()
	root, model, cfg := stage16RenderWorkerModel(t)
	t.Run("commit_after_drain_with_reserving_slot", func(t *testing.T) {
		t.Parallel()
		const (
			invariant = "Inv_WitnessDrainCommit"
			expr      = `~(state.draining /\ (\E k \in Keys : state.slot_phase[k] = 2 /\ state.drain_entry_active[k]))`
		)
		moduleEnd := strings.LastIndex(model, "\n====")
		require.NotEqual(t, -1, moduleEnd, "rendered model must close with ====")
		witnessModel := model[:moduleEnd] + "\n" + invariant + " == " + expr + "\n" + model[moduleEnd:]
		witnessCfg := append(append([]byte(nil), cfg...), []byte("  "+invariant+"\n")...)
		result := stage16RunWorkerModel(t, root, witnessModel, witnessCfg)
		output := result.Stdout + result.Stderr
		require.NotZero(t, result.ExitCode, "TLC never reached commit witness")
		require.Contains(t, output, "Invariant "+invariant+" is violated")
		require.Regexp(t, `(?m)^State [0-9]+: <OnBeginReserve `, output, "witness must reserve before shutdown")
		require.Regexp(t, `(?m)^State [0-9]+: <OnBeginShutdown `, output, "witness must enter drain with a reservation")
		require.Regexp(t, `(?m)^State [0-9]+: <OnCommitLaunch `, output, "witness must finish with OnCommitLaunch")
		require.Regexp(t, `draining \|-> TRUE`, output)
		require.Regexp(t, `slot_phase \|-> \[[^\]]*?a[12] \|-> 1`, output, "reservation must stay RESERVING when drain begins")
		require.Regexp(t, `drain_entry_active \|-> \[[^\]]*?a[12] \|-> TRUE`, output, "drain must snapshot the pre-existing reservation")
	})
	t.Run("rollback_after_drain_with_reserving_slot", func(t *testing.T) {
		t.Parallel()
		const invariant = "Inv_WitnessDrainRollback"
		witnessModel := stage16AddRollbackWitnessMonitor(t, model)
		moduleEnd := strings.LastIndex(witnessModel, "\n====")
		require.NotEqual(t, -1, moduleEnd, "rendered model must close with ====")
		witnessModel = witnessModel[:moduleEnd] + "\n" + invariant + ` == witness # "rolled"` + "\n" + witnessModel[moduleEnd:]
		witnessCfg := append(append([]byte(nil), cfg...), []byte("  "+invariant+"\n")...)
		result := stage16RunWorkerModel(t, root, witnessModel, witnessCfg)
		output := result.Stdout + result.Stderr
		require.NotZero(t, result.ExitCode, "TLC never reached rollback witness")
		_, trace, violated := strings.Cut(output, "Invariant "+invariant+" is violated.")
		require.True(t, violated, "TLC did not report %s:\n%s", invariant, output)
		states := stage16TLCStateHeader.FindAllStringSubmatchIndex(trace, -1)
		require.GreaterOrEqual(t, len(states), 4, "rollback witness trace too short:\n%s", trace)
		actions := make([]string, len(states))
		for i, state := range states {
			actions[i] = trace[state[2]:state[3]]
		}
		reserveAt := slices.Index(actions, "OnBeginReserve")
		shutdownAt := slices.Index(actions, "OnBeginShutdown")
		rollbackAt := slices.Index(actions, "OnRollbackReserve")
		require.NotEqual(t, -1, reserveAt, "witness trace: %v", actions)
		require.NotEqual(t, -1, shutdownAt, "witness trace: %v", actions)
		require.NotEqual(t, -1, rollbackAt, "witness trace: %v", actions)
		require.Less(t, reserveAt, shutdownAt)
		require.Less(t, shutdownAt, rollbackAt)
		require.Equal(t, "WitnessMonitor", actions[len(actions)-1], "witness trace: %v", actions)
		shutdownState := trace[states[shutdownAt][1]:states[shutdownAt+1][0]]
		require.Regexp(t, `draining \|-> TRUE`, shutdownState)
		require.Regexp(t, `slot_phase \|-> \[[^\]]*?a[12] \|-> 1`, shutdownState, "reservation must stay RESERVING when drain begins")
		require.Regexp(t, `drain_entry_active \|-> \[[^\]]*?a[12] \|-> TRUE`, shutdownState, "drain must snapshot the pre-existing reservation")
		finalState := trace[states[len(states)-1][1]:]
		require.Regexp(t, `slot_phase \|-> \[[^\]]*?a1 \|-> 0, a2 \|-> 0`, finalState)
		require.Regexp(t, `drain_entry_active \|-> \[[^\]]*?a1 \|-> FALSE, a2 \|-> FALSE`, finalState, "rollback must clear drain-entry metadata")
		require.Regexp(t, `drain_explicit_abort \|-> \[[^\]]*?a1 \|-> FALSE, a2 \|-> FALSE`, finalState, "rollback must clear explicit-abort metadata")
	})
}

// stage16AddRollbackWitnessMonitor adds a bounded witness monitor to the
// rendered model. Clearing drain-entry metadata on rollback means a state
// predicate can no longer detect the transition, so the witness records
// "witness_none" -> reserved key -> "rolled".
func stage16AddRollbackWitnessMonitor(t *testing.T, model string) string {
	t.Helper()
	const (
		varsBefore           = "VARIABLES state, outbox, network, reminders, probes\n"
		varsAfter            = "VARIABLES state, outbox, network, reminders, probes, witness\n"
		varsTupleBefore      = "vars == <<state, outbox, network, reminders, probes>>\n"
		varsTupleAfter       = "vars == <<state, outbox, network, reminders, probes, witness>>\n"
		initBefore           = "  /\\ probes = {}\n\nCanonicalizeState"
		initAfter            = "  /\\ probes = {}\n  /\\ witness = \"witness_none\"\n\nCanonicalizeState"
		actionNetwork        = "     /\\ UNCHANGED network\n"
		actionNetworkWitness = "     /\\ UNCHANGED network\n     /\\ UNCHANGED witness\n"
		helperProbes         = "  /\\ UNCHANGED probes\n"
		helperProbesWitness  = "  /\\ UNCHANGED probes\n  /\\ UNCHANGED witness\n"
		nextRetry            = "  \\/ RetryHeadOutbox\n"
		nextRetryMonitor     = "  \\/ RetryHeadOutbox\n  \\/ WitnessMonitor\n"
		nextHeader           = "\nNext ==\n"
		monitor              = `WitnessMonitor ==
  /\ ( \/ (witness = "witness_none" /\ state.draining /\ (\E k \in Keys : state.slot_phase[k] = 1 /\ state.drain_entry_active[k] /\ witness' = k))
        \/ (witness \in Keys /\ state.draining /\ state.slot_phase[witness] = 0 /\ ~state.drain_entry_active[witness] /\ witness' = "rolled")
        \/ (witness' = witness) )
  /\ UNCHANGED state
  /\ UNCHANGED outbox
  /\ UNCHANGED network
  /\ UNCHANGED reminders
  /\ UNCHANGED probes
`
	)
	stateWrites := strings.Count(model, "state' = CanonicalizeState")
	require.Positive(t, stateWrites)
	require.Equal(t, stateWrites, strings.Count(model, actionNetwork), "every generated action branch must leave network unchanged")
	require.Equal(t, 1, strings.Count(model, varsBefore))
	require.Equal(t, 1, strings.Count(model, varsTupleBefore))
	require.Equal(t, 1, strings.Count(model, initBefore))
	require.Equal(t, 3, strings.Count(model, helperProbes), "three network helper actions must leave probes unchanged")
	require.Equal(t, 1, strings.Count(model, nextRetry))
	require.Equal(t, 1, strings.Count(model, nextHeader))
	model = strings.Replace(model, varsBefore, varsAfter, 1)
	model = strings.Replace(model, varsTupleBefore, varsTupleAfter, 1)
	model = strings.Replace(model, initBefore, initAfter, 1)
	model = strings.ReplaceAll(model, actionNetwork, actionNetworkWitness)
	model = strings.ReplaceAll(model, helperProbes, helperProbesWitness)
	model = strings.Replace(model, nextRetry, nextRetryMonitor, 1)
	model = strings.Replace(model, nextHeader, "\n"+monitor+nextHeader, 1)
	return model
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

func stage16RunWorkerModel(t *testing.T, root, model string, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	tlaPath, cfgPath := filepath.Join(dir, "TaskWorker.tla"), filepath.Join(dir, "TaskWorker.cfg")
	require.NoError(t, os.WriteFile(tlaPath, []byte(model), 0o600))
	require.NoError(t, os.WriteFile(cfgPath, cfg, 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), workerStateFormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{Name: "TaskWorker", Dir: dir})
	require.NoError(t, err)
	require.Positive(t, result.DistinctStates, "TLC did not explore the model:\n%s%s", result.Stdout, result.Stderr)
	return result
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
