# Tasks: Slice 115a — caller source fencing, node gating, run lineage

**Feature**: `specs/115a-caller-source-fencing-and-lineage-state/`
**Blueprint**: `docs/stage8/115a-caller-source-fencing-and-lineage-state.md`
**Batch**: 22 — three sequentially executed, independently verifiable sub-slices sharing this spec
directory. This file is the single task board for the batch; only T001–T016 are executed by the
`115a-1` agent.

Legend: `[x]` done in this workspace. TDD order: every RED test task precedes its implementation task.

Scope is limited to the files named by the blueprint plus this spec directory. No git command
(`add`/`commit`/`push`/`checkout`/`reset`/`clean`/`status`) was run by the agent; the host captures
the workspace.

## Phase 1 — Spec-first artifacts (this agent)

- [x] T001 Author `spec.md`: problem statement, US1–US5, FR-001..FR-018, in/out-of-scope file lists, success criteria.
- [x] T002 Author `plan.md`: Constitution Check table (I–VI + no-golden + no-git), exact file table for all 3 sub-slices, helper signatures, data-flow diagram, decisions D1–D6, empty `Complexity Tracking`.
- [x] T003 Author `research.md`: R1 fence location, R2 zero-value compatibility, R3 JSON round-trip of `source,omitempty`, R4 why `RunActor` owns merge-host trap cards, R5 lineage inheritance in `UpsertRun`, R6 why `mergePendingInterjections` carries `Source`.
- [x] T004 Author `data-model.md`: `CallerKind`, `CallerSource`, sanitize table, `ConversationEntry.Source`, `DecisionCard.Source`, `RunSummary.CreatedBy`/`MCPLineageDepth`, persistence/state-sync matrix, fence grammar.
- [x] T005 Author `contracts/caller-source-fencing.md`: C1 session type, C2 exact fence strings, C3 node gate, C4 lineage, C5 `RunClient`, C6 non-goals.
- [x] T006 Author `quickstart.md`: targeted RED/GREEN commands and full gate sequence.
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — Sub-slice `115a-1` (session + worker)

### RED

- [x] T008 Add `TestCallerSource_SanitizeAndInterjectionPromptFencing` to `internal/session/gates_test.go` with subtests (i) sanitize table, (ii) `EffectiveKind`/`Normalize`, (iii) exact mixed-batch `PreToolUse` fence including per-item IDs and a single confirmation marker, (iv) byte-exact human `PreToolUse` pass-through, (v) exact pre-turn prompt via the `RunWorkPhase` harness for both a mixed batch (paused for confirmation) and a human-only batch.
- [x] T009 Run the focused RED gate and record the failure evidence below.

RED evidence — `go test ./internal/session/ -run 'TestCallerSource_SanitizeAndInterjectionPromptFencing' -count=1`:

```text
# github.com/lonegunmanb/sofa/internal/session_test [github.com/lonegunmanb/sofa/internal/session.test]
internal/session/gates_test.go:346:41: undefined: session.SanitizeClientName
internal/session/gates_test.go:347:38: undefined: session.SanitizeClientName
internal/session/gates_test.go:348:38: undefined: session.SanitizeClientName
internal/session/gates_test.go:349:41: undefined: session.SanitizeClientName
internal/session/gates_test.go:350:34: undefined: session.SanitizeClientName
internal/session/gates_test.go:351:25: undefined: session.SanitizeClientName
internal/session/gates_test.go:352:52: undefined: session.SanitizeClientName
internal/session/gates_test.go:354:32: undefined: session.SanitizeClientName
internal/session/gates_test.go:358:27: undefined: session.CallerKindHuman
internal/session/gates_test.go:358:52: undefined: session.CallerSource
internal/session/gates_test.go:358:52: too many errors
FAIL	github.com/lonegunmanb/sofa/internal/session [build failed]
```

