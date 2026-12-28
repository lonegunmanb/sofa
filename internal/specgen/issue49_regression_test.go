package specgen_test

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
)

// renderActorModule regenerates the single-actor TLA+ module for one shipped
// contract. Reading repository-root-relative contract paths instead of a copy
// keeps these regressions pinned to the bytes the generator writes to
// verification/tla/generated.
func renderActorModule(t *testing.T, specPath string) string {
	t.Helper()
	ir, issues, err := specgen.Check(filepath.Join("..", "..", specPath))
	if err != nil {
		t.Fatalf("specgen.Check(%s): %v", specPath, err)
	}
	if len(issues) != 0 {
		t.Fatalf("%s must be finding-free, got %v", specPath, issues)
	}
	module, _, err := specgen.GenerateTLA(ir)
	if err != nil {
		t.Fatalf("GenerateTLA(%s): %v", specPath, err)
	}
	return string(module)
}

var (
	sfArgVarPattern = regexp.MustCompile(`(sf_[a-z0-9_]+?)_arg\d*`)
	sfIdlePCPattern = regexp.MustCompile(`(sf_[a-z0-9_]+?)_pc' = "IDLE"`)
)

// TestGenTLA_IdleStageZeroTransitionResetsStageZeroArgs pins issue #49's first
// Merge.tla state-space multiplier: a SingleFlight chain that returns to IDLE
// used to keep its Stage-0 argument variables at their previous values, so every
// stale <<arg1, arg2>> pair stayed live and multiplied the reachable state graph.
// A transition back to IDLE must reset every argument to its initial "none".
func TestGenTLA_IdleStageZeroTransitionResetsStageZeroArgs(t *testing.T) {
	module := renderActorModule(t, "contracts/actors/merge_spec.go")

	argsByAction := make(map[string]map[string]struct{})
	for _, match := range sfArgVarPattern.FindAllStringSubmatch(module, -1) {
		id := match[1]
		if argsByAction[id] == nil {
			argsByAction[id] = make(map[string]struct{})
		}
		argsByAction[id][match[0]] = struct{}{}
	}
	if len(argsByAction) == 0 {
		t.Fatalf("Merge.tla is expected to model SingleFlight chains:\n%s", module)
	}

	idleBranches := 0
	// A branch is one `  \/ ` disjunct; a blank line starts the next operator, so
	// the block must stop there or it would swallow the following operator's
	// own UNCHANGED conjuncts.
	for _, block := range strings.Split(module, "\n  \\/ ") {
		if end := strings.Index(block, "\n\n"); end >= 0 {
			block = block[:end]
		}
		match := sfIdlePCPattern.FindStringSubmatch(block)
		if match == nil {
			continue
		}
		idleBranches++
		args := argsByAction[match[1]]
		if len(args) == 0 {
			t.Fatalf("%s returns to IDLE without declared Stage-0 arguments:\n%s", match[1], block)
		}
		for arg := range args {
			if strings.Contains(block, "UNCHANGED "+arg) {
				t.Fatalf("%s returns to IDLE but leaves %s unchanged, so a stale argument stays reachable:\n%s",
					match[1], arg, block)
			}
			if !strings.Contains(block, arg+`' = "none"`) {
				t.Fatalf("%s returns to IDLE without resetting %s to its initial value:\n%s",
					match[1], arg, block)
			}
		}
	}
	if idleBranches == 0 {
		t.Fatalf("no sf_<action>_pc' = \"IDLE\" transition was generated, so this regression cannot be observed:\n%s", module)
	}
}

// TestGenTLA_MaxOutboxDefaultsAndHonoursBound pins the outbox depth knob: an
// uncontracted spec keeps the historical MaxOutbox == 3, and a //tla:bound
// override replaces that literal instead of emitting a second definition SANY
// would reject.
func TestGenTLA_MaxOutboxDefaultsAndHonoursBound(t *testing.T) {
	// The tlaseqops fixture declares no bound, so the frozen default applies.
	def := seqOpsModule(t)
	if !strings.Contains(def, "MaxOutbox == 3") {
		t.Fatalf("an unbound spec must keep the default outbox depth:\n%s", def)
	}

	merge := renderActorModule(t, "contracts/actors/merge_spec.go")
	if !strings.Contains(merge, "MaxOutbox == 1") {
		t.Fatalf("merge_spec.go declares //tla:bound MaxOutbox = 1, so the override must win:\n%s", merge)
	}
	if got := strings.Count(merge, "MaxOutbox =="); got != 1 {
		t.Fatalf("MaxOutbox must be defined exactly once, found %d definitions:\n%s", got, merge)
	}
}

