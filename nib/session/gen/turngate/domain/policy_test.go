package domain_test

import (
	"strings"
	"testing"

	tg "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
)

func TestMergeCategory_Precedence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		categories []tg.Category
		want       tg.Category
	}{
		{name: "write_beats_all", categories: []tg.Category{tg.CategoryRead, tg.CategoryMeta, tg.CategoryExec, tg.CategoryWrite}, want: tg.CategoryWrite},
		{name: "exec_beats_unspecified", categories: []tg.Category{tg.CategoryUnspecified, tg.CategoryExec}, want: tg.CategoryExec},
		{name: "unspecified_beats_read", categories: []tg.Category{tg.CategoryRead, tg.CategoryUnspecified}, want: tg.CategoryUnspecified},
		{name: "read_beats_meta", categories: []tg.Category{tg.CategoryMeta, tg.CategoryRead}, want: tg.CategoryRead},
		{name: "unknown_fails_closed", categories: []tg.Category{tg.Category("bogus")}, want: tg.CategoryUnspecified},
		{name: "unknown_beats_meta", categories: []tg.Category{tg.Category("weird"), tg.CategoryMeta}, want: tg.CategoryUnspecified},
		{name: "empty_defaults_unspecified", categories: nil, want: tg.CategoryUnspecified},
		{name: "only_empty_is_unspecified", categories: []tg.Category{""}, want: tg.CategoryUnspecified},
		{name: "empty_ignored_when_read_present", categories: []tg.Category{"", tg.CategoryRead}, want: tg.CategoryRead},
		{name: "normalizes_case_and_space", categories: []tg.Category{tg.Category(" meta "), tg.Category("read")}, want: tg.CategoryRead},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tg.MergeCategory(tc.categories...); got != tc.want {
				t.Fatalf("MergeCategory(%v) = %s, want %s", tc.categories, got, tc.want)
			}
			if got := tg.EffectiveCategory(tc.categories...); got != tc.want {
				t.Fatalf("EffectiveCategory(%v) = %s, want %s", tc.categories, got, tc.want)
			}
		})
	}
}

func TestLookupTool_FailClosedClassification(t *testing.T) {
	t.Parallel()
	manifest := baseManifest()
	readSpec := tg.LookupTool(manifest, " READ_FILE ")
	if readSpec.Category != tg.CategoryRead || !readSpec.Registered || readSpec.IsHost || readSpec.IsMCP {
		t.Fatalf("read spec = %+v", readSpec)
	}
	hostSpec := tg.LookupTool(manifest, "submit_plan")
	if hostSpec.Category != tg.CategoryMeta || !hostSpec.Registered || !hostSpec.IsHost ||
		!hostSpec.RequiresNonHostDrain {
		t.Fatalf("host spec = %+v", hostSpec)
	}
	allowedMCP := tg.LookupTool(manifest, "MCP__DOCS__SEARCH")
	if allowedMCP.Category != tg.CategoryRead || !allowedMCP.Registered ||
		!allowedMCP.IsMCP || !allowedMCP.AllowedMCP {
		t.Fatalf("allowed MCP spec = %+v", allowedMCP)
	}
	blockedMCP := tg.LookupTool(manifest, "mcp__other__write")
	if blockedMCP.Category != tg.CategoryUnspecified || blockedMCP.Registered ||
		!blockedMCP.IsMCP || blockedMCP.AllowedMCP {
		t.Fatalf("blocked MCP spec = %+v", blockedMCP)
	}
	unknown := tg.LookupTool(manifest, "ghost")
	if unknown.Category != tg.CategoryUnspecified || unknown.Registered {
		t.Fatalf("unknown spec = %+v", unknown)
	}
	mystery := tg.LookupTool(manifest, "mystery_tool")
	if mystery.Category != tg.CategoryUnspecified || mystery.Registered {
		t.Fatalf("mystery spec = %+v", mystery)
	}
}

