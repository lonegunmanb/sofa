//go:build formal

package specgen_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/nib/specgen"
	"github.com/lonegunmanb/sofa/nib/tlcrunner"
	"github.com/stretchr/testify/require"
)

type depgateNegativeControl struct {
	name, invariant                   string
	anchor, exclude, old, replacement string
	before, after                     []string
}

func TestFormalDependencyGateNegativeControls(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	require.NoError(t, err)
	specFile := filepath.Join(root, "nib", "contracts", "depgate", "dependency_gate_spec.go")
	ir, issues, err := specgen.Check(specFile)
	require.NoError(t, err)
	require.Empty(t, issues)
	tla, cfg, err := specgen.GenerateTLA(ir)
	require.NoError(t, err)
	model := string(tla)
	for _, invariant := range []string{"Inv_NoPrematureDispatch", "Inv_OnReadyLatchMonotonic", dependencyGateFailureInvariant, "Inv_CascadeSound"} {
		require.Contains(t, strings.Fields(string(cfg)), invariant)
	}
	baseline := runDependencyGateModel(t, root, model, cfg)
	require.Zero(t, baseline.ExitCode, "baseline: %s %s", baseline.Stdout, baseline.Stderr)
	require.Greater(t, baseline.DistinctStates, int64(1))
	require.LessOrEqual(t, baseline.DistinctStates, int64(150000))
	for _, tc := range dependencyGateControls() {
		t.Run(tc.name, func(t *testing.T) {
			mutant, action := mutateDependencyGateBranch(t, model, tc)
			cfgForControl := dependencyGateInvariantConfig(t, cfg, tc.invariant)
			result := runDependencyGateModel(t, root, mutant, cfgForControl)
			requireDependencyGateViolation(t, result, tc, action)
		})
	}
}

func dependencyGateControls() []depgateNegativeControl {
	return []depgateNegativeControl{
		{
			name: "release without u2 success", invariant: "Inv_NoPrematureDispatch", anchor: dependencyGateReleaseAssignment,
			old: `(state.u2_status = "SUCCEEDED")`, replacement: `TRUE`,
			before: []string{`registered |-> TRUE`, `m1_gate |-> "waiting"`},
			after:  []string{`m1_gate |-> "released"`, `u1_latched |-> TRUE`},
		},
		{
			name: "not-ready clears a latched edge", invariant: "Inv_OnReadyLatchMonotonic",
			anchor: `!.u1_ready = FALSE`, exclude: `!.u1_status =`,
			old: `!.u1_ready = FALSE`, replacement: `!.u1_ready = FALSE, !.u1_latched = FALSE`,
			before: []string{`u1_ready |-> TRUE`, `u1_latched |-> TRUE`, `u1_ever_latched |-> TRUE`},
			after:  []string{`u1_ready |-> FALSE`, `u1_latched |-> FALSE`, `u1_ever_latched |-> TRUE`},
		},
		dependencyGateTerminalControl(),
	}
}

