# Spec 184 — Split Generic `nib/session` from sofa Session Hooks

**Status**: implemented
**Stage**: 12, Phase 3 (L2)
**Upstream**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md`,
`docs/stage12/184-split-generic-nib-session-from-sofa-hooks.md`
**Dependencies**: 178, 181 (and 182's `nib/checkpoint.DiaryInput` alias)

## Goal

Extract the domain-agnostic session execution kernel into the public
`github.com/lonegunmanb/sofa/nib/session` package while preserving 100% of sofa's
Work/QC session behavior. The substrate owns the generic runner loop, the four
gates, watchdogs, quotas, recovery/remediation, diary/board protocol state, the
generic protocol tools, and the previous-epoch read-only tools. Sofa keeps its
Git-specific tools, the concrete QC ledger, the deterministic duo-review router,
and the arbitration prompt formatters in `internal/session`, mounted into the
substrate through explicit extension points.

## Invariants

1. `nib/session` (including its tests) MUST NOT import any
   `github.com/lonegunmanb/sofa/internal/...`, `.../cmd/...`, or `.../tools/...`
   package (`[NIB001]`).
2. `nib/session` MUST NOT import `internal/git` or `internal/worker/spec`.
3. The four session gates MUST keep their exact semantics:
   human-interjection interception, `checkpointPending`, `roundComplete` +
   `activeToolCalls`, `sofa_pause`, `<mcp_agent_*>` prompt fencing, and
   `isReadOnlyBuiltInTool`.
4. Sofa export names remain source-compatible through real type aliases
   (`type X = nibsession.X`, never a defined type) and value forwards.
5. `sofa_git_chmod`, `sofa_gitignore`, the QC issue ledger, and duo-review
   arbitration continue to work exactly as before; `WorkerRunner` QC/arbitration
   behavior is untouched.
6. No changes under `web/**`, `internal/actor/registry/**`,
   `internal/actor/gen/registry/**`, `nib/actor/registry/**`,
   `contracts/actors/**`, or `tools/linters/hookspurity/**`.

## User Scenarios

### US1 — Snapshot the generic kernel

As an r42-style consumer, I can import `nib/session` and run Work/QC/negotiation/
arbitration session loops without inheriting any sofa Git or worker-schema
dependency.

**Acceptance**
- `go list -f '{{join .Imports "\n"}}' ./nib/session` contains no `sofa/internal`,
  `sofa/cmd`, or `sofa/tools` path.
- The moved in-package tests (close timeout, pseudo-tool detection, transport
  retry, watchdog cancellation) pass inside `nib/session`.
- `go run ./cmd/nibboundary ./nib/...` exits 0.

### US2 — Plug sofa-only Git tools back in

As sofa, I can register `sofa_git_chmod` and `sofa_gitignore` into the generic
Work protocol tool set without the substrate importing `internal/git`.

**Acceptance**
- `internal/session` registers a `nibsession.WorkProtocolExtension` in `init`.
- The tools mount only under the original conditions (Work role, Windows host,
  host workspace + setter; gitignore Work role + host editor).
- `git_chmod_test.go`, `gitignore_test.go`, and `pause_gate_test.go` pass through
  the `session.WorkProtocolTools` alias.

### US3 — Keep the QC ledger and arbitration in sofa

As sofa, my concrete QC ledger keeps its persistence/validation behavior, and my
duo-review router keeps its deterministic routing, while the generic runner only
depends on a narrow ledger SPI.

**Acceptance**
- `internal/session/qc_ledger.go` keeps the concrete `QCLedger` implementation
  and registers a `nibsession.QCLedgerFactory`.
- `nib/session` defines the `QCLedger` interface and generic QC DTOs.
- `EvaluateDuoReview` and the arbitration prompt formatters remain in
  `internal/session`; only the shared opinion DTO/validator live in `nib`.
- `qc_ledger_*`, `arbitration_*`, `negotiation_*`, and `board_conversation_*`
  tests pass unchanged.

### US4 — Source-compatible facade

As an existing sofa caller, all previously exported `session.*` names still
compile and behave identically.

**Acceptance**
- `internal/session` exposes real aliases/forwards for every moved generic symbol.
- `go build ./...` and `go test ./... -count=1 -p 1` pass.
- `go run ./scripts/check-go-quality.go` passes.

## Failure / Recovery Behavior

- If a consumer calls `RunQCPhase` without a ledger and without registering a
  factory, the substrate returns a clear error instead of panicking. Sofa always
  registers its factory from `internal/session`'s `init`.
- A nil `WorkProtocolExtension` registration is ignored.
- Extension-contributed tool names override nothing in the core set; core tools
  are mounted first, extensions last, matching the historical ordering.

## Out of Scope

- Any change to sofa's CLI, REST/WS JSON, `.sofaplan`, MCP, Web UI, or TLA+
  contracts.
- Any change to `WorkerRunner` QC/arbitration decisions.
- Any change to sibling slice 183's registry/codegen/formal artifacts.