func TestHostToolBarrierPolicy_FlagDriven(t *testing.T) {
	t.Parallel()
	if got := tg.HostToolBarrierPolicyForSpec(tg.HostToolSpec{Name: "any_name", RequiresNonHostDrain: true}); got != tg.BarrierDrainNonHost {
		t.Fatalf("barrier with drain = %s", got)
	}
	if got := tg.HostToolBarrierPolicyForSpec(tg.HostToolSpec{Name: "any_name", RequiresNonHostDrain: false}); got != tg.BarrierNone {
		t.Fatalf("barrier without drain = %s", got)
	}
	manifest := baseManifest()
	if got := tg.HostToolBarrierPolicyFor(manifest, "submit_plan"); got != tg.HostToolBarrierDrainNonHost {
		t.Fatalf("submit_plan barrier = %s", got)
	}
	if got := tg.HostToolBarrierPolicyFor(manifest, "post_note"); got != tg.HostToolBarrierNone {
		t.Fatalf("post_note barrier = %s", got)
	}
	if got := tg.HostToolBarrierPolicyFor(manifest, "unknown_tool"); got != tg.BarrierNone {
		t.Fatalf("unknown barrier = %s", got)
	}
}

func TestParseReadOnlyExecMode_FailClosedDefault(t *testing.T) {
	t.Parallel()
	cases := []struct {
		input tg.ReadOnlyExecMode
		want  tg.ReadOnlyExecMode
	}{
		{input: "", want: tg.ReadOnlyExecDeny},
		{input: "deny", want: tg.ReadOnlyExecDeny},
		{input: "allow", want: tg.ReadOnlyExecAllow},
		{input: "READ_ONLY_EXEC_ALLOW", want: tg.ReadOnlyExecAllow},
		{input: "pure_read_only", want: tg.ReadOnlyExecPureReadOnly},
		{input: "read_only_exec_pure_read_only", want: tg.ReadOnlyExecPureReadOnly},
		{input: "nonsense", want: tg.ReadOnlyExecDeny},
	}
	for _, tc := range cases {
		if got := tg.ParseReadOnlyExecMode(tc.input); got != tc.want {
			t.Fatalf("ParseReadOnlyExecMode(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestEvaluateReadOnlyPolicy_ExecModesAndHardDenials(t *testing.T) {
	t.Parallel()
	manifest := baseManifest()
	allowReq := func(tool string) tg.ReadOnlyRequest {
		return tg.ReadOnlyRequest{ToolName: tool, ReadOnlyExecMode: tg.ReadOnlyExecAllow}
	}

	readDecision := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{ToolName: "read_file"})
	if !readDecision.Allowed || readDecision.Code != "READ_ONLY_READ_ALLOWED" ||
		!readDecision.ChargeParentReadOnlyBucket {
		t.Fatalf("read decision = %+v", readDecision)
	}
	execDenied := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{ToolName: "run_cmd"})
	if execDenied.Allowed || execDenied.Code != "READ_ONLY_EXEC_DENIED" {
		t.Fatalf("default exec decision = %+v", execDenied)
	}
	execPure := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "run_cmd", ReadOnlyExecMode: tg.ReadOnlyExecPureReadOnly,
	})
	if execPure.Allowed || execPure.Code != "READ_ONLY_EXEC_DENIED" {
		t.Fatalf("pure exec decision = %+v", execPure)
	}
	execAllowed := tg.EvaluateReadOnlyPolicy(manifest, allowReq("run_cmd"))
	if !execAllowed.Allowed || execAllowed.Code != "READ_ONLY_EXEC_ALLOWED" ||
		!execAllowed.ChargeParentReadOnlyBucket {
		t.Fatalf("allow exec decision = %+v", execAllowed)
	}
	writeAllowedMode := tg.EvaluateReadOnlyPolicy(manifest, allowReq("write_file"))
	if writeAllowedMode.Allowed || writeAllowedMode.Code != "READ_ONLY_WRITE_DENIED" ||
		writeAllowedMode.EffectiveCategory != tg.CategoryWrite {
		t.Fatalf("write decision = %+v", writeAllowedMode)
	}
	unregistered := tg.EvaluateReadOnlyPolicy(manifest, allowReq("ghost"))
	if unregistered.Allowed || unregistered.Code != "READ_ONLY_UNREGISTERED_DENIED" {
		t.Fatalf("unregistered decision = %+v", unregistered)
	}
	blockedMCP := tg.EvaluateReadOnlyPolicy(manifest, allowReq("mcp__other__write"))
	if blockedMCP.Allowed || blockedMCP.Code != "READ_ONLY_MCP_DENIED" {
		t.Fatalf("blocked MCP decision = %+v", blockedMCP)
	}
	rogueExec := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "ghost_exec", Category: tg.CategoryExec,
		ReadOnlyExecMode: tg.ReadOnlyExecAllow, ReadOnlyReservationHeld: true,
	})
	if rogueExec.Allowed || rogueExec.Code != "READ_ONLY_UNREGISTERED_DENIED" ||
		!rogueExec.RollbackReadOnlyQuota {
		t.Fatalf("unregistered observed-exec decision = %+v", rogueExec)
	}
	allowedMCP := tg.EvaluateReadOnlyPolicy(manifest, allowReq("mcp__docs__search"))
	if !allowedMCP.Allowed || allowedMCP.Code != "READ_ONLY_READ_ALLOWED" {
		t.Fatalf("allowed MCP decision = %+v", allowedMCP)
	}
}

