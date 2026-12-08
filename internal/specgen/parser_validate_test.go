package specgen_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/specgen"
)

// issuesWithCode filters findings down to one rule so assertions stay precise.
func issuesWithCode(issues []specgen.Issue, code string) []specgen.Issue {
	var out []specgen.Issue
	for _, issue := range issues {
		if issue.Code == code {
			out = append(out, issue)
		}
	}
	return out
}

func checkFixture(t *testing.T, dir string) *specgen.ActorSpecIR {
	t.Helper()
	ir, err := specgen.ParseFile(filepath.Join("testdata", dir))
	require.NoError(t, err)
	return ir
}

func TestParser_ValidDirectivesBoundedRangeAndSingleFlight(t *testing.T) {
	ir, issues, err := specgen.Check(filepath.Join("testdata", "valid"))
	require.NoError(t, err)
	assert.Empty(t, issues, "the golden fixture must be finding-free")

	assert.Equal(t, "MergeActor", ir.Name)
	assert.Equal(t, "MergeActor", ir.ActorType)
	assert.Equal(t, "valid", ir.Package)
	assert.Equal(t, "MergeDomain", ir.DomainType)
	assert.Equal(t, "MergeCtrl", ir.CtrlType)
	assert.True(t, filepath.IsAbs(ir.File), "spec file must be resolved to an absolute path")
	assert.Equal(t, "spec.go", filepath.Base(ir.File))
	assert.Equal(t, "valid", filepath.Base(filepath.Dir(ir.File)))

	// //tla:model_set and //tla:bound directives.
	require.Len(t, ir.ModelSets, 1)
	assert.Equal(t, "Tickets", ir.ModelSets[0].Name)
	assert.Equal(t, []string{"t1", "t2"}, ir.ModelSets[0].Values)
	require.Len(t, ir.ModelBounds, 1)
	assert.Equal(t, "MaxEpoch", ir.ModelBounds[0].Name)
	assert.Equal(t, 2, ir.ModelBounds[0].Value)

	// The tla struct tag carries a brace list with an embedded comma and must
	// survive splitting untouched.
	require.Len(t, ir.CtrlFields, 3)
	tickets := ir.CtrlFields[0]
	assert.Equal(t, "Tickets", tickets.Name)
	assert.Equal(t, "map[string]Lease", tickets.GoType)
	assert.Equal(t, "kind=Map, elem={active,expired}, desc=Lease map", tickets.TLATag)
	assert.Equal(t, "Map", tickets.TLAAttrs["kind"])
	assert.Equal(t, "{active,expired}", tickets.TLAAttrs["elem"])
	assert.Equal(t, "Lease map", tickets.TLAAttrs["desc"])
	assert.Equal(t, "tickets,omitempty", tickets.JSONTag)
	assert.Equal(t, "Queue", ir.CtrlFields[1].Name)
	assert.Equal(t, "Closed", ir.CtrlFields[2].Name)

	// Domain / Effects surfaces with the //tla:rpc target annotation.
	require.Len(t, ir.DomainMethods, 1)
	assert.Equal(t, "Classify", ir.DomainMethods[0].Name)
	require.Len(t, ir.EffectsMethods, 1)
	assert.Equal(t, "ClaimSlot", ir.EffectsMethods[0].Name)
	assert.Equal(t, "WorkerPool", ir.EffectsMethods[0].TargetActor)
	assert.Equal(t, "ClaimSlot", ir.EffectsMethods[0].TargetMethod)

	// Every //sofa:rpc binding, with the "On" prefix preserved verbatim.
	byFunc := map[string]*specgen.ActionIR{}
	methods := map[string]string{}
	for i := range ir.Actions {
		byFunc[ir.Actions[i].FuncName] = &ir.Actions[i]
		methods[ir.Actions[i].FuncName] = ir.Actions[i].Method
	}
	assert.Equal(t, map[string]string{
		"OnEnqueueCandidate": "EnqueueCandidate",
		"OnWorkerDead":       "OnWorkerDead",
		"OnTryDispatch":      "TryDispatch",
		"Query_GetState":     "GetState",
	}, methods)

	dead, ok := byFunc["OnWorkerDead"]
	require.True(t, ok)
	require.Len(t, dead.Ranges, 1)
	assert.Equal(t, "Tickets", dead.Ranges[0].Container)
	assert.Equal(t, "map", dead.Ranges[0].Kind)
	assert.Equal(t, "ticketID", dead.Ranges[0].KeyVar)
	assert.Equal(t, "lease", dead.Ranges[0].ValVar)

	dispatch, ok := byFunc["OnTryDispatch"]
	require.True(t, ok)
	assert.True(t, dispatch.SingleFlight, "s.SingleFlight() must be recorded")
	require.NotEmpty(t, dispatch.Stages)
	assert.Equal(t, specgen.StageSingleFlight, dispatch.Stages[0].Kind)
	assert.Equal(t, specgen.StageRequire, dispatch.Stages[1].Kind)
	require.Len(t, dispatch.Switches, 1)
	assert.Equal(t, "MergeOutcome", dispatch.Switches[0].OutcomeType)
	require.Len(t, dispatch.Switches[0].Cases, 3)
	assert.False(t, dispatch.Switches[0].Cases[0].IsDefault)
	assert.Equal(t, "MergePending", dispatch.Switches[0].Cases[0].Values[0].Name)
	require.Len(t, dispatch.BranchRequires, 1)
	require.Len(t, dispatch.EffectsCalls, 1)
	assert.Equal(t, "ClaimSlot", dispatch.EffectsCalls[0].Method)
	require.Len(t, dispatch.WakeSelfs, 1)

	enqueue := byFunc["OnEnqueueCandidate"]
	require.NotNil(t, enqueue)
	require.Len(t, enqueue.Requires, 1)
	require.Len(t, enqueue.Emits, 1)
	require.NotEmpty(t, enqueue.ContainerOps)
	assert.Equal(t, "SeqAppend", enqueue.ContainerOps[0].Method)
	var seqAppend *specgen.StageIR
	for i := range enqueue.Stages {
		if enqueue.Stages[i].ContainerOp != "" {
			seqAppend = &enqueue.Stages[i]
		}
	}
	require.NotNil(t, seqAppend, "the ctrl queue append must be lowered to a container op")
	assert.Equal(t, specgen.OpSeqAppend, seqAppend.ContainerOp)
	assert.Equal(t, "Queue", seqAppend.Field)

	// Inv_* predicates are lowered, not mistaken for actions.
	require.Len(t, ir.Invariants, 1)
	assert.Equal(t, "Inv_QueueBounded", ir.Invariants[0].Name)
	require.NotNil(t, ir.Invariants[0].Expr)
}

