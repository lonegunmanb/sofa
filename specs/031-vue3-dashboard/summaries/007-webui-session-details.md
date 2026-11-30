# Slice `007-webui-session-details` — Completion Summary

Issue: GitHub Issue #7 — show Worker and QC session model/provider/phase details in the Node Inspector.

Scope guardrail honored: GitHub Issue #6 (session-attributed execution logs) is unchanged.
`web/src/lib/logStream.ts`, `buildLogLines`, `web/src/lib/liveLog.ts`, and the
`RunDetailView` log mapping were not touched; the 32 `execution-logs.spec.ts` tests still pass.

## 1. Files changed

### Spec artifacts (written before any production edit)

- `specs/031-vue3-dashboard/spec.md` — appended User Story 5 (P1) with acceptance scenarios, `FR-011`..`FR-013`, `SC-006`..`SC-007`; existing stories/FRs untouched.
- `specs/031-vue3-dashboard/data-model.md` — appended §4 (`node.SessionConfigSummary`, `spec.EffectiveQCSettings`, `server.SessionRuntimeStatus`, `NodeDetailResponse` wire schema, frontend TS mirror).
- `specs/031-vue3-dashboard/contracts/node-session-details.md` — NEW wire contract (shape, field sources, inheritance, phase vocabulary, usage aggregation, omission/failure semantics, `data-testid` contract).
- `specs/031-vue3-dashboard/tasks.md` — appended Phase 8 (`T048`..`T066`) with failing-test tasks ahead of implementation tasks.
- `specs/031-vue3-dashboard/plan.md` — appended the slice plan section for traceability.

### Backend (Go)

- `internal/worker/spec/session_settings.go` — NEW. `EffectiveSessionSettings`, `EffectiveQCSettings(Config)`, and `BlockAddress(cty.Value)`; the single source of truth for QC inheritance and block-address extraction.
- `internal/worker/runner/worker_runner.go` — `runQCRound` and the `Run` QC-sandbox override now consume `workerspec.EffectiveQCSettings` / `workerspec.BlockAddress`; `extractBlockAddress` delegates to `spec.BlockAddress` (behavior-preserving mechanical refactor).
- `internal/actor/node/types.go` — NEW `SessionConfigSummary`; additive `GetNodeStateResp.WorkerSession` / `.QCSession` (both `omitempty`).
- `internal/actor/node/actor.go` — NEW `sessionSummariesFromDispatch(*DispatchSpec)`; `NodeActor.GetState` populates the two summaries.
- `internal/server/session_runtime.go` — NEW. `SessionPhase`, `NodeSessionDetail`, `SessionRuntimeStatus`, `summarizeSessionRuntime(io.Reader)`, `phaseForSessionRole`, `applySessionRuntime`, `readSessionRuntime`.
- `internal/server/handlers.go` — `NodeDetailResponse` gains `worker_session`, `qc_session`, `active_phase`; `handleGetNode` wires configured summaries plus the best-effort runtime digest.

### Frontend (Vue 3 + TS)

- `web/src/api/types.ts` — `SessionPhase`, `SessionRuntimeStatus`, `NodeSessionDetail`; optional `NodeDetailResponse.worker_session` / `.qc_session` / `.active_phase`.
- `web/src/components/NodeInspectorDrawer.vue` — Worker Session and QC Session cards between the meta grid and Node Controls, `usageLine`/`formatTokenCount` helpers, and the required `data-testid` hooks. Log viewer, sticky scroll, checkpoint, diary, interjection, and artifact behavior untouched.
- `internal/webui/dist/**` — regenerated via `go run ./scripts/build-webui.go` (`.keep` retained; stale hashed assets removed).

### Tests (written first, Red captured, then Green)

- `internal/worker/spec/session_settings_test.go`
- `internal/actor/node/session_summary_test.go`
- `internal/worker/runner/qc_settings_parity_test.go`
- `internal/server/session_runtime_test.go`
- `internal/server/node_session_details_test.go`
- `web/src/__tests__/node-session-details.spec.ts`