// TestGenTLA_FairnessStaysOffExternalRPCs pins issue #49's liveness root cause
// and the fairness narrowing that followed it. Weak fairness on a single-shot
// inbound RPC makes the drain obligation vacuously true and costs an order of
// magnitude per parameterised action, so only the actor-scheduled families - the
// Stage0/Resume pair of a SingleFlight chain and a reminder-driven action - may
// be declared fair.
func TestGenTLA_FairnessStaysOffExternalRPCs(t *testing.T) {
	registry := renderActorModule(t, "nib/contracts/registry/registry_spec.go")
	if strings.Contains(registry, "sf_") {
		t.Fatalf("ClaimSlot and ReportProbeResults are out-of-turn fenced RPCs, so they must not be\n"+
			"modelled as SingleFlight chains (that leaves the stage unreachable and the\n"+
			"liveness property unsatisfiable):\n%s", registry)
	}
	// LivenessSweep is the one reminder-driven action the actor itself schedules.
	if !strings.Contains(registry, "WF_vars(LivenessSweep)") {
		t.Fatalf("the durable sweep reminder must be fair:\n%s", registry)
	}
	for _, unfair := range []string{
		"WF_vars(RegisterProcess)", "WF_vars(ClaimSlot)", "WF_vars(ReleaseSlot)",
		"WF_vars(ReportProbeResults)", "WF_vars(HeartbeatPing)", "WF_vars(UpdateTaints)",
	} {
		if strings.Contains(registry, unfair) {
			t.Fatalf("%s assumes the outside world always calls in, which makes the liveness property vacuous:\n%s",
				unfair, registry)
		}
	}

	merge := renderActorModule(t, "contracts/actors/merge_spec.go")
	// Every fair action here belongs to a SingleFlight chain.
	for _, match := range regexp.MustCompile(`WF_vars\(([A-Za-z0-9_]+)\)`).FindAllStringSubmatch(merge, -1) {
		name := match[1]
		if strings.HasPrefix(name, "Stage0_") || strings.HasSuffix(name, "_Resume") {
			continue
		}
		t.Fatalf("WF_vars(%s) is attached to a non-SingleFlight action, which assumes an\n"+
			"always-reachable external trigger:\n%s", name, merge)
	}
}

// TestGenerateCompose_DeclaresVariablesBeforeOperators pins the SANY blocker
// issue #49 uncovered in the cluster module: StatusOf reads worker_status and
// ClaimHandshakes reads rpc_inflight, so the VARIABLES block has to precede both.
// The previous layout emitted it after the abbreviation helpers and the module
// failed to parse at all.
func TestGenerateCompose_DeclaresVariablesBeforeOperators(t *testing.T) {
	unit := parseCompose(t, composeFixturePath)
	tla, _, err := specgen.GenerateCompose(unit)
	if err != nil {
		t.Fatalf("GenerateCompose: %v", err)
	}
	module := string(tla)

	if got := strings.Count(module, "\nVARIABLES "); got != 1 {
		t.Fatalf("the module must declare its VARIABLES exactly once, found %d:\n%s", got, module)
	}
	varsAt := strings.Index(module, "\nVARIABLES ")
	// StatusOf(w) uses worker_status and NONE, ClaimHandshakes uses rpc_inflight.
	for _, operator := range []string{`NONE == "none"`, "StatusOf(w) ==", "ClaimHandshakes =="} {
		at := strings.Index(module, operator)
		if at < 0 {
			t.Fatalf("the cluster module lost %q:\n%s", operator, module)
		}
		if varsAt > at {
			t.Fatalf("VARIABLES must be declared before %q, otherwise SANY reports the\n"+
				"referenced variable as an unknown operator:\n%s", operator, module)
		}
	}
}
