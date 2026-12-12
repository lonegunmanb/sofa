# Implementation Plan — Slice 184

## Technical Context

- **Language**: Go 1.27.3, module `github.com/lonegunmanb/sofa`.
- **Moved package**: `internal/session` (generic half) → `nib/session`.
- **Stays in `internal/session`**: `git_chmod.go`, `gitignore.go`,
  `arbitration.go` (router), `arbitration_prompts.go`, and the concrete
  `qc_ledger.go` state machine.
- **Shared leaf DTOs added to `nib/spec`**: `FallbackConfig`,
  `DefaultMaxProtocolAttempts`, gitignore read/update results and action names.
  `internal/worker/spec` and `internal/git` expose them through real aliases.
- **Testing**: Tier-1 only (`go test ./... -count=1 -p 1`), plus `nibboundary`.
- **Constraints**: no `nib/` → `sofa/internal|cmd|tools` imports; no `web/**`; no
  sibling-owned registry/codegen/linter paths; no behavior changes; true aliases
  only.

## Constitution Check

- **I. Spec-First**: this directory contains `spec.md`, `plan.md`, and `tasks.md`
  before the implementation is finalized.
- **II. TDD**: the moved in-package suites and the existing facade suites are the
  red/green safety net; they were run before and after each structural step.
- **III. Pure core / boundaries**: the substrate owns deterministic session
  state machines; Git and ledger persistence stay behind sofa-side extension/SPI
  seams.
- **IV. Runtime enforcement**: no gate is weakened or re-implemented; the moved
  code is byte-for-byte equivalent except for import paths and the two explicit
  seams below.
- **V. Parity**: the facade aliases preserve type identity, so standalone and
  distributed paths see the same behavior.
- **VI. Surgical sizing**: one package extraction plus the minimum shared DTOs
  and extension seams needed to keep `nib` free of `internal/` imports.

## Blast Radius

| Area | Importers | Risk | Mitigation |
| --- | --- | --- | --- |
| `internal/session` generic types | worker runner, actor node/run, server, CLI, tests | High | real aliases + all existing external suites kept in `internal/session` |
| `internal/session` unexported helpers | in-package tests | Medium | the four in-package test files moved into `nib/session` |
| `WorkProtocolTools` | worker runner, session tests | High | core tools unchanged; sofa registers its two Git tools through an extension |
| `QCLedger` | worker runner, actor node, session tests | High | narrow `nibsession.QCLedger` SPI + factory; concrete ledger stays in sofa |
| `FallbackConfig` / `DefaultMaxProtocolAttempts` | worker spec, applyeval, session runner | Low | `nib/spec` leaf DTO + real aliases |
| gitignore DTOs | internal/git, session gitignore tool | Low | `nib/spec` leaf DTO + real aliases |

## Design Decisions

### D1 — Move the kernel, keep sofa hooks

`runner.go`, `gates.go`, `watchdog.go`, `quota.go`, `recovery.go`,
`remediation.go`, `diary.go`, `protocol_tools.go`, `pseudo_tool.go`, and
`previous_epoch_tools.go` move to `nib/session`. `internal/session` keeps the
sofa-only files and exposes the moved names through real aliases/value forwards.

### D2 — Work protocol extension registration

`nib/session` exposes `WorkProtocolExtension` and
`RegisterWorkProtocolExtension`. `internal/session/git_chmod.go` registers a
single extension that mounts `sofa_git_chmod` and `sofa_gitignore` under their
original conditions. This keeps `nib/session` free of `internal/git` while
preserving tool order and mount rules.

### D3 — QC ledger SPI + factory

The generic runner needs issue/verdict state, but the concrete ledger is sofa's
state machine. `nib/session` defines the `QCLedger` interface, generic QC DTOs,
and a `QCLedgerFactory`. `internal/session/qc_ledger.go` keeps the concrete
implementation and registers the factory in `init`.

### D4 — Duo-review stays sofa-side

The deterministic router (`EvaluateDuoReview`) and prompt formatters stay in
`internal/session`. Only the expert opinion DTO and validator move to `nib`,
because the generic arbitrator protocol tool must decode and validate the opinion
without importing sofa's router.

### D5 — Git-agnostic path helpers

The git-chmod path fence moved from the generic gates into
`internal/session/git_chmod.go`. `nib/session` no longer imports `internal/git`;
its previous-epoch SHA validation uses a local frozen regex, and remediation uses
a local error-interface check.

## Complexity Tracking

| Exception | Why justified |
| --- | --- |
| Shared `nib/spec` DTOs added in a session slice | The alternative was a `nib/session → internal/worker/spec` or `nib/session → internal/git` edge, which violates `[NIB001]`. |
| `QCLedger` SPI + factory registration | Keeps the concrete ledger in sofa while letting the generic runner own the QC loop. Default sofa behavior is unchanged. |
| `IgnoreRuleToolName` variable in `nib/session` | Remediation guidance historically names `sofa_gitignore`; the variable keeps that byte-identical while giving other domains a seam. |
