package domain_test

import (
	"strings"
	"testing"

	tg "github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
)

func baseManifest() tg.ToolManifest {
	return tg.ToolManifest{
		Builtins: []tg.BuiltinToolSpec{
			{Name: "Bash", Category: tg.CategoryExec, ExpectsStreamStart: true},
			{Name: "shell", Category: tg.CategoryExec, ExpectsStreamStart: true},
			{Name: "PowerShell", Category: tg.CategoryExec, ExpectsStreamStart: true},
			{Name: "run_cmd", Category: tg.CategoryExec, ExpectsStreamStart: true},
			{Name: "write_stdin", Category: tg.CategoryExec, ExpectsStreamStart: false},
			{Name: "apply_patch", Category: tg.CategoryWrite, ExpectsStreamStart: true},
			{Name: "write_file", Category: tg.CategoryWrite, ExpectsStreamStart: true},
			{Name: "read_file", Category: tg.CategoryRead, PathArgKeys: []string{"path"}, ExpectsStreamStart: true},
			{Name: "view", Category: tg.CategoryRead, PathArgKeys: []string{"file_path"}, ExpectsStreamStart: false},
			{Name: "web_search", Category: tg.CategoryRead, ExpectsStreamStart: true},
			{Name: "todo_draft", Category: tg.CategoryMeta, ExpectsStreamStart: false},
			{Name: "mystery_tool", Category: tg.CategoryUnspecified},
		},
		HostTools: []tg.HostToolSpec{
			{Name: "submit_plan", Category: tg.CategoryMeta, RequiresNonHostDrain: true},
			{Name: "post_note", Category: tg.CategoryMeta, RequiresNonHostDrain: false},
		},
		MCPReadOnlyWhitelist: []string{"mcp__docs__search"},
	}
}

func hasString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func requireLen(t *testing.T, got, want int) {
	t.Helper()
	if got != want {
		t.Fatalf("length = %d, want %d", got, want)
	}
}

func TestCorrelateObservation_CodexShellStringAndArrayParity(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	slots, created := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "Bash",
		ArgumentsJSON: []byte(`{"command":"grep -n foo a.go"}`),
	})
	if !created.Created || created.Matched {
		t.Fatalf("hook result = %+v, want independent creation", created)
	}
	requireLen(t, len(slots), 1)
	if slots[0].EffectiveCategory != tg.CategoryExec || slots[0].CanonicalToolFamily != "shell" {
		t.Fatalf("slot classification = %s/%s", slots[0].EffectiveCategory, slots[0].CanonicalToolFamily)
	}
	if !hasString(slots[0].SubjectKeys, "EXEC|shell|grep -n foo a.go") {
		t.Fatalf("subject keys = %v", slots[0].SubjectKeys)
	}
	slotID := slots[0].SlotID

	slots, matched := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:     tg.ObservationKindStreamStart,
		Channel:  tg.ChannelStream,
		ToolName: "shell",
		ArgumentsJSON: []byte(
			`{"command":["/bin/bash","-lc","grep -n foo a.go"],"cwd":"/workspace"}`,
		),
	})
	if !matched.Matched || matched.Tier != tg.MatchTierSubject || matched.Created {
		t.Fatalf("stream result = %+v, want Tier-2 match", matched)
	}
	requireLen(t, len(slots), 1)
	if slots[0].SlotID != slotID || !slots[0].StreamStarted {
		t.Fatalf("slot after stream start = %+v", slots[0])
	}
}