## 2. Red evidence (captured before implementation)

Go — every new symbol was still undefined, so the packages failed to build:

```
# github.com/lonegunmanb/sofa/internal/worker/spec [github.com/lonegunmanb/sofa/internal/worker/spec.test]
internal/worker/spec/session_settings_test.go:37:29: undefined: BlockAddress
internal/worker/spec/session_settings_test.go:52:9: undefined: EffectiveQCSettings
internal/worker/spec/session_settings_test.go:84:9: undefined: EffectiveQCSettings
internal/worker/spec/session_settings_test.go:117:9: undefined: EffectiveQCSettings
internal/worker/spec/session_settings_test.go:145:9: undefined: EffectiveQCSettings
internal/worker/spec/session_settings_test.go:164:9: undefined: EffectiveQCSettings
FAIL	github.com/lonegunmanb/sofa/internal/worker/spec [build failed]
# github.com/lonegunmanb/sofa/internal/worker/runner_test [github.com/lonegunmanb/sofa/internal/worker/runner.test]
internal/worker/runner/qc_settings_parity_test.go:152:28: undefined: workerspec.EffectiveQCSettings
# github.com/lonegunmanb/sofa/internal/actor/node_test [github.com/lonegunmanb/sofa/internal/actor/node.test]
internal/actor/node/session_summary_test.go:28:22: state.WorkerSession undefined (type *node.GetNodeStateResp has no field or method WorkerSession)
internal/actor/node/session_summary_test.go:29:22: state.QCSession undefined (type *node.GetNodeStateResp has no field or method QCSession)
internal/actor/node/session_summary_test.go:60:23: too many errors
# github.com/lonegunmanb/sofa/internal/server [github.com/lonegunmanb/sofa/internal/server.test]
internal/server/session_runtime_test.go:25:19: undefined: summarizeSessionRuntime
internal/server/session_runtime_test.go:158:26: undefined: phaseForSessionRole
internal/server/session_runtime_test.go:160:32: too many errors
FAIL	github.com/lonegunmanb/sofa/internal/server [build failed]
FAIL	github.com/lonegunmanb/sofa/internal/worker/runner [build failed]
```

Vitest — the cards did not exist yet:

```
 FAIL  src/__tests__/node-session-details.spec.ts > NodeInspectorDrawer session details > renders configured worker and QC session cards with runtime status and usage
 AssertionError: expected false to be true
 ❯ src/__tests__/node-session-details.spec.ts:150:74
 FAIL  src/__tests__/node-session-details.spec.ts > NodeInspectorDrawer session details > renders configured fields without runtime status or usage when the log is unavailable
 Test Files  1 failed (1)
      Tests  3 failed | 1 passed (4)
```

The single pre-existing pass was the "no session details → no cards" case, which is correctly
Green from the start and guards against an always-rendered empty card.

## 3. Green evidence

```
ok  	github.com/lonegunmanb/sofa/internal/worker/spec	0.056s
ok  	github.com/lonegunmanb/sofa/internal/actor/node	0.014s
ok  	github.com/lonegunmanb/sofa/internal/worker/runner	0.168s
ok  	github.com/lonegunmanb/sofa/internal/server	0.462s

--- PASS: TestEffectiveQCSettings_ParityWithRunnerResolvedQCSession (0.01s)
    --- PASS: .../blank_qc_settings_inherit_the_worker (0.00s)
    --- PASS: .../explicit_qc_settings_win (0.00s)
    --- PASS: .../explicit_null_qc_provider_clears_inheritance (0.00s)
```

Vitest:

```
 ✓ src/__tests__/sandbox-preview.spec.ts (1 test)
 ✓ src/__tests__/node-session-details.spec.ts (4 tests)
 ✓ src/__tests__/run-dag-ws.spec.ts (1 test)
 ✓ src/__tests__/decisions-and-secrets.spec.ts (3 tests)
 ✓ src/__tests__/execution-logs.spec.ts (32 tests)
 Test Files  5 passed (5)
      Tests  41 passed (41)
```

## 4. Test coverage added

| Layer | Test | Guards |
|---|---|---|
| `internal/worker/spec` | `TestBlockAddress_ReturnsAddressOnlyForKnownObjectReferences` (11 cases) | nil/null/unknown/non-object/missing/non-string/empty/whitespace addresses |
| `internal/worker/spec` | `TestEffectiveQCSettings_InheritsWorkerWhenQCNil`, `_BlankQCSettingsInheritWorker`, `_ExplicitQCValuesWin`, `_ExplicitNullProviderClearsInheritance`, `_UnknownReferencesAreNotOverrides` | full inheritance matrix |
| `internal/actor/node` | `TestGetState_SessionSummariesNeverDispatchedAreNil`, `_WorkerSessionConfiguredWithoutQC`, `_QCSessionInheritsAndOverrides`, `_QCSessionExplicitNullProviderClearsInheritance`, `_WorkerBlockReferenceEdgeCases` | `GetState` derivation from persisted dispatch |
| `internal/actor/node` | `TestGetNodeStateResp_SessionSummariesJSONRoundTrip` | additive Dapr `InvokeActor` JSON round-trip and `omitempty` |
| `internal/worker/runner` | `TestEffectiveQCSettings_ParityWithRunnerResolvedQCSession` (3 subtests, full runner run) | summary values equal the values the runner actually launches QC with (model, profile, effort, provider presence/endpoint, sandbox image, harness name) |
| `internal/server` | `TestSummarizeSessionRuntime_*`, `TestPhaseForSessionRole` | phase from last attributed event, latest session id/round, per-role usage summation, `assistant_usage`-only accumulation, malformed/empty/unattributed handling |
| `internal/server` | `TestGetNode_SessionDetailsWithRuntimeFromCurrentEpochLog`, `TestGetNode_OmitsQCSessionWhenNotConfiguredAndToleratesMissingLog` | wire shape, `qc_session` omission (never `{}`), missing blob still `200 OK`, runtime omitted when unreadable |
| `web` | `node-session-details.spec.ts` (4 tests) | both cards render configured fields + phase/round/session id/usage; QC card absent when unset; usage hidden without runtime |

## 5. Verification gate tails

```
npm --prefix web run typecheck      # tsc --noEmit: clean
npm --prefix web test -- --run      # 5 files, 41 tests passed
go run ./scripts/build-webui.go     # Synced /workspace/web/dist -> /workspace/internal/webui/dist
gofmt -l .                          # (no output)
go vet ./...                        # clean
go vet -tags integration ./...      # clean
go test ./... -count=1              # all packages ok, no failures
go test ./internal/worker/runner/... ./internal/session/... -count=1
                                    # ok internal/worker/runner 0.167s
                                    # ok internal/session 0.143s
```

## 6. Deviations (all minimal and additive)

1. `active_phase` is emitted **both** top-level on `NodeDetailResponse` and inside each
   `runtime` object. The slice brief requested the top-level field and the frontend
   `SessionRuntimeStatus` type also lists `active_phase`; emitting it in both places satisfies
   both without a second derivation. `contracts/node-session-details.md` and `data-model.md` §4.3
   document this explicitly.
2. `BlockAddress`/`EffectiveQCSettings` live in `internal/worker/spec` (as the brief preferred),
   and the runner's `extractBlockAddress` now delegates to `spec.BlockAddress` instead of keeping a
   second copy of the same extraction logic. No semantics changed; the full runner suite and
   `internal/session` suite are the guard.