func TestParser_ActionWithoutRPCBindingRejected(t *testing.T) {
	// A compiling On*/*Query_* action that simply lacks the directive must fail
	// the load, not be silently skipped.
	_, err := specgen.ParseFile(filepath.Join("testdata", "invalid_missing_rpc"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.go:36:1")
	assert.Contains(t, err.Error(), "action OnMissing is missing a //sofa:rpc method binding directive")

	_, err = specgen.ParseFile(filepath.Join("testdata", "invalid_missing_rpc_query"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "action Query_GetState is missing a //sofa:rpc method binding directive")

	// Guard the directive contract directly: a spec path that is neither a file
	// nor a directory must fail loudly instead of silently returning an empty IR.
	_, err = specgen.ParseFile(filepath.Join("testdata", "does-not-exist"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "specgen:")
}

func TestParser_GoCompileErrorSurfaced(t *testing.T) {
	// A package that does not type-check must surface go/packages diagnostics
	// instead of degrading into an empty IR.
	_, err := specgen.ParseFile(filepath.Join("testdata", "invalid_compile_error"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "specgen:")
	assert.Contains(t, err.Error(), "cannot use \"not an int\" (untyped string constant) as int value")
}

func TestParser_PointerRPCBindingsPreserved(t *testing.T) {
	ir := checkFixture(t, "valid_pointer_rpc")
	require.Len(t, ir.Actions, 2)

	enqueue, ok := ir.Action("Enqueue")
	require.True(t, ok)
	assert.Equal(t, "OnEnqueue", enqueue.FuncName)
	assert.Equal(t, "*DispatchRequest", enqueue.Req)
	assert.Equal(t, "*DispatchResponse", enqueue.Resp)
	assert.Equal(t, "coalescedEnqueueResp", enqueue.CoalescedResp)
	assert.Equal(t, "retry-enqueue", enqueue.RetryReminder)

	dispatch, ok := ir.Action("Dispatch")
	require.True(t, ok)
	assert.Equal(t, "*DispatchRequest", dispatch.Req)
	assert.Equal(t, "*DispatchResponse", dispatch.Resp)
	assert.Equal(t, "coalescedDispatchResp", dispatch.CoalescedResp)
	assert.Empty(t, dispatch.RetryReminder)

	// Pointer parameters must still be classified by their interface identity.
	roles := map[string]string{}
	for _, param := range enqueue.Params {
		roles[param.Name] = param.Role
	}
	assert.Equal(t, "ctx", roles["s"])
	assert.Equal(t, "ctrl", roles["ctrl"])
	assert.Equal(t, "domain", roles["dom"])
	assert.Equal(t, "effects", roles["fx"])
	assert.Equal(t, "request", roles["req"])
}

func TestValidate_Spec001ForbiddenForms(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_syntax_forms"))
	require.NoError(t, err)
	findings := issuesWithCode(issues, "SPEC001")
	require.Len(t, findings, 9)

	want := []struct {
		line, col int
		message   string
	}{
		{37, 13, "function literals (closures) are forbidden"},
		{39, 2, "channel sends are forbidden"},
		{40, 2, "`select` statements are forbidden"},
		{44, 2, "`for` statements are forbidden"},
		{47, 2, "`go` statements are forbidden"},
		{48, 2, "`defer` statements are forbidden"},
		{49, 23, "must iterate directly over ctrl.<Container>"},
		{52, 12, "target ctrl.Attempts is not a control-state container"},
		{56, 4, "`break` is forbidden"},
	}
	for i, expectation := range want {
		assert.Equal(t, "SPEC001", findings[i].Code)
		assert.Equal(t, expectation.line, findings[i].Line, "SPEC001 #%d line", i)
		assert.Equal(t, expectation.col, findings[i].Column, "SPEC001 #%d column", i)
		assert.Contains(t, findings[i].Message, expectation.message)
		assert.Equal(t, "spec.go", filepath.Base(findings[i].File))
	}
}

func TestValidate_RequireOrderingAcrossMutationShapes(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_require_ordering"))
	require.NoError(t, err)
	findings := issuesWithCode(issues, "SPEC002")
	require.Len(t, findings, 3)
	for i, want := range []int{47, 54, 60} {
		assert.Equal(t, want, findings[i].Line, "SPEC002 #%d", i)
		assert.Equal(t, 2, findings[i].Column)
		assert.Equal(t, "s.Require must precede every state mutation, Domain call and Effects call", findings[i].Message)
	}
}

func TestValidate_EffectsDrivenStateWorkNeedsSingleFlight(t *testing.T) {
	// A ctrl write whose *value* is an Effects result completes only after the
	// call returns, so token position alone must not mark it lock-free.
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_effects_driven_write"))
	require.NoError(t, err)
	findings := issuesWithCode(issues, "SPEC004")
	require.Len(t, findings, 2)
	assert.Equal(t, 44, findings[0].Line)
	assert.Equal(t, 16, findings[0].Column)
	assert.Contains(t, findings[0].Message, "OnDriven")
	assert.Equal(t, 50, findings[1].Line)
	assert.Contains(t, findings[1].Message, "OnEnclosing")
	for _, finding := range findings {
		assert.Contains(t, finding.Message, "Effects cut point")
		assert.Contains(t, finding.Message, "s.SingleFlight()")
	}
}

func TestValidate_TrailingLockFreeEffectsTailAccepted(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "legal_effects_tail"))
	require.NoError(t, err)
	assert.Empty(t, issues, "a trailing lock-free Effects tail is legal")
}

func TestValidate_StaleSnapshotAcrossEveryCut(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_snapshot_cuts"))
	require.NoError(t, err)
	findings := issuesWithCode(issues, "SPEC005")
	require.Len(t, findings, 4, "every Effects boundary must be evaluated, not just the first")

	want := []struct{ line, col, snapshotLine int }{
		{53, 30, 51},
		{61, 30, 59},
		{73, 30, 67},
		{81, 30, 79},
	}
	for i, expectation := range want {
		assert.Equal(t, expectation.line, findings[i].Line, "SPEC005 #%d", i)
		assert.Equal(t, expectation.col, findings[i].Column, "SPEC005 #%d", i)
		assert.Contains(t, findings[i].Message, "variable \"ticketID\" holds a ctrl snapshot taken at line ")
		assert.Contains(t, findings[i].Message, fmt.Sprintf("taken at line %d", expectation.snapshotLine))
		assert.Contains(t, findings[i].Message, "crossed an Effects cut point")
		assert.Contains(t, findings[i].Message, "actorspec.PinID")
	}
}

func TestValidate_PinnedAndRefreshedSnapshotAccepted(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "valid_snapshot_refresh"))
	require.NoError(t, err)
	assert.Empty(t, issues, "actorspec.PinID and re-reading ctrl after the cut are both legal")
}

func TestValidate_EffectsMethodIdentityAcrossEmbedding(t *testing.T) {
	ir, issues, err := specgen.Check(filepath.Join("testdata", "invalid_effects_collision"))
	require.NoError(t, err)

	// Domain and Effects both declare ClaimSlot: the Effects annotation must
	// survive the collision instead of being deduplicated away.
	domainNames := make([]string, 0, len(ir.DomainMethods))
	for _, method := range ir.DomainMethods {
		domainNames = append(domainNames, method.Name)
	}
	assert.Equal(t, []string{"Classify", "ClaimSlot"}, domainNames)
	require.Len(t, ir.EffectsMethods, 1, "the embedded annotated method must be preserved")
	assert.Equal(t, "ClaimSlot", ir.EffectsMethods[0].Name)
	assert.Equal(t, "CollideActor", ir.EffectsMethods[0].TargetActor)
	assert.Equal(t, "ClaimSlot", ir.EffectsMethods[0].TargetMethod)
	assert.Equal(t, 37, ir.EffectsMethods[0].Line)

	findings := issuesWithCode(issues, "SPEC006")
	require.Len(t, findings, 1)
	assert.Equal(t, 49, findings[0].Line)
	assert.Equal(t, 5, findings[0].Column)
	assert.Equal(t, "Effects method \"ClaimSlot\" targets the owning actor \"CollideActor\" synchronously inside SingleFlight, which deadlocks non-reentrant daprd turn locks; use s.WakeSelf instead", findings[0].Message)
}

func TestValidate_EvalSwitchTypedOutcomeIdentity(t *testing.T) {
	ir := checkFixture(t, "invalid_eval_identity")
	require.Len(t, ir.Actions, 4)

	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_eval_identity"))
	require.NoError(t, err)
	findings := issuesWithCode(issues, "SPEC003")
	require.Len(t, findings, 5)

	// Inferred Eval[T] typing still discovers the outcome enum.
	assert.Equal(t, 49, findings[0].Line)
	assert.Contains(t, findings[0].Message, "switch over IdentityOutcome is not exhaustive")
	assert.Contains(t, findings[0].Message, "IdentityExpired")

	assert.Equal(t, 54, findings[1].Line)
	assert.Contains(t, findings[1].Message, "`default:` is forbidden")

	// A qualified `actorspec.Eval[IdentityOutcome]` keeps full type identity.
	assert.Equal(t, 62, findings[2].Line)
	assert.Contains(t, findings[2].Message, "not exhaustive")

	// A foreign untyped constant with a colliding name is not an outcome value.
	assert.Equal(t, 67, findings[3].Line)
	assert.Equal(t, 7, findings[3].Column)
	assert.Equal(t, "case value enumhelper.MergeExpired is not an outcome constant of type IdentityOutcome", findings[3].Message)

	// A tag bound by the switch's own initializer is still exhaustiveness-checked.
	assert.Equal(t, 82, findings[4].Line)
	assert.Contains(t, findings[4].Message, "`default:` is forbidden")

	// A tag whose binding appears *after* the switch is not that switch's tag.
	for _, finding := range findings {
		assert.NotEqual(t, 88, finding.Line)
	}
}

func TestValidate_RoleIdentityIsPerAction(t *testing.T) {
	ir := checkFixture(t, "invalid_renamed_params")
	require.Len(t, ir.Actions, 3)

	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_renamed_params"))
	require.NoError(t, err)

	// The renamed SingleFlight receiver is still recognised, so the later
	// rename-only action must not be reported for SPEC004.
	assert.Empty(t, issuesWithCode(issues, "SPEC004"))

	// Its s.Require after a ctrl mutation is still caught by role identity.
	findings := issuesWithCode(issues, "SPEC002")
	require.Len(t, findings, 1)
	assert.Equal(t, 58, findings[0].Line)
	assert.Equal(t, 2, findings[0].Column)
}

func TestParser_IRRoundTripPreservesRestrictedSyntax(t *testing.T) {
	ir := checkFixture(t, "valid_ir_roundtrip")
	require.Len(t, ir.Actions, 1)
	action := ir.Actions[0]
	require.NotEmpty(t, action.Stages)

	// `if claimed := fx.ClaimSlot(req.TicketID); claimed` keeps its declaration.
	var withInit *specgen.StageIR
	for i := range action.Stages {
		if len(action.Stages[i].Init) > 0 {
			withInit = &action.Stages[i]
		}
	}
	require.NotNil(t, withInit, "the if initializer must be represented in the stage IR")
	assert.Equal(t, specgen.StageIf, withInit.Kind)
	require.Len(t, withInit.Init, 1)
	init := withInit.Init[0]
	assert.Equal(t, specgen.StageAssign, init.Kind)
	assert.True(t, init.Declared, "`:=` in an if initializer declares its binding")
	require.Len(t, init.Targets, 1)
	assert.Equal(t, "claimed", init.Targets[0].Name)
	require.Len(t, init.Values, 1)
	assert.Equal(t, specgen.ExprCall, init.Values[0].Kind)
	assert.Equal(t, "fx.ClaimSlot(req.TicketID)", init.Values[0].GoString())
	require.NotNil(t, withInit.Expr)
	assert.Equal(t, "claimed", withInit.Expr.GoString())

	// Three-index slices keep the max operand.
	var slice string
	for _, stage := range action.Stages {
		for _, value := range stage.Values {
			if value.Kind == specgen.ExprSlice {
				slice = value.GoString()
				require.NotNil(t, value.Max, "a three-index slice must carry its max operand")
			}
		}
	}
	assert.Equal(t, "ctrl.Queue[0:1:2]", slice)

	// Variadic call ellipses survive.
	var spread string
	for _, stage := range action.Stages {
		for _, value := range stage.Values {
			if value.Kind == specgen.ExprCall && value.Ellipsis {
				spread = value.GoString()
			}
		}
	}
	assert.Equal(t, "append(window, req.Tags...)", spread)

	// ContainerOps is indexed from the complete source walk, top-level and nested.
	require.Len(t, action.ContainerOps, 2)
	assert.Equal(t, "SetAdd", action.ContainerOps[0].Method)
	require.NotEmpty(t, action.ContainerOps[0].Args)
	assert.Equal(t, "&ctrl.Set", action.ContainerOps[0].Args[0].GoString())
	assert.Equal(t, 50, action.ContainerOps[0].Line)
	assert.Equal(t, "SeqAppend", action.ContainerOps[1].Method)
	require.NotEmpty(t, action.ContainerOps[1].Args)
	assert.Equal(t, "ctrl.Queue", action.ContainerOps[1].Args[0].GoString())
	assert.Equal(t, 52, action.ContainerOps[1].Line)

	// The nested container call is also visible as a container stage.
	found := false
	for _, stage := range action.Stages {
		if stage.ContainerOp == specgen.OpSeqAppend {
			found = true
			assert.Equal(t, "Queue", stage.Field)
		}
	}
	assert.True(t, found, "the top-level container assignment keeps its op/field")
}

func TestValidate_ValidFixtureIsFindingFree(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "valid"))
	require.NoError(t, err)
	assert.Empty(t, issues)
}