func TestEvaluateReadOnlyPolicy_MCPWhitelistOverridesBuiltinRegistration(t *testing.T) {
	t.Parallel()
	manifest := baseManifest()
	manifest.Builtins = append(manifest.Builtins,
		tg.BuiltinToolSpec{Name: "mcp__private__delete", Category: tg.CategoryRead},
		tg.BuiltinToolSpec{Name: "mcp__docs__search", Category: tg.CategoryRead},
		tg.BuiltinToolSpec{Name: "mcp__docs__mutate", Category: tg.CategoryWrite},
	)
	manifest.MCPReadOnlyWhitelist = append(manifest.MCPReadOnlyWhitelist, "mcp__docs__mutate")

	blockedSpec := tg.LookupTool(manifest, "mcp__private__delete")
	if !blockedSpec.Registered || !blockedSpec.IsMCP || blockedSpec.AllowedMCP ||
		blockedSpec.Category != tg.CategoryRead {
		t.Fatalf("non-whitelisted registered MCP spec = %+v", blockedSpec)
	}
	blocked := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "mcp__private__delete", ReadOnlyExecMode: tg.ReadOnlyExecAllow,
	})
	if blocked.Allowed || blocked.Code != "READ_ONLY_MCP_DENIED" {
		t.Fatalf("non-whitelisted registered MCP decision = %+v", blocked)
	}
	allowed := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "mcp__docs__search", ReadOnlyExecMode: tg.ReadOnlyExecAllow,
	})
	if !allowed.Allowed || allowed.Code != "READ_ONLY_READ_ALLOWED" {
		t.Fatalf("whitelisted registered MCP decision = %+v", allowed)
	}
	write := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "mcp__docs__mutate", ReadOnlyExecMode: tg.ReadOnlyExecAllow,
	})
	if write.Allowed || write.Code != "READ_ONLY_WRITE_DENIED" {
		t.Fatalf("whitelisted write MCP decision = %+v", write)
	}
}

