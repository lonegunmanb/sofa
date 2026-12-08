# Tasks: `sofa.node.state_changed` for Every Node Status Transition (`fix-issue23-node-state-changed-event`)

**Input**: `specs/fix-issue23-node-state-changed-event/{spec.md,plan.md}`

## Phase 1: Tests First (Red Phase — MUST fail before implementation)

- [x] T001 [US1] Add `internal/mcpserver/node_state_changed_internal_test.go` covering every node
      status transition (`PENDING`, `QUEUED_SLOT`, `RUNNING`, `WAITING_HUMAN`, `PAUSED`,
      `SUCCEEDED`, `FAILED`, `FALLBACK_TRIGGERED`, `ARMED`), baseline suppression,
      new-node `prev_status: ""`, epoch-only non-emission, and the full payload field set.
- [x] T002 [US1] Extend the same file with deterministic-id coverage: replay after a failed append and
      a simulated restart over the shared journal yield exactly one entry per transition.
- [x] T003 [US1] Extend the same file with filter coverage: `target_states`, `node_addr`, the
      `sofa.control.event` umbrella (`event_name`), and `event_names`; assert no
      question/context/widget data.
- [x] T004 [US2] Extend `internal/server/mcp_event_observation_test.go` with a projection test that
      asserts `NodeKind`, `WorkBranch`, and `ErrorMessage` are populated and card text is not.
- [x] T005 [US3] Add `internal/mcpserver/node_state_changed_wire_test.go` covering `events/list`
      descriptor schema, `events/poll` delivery with filters, and `events/stream` delivery.
- [x] T006 [US3] Add `internal/mcpserver/node_state_changed_webhook_test.go` proving a filtered
      webhook subscription receives node state transitions and skips non-matching nodes/statuses.
- [x] T007 [US4] Add `internal/cli/events_cmd_node_test.go` for `--event sofa.node.state_changed`,
      `--node` alone (aggregate narrowed to node-scoped events), `--target-state` on node events,
      and exit `2` with no network call for invalid `--node`/`--target-state` combinations.
- [x] T008 [US3] Update the existing `events/list` count/order assertion and the aggregate sequence
      assertion in `internal/mcpserver/sep3415_events_test.go` for the new descriptor and payload.
- [x] T009 Run the focused suites and confirm the new tests fail for the expected reasons (unknown
      event name, missing payload fields, unknown flag).

## Phase 2: Implementation (Green Phase)

- [x] T010 [US1] In `internal/mcpserver/event_ingestor.go` add `EventNodeStateChanged`, extend
      `NodeObservation`, add `seq` to `observedNode`, emit transitions with the documented payload
      and `evt_node_<run>_<node>_<status>_<ordinal>` ids, and seed ordinals from the journal at
      baseline.
- [x] T011 [US1] Apply `target_states` to `EventNodeStateChanged` in `matchesEventFilter`.
- [x] T012 [US3] Register the event in `events_rpc.go`'s catalogue and add `node_addr` to the
      aggregate descriptor schema.
- [x] T013 [US2] Populate `NodeKind`, `WorkBranch`, `ErrorMessage` in `internal/server/ws_hub.go`.
- [x] T014 [US4] In `internal/cli/events_cmd.go` add `--node`, local combination validation,
      `eventNodeStateChanged`, and the updated `eventSubscription` argument construction.
- [x] T015 Refactor: keep `seedRunStateSeqLocked` callers working by folding node-ordinal seeding into
      one ledger scan without changing run-status behavior.

## Phase 3: Verification

- [x] T016 Run `go run ./scripts/check-go-quality.go`.
- [x] T017 Run `go test ./internal/mcpserver/... ./internal/server/... ./internal/cli/... -count=1`.
- [x] T018 Run `go test ./... -count=1` and record evidence in this file.

## Phase 4: QC Review Round 1 Repairs

- [x] T019 [US1] Add `TestNodeStateChangedOrdinalSurvivesNodeRemoval`: a node that disappears from the
      snapshot (cascade reset) keeps its ordinal, and a second birth at the same address mints
      `..._PENDING_2` with `prev_status: ""` instead of colliding with `..._PENDING_1`.
- [x] T020 [US1] Add `TestNodeStateChangedOrdinalSurvivesRestartWithNodeAbsent`: a restarted ingestor
      seeds the ordinal for an address already gone from the baseline snapshot.