func TestValidate_InfiniteLoopAndNestedRangeRejected(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_for"))
	require.NoError(t, err)
	forbidden := issuesWithCode(issues, "SPEC001")
	require.Len(t, forbidden, 3)
	messages := make([]string, 0, len(forbidden))
	for _, issue := range forbidden {
		messages = append(messages, issue.Message)
		assert.Equal(t, "SPEC001", issue.Code)
		assert.Greater(t, issue.Line, 0)
		assert.Greater(t, issue.Column, 0)
	}
	joined := strings.Join(messages, "\n")
	assert.Contains(t, joined, "`for` statements are forbidden")
	assert.Contains(t, joined, "`go` statements are forbidden")
	assert.Contains(t, joined, "`defer` statements are forbidden")

	_, issues, err = specgen.Check(filepath.Join("testdata", "invalid_nested_range"))
	require.NoError(t, err)
	nested := issuesWithCode(issues, "SPEC001")
	require.Len(t, nested, 2)
	joined = nested[0].String() + "\n" + nested[1].String()
	assert.Contains(t, joined, "nested `for ... range` loops are forbidden")
	assert.Contains(t, joined, "Effects calls are forbidden inside a bounded `for ... range` loop")
}

func TestValidate_NonExhaustiveOutcomeSwitchRejected(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_nonexhaustive"))
	require.NoError(t, err)
	incomplete := issuesWithCode(issues, "SPEC003")
	require.Len(t, incomplete, 1)
	assert.Contains(t, incomplete[0].Message, "not exhaustive")
	assert.Contains(t, incomplete[0].Message, "MergeExpired")

	_, issues, err = specgen.Check(filepath.Join("testdata", "invalid_default_case"))
	require.NoError(t, err)
	defaulted := issuesWithCode(issues, "SPEC003")
	require.Len(t, defaulted, 1)
	assert.Contains(t, defaulted[0].Message, "`default:` is forbidden")
}