func TestMCPNonWhitelistedPreservesRegisteredMetadataAndReclaimsAfterFlush(t *testing.T) {
	t.Parallel()
	manifest := baseManifest()
	manifest.Builtins = append(manifest.Builtins, tg.BuiltinToolSpec{
		Name:               "mcp__private__stream",
		Category:           tg.CategoryRead,
		PathArgKeys:        []string{"path"},
		ExpectsStreamStart: true,
	})
	spec := tg.LookupTool(manifest, "mcp__private__stream")
	if !spec.Registered || !spec.IsMCP || spec.AllowedMCP ||
		!spec.ExpectsStreamStart || spec.Category != tg.CategoryRead ||
		!equalStrings(spec.PathArgKeys, []string{"path"}) {
		t.Fatalf("non-whitelisted MCP metadata = %+v", spec)
	}
	decision := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "mcp__private__stream",
	})
	if decision.Allowed || decision.Code != "READ_ONLY_MCP_DENIED" {
		t.Fatalf("non-whitelisted MCP policy decision = %+v", decision)
	}

	domain := tg.TurnGateDomain{
		Manifest: manifest,
		WorkDir:  "/workspace",
		ReadOnly: false,
	}
	slots, created := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:                tg.ObservationKindPreTool,
		Channel:             tg.ChannelHook,
		ToolCallID:          "mcp-hook-1",
		ToolName:            "mcp__private__stream",
		ArgumentsJSON:       []byte(`{"path":"a.go"}`),
		ApprovedStep:        1,
		ModelStepSeq:        1,
		ReadOnlyReservation: true,
	})
	if !created.Created || created.Matched {
		t.Fatalf("normal worker MCP approval = %+v", created)
	}
	requireLen(t, len(slots), 1)
	if !slots[0].ExpectsStreamStart || !slots[0].Approved || slots[0].StreamStarted ||
		!slots[0].ReadOnlyReservationHeld {
		t.Fatalf("normal worker MCP slot = %+v", slots[0])
	}
	reclaim := tg.ReclaimOrphansAfterFlushAck(slots, true, 2)
	requireLen(t, len(reclaim.Reclaimed), 1)
	if len(reclaim.Slots) != 0 ||
		reclaim.Reclaimed[0].Reason != tg.OutcomeAbandonedPreExec ||
		!reclaim.Reclaimed[0].RollbackReadOnlyQuota {
		t.Fatalf("normal worker MCP reclaim = %+v", reclaim)
	}
}

func TestEvaluateReadOnlyPolicy_PauseSubagentAndBucket(t *testing.T) {
	t.Parallel()
	manifest := baseManifest()
	pausedExec := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "run_cmd", ReadOnlyExecMode: tg.ReadOnlyExecAllow, PauseRequested: true, SubagentID: "sub-1",
	})
	if pausedExec.Allowed || pausedExec.Code != "PAUSE_DENIED" {
		t.Fatalf("paused exec decision = %+v", pausedExec)
	}
	pausedRead := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "read_file", Paused: true, SubagentID: "sub-1",
	})
	if !pausedRead.Allowed || pausedRead.ChargeParentReadOnlyBucket {
		t.Fatalf("paused read decision = %+v", pausedRead)
	}
	metaDecision := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "todo_draft", PauseRequested: true, SubagentID: "sub-1", MetaDraftUsed: 0, MetaDraftLimit: 2,
	})
	if !metaDecision.Allowed || !metaDecision.MetaExempt || metaDecision.ChargeParentReadOnlyBucket {
		t.Fatalf("meta decision = %+v", metaDecision)
	}
	subExec := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "run_cmd", ReadOnlyExecMode: tg.ReadOnlyExecAllow, SubagentID: "sub-1",
	})
	if !subExec.Allowed || !subExec.ChargeParentReadOnlyBucket {
		t.Fatalf("subagent exec decision = %+v", subExec)
	}
	subWrite := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "write_file", ReadOnlyExecMode: tg.ReadOnlyExecAllow, SubagentID: "sub-1",
	})
	if subWrite.Allowed || subWrite.Code != "READ_ONLY_WRITE_DENIED" {
		t.Fatalf("subagent write decision = %+v", subWrite)
	}
	if tg.ShouldChargeParentReadOnlyBucket("", tg.CategoryRead) != true ||
		tg.ShouldChargeParentReadOnlyBucket("sub-1", tg.CategoryRead) != false ||
		tg.ShouldChargeParentReadOnlyBucket("sub-1", tg.CategoryMeta) != false ||
		tg.ShouldChargeParentReadOnlyBucket("sub-1", tg.CategoryExec) != true {
		t.Fatalf("parent bucket charging rules regressed")
	}
}