func TestCorrelateObservation_CodexCrossChannelDistinctIDsMergeAndPreventOrphanReclaim(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	slots, approved := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolCallID:    "hook-a",
		ToolName:      "Bash",
		ArgumentsJSON: []byte(`{"command":"grep -n foo a.go"}`),
		ApprovedStep:  1,
		ModelStepSeq:  1,
	})
	if !approved.Created || approved.Matched {
		t.Fatalf("hook approval result = %+v", approved)
	}
	requireLen(t, len(slots), 1)
	slots, started := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolCallID:    "item-a",
		ToolName:      "Bash",
		ArgumentsJSON: []byte(`{"command":["/bin/bash","-lc","grep -n foo a.go"]}`),
		ApprovedStep:  1,
		ModelStepSeq:  1,
	})
	if !started.Matched || started.Created || started.Tier != tg.MatchTierSubject {
		t.Fatalf("cross-channel Codex start = %+v, slots = %+v", started, slots)
	}
	requireLen(t, len(slots), 1)
	if slots[0].SlotID != approved.SlotID || !slots[0].StreamStarted ||
		!hasString(slots[0].BoundIDs, "hook-a") || !hasString(slots[0].BoundIDs, "item-a") {
		t.Fatalf("cross-channel alias slot = %+v", slots[0])
	}
	reclaim := tg.ReclaimOrphansAfterFlushAck(slots, true, 2)
	if len(reclaim.Reclaimed) != 0 || len(reclaim.Slots) != 1 {
		t.Fatalf("started cross-channel slot was reclaimed: %+v", reclaim)
	}
}

func TestCorrelateObservation_CrossChannelAliasPreservesAmbiguousSiblings(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	args := []byte(`{"command":"echo same"}`)
	slots, _ := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind: tg.ObservationKindPreTool, Channel: tg.ChannelHook,
		ToolCallID: "hook-a", ToolName: "Bash", ArgumentsJSON: args,
	})
	slots, _ = tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind: tg.ObservationKindPreTool, Channel: tg.ChannelHook,
		ToolCallID: "hook-b", ToolName: "Bash", ArgumentsJSON: args,
	})
	requireLen(t, len(slots), 2)

	slots, started := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind: tg.ObservationKindStreamStart, Channel: tg.ChannelStream,
		ToolCallID: "item-a", ToolName: "Bash", ArgumentsJSON: args,
	})
	if !started.Created || started.Matched {
		t.Fatalf("ambiguous cross-channel alias stole a sibling: %+v", started)
	}
	requireLen(t, len(slots), 3)
	if slots[0].StreamStarted || slots[1].StreamStarted || !slots[2].StreamStarted {
		t.Fatalf("ambiguous cross-channel start binding = %+v", slots)
	}
}

func TestCorrelateObservation_CopilotModifiedArgumentsDualBinding(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	original := []byte(`{"command":"cat a.go"}`)
	modified := []byte(`{"command":"sed -n '1,5p' a.go"}`)
	slots, created := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:                  tg.ObservationKindPreTool,
		Channel:               tg.ChannelHook,
		ToolName:              "bash",
		ArgumentsJSON:         original,
		ModifiedArgumentsJSON: modified,
	})
	if !created.Created {
		t.Fatalf("hook result = %+v, want creation", created)
	}
	requireLen(t, len(slots), 1)
	requireLen(t, len(slots[0].SubjectKeys), 2)

	slots, matched := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolCallID:    "call_abc123",
		ToolName:      "bash",
		ArgumentsJSON: modified,
	})
	if !matched.Matched || matched.Tier != tg.MatchTierSubject {
		t.Fatalf("stream result = %+v, want Tier-2 match", matched)
	}
	if !hasString(slots[0].BoundIDs, "call_abc123") {
		t.Fatalf("bound ids = %v", slots[0].BoundIDs)
	}
	slots, completed := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamComplete,
		Channel:       tg.ChannelStream,
		ToolCallID:    "call_abc123",
		ToolName:      "bash",
		ArgumentsJSON: []byte(`{"command":`),
	})
	if !completed.Matched || completed.Tier != tg.MatchTierID || !slots[0].Completed {
		t.Fatalf("complete result = %+v, slot = %+v", completed, slots[0])
	}
	requireLen(t, len(slots[0].SubjectKeys), 2)
}