func TestValidate_MidEffectsWithoutSingleFlightAndStaleSnapshotRejected(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_effects_no_singleflight"))
	require.NoError(t, err)
	midEffects := issuesWithCode(issues, "SPEC004")
	require.Len(t, midEffects, 1)
	assert.Contains(t, midEffects[0].Message, "Effects cut point")
	assert.Contains(t, midEffects[0].Message, "s.SingleFlight()")

	_, issues, err = specgen.Check(filepath.Join("testdata", "invalid_stale_snapshot"))
	require.NoError(t, err)
	stale := issuesWithCode(issues, "SPEC005")
	require.Len(t, stale, 1)
	assert.Contains(t, stale[0].Message, `variable "ticketID"`)
	assert.Contains(t, stale[0].Message, "actorspec.PinID")
	assert.Empty(t, issuesWithCode(issues, "SPEC004"), "SingleFlight-first action must not trip SPEC004")

	// actorspec.PinID(...) exempts an immutable business key from the
	// taintedCtrlSnapshot rule: the golden fixture reads ctrl across a cut
	// point through PinID and stays clean.
	_, issues, err = specgen.Check(filepath.Join("testdata", "valid"))
	require.NoError(t, err)
	assert.Empty(t, issuesWithCode(issues, "SPEC005"))
}