func TestEvaluateReadOnlyEscalation_RollsBackReservationOnDenial(t *testing.T) {
	t.Parallel()
	manifest := baseManifest()
	escalated := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName:                "read_file",
		EscalationCategory:      tg.CategoryWrite,
		ReadOnlyExecMode:        tg.ReadOnlyExecAllow,
		ReadOnlyReservationHeld: true,
	})
	if escalated.Allowed || escalated.Code != "READ_ONLY_WRITE_DENIED" || !escalated.RollbackReadOnlyQuota {
		t.Fatalf("escalation decision = %+v", escalated)
	}
	helperEscalation := tg.EvaluateReadOnlyEscalation(manifest, tg.ReadOnlyRequest{
		ToolName:                "read_file",
		ReadOnlyReservationHeld: true,
	}, tg.CategoryExec)
	if helperEscalation.Allowed || !helperEscalation.RollbackReadOnlyQuota {
		t.Fatalf("helper escalation decision = %+v", helperEscalation)
	}
	allowed := tg.EvaluateReadOnlyPolicy(manifest, tg.ReadOnlyRequest{
		ToolName: "read_file", ReadOnlyReservationHeld: true,
	})
	if !allowed.Allowed || allowed.RollbackReadOnlyQuota {
		t.Fatalf("allowed decision = %+v", allowed)
	}
	if tg.ApplyReadOnlyQuotaRollback(tg.ReadOnlyDecision{Allowed: false}, true) !=
		(tg.ReadOnlyDecision{Allowed: false, RollbackReadOnlyQuota: true}) {
		t.Fatalf("rollback helper did not mark denied reservation")
	}
	if tg.ApplyReadOnlyQuotaRollback(tg.ReadOnlyDecision{Allowed: true}, true).RollbackReadOnlyQuota {
		t.Fatalf("rollback helper marked allowed decision")
	}
	if tg.ApplyReadOnlyQuotaRollback(tg.ReadOnlyDecision{Allowed: false}, false).RollbackReadOnlyQuota {
		t.Fatalf("rollback helper marked absent reservation")
	}
}

func TestEvaluateMetaDraft_BoundedExemption(t *testing.T) {
	t.Parallel()
	exhausted := tg.EvaluateMetaDraft(tg.CategoryMeta, 3, 3)
	if exhausted.Allowed || !exhausted.Exhausted || !exhausted.Exempt || exhausted.ChargeReadOnly {
		t.Fatalf("exhausted decision = %+v", exhausted)
	}
	remaining := tg.EvaluateMetaDraft(tg.CategoryMeta, 1, 3)
	if !remaining.Allowed || remaining.RemainingCredits != 2 || !remaining.Exempt {
		t.Fatalf("remaining decision = %+v", remaining)
	}
	unbounded := tg.EvaluateMetaDraft(tg.CategoryMeta, 99, 0)
	if !unbounded.Allowed || !unbounded.Exempt {
		t.Fatalf("unbounded decision = %+v", unbounded)
	}
	nonMeta := tg.EvaluateMetaDraft(tg.CategoryRead, 99, 1)
	if !nonMeta.Allowed || nonMeta.Exempt || nonMeta.Exhausted {
		t.Fatalf("non-meta decision = %+v", nonMeta)
	}
	policyDenied := tg.EvaluateReadOnlyPolicy(baseManifest(), tg.ReadOnlyRequest{
		ToolName:                "todo_draft",
		MetaDraftUsed:           2,
		MetaDraftLimit:          2,
		ReadOnlyReservationHeld: true,
	})
	if policyDenied.Allowed || policyDenied.Code != "META_DRAFT_BOUND_EXHAUSTED" ||
		!policyDenied.RollbackReadOnlyQuota {
		t.Fatalf("policy meta denial = %+v", policyDenied)
	}
}

