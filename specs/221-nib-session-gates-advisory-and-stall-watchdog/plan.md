# Implementation Plan — Slice 221

## Files

- Create `nib/session/gates_read_budget.go`: in-flight read metadata, lock-free
  workspace sampling, read admission guards, non-host/host settlement, advisory
  queueing/consumption, and post-commit stall advisories.
- Modify `nib/session/gates.go`: add configuration/state fields, initialize read
  budget primitives, hook `PreToolUse`, add `PostToolUseContext`, and align
  `WrapHostTool` admission/finish paths.
- Modify `nib/session/checkpoint_watchdog.go`: add post-commit stall thresholds,
  handoff-draining exemption, call-count-aware reports, and payload field.
- Modify `nib/session/runner.go`: propagate probe/quota/threshold fields, bind
  `PostToolUseContextHook`, and seed the Work baseline.
- Create `nib/session/gates_read_budget_test.go`: required behavioral and
  concurrency tests with an in-memory `WorkspaceProbe`.
- Modify `nib/session/checkpoint_watchdog_test.go`: add post-commit stall and
  continuous-edit zero-false-positive tests, plus handoff exemption coverage.

## Design Decisions

- All workspace probing happens outside `GateController.mu`; only immutable
  configuration/state snapshots are read under the lock. Probe errors emit one
  `EventSessionWarning` and degrade to an empty digest without failing the tool.
- Non-host call correlation uses `ToolCallID` via the existing `correlationKey`
  and the same unique same-tool alias fallback used by reservation release. Direct
  `PostToolUse` callers also clear in-flight read metadata to prevent leaks.
- Host read admission maps `HostToolReadOnly` to `ToolCategoryRead` and
  `HostToolBusiness` to `ToolCategoryUnspecified`; all other host kinds are
  protocol tools and bypass the read bucket. Protocol host tools still deliver any
  buffered pending advisory in their result text.
- Advisory strings are assembled in deterministic order: budget warning, duplicate
  read notice, then post-commit stall warning. Pending advisories are trimmed and
  exact duplicates are not re-appended.
- Post-commit stall thresholds use the blueprint defaults (45 soft / 60 hard) and
  are configurable through `GateControllerConfig` and `WorkSessionConfig`.

## Complexity Strategy

- Keep `PreToolUse` within 80 lines by extracting small helpers for negotiation
  denial, read guard, pending-advisory consumption, and admission recording.
- Keep every new helper below `funlen <= 80` and `gocognit <= 30` with no `//nolint`.
- Split settlement into bucket settlement, dedup recording, stall formatting, and
  advisory combination helpers.

## QC Rework Decisions

- Quota reservation precedes read-budget admission on both channels so a quota
  denial cannot spend a probation pass; a read-guard denial rolls reserved quota
  back.
- Non-host completion correlation returns a one-shot `completionRelease` from the
  live reservation (or anonymous admission) and records settled call keys, so
  event-fallback, definitive, and alias reports settle once while quota rollback
  still observes the definitive failure outcome.
- Named and anonymous read metadata are stored and reconciled separately; shared
  turn cleanup clears both maps and the settled-key set.
- QC and arbitrator phases force a read-only `GateController` context from the
  phase, and the Work event relay is installed before `SeedWorkspaceBaseline`.

## TDD Sequence (Red → Green → Refactor)

1. Write the spec-first artifacts (this plan, `spec.md`, `tasks.md`).
2. Red: add `gates_read_budget_test.go` and checkpoint watchdog additions; run
   `go test ./nib/session/... -count=1` and confirm missing behavior/symbols fail.
3. Green: implement `gates_read_budget.go` and wire `gates.go`.
4. Green: extend `checkpoint_watchdog.go`.
5. Green: wire `runner.go` fields/hooks/baseline seeding.
6. Refactor: run gofmt, targeted tests, `TestProductionFilesNeverInvokeGit`, and
   inspect function lengths/complexity.
7. Verify: run slice acceptance commands and `go run ./scripts/check-go-quality.go`.

## Constitution Check

- **Spec-first**: artifacts are created before production code and tests.
- **TDD**: failing tests precede implementation.
- **Pure core**: no external processes; probing is behind `WorkspaceProbe`.
- **Runtime enforcement**: gates enforce budgets and duplicate reads deterministically.
- **Boundary safety**: no `os/exec`, `sofa/internal`, HCL/CTY/Golden, or `"git"` literal.
- **Parallel isolation**: only `nib/session/**` and `specs/221-.../**` are modified.

## QC Round 2 Rework Decisions

- `PostToolUseContext` detects the runtime's synthetic event-fallback request
  (`HookCallID == "event-"+ToolCallID`) and retains any synchronous advisory in a
  per-call `pendingPostCompletion` entry keyed by the canonical call/alias keys.
  A matching definitive `PostToolUse` returns the retained advisory exactly once;
  if no definitive report arrives, `consumePendingAdvisoryLocked` drains retained
  advisories into the existing atomic `PreToolUse` allow/denial delivery path.
  Physical read-bucket and duplicate-read settlement remains guarded by
  `settledReadCalls`.
- `settleTracked` records the pre-refill digest, actual tokens added, probation
  count, and verifier-credit value when an event fallback provisionally awards a
  verifier refill. On a matching definitive failure,
  `reconcileFailedVerifierLocked` removes only the unconsumed refill, restores
  probation and verifier credit when still attributable to that attempt, and
  applies one no-progress charge. A changed workspace digest supersedes the
  provisional refill so later physical progress is never undone.

## QC Round 3 Rework Decisions

- `cleanupNonHostLocked` drains retained event advisories into
  `pendingAdvisoryContext` before clearing `pendingPostCompletions`, preserving
  single delivery across `AbortTurnCleanup` and `EndTurn` while still clearing
  per-call read metadata and settlement markers.
- Event-first settlements record the provisional stall text in the
  `pendingPostCompletion` entry. Definitive verifier failure reconciliation
  recomputes the stall advisory from the post-charge `CallsSinceLastMutation`
  count and replaces the provisional stall text in the synchronous ack or the
  pending advisory buffer.
- `sampleWorkspaceSnapshot` assigns a monotonic probe sequence before I/O.
  Both non-host and host settlement paths apply a digest only when its sequence
  is newer than the last applied sample. `resolveWorkspaceSnapshotLocked`
  distinguishes a missing probe from a known obsolete snapshot by comparing a
  stale sample's digest with the latest accepted digest: a different digest is
  obsolete and skips all current-snapshot budget, verifier, dedup, and stall
  accounting, while same-digest concurrent completions still account normally.

## QC Round 4 Rework Decisions

- `prepareQCNegotiation` creates the gate controller with a `qc-negotiation`
  session-role fallback and `PermissionMode: read_only`, so the phase's
  read-only exemption is inherent and does not depend on optional event or base
  session metadata. `SnapshotReadDedup` remains enabled while the token cap is
  bypassed.
- Workspace snapshot resolution tracks both the highest accepted probe sequence
  and its digest. Missing probes return an empty digest so callers preserve
  existing accounting against the current snapshot; older probes with a
  different digest are marked obsolete before bucket or dedup settlement, on
  both non-host and host channels.