func TestValidate_SelfCallbackEffectRejected(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_self_callback"))
	require.NoError(t, err)
	selfCallback := issuesWithCode(issues, "SPEC006")
	require.Len(t, selfCallback, 1)
	assert.Equal(t, `Effects method "ClaimSlot" targets the owning actor "MergeActor" synchronously inside SingleFlight, which deadlocks non-reentrant daprd turn locks; use s.WakeSelf instead`, selfCallback[0].Message)
}

func TestValidate_ModelBoundInGuardRejected(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_bound_guard"))
	require.NoError(t, err)
	bounds := issuesWithCode(issues, "SPEC007")
	require.Len(t, bounds, 2)
	assert.Contains(t, bounds[0].Message, `model bound "MaxEpoch" must only appear in struct tla tags or //tla:bound directives, never in executable Go guards`)
	assert.Contains(t, bounds[1].Message, `model bound "MaxQueue" must only appear in struct tla tags or //tla:bound directives, never in executable Go guards`)
}

func TestValidate_RequirePositionRejected(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_require_position"))
	require.NoError(t, err)
	position := issuesWithCode(issues, "SPEC002")
	require.Len(t, position, 2)
	assert.Contains(t, position[0].Message, "s.Require must precede every state mutation")
	assert.Contains(t, position[1].Message, "s.BranchRequire is only allowed as the first statement of a switch case")
}