func TestReclaimOrphansAfterFlushAck_FourConditions(t *testing.T) {
	t.Parallel()
	base := tg.InFlightSlot{
		SlotID:                  "orphan",
		Approved:                true,
		ExpectsStreamStart:      true,
		ApprovedStep:            1,
		ModelStepSeq:            2,
		ReadOnlyReservationHeld: true,
	}
	reclaimed := tg.ReclaimOrphansAfterFlushAck([]tg.InFlightSlot{base}, true, 2)
	requireLen(t, len(reclaimed.Reclaimed), 1)
	requireLen(t, len(reclaimed.Slots), 0)
	if reclaimed.Reclaimed[0].Reason != tg.OutcomeAbandonedPreExec ||
		reclaimed.Reclaimed[0].Slot.Outcome != tg.OutcomeAbandonedPreExec ||
		reclaimed.Reclaimed[0].Slot.ReadOnlyReservationHeld ||
		!reclaimed.Reclaimed[0].RollbackReadOnlyQuota {
		t.Fatalf("reclaimed slot = %+v", reclaimed.Reclaimed[0])
	}

	cases := []struct {
		name     string
		mutate   func(*tg.InFlightSlot)
		flushAck bool
		seq      int64
	}{
		{name: "no_flush_ack", mutate: func(*tg.InFlightSlot) {}, flushAck: false, seq: 2},
		{name: "no_stream_start_expectation", mutate: func(s *tg.InFlightSlot) { s.ExpectsStreamStart = false }, flushAck: true, seq: 2},
		{name: "stream_already_started", mutate: func(s *tg.InFlightSlot) { s.StreamStarted = true }, flushAck: true, seq: 2},
		{name: "not_approved", mutate: func(s *tg.InFlightSlot) { s.Approved = false }, flushAck: true, seq: 2},
		{name: "same_step", mutate: func(s *tg.InFlightSlot) { s.ApprovedStep = 2 }, flushAck: true, seq: 2},
		{name: "future_step", mutate: func(s *tg.InFlightSlot) { s.ApprovedStep = 3 }, flushAck: true, seq: 2},
		{name: "completed", mutate: func(s *tg.InFlightSlot) { s.Completed = true }, flushAck: true, seq: 2},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			slot := base
			tc.mutate(&slot)
			input := []tg.InFlightSlot{slot}
			result := tg.ReclaimOrphansAfterFlushAck(input, tc.flushAck, tc.seq)
			requireLen(t, len(result.Reclaimed), 0)
			requireLen(t, len(result.Slots), 1)
			if slot.Outcome != "" || input[0].Outcome != "" {
				t.Fatalf("input slot mutated: %+v", input[0])
			}
		})
	}
}

