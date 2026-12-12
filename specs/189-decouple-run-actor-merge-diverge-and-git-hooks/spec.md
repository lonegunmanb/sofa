# Feature Specification — Slice 189: Decouple `RunActor` from Merge, Publication, Diverge and Git Hooks

## Summary

Pure structural decoupling inside `internal/actor/run` (no file moves; those are slice 190). The
generic Run orchestrator stops importing sofa-specific packages and receives every product-specific
dependency through a single host seam, `RunHooks`, implemented by `internal/sofaorchestrator`.
Three domain-neutral substrates are extracted into `nib/` first so both sides can share them without
an `internal/` dependency: `nib/gitx` (branch naming + ownership ledger), `nib/actor/mergeapi`
(merge wire contract + narrow client) and `nib/hcloverride` (override mode / diagnostic /
symbol vocabulary).

Observable behaviour is unchanged: `RunActor` persisted state, the `NodeRunSummary` REST/WS JSON
projection, `.sofaplan` archives, MCP tool results, the Web UI, the TLA+ contracts and every
`MergeActor` / `diverge` / cooperative-pause / `after`-chain / `DeleteRun` semantic stay exactly as
they were.

## Requirements

- **FR-001**: `internal/actor/run` declares `RunHooks` with the six blueprint domain methods
  (`DispatchDomainNode`, `CleanupRunResources`, `BuildNodeOutputValue`, `EvalDynamicExpansion`,
  `EvalAfterConfig`, `HandleDomainCallback`) plus the two seams the orchestrator needs to keep its
  current default behaviour (`NewGitAdapter`, `ApplyNodeOverride`), together with the neutral
  request/result DTOs they carry.
- **FR-002**: `go list -f '{{join .Imports "\n"}}' ./internal/actor/run` contains no
  `internal/actor/merge`, `internal/actor/gen/publication`, `internal/diverge`, `internal/git` or
  `internal/worker/runner` entry.
- **FR-003**: `nib/gitx` hosts the branch-naming policy (`Namespaces`, `NamespacesFor`,
  `WorkBranchName`, `CandidateBranchName`, `CheckpointBranchName`, `BaseBranchName`,
  `IsCandidateBranch`, `IsManagedAnchorBranch`), the ownership ledger (`Ledger`, `BranchEntry`,
  `BranchTarget`, `SourceRef`, `PreserveRef`, `LedgerSnapshot`), the four sentinels and
  `ValidateBranchName`. Branch names stay byte-identical (`sofa/work/`, `sofa/base/`,
  `sofa/ckpt/`, `sofa/candidate/`).
- **FR-004**: `nib/actor/mergeapi` hosts the merge wire contract (`TicketStatus`,
  `CandidateTicket`, `MergeCandidateNotification`, `EnqueueCandidateReq/Resp`,
  `CancelByRunReq/Resp`, `GetMergeStateReq/Resp`, `RecoverReq/Resp`), `MergeActorID`,
  `EffectiveTargetBranch`, `ErrInvalidTarget` (message `"merge: invalid merge target"`) and the
  four-RPC narrow `Client` whose `Type()` is `"MergeActor"`, so the Dapr wire shape is unchanged.
- **FR-005**: `nib/hcloverride` hosts `OverrideMode` (`merge`/`replace`), `ParseOverrideMode`,
  `Diagnostic` with its exact legacy `Error()` rendering and `AvailableSymbols`.
- **FR-006**: `internal/git`, `internal/actor/merge/types.go` and `internal/diverge/types.go` keep
  **real** type aliases (`type X = nibpkg.X`) plus constant/var forwards and forwarding functions;
  no `type X nibpkg.X` anywhere.
- **FR-007**: `internal/sofaorchestrator.SofaRunHooks` implements `RunHooks`: it returns the Git CLI
  adapter (`git.NewCLIAdapter(git.CLIAdapterOptions{})`, the exact previous default), applies
  operator overlays through `diverge.ApplyHCLOverride` with the resolved inherited worker defaults,
  defers every domain node/output/dynamic/after/callback decision to the orchestrator's built-in
  path (`Handled=false`), and provides `NewPublicationControllerFactory`, which adapts the generated
  publication controller onto the neutral `PublicationCandidate`/`PublicationResult` vocabulary and
  translates `publication.ErrStaleCandidate` into `run.ErrStalePublicationCandidate`.
- **FR-008**: `internal/actor/run/publication.go` declares `PublicationCandidate`,
  `PublicationResult`, `ErrStalePublicationCandidate`, `PublicationController` and
  `PublicationControllerFactory`; the generated-publication import is gone.
- **FR-009**: `internal/cli/server_cmd.go` injects `Hooks: sofaorchestrator.SofaRunHooks{}` and
  `PublicationFactory: sofaorchestrator.NewPublicationControllerFactory(gitAdapter)`, reproducing
  the previous production wiring exactly.
- **FR-010**: Persisted `RunActor` state, every REST/WS/MCP/CLI JSON field, the `<10ms` pure reducer
  callbacks, `MergeActor` business semantics, `diverge` export, cooperative-pause queued resume,
  `after`-chain serialisation and `DeleteRun` async reminders are unchanged.
- **FR-011**: All `internal/actor/run/...`, `internal/server`, `internal/cli` and repo-wide tests
  pass; `go run ./cmd/nibboundary ./nib/...` reports zero warnings and
  `go run ./scripts/check-go-quality.go` exits 0.

## Non-Goals

- No move of `internal/actor/run` into `nib/` (slice 190).
- No behaviour change in `MergeActor`, `internal/diverge`, cooperative pause, `after` chains or
  `DeleteRun`.
- `internal/applyeval` and `internal/worker/spec` remain sofa-side dependencies of the orchestrator
  in this slice; design §3.1 defers their removal to slice 190, and blueprint acceptance criterion 1
  does not name them.
- `web/**` is untouched.

## Verification

Acceptance criterion 1 (import list), criterion 2 (run + server suites) and criterion 3 (quality
gate + `nibboundary`) from the slice blueprint are all checked in `tasks.md`.