func TestIssue_StringFormatIsFrozen(t *testing.T) {
	issue := specgen.Issue{File: "spec.go", Line: 7, Column: 3, Code: "SPEC004", Message: "boom"}
	assert.Equal(t, "spec.go:7:3: [SPEC004] boom", issue.String())
	assert.Equal(t, issue.String(), issue.Error())
	assert.Implements(t, (*error)(nil), issue)
}

// ---------------------------------------------------------------------------
// Slice 129b: DomainResp forwarding, Eval(eff) cut points and kind=Set fields
// ---------------------------------------------------------------------------

func TestParserDetectsDomainRespReturn(t *testing.T) {
	ir, issues, err := specgen.Check(filepath.Join("testdata", "dispatchactor"))
	require.NoError(t, err)
	assert.Empty(t, issues)

	var claim, enqueue *specgen.ActionIR
	for i := range ir.Actions {
		switch ir.Actions[i].FuncName {
		case "OnClaim":
			claim = &ir.Actions[i]
		case "OnEnqueue":
			enqueue = &ir.Actions[i]
		}
	}
	require.NotNil(t, claim, "OnClaim must lower to an action")
	assert.True(t, claim.DomainResp, "a DomainResp return must mark the action")
	assert.Equal(t, "*ClaimResponse", claim.DomainRespType)

	require.NotNil(t, enqueue, "OnEnqueue must lower to an action")
	assert.False(t, enqueue.DomainResp, "a literal response return must not mark the action")
	assert.Empty(t, enqueue.DomainRespType)
}