- [x] T021 [US1] Add `TestNodeStateChangedReplicaIdentityConverges`: two replicas over one shared
      journal produce one id per logical transition, including a replica whose baseline snapshot
      predates a commit.
- [x] T022 [US1] Add `lostAckJournal` + `TestNodeStateChangedLostAckReplayKeepsIdentity`: a commit whose
      acknowledgement was lost replays the same id, and a restart over the same ledger continues above
      it.
- [x] T023 [US1] Add `TestNodeStateChangedBoundsFailureDiagnostics`: a multiline gatekeeper blob with a
      stack trace and artifact contents becomes one bounded line that never reaches the journal; a
      normal safe message is unchanged.
- [x] T024 [US3] Add `TestNodeStateChangedEmptyPayloadStringsAndDeletedRun`: `work_branch` and
      `error_message` stay present as empty strings, and a `DELETING`/`DELETED` run synthesizes no node
      transitions and never replays the retained baseline.
- [x] T025 [US4] Add CLI assertions that `--node` accepts mixed selections with and without an explicit
      `sofa.control.event`, forwarding `node_addr` and the whole `event_names` list.
- [x] T026 [US3] Assert the `--once` NDJSON line carries the SSE occurrence frame cursor.
- [x] T027 [US1] Implementation: replace `observedNode.seq` with a run-scoped ordinal ledger copied
      forward and never pruned; seed it (and the per-address committed status) from the journal. The
      initial `nodeSeqs` shape and its baseline status adoption were superseded by T036/T037 and then
      by T042/T043 (per-status ledger-derived ordinals and a non-consuming `nodeLatest` identity).
- [x] T028 [US1] Implementation: add `nodeErrorSummary` (whitespace collapse, rune-safe 200-byte
      truncation with an explicit `...`) and project `error_message` through it.
- [x] T029 [US4] Implementation: validate `--node`/`--target-state` over the whole selection via
      `selectionMatches`, so any node-scoped event or the explicit aggregate qualifies.

## Phase 5: QC Review Round 2 Repairs

- [x] T030 [US1] Guard the node projection for deleted runs: `ObserveRun` computes
      `nodeEventsSuppressed` from `run.RunStatusDeleting`/`run.RunStatusDeleted` and skips both the
      `sofa.node.state_changed` and `sofa.node.attention_needed` appends while still recording
      `cur.nodes` and the ordinal ledger and journaling the run-level lifecycle event.
- [x] T031 [US1] Rewrite `TestNodeStateChangedEmptyPayloadStringsAndDeletedRun` to drive deletion with
      retained node summaries (a birth, a status change, and a FAILED node) and assert no node state
      **and** no attention occurrence appears while the run lifecycle event reaches `DELETED`.
- [x] T032 [US1] Make `error_message` fit the declared bound with the marker inside the budget
      (`cut = maxNodeErrorSummary - len(nodeErrorSummaryMarker)`) and tighten
      `TestNodeStateChangedBoundsFailureDiagnostics` to the exact upper bound, plus a single
      oversized token (exactly 200) and a body of exactly 200 characters returned verbatim.

## Phase 6: QC Review Round 3 Repairs

- [x] T033 [US1] Write `TestNodeStateChangedProjectsSafeErrorSummary` (Red first, then green) proving
      the projection is content aware: a `formatGatekeeperFailurePrompt`-shaped reason that already
      fits the 200-character bound yields only the prose header, with the captured stdout and the
      stack frame both absent from the summary *and* from the journaled payload; a header-only reason
      is returned unchanged (CRLF normalised); a reason opening straight into `panic:`/`goroutine`
      yields the fixed safe fallback; oversized prose keeps the exact bound.