3. Unknown (`cty.DynamicVal`) block references cannot survive the actor's JSON persistence, so the
   unknown-value branch of `BlockAddress` is covered by the `internal/worker/spec` table test
   rather than by the `GetState` test (which covers nil/null/non-object/address-less values).

## 7. Scope and non-claims

In scope and delivered: configured worker/QC session summaries, the shared QC inheritance helper,
best-effort current-epoch runtime status (active phase, session id, round, token usage), and the two
Node Inspector cards.

Explicit non-claims:

- No new dependencies; `go.mod`/`go.sum` unchanged.
- No new persistence: summaries are derived from the already-persisted `DispatchSpec` on read.
- No changes to `golden` behavior, HCL decoding, DAG planning, or the runner's execution semantics.
- No changes to the `006` execution-log pipeline, `logStream.ts`, `buildLogLines`, `liveLog.ts`, or
  the log viewer/sticky-scroll behavior.
- No historical-epoch log aggregation: only the current epoch's JSONL archive is read.
- No new REST endpoints and no WebSocket changes.

## 8. QC Round 1 remediation (QC-001)

**Issue**: the frozen contract's unreadable-reader and metadata-preservation behaviors had
implementation branches but no tests.

### 8.1 Defect found while closing the gap

Writing the test exposed a genuine implementation bug: `summarizeSessionRuntime` accepted a
whitespace-only `session_id` (`"   "`) as the latest value, erasing a previously recorded id. The
contract requires the *latest non-empty* id, so whitespace must be treated as blank.

Fix (`internal/server/session_runtime.go`, one line):

```go
- if ev.SessionID != "" {
-     role.sessionID = ev.SessionID
- }
+ if id := strings.TrimSpace(ev.SessionID); id != "" {
+     role.sessionID = id
+ }
```

### 8.2 Genuine Red evidence for this remediation

Before the fix:

```
--- FAIL: TestSummarizeSessionRuntime_LaterBlankMetadataDoesNotEraseLatestValues (0.00s)
    session_runtime_test.go:219:
        Error: Not equal:
        expected: "work-sess-2"
        actual  : "   "
        Messages: a blank session id must not erase the latest non-empty id
FAIL	github.com/lonegunmanb/sofa/internal/server	0.013s
```

The reader-error tests were proven meaningful by mutating the implementation to drop the
`scanner.Err()` check (restored immediately afterwards):

```
--- FAIL: TestSummarizeSessionRuntime_ReaderErrorIsReportedNotSwallowed (0.00s)
    Error: An error is expected but got nil.
--- FAIL: TestSummarizeSessionRuntime_ReaderErrorAfterValidLinesYieldsNoPartialDigest (0.00s)
    Error: An error is expected but got nil.
FAIL	github.com/lonegunmanb/sofa/internal/server	0.009s
```

### 8.3 Tests added

| Test | Guards |
|---|---|
| `TestSummarizeSessionRuntime_ReaderErrorIsReportedNotSwallowed` | a failing `io.Reader` surfaces an error and yields no digest |
| `TestSummarizeSessionRuntime_ReaderErrorAfterValidLinesYieldsNoPartialDigest` | a mid-stream failure never returns partially-accumulated runtime state |
| `TestReadSessionRuntime_UnreadableLogYieldsNil` | `readSessionRuntime` degrades to `nil` for an unreadable stream |
| `TestGetNode_UnreadableLogStillReturnsConfiguredSessionDetails` | `GET /api/v1/runs/{run_id}/nodes/{node_addr}` still returns `200` with `worker_session`/`qc_session` configured fields and no `runtime`/`active_phase` |
| `TestSummarizeSessionRuntime_LaterBlankMetadataDoesNotEraseLatestValues` | later empty/whitespace ids and round `0` preserve the latest non-empty id, non-zero round, and still accumulate usage |
| `TestSummarizeSessionRuntime_BlankSessionIDOnlyEventsLeaveSessionIDEmpty` | an only-blank role yields empty id/round and nil usage rather than fabricated values |