func TestCorrelateObservation_ClaudeTruncatedStartUsesToolCallID(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	slots, created := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelPermission,
		ToolCallID:    "toolu_01",
		ToolName:      "Bash",
		ArgumentsJSON: []byte(`{"command":"go test ./..."}`),
	})
	if !created.Created {
		t.Fatalf("hook result = %+v, want creation", created)
	}
	slots, started := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolCallID:    "toolu_01",
		ToolName:      "Bash",
		ArgumentsJSON: []byte(`{"command":"go test \"unterminated`),
	})
	if !started.Matched || started.Tier != tg.MatchTierID || !slots[0].StreamStarted {
		t.Fatalf("truncated start result = %+v, slot = %+v", started, slots[0])
	}
	requireLen(t, len(slots), 1)
	requireLen(t, len(slots[0].SubjectKeys), 1)

	slots, completed := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:       tg.ObservationKindStreamComplete,
		Channel:    tg.ChannelStream,
		ToolCallID: "toolu_01",
		ToolName:   "Bash",
	})
	if !completed.Matched || completed.Tier != tg.MatchTierID || !slots[0].Completed {
		t.Fatalf("complete result = %+v, slot = %+v", completed, slots[0])
	}
}

func TestCorrelateObservation_TierOneShortCircuitsBeforeSubject(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	slots, _ := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolCallID:    "id-1",
		ToolName:      "shell",
		ArgumentsJSON: []byte(`{"command":"echo safe"}`),
	})
	slots, result := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:                  tg.ObservationKindStreamStart,
		Channel:               tg.ChannelStream,
		ToolCallID:            "id-1",
		ToolName:              "shell",
		ArgumentsJSON:         []byte(`{"command":"echo different"}`),
		ModifiedArgumentsJSON: []byte(`{`),
	})
	if !result.Matched || result.Tier != tg.MatchTierID {
		t.Fatalf("result = %+v, want Tier-1", result)
	}
	requireLen(t, len(slots), 1)
	requireLen(t, len(slots[0].SubjectKeys), 1)
	if hasString(slots[0].SubjectKeys, "EXEC|shell|echo different") {
		t.Fatalf("Tier-1 parsed mismatched subject: %v", slots[0].SubjectKeys)
	}
}

func TestCorrelateObservation_NoStealingBetweenConcurrentBash(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	slots, first := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "shell",
		ArgumentsJSON: []byte(`{"command":"echo one"}`),
	})
	slots, second := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "shell",
		ArgumentsJSON: []byte(`{"command":"echo two"}`),
	})
	requireLen(t, len(slots), 2)

	slots, third := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "shell",
		ArgumentsJSON: []byte(`{"command":"echo three"}`),
	})
	if !third.Created || third.Matched {
		t.Fatalf("third start result = %+v, want independent slot", third)
	}
	requireLen(t, len(slots), 3)
	if slots[0].StreamStarted || slots[1].StreamStarted || !slots[2].StreamStarted {
		t.Fatalf("unexpected stream start binding: %+v", slots)
	}
	if slots[0].SlotID != first.SlotID || slots[1].SlotID != second.SlotID {
		t.Fatalf("slot identities changed")
	}

	slots, firstStart := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "shell",
		ArgumentsJSON: []byte(`{"command":"echo one"}`),
	})
	if !firstStart.Matched || firstStart.SlotID != first.SlotID || slots[1].StreamStarted {
		t.Fatalf("first start = %+v, slots = %+v", firstStart, slots)
	}

	slots, orphan := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamComplete,
		Channel:       tg.ChannelStream,
		ToolName:      "shell",
		ArgumentsJSON: []byte(`{"command":"echo ghost"}`),
	})
	if orphan.Matched || orphan.Created || !orphan.IgnoredOrphan {
		t.Fatalf("orphan result = %+v, want ignored orphan", orphan)
	}
	requireLen(t, len(slots), 3)
	if slots[1].Completed || slots[2].Completed {
		t.Fatalf("orphan completion stole a slot: %+v", slots)
	}
}