- [x] T034 [US1] Replace `nodeErrorSummary` with a structural projection: `errorProse` normalises line
      endings, keeps the leading prose, stops at the first diagnostic boundary
      (`diagnosticBoundaryPrefixes`: `- stdout:`/`- stderr:`/`- output:`, `stdout:`/`stderr:`/
      `output:`, `- traceback`/`Traceback`, `- panic:`/`panic:`, `goroutine `, `---`, `===`, ```),
      plus a blank separator or an indented stack frame, then collapses and applies the rune-safe
      200-character bound with the marker reserved inside it. `""` in yields `""` out; no prose
      yields `nodeErrorSummaryFallback`.
- [x] T035 [US1] Write the shared-journal baseline regressions (Red first):
      `TestNodeStateChangedColdBaselineHasNoPhantomTransition` (a fresh ingestor whose first snapshot
      is newer than the ledger stays silent on a repeat and still publishes a legitimate return to the
      previously committed status; rebuilt for real in T046) and `TestNodeStateChangedStaleBaselineNotDuplicated` (a repeated
      stale baseline never resurrects a phantom transition, the committed transition is not minted
      twice, and a recurring transition later in the run is still published — proving the
      reconciliation is one-shot).
- [x] T036 [US1] Remove baseline status adoption: the baseline records the observed snapshot status
      verbatim, so no phantom transition can be synthesized and no real transition is swallowed.
- [x] T037 [US1] Add authoritative ledger reconciliation: `nodeSeed` carries the committed
      `(prev_status, status, epoch)` identity and the transition branch skips only on an exact match.
      The consumed-once per-address `nodeDedup` map was superseded by T043's non-consuming
      `nodeLatest` (a consumed reconciliation suppresses a genuine recurrence, and a `continue` on a
      match also swallowed independent attention detection). Adds `asUint64` for the decoded `epoch`
      field.
- [x] T038 [US1] Update `spec.md` (FR-004, FR-010, edge cases) and `plan.md` (decisions 2 and 6) so
      the documents describe ledger-identity dedup and the content-aware projection instead of
      baseline status adoption and length-based truncation.

## Phase 7: QC Review Round 4 Repairs

- [x] T039 [US1] Remove baseline status adoption entirely (QC-008): the baseline records the observed
      snapshot status verbatim, so freshness is never inferred from status inequality. Proven Red by
      temporarily restoring adoption: `TestNodeStateChangedColdBaselineHasNoPhantomTransition` failed
      with an extra `evt_node_run_c_worker.alpha_PAUSED_1` minted from a *repeated* unchanged PAUSED
      snapshot whose ledger baseline was RUNNING, and swallowed/normalised the later real return.
- [x] T040 [US1] Replace the local ordinal counters with ledger-derived per-status ordinals (QC-010):
      `nextNodeOrdinalLocked` returns `1 + max committed ordinal` for
      `nodeStatusKey(addr, status)`, so two live replicas that observed a different number of
      intermediate states mint the same id for the same transition. Red first:
      `TestNodeStateChangedReplicaOrdinalDrift` produced `FAILED_3` (replica A, saw QUEUED_SLOT) and
      `FAILED_2` (replica B, missed it) — two journal entries; now one
      `evt_node_run_o_worker.alpha_FAILED_1`.
- [x] T041 [US1] Add the run-scoped `nodeHighWater` floor and `nodeRetained` ledger (QC-011): an
      address with no retained entry floors at `nodeHighWater + 1`, so a rebirth after that address's
      own occurrences aged out mints a fresh id. Red first:
      `TestNodeStateChangedRestartAfterEvictionMintsNewID` saw the rebirth reuse
      `evt_node_run_e_worker.alpha_PENDING_1`; it now expects `_beta_PENDING_2` (fresh address floors
      above the high-water mark) and `_alpha_PENDING_3`.
- [x] T042 [US1] Pin the fully-evicted retention boundary (QC-011) with
      `TestNodeStateChangedRetentionBoundaryIsDocumented`: after every node occurrence of the run is
      truncated, the rebirth reuses the ordinal and the journal's stale dedup record suppresses the
      new record (observed: tail seq unchanged at `v1:<epoch>:1`, full-range query returns 0 entries).
      The limitation is now an explicit contract boundary in FR-004 with the follow-up journal slice
      named, not an implied guarantee.
- [x] T043 [US1] Suppression no longer consumes the identity and no longer skips attention (QC-013):
      `observedRun.nodeLatest` holds the newest committed `(prev_status, status, epoch)` per address
      (from the highest `entry.Seq`), the comparison requires the address to have existed in the
      previous snapshot, the `continue` is gone, and a match skips only the state append so
      `attentionReason` still runs. Red first: `TestNodeStateChangedSuppressedTransitionKeepsAttention`
      journaled zero `rework` attention events when the stale replica's repeated epoch-bump transition
      was suppressed; it now expects exactly one.
- [x] T044 [US1] Extend the diagnostic-isolation regression (QC-009) so the production-shaped
      gatekeeper blob carries both a `- stdout:` block (`ARTIFACT-LEAK`, `goroutine 42 [running]:`) and
      a `- stderr:` block (`STDERR-LEAK` plus an indented frame) below the 200-character bound, and
      assert the journaled payload excludes all three tokens while keeping the header only. Red first:
      the old length-based helper published the stdout token and the `goroutine 42` frame intact.
- [x] T045 [US4] Resolve the aggregate + `--node` subscription to a satisfiable form (QC-012): when
      `--node` is set with an explicit `sofa.control.event`, `eventSubscription` drops the narrowed
      `event_names` list and subscribes to `sofa.control.event` with `node_addr`. Red first: both the
      updated mixed-selection subtest and the new
      `--event sofa.control.event,sofa.run.state_changed --node worker.alpha` subtest failed the
      "arguments must not contain event_names" assertion.
- [x] T046 [US1] Rebuild the newer-cold-baseline regression for real (QC-015): the ledger now ends at
      `RUNNING` (`_RUNNING_1`) while the cold ingestor's first snapshot is genuinely newer at
      `PAUSED`, so the repeat is silent, the return to `RUNNING` is a real transition, and a later
      recurrence is published (`_PAUSED_1`). Added
      `TestNodeStateChangedRebirthAfterRestartIsNeverSuppressed` for a recurrence that matches an old
      triple after the dynamic instance disappeared following a recorded birth, and
      `TestNodeStateChangedReplicaOrdinalDrift` (T040) for the never-exercised recurrence case.
- [x] T047 [US1] Update `spec.md` FR-004/FR-008 and the edge cases, and `plan.md` decisions 1, 2, 5 and
      7, so the documents describe ledger-derived per-status ordinals, the `nodeHighWater` floor, the
      non-consuming `nodeLatest` suppression, attention independence, the explicit retention boundary,
      and the aggregate + `--node` resolution.
- [x] T048 [US1] Remove the trailing whitespace flagged by QC-014 (`git diff --check` clean) and
      correct the false round-3 `PAUSED_2` claim in the artifact summary and in the round-3
      evidence section above.

## Verification Evidence

- **Red phase**: the new `internal/mcpserver` tests failed to compile against the old API
  (`undefined: EventNodeStateChanged`, `NodeObservation.NodeKind/WorkBranch/ErrorMessage`), which is
  the expected first failure; the CLI tests failed on the unknown `--node` flag.
- **Green phase**: `go test ./internal/mcpserver/... ./internal/server/... ./internal/cli/... -count=1`
  → `ok internal/mcpserver 8.287s`, `ok internal/server 3.044s`, `ok internal/cli 10.793s`.
- **Gate**: `go run ./scripts/check-go-quality.go` (gofmt + `go vet ./...` + `go test ./... -count=1`)
  exits `0` with no non-`ok` output.

### QC round 1 repair evidence

- `go test ./internal/mcpserver/ -run TestNodeStateChanged -count=1` → `ok`
  (`TestNodeStateChangedOrdinalSurvivesNodeRemoval`,
  `TestNodeStateChangedOrdinalSurvivesRestartWithNodeAbsent`,
  `TestNodeStateChangedReplicaIdentityConverges`, `TestNodeStateChangedLostAckReplayKeepsIdentity`,
  `TestNodeStateChangedBoundsFailureDiagnostics`,
  `TestNodeStateChangedEmptyPayloadStringsAndDeletedRun` and the original coverage).
- `go test ./internal/cli/ -run TestCLIEventsWatch -count=1` → `ok` (mixed selection without the
  aggregate, mixed selection with an explicit aggregate, occurrence-cursor assertion).
- `go test ./internal/mcpserver/... ./internal/server/... ./internal/cli/... -count=1` → all `ok`.
- `go run ./scripts/check-go-quality.go` → exit `0`.

### QC round 2 repair evidence

- Red proofs (guard/limit temporarily reverted): the deletion test failed with 3 extra node events
  plus `failed` and two `rework` attention occurrences; the bound test failed with
  `"203" is not less than or equal to "200"` and `should have 200 item(s), but has 203`.
- With the repairs restored: `go test ./internal/mcpserver/ -run 'TestNodeStateChanged' -count=1` →
  `ok`; `go test ./internal/mcpserver/ ./internal/server/ ./internal/cli/ -count=1` → all `ok`
  (8.12s / 7.92s / 10.79s); `gofmt -l internal/` clean; `go run ./scripts/check-go-quality.go` → exit
  `0`.

### QC round 3 repair evidence

- Red proofs: before the projection existed the package failed to build
  (`undefined: nodeErrorSummaryFallback`); with the old length-based helper plus the new content
  expectations the projection test failed on the short-blob assertion, and with the old baseline
  adoption both baseline regressions failed — `TestNodeStateChangedStaleBaselineNotDuplicated`
  produced a phantom `evt_node_run_d_worker.alpha_RUNNING_2` from a *repeated* stale baseline.
  **Correction (round 4)**: the claim that `TestNodeStateChangedColdBaselineHasNoPhantomTransition`
  emitted `evt_node_run_c_worker.alpha_PAUSED_2` was false — that test left the journal at `PAUSED`
  and seeded a `PAUSED` snapshot, so the inequality-based adoption could never trigger and the test
  could not have failed. The genuine phantom, observed in round 4 after rebuilding the fixture so the
  ledger ends at `RUNNING` and the cold snapshot is `PAUSED`, is
  `evt_node_run_c_worker.alpha_PAUSED_1` (see the round-4 evidence). Confirmed Red, then Green.
- After the repairs: `go test ./internal/mcpserver/ -run 'TestNodeStateChanged' -count=1` → `ok`;
  `gofmt -l internal/mcpserver/` clean; `go test ./internal/mcpserver/... ./internal/server/...
  ./internal/cli/... -count=1` → `ok` (8.17s / 2.85s / 10.81s); `go run
  ./scripts/check-go-quality.go` → exit `0`; `go test ./... -count=1` → all `ok`.

### QC round 4 repair evidence

- Red proofs (each repair reverted in place, then restored):
  - QC-008/015 phantom: with baseline adoption temporarily restored,
    `TestNodeStateChangedColdBaselineHasNoPhantomTransition` failed with
    `actual: ["evt_node_run_c_worker.alpha_RUNNING_1", "evt_node_run_c_worker.alpha_PAUSED_1", "evt_node_run_c_worker.alpha_RUNNING_2"]`
    versus `expected: ["..._RUNNING_1", "..._RUNNING_2"]` — the repeated, unchanged PAUSED snapshot
    minted a phantom transition from the adopted RUNNING baseline. (Note the phantom id is
    `PAUSED_1`, not the `PAUSED_2` claimed in the round-3 summary: ordinals are ledger-derived, so
    the phantom is the first committed PAUSED entry.)
  - QC-010 drift: with the process-local per-status counters restored,
    `TestNodeStateChangedReplicaOrdinalDrift` recorded `FAILED_3` (replica A) and `FAILED_2`
    (replica B) for one transition; now one `evt_node_run_o_worker.alpha_FAILED_1`.
  - QC-011 eviction: with the high-water floor disabled, the rebirth after eviction reused
    `evt_node_run_e_worker.alpha_PENDING_1`; now `_beta_PENDING_2` and `_alpha_PENDING_3`.
  - QC-013 attention: with the dedup `continue` restored, `TestNodeStateChangedSuppressedTransitionKeepsAttention`
    journaled zero `rework` attention occurrences; now exactly one, with epoch 2.
  - QC-009 diagnostics: with the length-based helper, the journaled payload contained the
    `ARTIFACT-LEAK` stdout token and the `goroutine 42 [running]:` frame; now only the header
    `Gatekeeper "lint" failed: - command: go vet ./... - exit_code: 1`.
  - QC-012 CLI: both mixed-selection subtests failed with
    `map[...]{"event_names":..., "node_addr":"worker.alpha"} should not contain "event_names"`.
- Green: `go test ./internal/mcpserver/ ./internal/server/ ./internal/cli/ -count=1` → `ok`
  (8.08s / 2.91s / 10.81s); `go test ./... -count=1` → all `ok` (exit 0); `gofmt -l internal/ cmd/`
  clean; `go vet ./...` clean; `go run ./scripts/check-go-quality.go` → exit `0`.
- `git diff --check` clean (QC-014 trailing whitespace removed).

### Test files

- `internal/mcpserver/node_state_changed_internal_test.go` — every status transition, baseline
  suppression, new-node `prev_status: ""`, exact payload, epoch-only non-emission, unnamed-node guard,
  durable ordinals across a failed append and a restart, ordinal retention across node removal
  (in-process and across a restart), replica identity over a shared journal, lost-acknowledgement
  replay, content-aware failure-summary projection (production-shaped gatekeeper output below the
  bound, header-only reason, diagnostics-only fallback, exact bound), cold-baseline and stale-baseline
  ledger reconciliation, empty-string payload keys and the deleted-run edge case, and the
  `node_addr`/`target_states`/`event_names` filters.
- `internal/mcpserver/node_state_changed_identity_internal_test.go` — replica ordinal drift over one
  shared journal, eviction floor and the fully-evicted retention boundary, attention independence
  under suppression, and rebirth-after-restart identity.
- `internal/mcpserver/node_state_changed_wire_test.go` — `events/list` descriptor schema, `events/poll`
  delivery with filters, `events/stream` live delivery.
- `internal/mcpserver/node_state_changed_webhook_test.go` — filtered webhook delivery plus watermark
  advance across skipped entries.
- `internal/server/mcp_event_observation_test.go` — kind/branch/error projection.
- `internal/cli/events_cmd_node_test.go` — fine-grained subscription with the occurrence cursor,
  node-scoped aggregate narrowing, mixed selections with and without an explicit aggregate,
  `--target-state` on node statuses, and exit `2` with no network call for every invalid combination.
- `internal/mcpserver/sep3415_events_test.go` — eight-descriptor catalogue and the updated aggregate
  transition sequence.

## Phase 8: QC Review Rounds 5–6 Repairs and Human-Adjudicated Closeout

- [x] T049 [US1] Order suppression against local evidence (QC-008): `nodeSeed` carries the ledger
      sequence an entry was committed at, `observedRun.nodeWatermark[addr]` records the highest
      sequence already seen for that address when the process took its baseline, and suppression now
      requires `seed.seq > watermark` in addition to the `(prev_status, status, epoch)` identity and
      the previous-snapshot presence check. Identity alone could not tell a stale replay from a
      recurrence, so a node returning to `RUNNING` unobserved and going `PAUSED` again had its
      genuinely new `RUNNING→PAUSED`/e1 occurrence dropped. Red first: with the ordering clause
      removed, `TestNodeStateChangedRecurrenceSurvivesOrderingEvidence` journaled only
      `evt_node_run_q_worker.alpha_PAUSED_1`; with it, the recurrence is delivered as `PAUSED_2`.
- [x] T050 [US1] Rebuild the suppression regressions to the ordering rule:
      `TestNodeStateChangedStaleBaselineNotDuplicated` now seeds *before* the commit (a provable
      catch-up, still skipped), `TestNodeStateChangedSuppressedTransitionKeepsAttention` seeds before
      the commit while a second replica commits the state transition (state skipped, attention still
      journaled once), and `TestNodeStateChangedReplicaIdentityConverges` documents the at-least-once
      boundary for a replica that baselines after the commit instead of claiming an unprovable
      suppression.
- [x] T051 [US4] Restrict the aggregate-plus-`--node` subscription (QC-018): `eventSubscription` now
      sets `event_names = nodeScopedEventNames()` instead of clearing the filter, so the QC-012
      satisfiability fix no longer over-selects. Both decision event types carry `node_addr`, so an
      address match could otherwise satisfy a `--once` watch with an event `--node` never selects.
- [x] T052 [US3] Pin the resolved subscription against the real server filter:
      `TestSEP3415NodeAggregateSubscriptionExcludesDecisionEvents` publishes a decision request and a
      node transition for the same address, then asserts an address-only aggregate subscription sees
      the decision occurrence while the resolved `node_addr` + node-scoped `event_names` subscription
      delivers only `evt_node_run_agg_worker.alpha_RUNNING_1`.
- [x] T053 [US4] Update the CLI request assertions for the narrowed resolution
      (`internal/cli/events_cmd_node_test.go`, both explicit-aggregate subtests) from "no
      `event_names`" to the three node-scoped names.
- [x] T054 [All] Record the human adjudication that bounds this slice's contract: the event
      consistency boundary is parity with `sofa.run.state_changed` (identity from the shared journal,
      suppression from local ordering evidence, at-least-once delivery), so permanent id non-reuse
      across journal truncation (QC-011/QC-016 durable ordering) and a repo-wide `ErrorMessage`
      producer allowlist (QC-009/QC-017) are **out of scope** and documented as residuals in
      `spec.md` FR-004/FR-010 plus the edge cases, not silently dropped.
- [x] T055 [All] Verification: `gofmt -l internal/ cmd/` clean, `go vet ./...` clean,
      `go test ./internal/mcpserver/ ./internal/server/ ./internal/cli/ -count=1` → `ok`, plus the
      full `go test ./... -count=1` and `go run ./scripts/check-go-quality.go` before completion.