- [x] T010 Add `MergePendingInterjectionsForTest` to `internal/worker/runner/export_test.go` and `TestMergePendingInterjectionsPreservesCallerSource` to `internal/worker/runner/runner_test.go`.
- [x] T011 Run the focused RED gate and record the failure evidence below.

RED evidence — `go test ./internal/worker/runner/ -run 'TestMergePendingInterjectionsPreservesCallerSource' -count=1`:

```text
# github.com/lonegunmanb/sofa/internal/worker/runner_test [github.com/lonegunmanb/sofa/internal/worker/runner.test]
internal/worker/runner/runner_test.go:4258:4: unknown field Source in struct literal of type "github.com/lonegunmanb/sofa/internal/session".HumanInterjection
internal/worker/runner/runner_test.go:4258:21: undefined: session.CallerSource
internal/worker/runner/runner_test.go:4258:48: undefined: session.CallerKindMCP
internal/worker/runner/runner_test.go:4261:27: undefined: session.CallerKindMCP
internal/worker/runner/runner_test.go:4261:53: entries[0].Source undefined (type "github.com/lonegunmanb/sofa/internal/session".ConversationEntry has no field or method Source)
internal/worker/runner/runner_test.go:4262:44: entries[0].Source undefined (type "github.com/lonegunmanb/sofa/internal/session".ConversationEntry has no field or method Source)
internal/worker/runner/runner_test.go:4274:27: undefined: session.CallerSource
internal/worker/runner/runner_test.go:4274:54: undefined: session.CallerKindHuman
internal/worker/runner/runner_test.go:4274:83: entries[0].Source undefined (type "github.com/lonegunmanb/sofa/internal/session".ConversationEntry has no field or method Source)
internal/worker/runner/runner_test.go:4275:27: undefined: session.CallerKindHuman
internal/worker/runner/runner_test.go:4275:27: too many errors
FAIL	github.com/lonegunmanb/sofa/internal/worker/runner [build failed]
```

### GREEN

- [x] T012 `internal/session/diary.go`: `CallerKind`/`CallerKindHuman`/`CallerKindMCP`, `CallerSource` + `EffectiveKind` + `Normalize`, `SanitizeClientName`, `FormatInterjectionForLLM`; `Source` on `HumanInterjection` and `ConversationEntry`; MCP headings in `writeConversationEntry`.
- [x] T013 `internal/session/gates.go`: `formatInterjectionsContext` renders each body through `FormatInterjectionForLLM` and switches to `[Board Interjection]` when the batch contains MCP.
- [x] T014 `internal/session/runner.go`: `mergePreTurnInterjections` renders each body through `FormatInterjectionForLLM` and switches to `## Latest Board Messages` when the batch contains MCP.
- [x] T015 `internal/worker/runner/worker_runner.go`: `mergePendingInterjections` copies `Source: item.Source.Normalize()` into every synthesized entry, leaving identity matching, `Archived` skipping, `TimelineSeq` allocation and raw `Text` untouched.
- [x] T016 Re-run the focused gates → GREEN; then run the full gate sequence (gofmt, vet, targeted packages, full suite) and record the results below.

GREEN evidence — `go test ./internal/session/ -run 'TestCallerSource' -count=1` and `go test ./internal/worker/runner/ -run 'TestMergePendingInterjectionsPreservesCallerSource' -count=1`:

```text
ok  	github.com/lonegunmanb/sofa/internal/session
ok  	github.com/lonegunmanb/sofa/internal/worker/runner
```

Gate results:

```text
$ gofmt -l .
(no output)

$ go vet ./...
(no output)

$ go test ./internal/session/ ./internal/worker/runner/ -count=1
ok  	github.com/lonegunmanb/sofa/internal/session	1.353s
ok  	github.com/lonegunmanb/sofa/internal/worker/runner	1.825s

$ go test ./... -count=1
ok  	github.com/lonegunmanb/sofa/cmd/sofa	0.029s
ok  	github.com/lonegunmanb/sofa/cmd/sofa-ui-demo	0.166s
ok  	github.com/lonegunmanb/sofa/examples	68.322s
ok  	github.com/lonegunmanb/sofa/internal/action/runtime	0.458s
ok  	github.com/lonegunmanb/sofa/internal/action/spec	0.022s
ok  	github.com/lonegunmanb/sofa/internal/actor/config	0.260s
ok  	github.com/lonegunmanb/sofa/internal/actor/merge	1.240s
ok  	github.com/lonegunmanb/sofa/internal/actor/node	1.257s
ok  	github.com/lonegunmanb/sofa/internal/actor/registry	0.072s
ok  	github.com/lonegunmanb/sofa/internal/actor/relay	0.107s
ok  	github.com/lonegunmanb/sofa/internal/actor/run	5.736s
ok  	github.com/lonegunmanb/sofa/internal/applyeval	0.158s
ok  	github.com/lonegunmanb/sofa/internal/artifact	0.054s
ok  	github.com/lonegunmanb/sofa/internal/blob	0.029s
ok  	github.com/lonegunmanb/sofa/internal/blob/presigned	0.011s
ok  	github.com/lonegunmanb/sofa/internal/blob/s3	0.008s
ok  	github.com/lonegunmanb/sofa/internal/checkpoint	0.034s
ok  	github.com/lonegunmanb/sofa/internal/cli	10.409s
ok  	github.com/lonegunmanb/sofa/internal/config	0.020s
ok  	github.com/lonegunmanb/sofa/internal/daprhost	0.016s
ok  	github.com/lonegunmanb/sofa/internal/devicehealth	0.004s
ok  	github.com/lonegunmanb/sofa/internal/diverge	0.052s
ok  	github.com/lonegunmanb/sofa/internal/gatequality	0.016s
ok  	github.com/lonegunmanb/sofa/internal/git	0.015s
ok  	github.com/lonegunmanb/sofa/internal/harness	0.090s
ok  	github.com/lonegunmanb/sofa/internal/harness/installer	0.028s
ok  	github.com/lonegunmanb/sofa/internal/harness/runtime	35.962s
ok  	github.com/lonegunmanb/sofa/internal/harness/spec	0.009s
ok  	github.com/lonegunmanb/sofa/internal/mcp	0.008s
ok  	github.com/lonegunmanb/sofa/internal/mcp/spec	0.011s
ok  	github.com/lonegunmanb/sofa/internal/merge/spec	0.030s
ok  	github.com/lonegunmanb/sofa/internal/module	0.037s
ok  	github.com/lonegunmanb/sofa/internal/module/spec	0.012s
ok  	github.com/lonegunmanb/sofa/internal/plan	0.024s
ok  	github.com/lonegunmanb/sofa/internal/planner	3.631s
ok  	github.com/lonegunmanb/sofa/internal/project	0.031s
ok  	github.com/lonegunmanb/sofa/internal/protocol	0.085s
ok  	github.com/lonegunmanb/sofa/internal/provider	0.008s
ok  	github.com/lonegunmanb/sofa/internal/redact	0.004s
ok  	github.com/lonegunmanb/sofa/internal/sandbox/runtime	2.206s
ok  	github.com/lonegunmanb/sofa/internal/sandbox/spec	0.058s
ok  	github.com/lonegunmanb/sofa/internal/server	1.472s
ok  	github.com/lonegunmanb/sofa/internal/session	1.362s
ok  	github.com/lonegunmanb/sofa/internal/source	0.016s
ok  	github.com/lonegunmanb/sofa/internal/spec	0.012s
ok  	github.com/lonegunmanb/sofa/internal/sysinfo	0.009s
ok  	github.com/lonegunmanb/sofa/internal/third_party/wontonsched	0.150s
ok  	github.com/lonegunmanb/sofa/internal/tool/gotool	0.089s
ok  	github.com/lonegunmanb/sofa/internal/tool/runtime	0.555s
ok  	github.com/lonegunmanb/sofa/internal/tool/spec	0.090s
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.064s
ok  	github.com/lonegunmanb/sofa/internal/trap/spec	0.077s
ok  	github.com/lonegunmanb/sofa/internal/uidemo	3.137s
ok  	github.com/lonegunmanb/sofa/internal/variableschema	0.015s
ok  	github.com/lonegunmanb/sofa/internal/webui	0.014s
ok  	github.com/lonegunmanb/sofa/internal/worker/daemon	0.719s
ok  	github.com/lonegunmanb/sofa/internal/worker/runner	1.932s
ok  	github.com/lonegunmanb/sofa/internal/worker/spec	0.100s
ok  	github.com/lonegunmanb/sofa/pkg/harnessplugin	0.005s
```