### 8.4 Final gate run after remediation

```
gofmt -l .                          # (no output)
go vet ./...                        # clean
go vet -tags integration ./...      # clean
npm --prefix web run typecheck      # clean
go test ./... -count=1              # all packages ok
npm --prefix web test -- --run      # 5 files, 41 tests passed
```

## 9. QC Round 2 remediation (QC-002, QC-003)

### 9.1 QC-002 — unrelated `web/package-lock.json` churn (removed)

`npm --prefix web install` (run only to create the missing `web/node_modules` before the Vitest
gate) rewrote `web/package-lock.json`. The diff versus the slice base (`e49cb3b`) was 39 pure
deletions of `libc` arrays inside optional platform-specific dependency entries — npm metadata
normalisation with **zero** dependency-version, resolution, or integrity changes. It was never a
functional requirement of this slice.

Resolution: the file was restored byte-for-byte to its slice-base content, so this slice now ships
**no** lockfile change at all. `web/package-lock.json` is therefore removed from the modified-files
list rather than documented as an intentional change; keeping it would have added unexplained
noise to an otherwise surgical diff. Verified with an empty
`git diff --stat e49cb3b -- web/package-lock.json`.

No new dependency was introduced by this slice, so no `package.json`/`package-lock.json` edit is
warranted.

### 9.2 QC-003 — nested `runtime.active_phase` wire coverage (added)

The contract emits the phase twice, deliberately: top-level `active_phase` on the node-detail
response *and* nested `active_phase` inside each session's `runtime` object, so a session card can
render its phase standalone. Only the top-level field was asserted. Both layers are now pinned in
`TestGetNode_SessionDetailsWithRuntimeFromCurrentEpochLog`:

| Assertion | Location | Guards |
|---|---|---|
| `WorkerSession.Runtime.ActivePhase == "qc"` | Go struct | worker runtime carries the node-level phase |
| `QCSession.Runtime.ActivePhase == "qc"` | Go struct | QC runtime carries the node-level phase |
| `worker_session.runtime.active_phase == "qc"` | raw JSON | no `omitempty`/tag drift hides it on the wire |
| `qc_session.runtime.active_phase == "qc"` | raw JSON | same, for the QC branch |

The expected value is `qc` for both roles because the fixture's chronologically last attributed
event is the QC round, and `applySessionRuntime` mirrors `digest.activePhase` into every attributed
role's runtime.

**Genuine Red evidence** (mutation: delete `ActivePhase: SessionPhase(digest.activePhase)` from
`applySessionRuntime`, run the test, restore):

```
--- FAIL: TestGetNode_SessionDetailsWithRuntimeFromCurrentEpochLog
    node_session_details_test.go:112  expected: "qc"  actual: ""
    node_session_details_test.go:127  expected: "qc"  actual: ""
    node_session_details_test.go:149  expected: string("qc")  actual: <nil>(<nil>)
    node_session_details_test.go:152  expected: string("qc")  actual: <nil>(<nil>)
FAIL
```

Four independent assertions fail, covering both the struct and raw-JSON layers, so the behavior is
protected rather than incidentally satisfied. The mutation was reverted and the suite re-run green.

### 9.3 Final gate run after Round 2

```
gofmt -l .                                              # (no output)
go vet ./...                                            # clean
go vet -tags integration ./...                          # clean
go test ./... -count=1                                  # all packages ok
go test ./internal/worker/runner/... ./internal/session/... -count=1   # ok (QC-helper refactor still behaviour-preserving)
npm --prefix web run typecheck                          # clean
npm --prefix web test -- --run                          # 5 files, 41 tests passed (32 execution-log tests intact)
go run ./scripts/build-webui.go                         # idempotent: rebuilt asset hashes unchanged, .keep retained
git diff --stat e49cb3b -- web/package-lock.json        # empty (lockfile restored to slice base)
```