var dependencyGateActionHeader = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]* ==$`)

func mutateDependencyGateBranch(t *testing.T, model string, tc depgateNegativeControl) (string, string) {
	t.Helper()
	if tc.invariant == dependencyGateFailureInvariant {
		return redirectDependencyGateTerminalFailure(t, model), dependencyGateEvaluateAction
	}
	blocks := strings.Split(model, "\n\n")
	const disjunct = "\n  \\/ "
	var modifiedAction string
	for i, block := range blocks {
		header, body, found := strings.Cut(block, "\n")
		if !found || !dependencyGateActionHeader.MatchString(header) || !strings.Contains("\n"+body, disjunct) {
			continue
		}
		branches := strings.Split("\n"+body, disjunct)
		for j, branch := range branches {
			if !strings.Contains(branch, tc.anchor) || !strings.Contains(branch, tc.old) || (tc.exclude != "" && strings.Contains(branch, tc.exclude)) {
				continue
			}
			require.Empty(t, modifiedAction, "the mutation must identify exactly one generated action branch")
			require.Equal(t, 1, strings.Count(branch, tc.old), "replace only the selected guard or assignment")
			modifiedAction = strings.TrimSuffix(header, " ==")
			branches[j] = strings.Replace(branch, tc.old, tc.replacement, 1)
		}
		blocks[i] = header + strings.Join(branches, disjunct)
	}
	require.NotEmpty(t, modifiedAction, "mutant must change the generated DependencyGate model")
	return strings.Join(blocks, "\n\n"), modifiedAction
}

func dependencyGateInvariantConfig(t *testing.T, cfg []byte, invariant string) []byte {
	t.Helper()
	require.Contains(t, strings.Fields(string(cfg)), invariant, "production config must check the invariant")
	require.Contains(t, string(cfg), "SPECIFICATION Spec")
	// Keep TypeOK, but isolate the target so an overlapping safety invariant
	// cannot mask its result. The baseline above checks the full configuration.
	return []byte("SPECIFICATION Spec\nINVARIANTS\n  TypeOK\n  " + invariant + "\n")
}

func runDependencyGateModel(t *testing.T, root, model string, cfg []byte) tlcrunner.Result {
	t.Helper()
	dir := t.TempDir()
	const name = "DependencyGate"
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".tla"), []byte(model), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".cfg"), cfg, 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), workerStateFormalTimeout)
	defer cancel()
	runner := &tlcrunner.Runner{RepoRoot: root}
	result, err := runner.Verify(ctx, tlcrunner.ModelArtifact{Name: name, Dir: dir})
	require.NoError(t, err)
	return result
}

func requireDependencyGateViolation(t *testing.T, result tlcrunner.Result, tc depgateNegativeControl, action string) {
	t.Helper()
	output := result.Stdout + "\n" + result.Stderr
	require.NotZero(t, result.ExitCode, "TLC accepted mutant:\n%s", output)
	require.Greater(t, result.DistinctStates, int64(1), "TLC must explore reachable states:\n%s", output)
	_, trace, found := strings.Cut(output, "Invariant "+tc.invariant+" is violated.")
	require.True(t, found, "expected %s:\n%s", tc.invariant, output)
	steps := stage16TLCStateHeader.FindAllStringSubmatchIndex(trace, -1)
	require.GreaterOrEqual(t, len(steps), 2, "expected a state transition witness:\n%s", trace)
	previous, final := steps[len(steps)-2], steps[len(steps)-1]
	require.Equal(t, action, trace[final[2]:final[3]])
	for _, field := range tc.before {
		require.Regexp(t, regexp.QuoteMeta(field), trace[previous[1]:final[0]])
	}
	for _, field := range tc.after {
		require.Regexp(t, regexp.QuoteMeta(field), trace[final[1]:])
	}
	if tc.invariant == "Inv_NoPrematureDispatch" {
		require.NotContains(t, trace[final[1]:], `u2_status |-> "SUCCEEDED"`)
	}
}

const (
	dependencyGateFailureInvariant  = "Inv_FailurePropagationSound"
	dependencyGateEvaluateAction    = "EvaluateSnapshot"
	dependencyGateReleaseAssignment = `!.m1_gate = "released"`
)

func dependencyGateTerminalControl() depgateNegativeControl {
	return depgateNegativeControl{
		name: "terminal without readiness is treated as ready", invariant: dependencyGateFailureInvariant,
		before: []string{`registered |-> TRUE`, `m1_gate |-> "waiting"`, `u1_status |-> "SUCCEEDED"`, `u1_ever_ready |-> FALSE`, `u1_latched |-> FALSE`, `u2_status |-> "SUCCEEDED"`},
		after:  []string{`m1_gate |-> "released"`, `u1_status |-> "SUCCEEDED"`, `u1_ever_ready |-> FALSE`, `u2_status |-> "SUCCEEDED"`},
	}
}

func redirectDependencyGateTerminalFailure(t *testing.T, model string) string {
	t.Helper()
	const header = "\nEvaluateSnapshot ==\n"
	prefix, action, found := strings.Cut(model, header)
	require.True(t, found, "missing generated EvaluateSnapshot action")
	body, suffix, found := strings.Cut(action, "\n\n")
	require.True(t, found, "missing EvaluateSnapshot separator")
	const and = `/\`
	const or = `\/`
	var effects string
	for _, branch := range strings.Split(body, "\n  "+or+" ") {
		if strings.Contains(branch, dependencyGateReleaseAssignment) {
			_, effectBody, ok := strings.Cut(branch, "\n     "+and+" state' = ")
			require.True(t, ok, "missing generated state update in the release branch")
			effect := "state' = " + effectBody
			if effects != "" {
				require.Equal(t, effects, effect, "release paths must agree on the update")
			}
			effects = effect
		}
	}
	require.NotEmpty(t, effects, "missing generated release branch")

	// Swap failure for the normal release effect only at this predecessor.
	// The clean disjunction is excluded there, even if its failure branch
	// comes first and its release branch explicitly negates the failure guard.
	const witness = `(state.registered /\ (state.m1_gate = "waiting") /\ (state.u1_status = "SUCCEEDED") /\ ~state.u1_ever_ready /\ ~state.u1_latched /\ (state.u2_status = "SUCCEEDED"))`
	return prefix + "\nEvaluateSnapshotClean ==\n" + body + "\n" + header +
		"  " + or + " " + and + " " + witness + "\n     " + and + " " + effects + "\n" +
		"  " + or + " " + and + " ~" + witness + "\n     " + and + " EvaluateSnapshotClean\n\n" + suffix
}

// Generate real branch guards and state updates from a small failure-first
// spec. This test can run before the production contract is available.
func TestFormalDependencyGateFailureFirstMutation(t *testing.T) {
	root, err := tlcrunner.FindRepoRoot()
	require.NoError(t, err)
	lockBytes, err := os.ReadFile(filepath.Join(root, "verification", "tla", "generated", "proofs.lock.json"))
	require.NoError(t, err)
	require.Contains(t, string(lockBytes), `"DependencyGate"`)
	dir := t.TempDir()
	const fixtureModule = `module depgatefixture