func TestCorrelateObservation_DistinctKnownIDsWithIdenticalArgumentsDoNotCollapse(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	args := []byte(`{"command":"echo same"}`)
	slots, first := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolCallID:    "call-1",
		ToolName:      "Bash",
		ArgumentsJSON: args,
	})
	if !first.Created || first.Matched {
		t.Fatalf("first result = %+v, want independent creation", first)
	}
	slots, second := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolCallID:    "call-2",
		ToolName:      "Bash",
		ArgumentsJSON: args,
	})
	if !second.Created || second.Matched {
		t.Fatalf("second identical call collapsed into sibling: %+v", second)
	}
	requireLen(t, len(slots), 2)
	if slots[0].SlotID != first.SlotID || slots[1].SlotID != second.SlotID {
		t.Fatalf("slot identities changed: %+v", slots)
	}
	if hasString(slots[0].BoundIDs, "call-2") || !hasString(slots[1].BoundIDs, "call-2") {
		t.Fatalf("call-2 bound to wrong slot: %+v", slots)
	}

	slots, start := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolCallID:    "call-2",
		ToolName:      "Bash",
		ArgumentsJSON: args,
	})
	if !start.Matched || start.Tier != tg.MatchTierID || start.SlotID != second.SlotID {
		t.Fatalf("tier1 call-2 start = %+v, slots = %+v", start, slots)
	}
	if slots[0].StreamStarted || !slots[1].StreamStarted {
		t.Fatalf("stream start bound wrong sibling: %+v", slots)
	}

	slots, ambiguous := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "Bash",
		ArgumentsJSON: args,
	})
	if !ambiguous.Created || ambiguous.Matched {
		t.Fatalf("ambiguous identity-less subject match stole sibling: %+v", ambiguous)
	}
	requireLen(t, len(slots), 3)
}

func TestCorrelateObservation_EmptySubjectFallbackFiltersExpectsStreamStart(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	eligible := tg.InFlightSlot{
		SlotID:              "bash-slot",
		ToolName:            "Bash",
		EffectiveCategory:   tg.CategoryExec,
		CanonicalToolFamily: "shell",
		ExpectsStreamStart:  true,
		Approved:            true,
	}
	nonStreaming := tg.InFlightSlot{
		SlotID:              "write-stdin-slot",
		ToolName:            "write_stdin",
		EffectiveCategory:   tg.CategoryExec,
		CanonicalToolFamily: "shell",
		ExpectsStreamStart:  false,
		Approved:            true,
	}
	obs := tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "Bash",
		ArgumentsJSON: []byte(`null`),
	}
	slots, matched := tg.CorrelateObservation(domain, []tg.InFlightSlot{eligible, nonStreaming}, obs)
	if !matched.Matched || matched.SlotID != "bash-slot" ||
		matched.Reason != "tier2_empty_subject_unique_fallback" {
		t.Fatalf("non-streaming sibling broke eligible fallback: %+v", matched)
	}
	requireLen(t, len(slots), 2)
	if !slots[0].StreamStarted || slots[1].StreamStarted {
		t.Fatalf("fallback bound wrong slot: %+v", slots)
	}

	ambiguousSlots, ambiguous := tg.CorrelateObservation(
		domain,
		[]tg.InFlightSlot{eligible, eligible, nonStreaming},
		obs,
	)
	if !ambiguous.Created || ambiguous.Matched {
		t.Fatalf("multiple eligible stream slots should stay ambiguous: %+v", ambiguous)
	}
	requireLen(t, len(ambiguousSlots), 4)
	if ambiguousSlots[0].StreamStarted || ambiguousSlots[1].StreamStarted ||
		ambiguousSlots[2].StreamStarted {
		t.Fatalf("ambiguous fallback stole a slot: %+v", ambiguousSlots)
	}

	unapproved := eligible
	unapproved.SlotID = "unapproved-slot"
	unapproved.Approved = false
	unapprovedSlots, created := tg.CorrelateObservation(
		domain,
		[]tg.InFlightSlot{unapproved, nonStreaming},
		obs,
	)
	if !created.Created || created.Matched {
		t.Fatalf("unapproved slot must not be eligible fallback: %+v", created)
	}
	requireLen(t, len(unapprovedSlots), 3)
}

