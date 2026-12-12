# Tasks — Slice 189

## Phase 1 — Investigation

- [x] T001 Read `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` (§3.1 coupling table, §4.4 `RunHooks`, §5 red lines) and the slice 189 blueprint verbatim.
- [x] T002 Enumerate the exact coupling surface of every production file in `internal/actor/run` and classify each used symbol as git, runner, merge, publication, diverge, applyeval or worker-spec.
- [x] T003 Confirm the blueprint's six `RunHooks` domain methods and record the two additional seams (`NewGitAdapter`, `ApplyNodeOverride`) the orchestrator needs to keep its defaults.
- [x] T004 Record the forbidden areas: `internal/actor/run` must not move to `nib/`; `MergeActor`, `diverge`, cooperative pause, `after` chains, `DeleteRun` reminders and `web/**` are off limits.

## Phase 2 — Extract the neutral substrates into `nib/`

- [x] T005 Create `nib/gitx/ledger.go`: `Namespaces`/`NamespacesFor`, `ManagedAnchorBranchPrefixes`, `NewLedger`, namespace-threaded `WorkBranchName`/`CandidateBranchName`/`CheckpointBranchName`/`BaseBranchName`, `IsCandidateBranch`, `IsManagedAnchorBranch`, `IsValidBranchKind`, `NodeKey`, `ValidateBranchName`, `BranchKind` + `Kind*`, the four sentinels, `SourceRef`/`PreserveRef`/`BranchTarget`/`BranchEntry`/`LedgerSnapshot` and `Ledger`.
- [x] T006 Reduce `internal/git/ledger.go` to deprecated real aliases plus package-private shims (`isManagedAnchorBranch`, `isValidBranchKind`, `sanitizeNodeKey`, `isASCIIAlpha`, `sofaNamespaces`, `managedAnchorBranchPrefixes`) so `cli.go` and `ledger_test.go` compile untouched.
- [x] T007 Create `nib/actor/mergeapi/types.go` with the merge wire contract (`TicketStatus` + six constants, `CandidateTicket`, `MergeCandidateNotification`, `EnqueueCandidateReq/Resp`, `CancelByRunReq/Resp`, `GetMergeStateReq/Resp`, `RecoverReq/Resp`).
- [x] T008 Create `nib/actor/mergeapi/client.go` with `ActorType`, `ErrInvalidTarget`, `EffectiveTargetBranch`, `MergeActorID`, and the four-RPC narrow `Client`/`NewClient`/`NewClientForTarget`.
- [x] T009 Reduce `internal/actor/merge/types.go` DTO declarations to deprecated real aliases over `mergeapi` and keep `EffectiveTargetBranch`/`MergeActorID`/`ErrInvalidTarget` as forwards with `sofaNamespaces()`.
- [x] T010 Create `nib/hcloverride/types.go` (`OverrideMode`, `ParseOverrideMode`, `Diagnostic` with the legacy `Error()` rendering, `AvailableSymbols`) and reduce `internal/diverge/types.go` to deprecated aliases.

## Phase 3 — Declare the host seam

- [x] T011 Create `internal/actor/run/hooks.go`: `RunHooks` (six blueprint methods + `NewGitAdapter` + `ApplyNodeOverride`), the neutral request/result DTOs, `NoopRunHooks`, `runBranchNamespaces = gitx.NamespacesFor(brand.DefaultSofa())`, `(*RunActor).runHooks()`, `(RunOptions).hooks()`, `errNoOverrideMerger`, `errNoEvaluator`.
- [x] T012 Add `RunOptions.Hooks RunHooks` and make the default Git adapter `opts.hooks().NewGitAdapter()`.

## Phase 4 — Rewire the orchestrator