func TestAdvisory_SingleConsumptionAndUnsupportedPreservation(t *testing.T) {
	t.Parallel()
	pending := tg.AppendPendingAdvisory("", "  A  ")
	if pending != "A" {
		t.Fatalf("pending = %q", pending)
	}
	pending = tg.AppendPendingAdvisory(pending, "A")
	if pending != "A" {
		t.Fatalf("duplicate advisory was appended: %q", pending)
	}
	pending = tg.AppendAdvisoryContext(pending, "B")
	if pending != "A\n\nB" {
		t.Fatalf("combined advisory = %q", pending)
	}

	unsupported := tg.DeliverPendingAdvisory(pending, false)
	if unsupported.Preserved != true || len(unsupported.Delivered) != 0 ||
		!equalStrings(unsupported.Remaining, []string{"A", "B"}) {
		t.Fatalf("unsupported delivery = %+v", unsupported)
	}
	again := tg.DeliverPendingAdvisory(pending, false)
	if !again.Preserved || !equalStrings(again.Remaining, []string{"A", "B"}) {
		t.Fatalf("unsupported delivery consumed advisory: %+v", again)
	}
	supported := tg.DeliverPendingAdvisory(pending, true)
	if supported.Preserved || !equalStrings(supported.Delivered, []string{"A", "B"}) ||
		len(supported.Remaining) != 0 {
		t.Fatalf("supported delivery = %+v", supported)
	}
	delivered, remaining := tg.ConsumePendingAdvisory(pending)
	if delivered != pending || remaining != "" {
		t.Fatalf("consume = %q / %q", delivered, remaining)
	}
	if second, rest := tg.ConsumePendingAdvisory(remaining); second != "" || rest != "" {
		t.Fatalf("second consume = %q / %q", second, rest)
	}
	if got := tg.RemoveAdvisoryPart(pending, "A"); got != "B" {
		t.Fatalf("remove A = %q", got)
	}
	if got := tg.RemovePendingAdvisory("prefix B suffix", "B"); got != "prefix  suffix" {
		t.Fatalf("remove embedded advisory = %q", got)
	}
	if got := tg.RemovePendingAdvisory(pending, "missing"); got != pending {
		t.Fatalf("remove missing = %q", got)
	}
	if got := tg.AppendPendingAdvisory("prefix A suffix", "A"); got != "prefix A suffix" {
		t.Fatalf("embedded duplicate was appended: %q", got)
	}
	sliceDelivery := tg.DeliverAdvisories([]string{"A", " ", "B"}, false)
	if !sliceDelivery.Preserved || !equalStrings(sliceDelivery.Remaining, []string{"A", "B"}) {
		t.Fatalf("slice delivery = %+v", sliceDelivery)
	}
	if empty := tg.DeliverPendingAdvisory("   ", true); len(empty.Delivered) != 0 || empty.Preserved {
		t.Fatalf("empty delivery = %+v", empty)
	}
}

func TestHandoffDenialReason_GenericAndPostCheckpointGuidance(t *testing.T) {
	t.Parallel()
	readOnly := tg.HandoffDenialReason(tg.HandoffDrainingReadOnly, "checkpoint_tool")
	if !strings.Contains(readOnly, "HANDOFF_DRAINING") ||
		!strings.Contains(readOnly, "checkpoint_tool") ||
		!strings.Contains(readOnly, "file:line:function") {
		t.Fatalf("read-only handoff reason = %q", readOnly)
	}
	grace := tg.HandoffDenialReason(tg.HandoffDrainingGraceExhausted, "exec_checkpoint")
	if !strings.Contains(grace, "exec_checkpoint") || !strings.Contains(grace, "grace") {
		t.Fatalf("grace handoff reason = %q", grace)
	}
	fallback := tg.HandoffDenialReason(tg.HandoffDrainingReadOnly, "  ")
	if !strings.Contains(fallback, "the checkpoint tool") {
		t.Fatalf("fallback handoff reason = %q", fallback)
	}
	ready := tg.HandoffDenialReason(tg.HandoffCheckpointReady, "checkpoint_tool")
	if ready != tg.PostCheckpointHandoffGuidance() {
		t.Fatalf("ready reason does not match fixed guidance: %q", ready)
	}
	if !strings.Contains(ready, "stop calling tools") || strings.Contains(ready, "checkpoint_tool") {
		t.Fatalf("post-checkpoint guidance must tell agent to stop calling tools: %q", ready)
	}
	if got := tg.HandoffDenialReason(tg.HandoffNone, "checkpoint_tool"); got != "" {
		t.Fatalf("none handoff reason = %q", got)
	}
}