func TestCorrelateObservation_EmptyChangesUniqueFallbackOnly(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	patch := []byte(`{"input":"*** Begin Patch\n*** Update File: /workspace/a.go\n*** Add File: ./b.go\n*** End Patch\n"}`)
	slots, _ := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "apply_patch",
		ArgumentsJSON: patch,
	})
	requireLen(t, len(slots), 1)
	if !hasString(slots[0].SubjectKeys, "WRITE|apply_patch|a.go\nb.go") {
		t.Fatalf("patch subject keys = %v", slots[0].SubjectKeys)
	}
	slots, matched := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "apply_patch",
		ArgumentsJSON: []byte(`{"changes":[]}`),
	})
	if !matched.Matched || matched.Tier != tg.MatchTierSubject ||
		matched.Reason != "tier2_empty_subject_unique_fallback" {
		t.Fatalf("empty changes result = %+v", matched)
	}
	requireLen(t, len(slots), 1)
	if !slots[0].StreamStarted {
		t.Fatalf("unique fallback did not bind stream start")
	}

	twoSlots, _ := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "apply_patch",
		ArgumentsJSON: []byte(`{"input":"*** Update File: /workspace/a.go\n"}`),
	})
	twoSlots, _ = tg.CorrelateObservation(domain, twoSlots, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "apply_patch",
		ArgumentsJSON: []byte(`{"input":"*** Update File: /workspace/b.go\n"}`),
	})
	twoSlots, ambiguous := tg.CorrelateObservation(domain, twoSlots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "apply_patch",
		ArgumentsJSON: []byte(`{"changes":[]}`),
	})
	if !ambiguous.Created || ambiguous.Matched {
		t.Fatalf("ambiguous fallback result = %+v, want independent slot", ambiguous)
	}
	requireLen(t, len(twoSlots), 3)
	if twoSlots[0].StreamStarted || twoSlots[1].StreamStarted {
		t.Fatalf("empty fallback stole among multiple candidates: %+v", twoSlots)
	}

	oneSlot, _ := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "apply_patch",
		ArgumentsJSON: []byte(`{"input":"*** Update File: /workspace/z.go\n"}`),
	})
	oneSlot, mismatch := tg.CorrelateObservation(domain, oneSlot, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "apply_patch",
		ArgumentsJSON: []byte(`{"changes":[{"path":"./q.go"}]}`),
	})
	if !mismatch.Created || mismatch.Matched || oneSlot[0].StreamStarted {
		t.Fatalf("non-empty mismatch result = %+v, slots = %+v", mismatch, oneSlot)
	}
}

func TestNormalizeSubjectPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		workDir string
		want    string
	}{
		{name: "absolute under workdir", raw: "/workspace/a.go", workDir: "/workspace", want: "a.go"},
		{name: "relative dot", raw: "./a.go", workDir: "/workspace", want: "a.go"},
		{name: "parent collapse", raw: "/workspace/dir/../a.go", workDir: "/workspace", want: "a.go"},
		{name: "windows slash", raw: `/workspace\sub\b.go`, workDir: "/workspace", want: "sub/b.go"},
		{name: "file uri", raw: "file:///workspace/a.go", workDir: "/workspace", want: "a.go"},
		{name: "outside workdir", raw: "/other/a.go", workDir: "/workspace", want: "/other/a.go"},
		{name: "empty", raw: "   ", workDir: "/workspace", want: ""},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tg.NormalizeSubjectPath(tc.raw, tc.workDir); got != tc.want {
				t.Fatalf("NormalizeSubjectPath(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestCorrelateObservation_PathPatchAndWebSearchSubjects(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	slots, _ := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "read_file",
		ArgumentsJSON: []byte(`{"path":"/workspace/dir/../a.go"}`),
	})
	slots, readMatch := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "read_file",
		ArgumentsJSON: []byte(`{"path":"./a.go"}`),
	})
	if !readMatch.Matched || readMatch.Tier != tg.MatchTierSubject {
		t.Fatalf("read match = %+v", readMatch)
	}

	slots, _ = tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "web_search",
		ArgumentsJSON: []byte(`{"query":"  alpha   beta   "}`),
	})
	slots, webMatch := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "web_search",
		ArgumentsJSON: []byte(`{"query":"alpha beta"}`),
	})
	if !webMatch.Matched || !hasString(slots[len(slots)-1].SubjectKeys, "READ|web_search|alpha beta") {
		t.Fatalf("web match = %+v, slots = %+v", webMatch, slots)
	}

	slots, _ = tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "apply_patch",
		ArgumentsJSON: []byte(`{"input":"*** Update File: /workspace/a.go\n*** Add File: ./b.go\n"}`),
	})
	_, patchMatch := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "apply_patch",
		ArgumentsJSON: []byte(`{"changes":[{"path":"./b.go"},{"path":"/workspace/a.go"}]}`),
	})
	if !patchMatch.Matched || patchMatch.Tier != tg.MatchTierSubject {
		t.Fatalf("patch match = %+v", patchMatch)
	}
}