- [x] T013 Replace every `git.*` terminal symbol with `gitx.*`, `runner.*` with `nibexecutor.*`, and `merge.*` with `mergeapi.*` across the production files of `internal/actor/run`.
- [x] T014 Thread the branch namespace through `gitx.NewLedger`, `gitx.WorkBranchName`, `gitx.BaseBranchName`, `gitx.CandidateBranchName` and `mergeapi.EffectiveTargetBranch`.
- [x] T015 Retype `MergeController`, `OnMergeCandidateResult` and `daprMergeController` onto `mergeapi`, replacing the stub with `mergeapi.Client`/`NewClientForTarget`.
- [x] T016 Neutralise `internal/actor/run/publication.go`: `PublicationCandidate`, `PublicationResult`, `ErrStalePublicationCandidate` (`"publication: stale candidate"`), `PublicationController`, `PublicationControllerFactory`; drop the generated-publication import and the old factory.
- [x] T017 Route the override path through the hook: `(*RunActor).applyNodeOverrideDerivation` builds `NodeOverrideRequest` (including `workerspec.ResolveInheritedWorkerDefaults` as the opaque `Inherited` payload) and `effectiveWorkerFromOverride` asserts the worker payload back to `workerspec.Config` and the merge branch of `reconcileMergeNodeLocked` asserts `*mergespec.Config`, failing with an explicit `unsupported … configuration %T` error on mismatch.
- [x] T018 Replace the `internal/diverge` aliases in `internal/actor/run/types.go` (`HclDiagnostic`, `AvailableSymbols`, `OverrideMode`) with `internal/actor/run`'s neutral `hcloverride` aliases while preserving `Diagnostic.Error()` and the REST JSON field shape.

## Phase 5 — sofa adapter

- [x] T019 Create `internal/sofaorchestrator/hooks.go` with `SofaRunHooks`: `NewGitAdapter` → `git.NewCLIAdapter(git.CLIAdapterOptions{})`, `ApplyNodeOverride` → `diverge.ApplyHCLOverride`, and `Handled=false`/no-op implementations for the six domain methods so the built-in generic path is unchanged.
- [x] T020 Add `sofaorchestrator.NewPublicationControllerFactory`, wrapping `publication.NewController` and translating `publication.ErrStaleCandidate` into `run.ErrStalePublicationCandidate`.
- [x] T021 Wire `Hooks: sofaorchestrator.SofaRunHooks{}` and `PublicationFactory: sofaorchestrator.NewPublicationControllerFactory(gitAdapter)` in `internal/cli/server_cmd.go`; point `publication_fault_test.go` at the new factory.

## Phase 6 — Test repair (red → green)

- [x] T022 Fix the `derived.Merge` opaque-payload assertion in `reconcileMergeNodeLocked` and rebuild.
- [x] T023 Inject `Hooks: sofaorchestrator.SofaRunHooks{}` in the `run_test` harness and every fresh/cold/relay/rebind `run.NewRunActor` construction so override dispatch behaves exactly as before.
- [x] T024 `go test ./internal/actor/run/... -count=1`, `go test ./internal/server/... -count=1` and `go test ./internal/cli/... -count=1` green, including Merge, SerializedWorker, DynamicWorker, Diverge, Pause/Resume, `after` chains and `DeleteRun`.

## Phase 7 — Verification

- [x] T025 `go build ./...` green.
- [x] T026 `go vet ./...` green.
- [x] T027 `go list -f '{{join .Imports "\n"}}' ./internal/actor/run` proves no `internal/actor/merge`, `internal/actor/gen/publication`, `internal/diverge`, `internal/git`, `internal/worker/runner` import.
- [x] T028 `go list -deps ./nib/gitx ./nib/actor/mergeapi ./nib/hcloverride` proves zero `sofa/internal|cmd|tools` package.
- [x] T029 `go run ./cmd/nibboundary ./nib/...` with zero warnings.
- [x] T030 `go run ./scripts/check-go-quality.go` exits 0.
- [x] T031 Write `/.sofa/artifacts/summary.md` with factual verification evidence.