go 1.27.3

require github.com/lonegunmanb/sofa v0.0.0
replace github.com/lonegunmanb/sofa => %s
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte(fmt.Sprintf(fixtureModule, strconv.Quote(filepath.ToSlash(root)))), 0o600))
	fixture := filepath.Join(dir, "fixture.go")
	source := strings.ReplaceAll(dependencyGateFailureFirstSpec, "@", "`")
	require.NoError(t, os.WriteFile(fixture, []byte(source), 0o600))
	ir, issues, err := specgen.Check(fixture)
	require.NoError(t, err)
	require.Empty(t, issues)
	tla, cfg, err := specgen.GenerateTLA(ir)
	require.NoError(t, err)
	model := string(tla)
	baseline := runDependencyGateModel(t, root, model, cfg)
	require.Zero(t, baseline.ExitCode, "failure-first baseline: %s %s", baseline.Stdout, baseline.Stderr)
	require.Greater(t, baseline.DistinctStates, int64(1))

	tc := dependencyGateTerminalControl()
	mutant, action := mutateDependencyGateBranch(t, model, tc)
	require.Equal(t, dependencyGateEvaluateAction, action)
	result := runDependencyGateModel(t, root, mutant, dependencyGateInvariantConfig(t, cfg, tc.invariant))
	requireDependencyGateViolation(t, result, tc, action)
}

const dependencyGateFailureFirstSpec = `package fixture

import "github.com/lonegunmanb/sofa/nib/actorspec"

//sofa:actor name=DependencyGate type=DependencyGateActor package=fixture domain_type=FixtureDomain
type FixtureDomain interface { actorspec.Domain }

type FixtureCtrl struct {
    Registered bool
    U1Status string @tla:"values={RUNNING,SUCCEEDED,FAILED,CANCELED}"@
    U1EverReady bool
    U1Latched bool
    U2Status string @tla:"values={RUNNING,SUCCEEDED,FAILED,CANCELED}"@
    M1Gate string @tla:"values={unregistered,waiting,failed,released}"@
}

type Request struct{}
type Response struct{}

//sofa:rpc method=RegisterBatch req=Request resp=Response
func Register(s *actorspec.Ctx, ctrl *FixtureCtrl, req Request) Response {
    s.Require(!ctrl.Registered)
    ctrl.Registered = true
    ctrl.M1Gate = "waiting"
    return Response{}
}

//sofa:rpc method=U1Ready req=Request resp=Response
func U1Ready(s *actorspec.Ctx, ctrl *FixtureCtrl, req Request) Response {
    s.Require(ctrl.U1Status == "RUNNING")
    ctrl.U1EverReady = true
    ctrl.U1Latched = true
    return Response{}
}

//sofa:rpc method=U1Succeeds req=Request resp=Response
func U1Succeeds(s *actorspec.Ctx, ctrl *FixtureCtrl, req Request) Response {
    s.Require(ctrl.U1Status == "RUNNING")
    ctrl.U1Status = "SUCCEEDED"
    return Response{}
}

//sofa:rpc method=U2Succeeds req=Request resp=Response
func U2Succeeds(s *actorspec.Ctx, ctrl *FixtureCtrl, req Request) Response {
    s.Require(ctrl.U2Status == "RUNNING")
    ctrl.U2Status = "SUCCEEDED"
    return Response{}
}

//sofa:rpc method=EvaluateSnapshot req=Request resp=Response
func Evaluate(s *actorspec.Ctx, ctrl *FixtureCtrl, req Request) Response {
    s.Require(ctrl.Registered && ctrl.M1Gate == "waiting")
    if !ctrl.U1EverReady && (ctrl.U1Status == "SUCCEEDED" || ctrl.U1Status == "FAILED" || ctrl.U1Status == "CANCELED") {
        ctrl.M1Gate = "failed"
        return Response{}
    }
    if ctrl.U1Latched && ctrl.U2Status == "SUCCEEDED" {
        ctrl.M1Gate = "released"
    }
    return Response{}
}

func Inv_FailurePropagationSound(ctrl *FixtureCtrl) bool {
    return actorspec.Implies(ctrl.U2Status == "FAILED" || ctrl.U2Status == "CANCELED", ctrl.M1Gate != "released") &&
        actorspec.Implies(!ctrl.U1EverReady && (ctrl.U1Status == "SUCCEEDED" || ctrl.U1Status == "FAILED" || ctrl.U1Status == "CANCELED"), ctrl.M1Gate != "released")
}
`