### QC round 1 repairs (QC-001, QC-002, QC-003)

- [x] T016a [RED] QC-001/QC-002 — strengthen `TestCallerSource_SanitizeAndInterjectionPromptFencing`: exact full-fence equality on both real prompt seams (`PreToolUse` and the pre-turn merge), an unsanitized client name (`evil"><script>`) on both paths, a mixed MCP/human batch with distinct IDs and exactly one `WaitForConfirmation`, and a closing-fence assertion.

RED evidence before the `mergePreTurnInterjections` repair — `go test ./internal/session/ -run 'TestCallerSource_SanitizeAndInterjectionPromptFencing' -count=1`:

```text
--- FAIL: TestCallerSource_SanitizeAndInterjectionPromptFencing/(v)_pre-turn_merge_fences_and_preserves_per-item_metadata
    expected: "INITIAL_TASK_PROMPT\n\n## Latest Board Messages\n- (ij-mcp) <mcp_agent_guidance client=\"evilscript\">\nplease rotate keys\n</mcp_agent_guidance> [WAIT_FOR_CONFIRMATION: answer the human and call sofa_pause_for_human]\n- (ij-human) ship it\n\nConfirmation is required: ..."
    actual  : "INITIAL_TASK_PROMPT\n\n## Latest Board Messages\n- <mcp_agent_guidance client=\"evilscript\">\nplease rotate keys\n</mcp_agent_guidance>\n- ship it\n\nConfirmation is required: ..."
    expected: "INITIAL_TASK_PROMPT\n\n## Latest Human Board Messages\n- (ij-human) please rotate keys\n\nRespond to each message with sofa_post_message before completing work."
    actual  : "INITIAL_TASK_PROMPT\n\n## Latest Human Board Messages\n- please rotate keys\n\nRespond to each message with sofa_post_message before completing work."
FAIL	github.com/lonegunmanb/sofa/internal/session	0.009s
```

- [x] T016b [GREEN] QC-001 — `internal/session/runner.go`: `mergePreTurnInterjections` now renders `- ` + `(<id>) ` (only when `ID != ""`) + `FormatInterjectionForLLM(item)` + `" [WAIT_FOR_CONFIRMATION: answer the human and call sofa_pause_for_human]"` when the item sets `WaitForConfirmation`, preserving the batch-level confirmation/respond footer unchanged. This restores parity with `formatInterjectionsContext` and satisfies contract C2 in both seams.
- [x] T016c QC-003 — `TestCallerSource_TimelineHeadingsAndLegacyJSONDecoding` pins `### [MCP: cursor]` and `### [MCP: cursor Decision Reply]` headings with unwrapped bodies via `FormatInterleavedTimeline`, sanitizes the heading client name, decodes legacy `HumanInterjection` / `ConversationEntry` JSON (no `source` key) as human, and checks the `source` JSON round-trip.

Gate re-run after the QC repairs:

```text
$ gofmt -l .
(no output)

$ go vet ./...
(no output)

$ go test ./internal/session/ ./internal/worker/runner/ -count=1
ok  	github.com/lonegunmanb/sofa/internal/session	1.352s
ok  	github.com/lonegunmanb/sofa/internal/worker/runner	1.778s

$ go test ./... -count=1
(exit 0; only pkg/harnessplugin/v1 reports "no test files")
```