func TestValidate_DomainRespWithoutDomainCallIsRejected(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_domainresp"))
	require.NoError(t, err)
	forwarded := issuesWithCode(issues, "SPEC008")
	require.Len(t, forwarded, 2, "both the mutation-less action and the Query_ action must be rejected")
	for _, issue := range forwarded {
		assert.Contains(t, issue.Message, "forwards no Domain mutation response")
		assert.Greater(t, issue.Line, 0)
	}
}

func TestParserKeepsEvalEffectsCutPoint(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "valid_eval_effects"))
	require.NoError(t, err)
	assert.Empty(t, issues, "an Eval(eff) outcome is produced after the cut point, so binding it is not a stale ctrl snapshot read")
}

func TestValidate_EvalEffectsSwitchRequiresExhaustiveCases(t *testing.T) {
	_, issues, err := specgen.Check(filepath.Join("testdata", "invalid_eval_effects_nonexhaustive"))
	require.NoError(t, err)
	incomplete := issuesWithCode(issues, "SPEC003")
	require.Len(t, incomplete, 1)
	assert.Contains(t, incomplete[0].Message, "not exhaustive")
	assert.Contains(t, incomplete[0].Message, "ProbeDead")
}

func TestParserReadsSetKindCtrlField(t *testing.T) {
	ir, issues, err := specgen.Check(filepath.Join("testdata", "tlasetactor"))
	require.NoError(t, err)
	assert.Empty(t, issues)

	var pending *specgen.CtrlFieldIR
	for i := range ir.CtrlFields {
		if ir.CtrlFields[i].Name == "PendingReleases" {
			pending = &ir.CtrlFields[i]
		}
	}
	require.NotNil(t, pending, "PendingReleases must lower to a ctrl field")
	assert.Equal(t, "Set", pending.TLAAttrs["kind"])
	assert.Equal(t, "TicketID", pending.TLAAttrs["elem"])
}