func TestExtractSubject_RealPluginFamiliesAndChangeShapes(t *testing.T) {
	t.Parallel()
	for input, want := range map[string]string{
		"commandExecution":  "shell",
		"command_execution": "shell",
		"fileChange":        "apply_patch",
		"file_change":       "apply_patch",
		"patch":             "apply_patch",
	} {
		if got := tg.CanonicalToolFamily(input); got != want {
			t.Fatalf("CanonicalToolFamily(%q) = %q, want %q", input, got, want)
		}
	}
	options := tg.ExtractSubject(
		tg.CategoryExec, "shell",
		[]byte(`{"command":["bash","--login","--noprofile","-o","pipefail","-lc","grep -n foo a.go"]}`),
		nil, "/workspace",
	)
	plain := tg.ExtractSubject(
		tg.CategoryExec, "shell", []byte(`{"command":"grep -n foo a.go"}`), nil, "/workspace",
	)
	if options.PrimarySubjectKey != plain.PrimarySubjectKey ||
		options.PrimarySubjectKey != "EXEC|shell|grep -n foo a.go" {
		t.Fatalf("option wrapper keys = %q / %q", options.PrimarySubjectKey, plain.PrimarySubjectKey)
	}

	arrayChanges := tg.ExtractSubject(
		tg.CategoryWrite, "fileChange",
		[]byte(`[{"path":"/workspace/b.go"},{"path":"./a.go"}]`),
		nil, "/workspace",
	)
	if arrayChanges.PrimarySubjectKey != "WRITE|apply_patch|a.go\nb.go" {
		t.Fatalf("array changes subject = %q", arrayChanges.PrimarySubjectKey)
	}
	mapChanges := tg.ExtractSubject(
		tg.CategoryWrite, "apply_patch",
		[]byte(`{"changes":{"b.go":"update","a.go":{"kind":"update"}}}`),
		nil, "/workspace",
	)
	if mapChanges.PrimarySubjectKey != "WRITE|apply_patch|a.go\nb.go" {
		t.Fatalf("map changes subject = %q", mapChanges.PrimarySubjectKey)
	}
}

func TestExtractSubject_ShellUnwrapMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		a    string
		b    string
		want string
	}{
		{
			name: "string_vs_bash_array",
			a:    `{"command":"grep -n foo a.go"}`,
			b:    `{"command":["/bin/bash","-lc","grep -n foo a.go"]}`,
			want: "grep -n foo a.go",
		},
		{
			name: "nested_shell_wrapper",
			a:    `{"command":"bash -lc 'ls -la'"}`,
			b:    `{"command":["sh","-c","ls -la"]}`,
			want: "ls -la",
		},
		{
			name: "powershell_wrapper",
			a:    `{"command":"powershell -Command 'Get-ChildItem -Force'"}`,
			b:    `{"cmd":["pwsh","-Command","Get-ChildItem -Force"]}`,
			want: "Get-ChildItem -Force",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			left := tg.ExtractSubject(tg.CategoryExec, "shell", []byte(tc.a), nil, "/workspace")
			right := tg.ExtractSubject(tg.CategoryExec, "shell", []byte(tc.b), nil, "/workspace")
			if left.PrimarySubject != tc.want || right.PrimarySubject != tc.want {
				t.Fatalf("subjects = %q / %q, want %q", left.PrimarySubject, right.PrimarySubject, tc.want)
			}
			if left.PrimarySubjectKey != right.PrimarySubjectKey {
				t.Fatalf("keys differ: %q vs %q", left.PrimarySubjectKey, right.PrimarySubjectKey)
			}
		})
	}
}