## Phase 3 — Sub-slice `115a-2` (node actor) — NOT executed by this agent

- [ ] T017 [RED] Extend `internal/actor/node/node_test.go` with `TestNodeActor_MCPBoardMessagePreservesRawTextBlocksAutoCardAnswerAndIsolatesSnapshot` covering raw `Text` fidelity, `ErrInvalidState` on MCP auto-answer, human auto-answer parity, single/multi-question decision fences and `RecentHumanContext` isolation.
- [ ] T018 Run the focused node RED gate and record the build/test failure evidence.
- [ ] T019 `internal/actor/node/types.go`: add `Source session.CallerSource` to `EnqueueInterjectionReq`, `SubmitDecisionReq` and `DecisionCard`.
- [ ] T020 `internal/actor/node/actor.go`: `EnqueueInterjection` persists `strings.TrimSpace(req.Message)` and `req.Source.Normalize()` on both the `ConversationEntry` and the queued `HumanInterjection`, keeping the `PendingUnrepliedHumanCount` increment for MCP.
- [ ] T021 `internal/actor/node/actor.go`: in the `StatusWaitingHuman` branch, return `fmt.Errorf("%w: pending decision card must be answered with SubmitDecision", ErrInvalidState)` when a pending card exists and the source is MCP (unlock before returning); humans keep the auto-answer path.
- [ ] T022 `internal/actor/node/actor.go`: `SubmitDecision` stores `req.Source.Normalize()` on the card and decision response entry.
- [ ] T023 `internal/actor/node/actor.go`: `formatDecisionInterjection` and `formatMultiQuestionInterjection` wrap MCP answers in `<mcp_agent_decision_response card_id=%q client=%q>`.
- [ ] T024 `internal/actor/node/actor.go`: `buildDecisionSnapshotLocked` skips non-human entries in `RecentHumanContext`.
- [ ] T025 Re-run the node and session/worker gates → GREEN and record the evidence.

## Phase 4 — Sub-slice `115a-3` (run actor) — NOT executed by this agent

- [ ] T026 [RED] Extend `internal/actor/run/run_actor_test.go` with `TestRunActor_PreservesMCPLineageAcrossStateSyncAndOperatorUpsert` (depth `2` survives an `OperatorActor` sync that presents the zero value, plus `RunClient.SubmitTrapDecision`).
- [ ] T027 Run the focused run RED gate and record the build/test failure evidence.
- [ ] T028 `internal/actor/run/types.go`: `RunSummary.CreatedBy`/`MCPLineageDepth`, `StartRunReq.CreatedBy`/`MCPLineageDepth`, `SubmitTrapDecisionReq.Source`, `GetRunStateResp` fields.
- [ ] T029 `internal/actor/run/types.go`: add `SubmitTrapDecision` to the `RunClient` interface, `RunClientStub`, `directRunClient` and `daprRunClient`.
- [ ] T030 `internal/actor/run/run_actor.go`: persist `CreatedBy` and `MCPLineageDepth` in `persistedRunState`; populate both in `summaryFromState`.
- [ ] T031 `internal/actor/run/operator_actor.go`: `UpsertRun` inherits non-zero `existing.CreatedBy` / `existing.MCPLineageDepth` when the incoming sync is zero (mirroring `PlanSHA256`).
- [ ] T032 Re-run the run gate → GREEN.
- [ ] T033 Full `gofmt -l .` → empty.
- [ ] T034 Full `go vet ./...` → clean.
- [ ] T035 Full `go test ./internal/session/ ./internal/worker/runner/ ./internal/actor/node/ ./internal/actor/run/ -count=1` → green.
- [ ] T036 Full `go test ./... -count=1` → green.
- [ ] T037 Batch closure: confirm no file outside the declared boundaries changed and no `go.mod`/`go.sum` delta.