func TestExtractSubject_MCPWebAndDeterministicHash(t *testing.T) {
	t.Parallel()
	web := tg.ExtractSubject(tg.CategoryRead, "web_search", []byte(`{"q":"  foo   bar "}`), nil, "/workspace")
	if web.PrimarySubjectKey != "READ|web_search|foo bar" {
		t.Fatalf("web key = %q", web.PrimarySubjectKey)
	}
	left := tg.ExtractSubject(tg.CategoryRead, "MCP__Docs__Search", []byte(`{"b":2,"a":1}`), nil, "/workspace")
	right := tg.ExtractSubject(tg.CategoryRead, "MCP__Docs__Search", []byte(`{"a":1,"b":2}`), nil, "/workspace")
	if left.PrimarySubjectKey != right.PrimarySubjectKey {
		t.Fatalf("MCP canonical order mismatch: %q vs %q", left.PrimarySubjectKey, right.PrimarySubjectKey)
	}
	if !strings.HasPrefix(left.PrimarySubject, "json:") || left.ToolFamily != "mcp__docs__search" {
		t.Fatalf("MCP fingerprint = %+v", left)
	}
	different := tg.ExtractSubject(tg.CategoryRead, "MCP__Docs__Search", []byte(`{"a":1,"b":3}`), nil, "/workspace")
	if different.PrimarySubjectKey == left.PrimarySubjectKey {
		t.Fatalf("MCP distinct arguments produced same key")
	}
	invalidLeft := tg.ExtractSubject(tg.CategoryUnspecified, "custom_tool", []byte("{bad"), nil, "/workspace")
	invalidRight := tg.ExtractSubject(tg.CategoryUnspecified, "custom_tool", []byte("{bad"), nil, "/workspace")
	if invalidLeft.PrimarySubjectKey == "" || invalidLeft.PrimarySubjectKey != invalidRight.PrimarySubjectKey {
		t.Fatalf("invalid JSON hash not deterministic: %+v / %+v", invalidLeft, invalidRight)
	}
}

func TestCorrelateObservation_DefensiveCopiesAndFamilyNormalization(t *testing.T) {
	t.Parallel()
	domain := tg.TurnGateDomain{Manifest: baseManifest(), WorkDir: "/workspace"}
	slots, _ := tg.CorrelateObservation(domain, nil, tg.ToolObservation{
		Kind:          tg.ObservationKindPreTool,
		Channel:       tg.ChannelHook,
		ToolName:      "PowerShell",
		ArgumentsJSON: []byte(`{"command":"Get-Location"}`),
	})
	requireLen(t, len(slots), 1)
	if slots[0].CanonicalToolFamily != "shell" || slots[0].EffectiveCategory != tg.CategoryExec {
		t.Fatalf("case-insensitive alias lookup failed: %+v", slots[0])
	}
	beforeKeys := append([]string(nil), slots[0].SubjectKeys...)
	updated, next := tg.CorrelateObservation(domain, slots, tg.ToolObservation{
		Kind:          tg.ObservationKindStreamStart,
		Channel:       tg.ChannelStream,
		ToolName:      "shell",
		ArgumentsJSON: []byte(`{"command":"Get-Location"}`),
	})
	if !next.Matched || !updated[0].StreamStarted {
		t.Fatalf("family normalization match failed: %+v", next)
	}
	if !equalStrings(slots[0].SubjectKeys, beforeKeys) || slots[0].StreamStarted {
		t.Fatalf("CorrelateObservation mutated caller-owned input slot")
	}
}
