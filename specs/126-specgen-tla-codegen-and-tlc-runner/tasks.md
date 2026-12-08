# Tasks — 126 `internal/specgen` TLA+ backend + containerised TLC gate

Strict Red → Green → Refactor. Tests are never optional: every story lists failing test tasks before
implementation tasks. All tasks below are complete.

## Phase 1 — IR gaps the model needs (no behaviour change)

- [x] T001 Add `StructFieldIR`, `StructIR`, `ActorSpecIR.Structs` and `(*ActorSpecIR).Struct(name)` to `internal/specgen/ir.go`, because message/lease/reminder record sets need field types.
- [x] T002 Add `parsedSpec.collectStructs` to `internal/specgen/parser.go` so declared payload structs reach the IR.
- [x] T003 Add `Reminder` to `RPCBindingIR` and `ActionIR` and wire `//sofa:rpc … reminder=` in `actionBinding`/`buildAction`; the tag was previously parsed and dropped.
- [x] T004 Re-run the slice-124/125 suites and confirm no regression: `go test ./internal/specgen ./cmd/sofa-spec-gen -count=1`.

## Phase 2 — Fixtures (US1–US3)

- [x] T005 Author `internal/specgen/testdata/tlaactor/spec.go` (`RegistryActor`): every construct the translator must model — explicit wake bit, consuming outbox/network, bounded map range, batched `s.Emit` range, probe channel, zero-ABA generation fields (`probe_nonce`, `drain_epoch`).
- [x] T006 Author `internal/specgen/testdata/tlamin/spec.go` (`SlotActor`): deliberately tiny so TLC exhausts it in under a second; bounds lowered to `1`, `DispatchPending` re-arms with `s.WakeSelf` and emits `DispatchClaimed`.
- [x] T007 Author `internal/specgen/testdata/tlamin_noguard/spec.go`: identical to `tlamin` minus `rem.Epoch == ctrl.Epoch` (safety negative control).
- [x] T008 Author `internal/specgen/testdata/tlamin_nowake/spec.go`: identical to `tlamin` minus the fallback `s.WakeSelf` (liveness negative control).
- [x] T009 Document each fixture's role in its own package doc comment.

## Phase 3 — Red: prove the backend does not exist

- [x] T010 Write `internal/specgen/gen_tla_test.go` (`package specgen_test`, helper `generateTLA`).
- [x] T011 `TestGenTLA_ExplicitWakeSelfAndConsumingNetwork` — stage 0 requires `sf_*_wake = TRUE` and consumes it; `SettleNetworkMsg` does `network \ {m}`.
- [x] T012 `TestGenTLA_BoundedRangeUsesFunctionComprehensionNeverQuantifiedExcept` — `[k \in … |-> IF` present, `\A`-wrapped `state'` absent.
- [x] T013 `TestGenTLA_CanonicalizeStateGuardsOnEmptyProbesAndReminders` — `~(\E p \in nextProbes` and `~(\E r \in nextReminders`.
- [x] T014 `TestGenTLA_EmitsSpecificationTypeOKInvariantsAndFairness` — `VARIABLES`/`vars` order, `Spec`/`WF_vars`, `.cfg` blocks.
- [x] T015 `TestGenTLA_IsDeterministic` — 100 repeated generations are byte-identical.
- [x] T016 `TestGenTLA_MinimalFixtureStaysSmall` — the `tlamin` module stays under the TLC-explorable size budget.
- [x] T017 Run the suite and capture the first Red.

RED evidence:

```
# RED 1 — no symbol at all
internal/specgen/gen_tla_test.go: undefined: specgen.GenerateTLA
FAIL    github.com/lonegunmanb/sofa/internal/specgen [build failed]
```

## Phase 4 — Green: implement `gen_tla.go`

- [x] T018 Implement `GenerateTLA`, `renderModule`, `newTLAScope` (model sets, bounds, clamps, record sets).
- [x] T019 Implement `renderVariables` — `VARIABLES` first, `vars` second (TLC rejects the reverse).
- [x] T020 Implement `renderStateSet`/`renderTypeOK`/`renderInit`; `Init` builds records with `[k \in Keys |-> zero]`, never assigns a set to a variable.
- [x] T021 Implement `tlaSnake` (acronym-aware) and `tlaSortedKeys`; replace the naive `snakeCase` (`ticketID` → `ticket_i_d`).
- [x] T022 Implement `Stage0_<M>` / `<M>_Resume` with exactly one `WAIT_1` cut point, wake gating and wake consumption.
- [x] T023 Implement reminder binders (`\E rem \in {r \in reminders : r.name = "<name>"}`) joined with `" :\n     "`.
- [x] T024 Implement `PublishHeadOutbox` / `SettleNetworkMsg` / `RetryHeadOutbox` and hook `\E m \in network : SettleNetworkMsg(m)` into `Next`.
- [x] T025 Implement the map-range function-comprehension fold inside one `EXCEPT`, and the sequence-range `RECURSIVE EmittedFor_<Method>(_, _)` fold.
- [x] T026 Implement `probes` dispatch/consume with `MaxInFlightProbes = 1` and `MaxNonce = MaxInFlightProbes + 2`.
- [x] T027 Implement `CanonicalizeState(raw, nextProbes, nextReminders)` with the joint empty-environment guard.
- [x] T028 Implement `Spec`, invariants, liveness predicates and the `.cfg` renderer.
- [x] T029 Make every container-op read use `containerOpArgs` (the receiver lives in `Values[0]`) and make `ctrlFieldOf` receiver-agnostic.
- [x] T030 Register range loop variables in `sub.localDom` so TLC can infer their domain.
- [x] T031 `go test ./internal/specgen -run TestGenTLA -count=1` → 6/6 green.

## Phase 5 — Validate against real TLC (the modelling bugs TLC found)

- [x] T032 Dump `tlamin` and run `java -cp tla2tools.jar tlc2.TLC -config … -deadlock …`; fix the missing `VARIABLES` declaration.
- [x] T033 Fix `Init` set-assignment (`state = StateSet`) to record constructors.
- [x] T034 Fix the `ticket_i_d` identifier corruption.
- [x] T035 Collapse the multi-cut-point chain to a single `WAIT_1` (the chain blew up the state space and made fairness vacuous).
- [x] T036 Make stage 0 consume the retry reminder; without it the missing-`WakeSelf` control passed.
- [x] T037 Rewrite `SettleNetworkMsg` to the conditional-pop form so the idempotent redelivery branch is reachable.
- [x] T038 Fix the minimal fixture's `DispatchPending` (`BranchRequire` → `s.WakeSelf` + `s.Emit`) so the positive liveness property is honest.
- [x] T039 Confirm: positive fixture `2109 distinct states`, temporal properties satisfied; both negative controls fail (see Phase 7).

## Phase 6 — Red → Green: `internal/tlcrunner`

- [x] T040 Red: write `internal/tlcrunner/smart_test.go`; first failure is `undefined: tlcrunner.*`.
- [x] T041 `TestSmartRunner_CRLFNormalizedFingerprintAndAffectedGraph` — ① CRLF vs LF fingerprint equality; ② unchanged tree ⇒ `0` fake-TLC calls; ③ changing `A` ⇒ exactly `A` + `ABCluster`, `B` skipped; ④ `--check-lock` blocks a drifted ledger.
- [x] T042 `TestFindRepoRootFromWalksUpToGoMod`.
- [x] T043 `TestDetectRuntimePrefersPodman`.
- [x] T044 `TestRunnerVerifyBuildsDeterministicContainerCommand` — asserts the two read-only mounts, `-w`, the image and the `tlc2.TLC` argv.
- [x] T045 `TestSmartRunner_CheckLockRejectsHandEditedGeneratedFile` (Red first: `undefined: tlcrunner.CheckDiskDrift`).
- [x] T046 Green: implement `runner.go` — `FindRepoRoot`/`FindRepoRootFrom`, `DetectRuntime`, `CommandRunner`/`OSRunner`, `Runner.Verify`, `parseDistinctStates`, `FileSHA256`.
- [x] T047 Green: implement `smart.go` — `ModelArtifact`/`Fingerprint`, `ComputeModelArtifactSHA256`, `Lock`/`ParseLock`/`Marshal`/`LoadLock`/`SaveLock`, `SelectAffectedModels`, `CheckDrift`, `CheckDiskDrift`, `UpdateLock`, `SmartRunner.Execute`.
- [x] T048 Guard both `OSRunner.Run` and `SmartRunner.Execute` against a nil `context.Context` (found by a panic during end-to-end validation).
- [x] T049 `go test ./internal/tlcrunner -count=1` → 5/5 green.

## Phase 7 — `//go:build formal` negative controls

- [x] T050 Write `internal/specgen/formal_negative_control_test.go` with `//go:build formal` as the very first line.
- [x] T051 `TestFormal_PositiveSpecPassesSafetyAndLiveness` — `ExitCode == 0` and `DistinctStates > 0`.
- [x] T052 `TestFormal_NegativeControlMissingEpochGuardCaughtByTLC` — `ExitCode != 0` naming the violated invariant.
- [x] T053 `TestFormal_NegativeControlMissingWakeSelfCaughtByTLC` — `ExitCode != 0` on the temporal property.
- [x] T054 Make `runFormal` skip (never silently pass) when the jar or a container runtime is missing, and fail when TLC "succeeds" with `0` distinct states.
- [x] T055 Fix the over-narrow assertion: a liveness violation reads `Temporal properties were violated.`, so both controls assert on `violated`.
- [x] T056 Verify `go vet -tags formal ./internal/specgen/...` is clean and `go test ./... -count=1` stays container-free.

## Phase 8 — CLI wiring

- [x] T057 Red: update `cmd/sofa-spec-gen/main_test.go` — the slice-125 cases asserting `--tla-out` fails closed with `slice 126` are now wrong.
- [x] T058 Add `--tla-out` success coverage (`RegistryActor.tla`/`.cfg` written, module header and `VARIABLES` present), `--tla-out=` usage error, `--check` writes nothing, ledger flags without `--verify` usage error, and keep `--compose` reserved for slice 129.
- [x] T059 Green: implement `cmd/sofa-spec-gen/tla.go` (`usageError`, `tlaOptions`, `writeTLABackend`, `verifyModels`, `actorName`, `repoRelative`, `gitDiffNames`, `gitShow`, `gitOutput`).
- [x] T060 Wire the flags and dispatch in `cmd/sofa-spec-gen/main.go`, mapping `usageError` to `exitUsage`.
- [x] T061 Red → Green: `TestCheckGeneratedFileDriftRejectsHandEditedSources` plus `checkGeneratedFileDrift`, so `--check-lock` also blocks a hand-edited `*.gen.go`.
- [x] T062 Reorder `writeTLABackend` so `CheckDiskDrift` runs **before** the write; regenerating first silently laundered a tampered module.
- [x] T063 `go test ./cmd/sofa-spec-gen -count=1` → green.

## Phase 9 — Scripts and ignores

- [x] T064 `scripts/fetch-tla2tools.sh` / `.ps1` — pin `v1.7.1`, verify `d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5`, atomic move, short-circuit when already pinned.
- [x] T065 `scripts/verify-tla.sh` / `.ps1` — fetch when missing, require a runtime, loop `contracts/actors/*_spec.go`, `--check-lock` by default with `UPDATE_LOCK`/`FORCE`/`BASE_REF` knobs, then run the formal suite.
- [x] T066 `tools/tla/.gitignore` with `*.jar` (the repository-root `.gitignore` is outside the writable allow-list); the ledger must stay tracked.
- [x] T067 Verify `bash -n` on both shell scripts, the pinned-jar short-circuit, and a full `bash scripts/verify-tla.sh` run.

## Phase 10 — End-to-end validation and quality gate

- [x] T068 End-to-end with real TLC: `--verify --update-lock` writes `proofs.lock.json` (`distinct_states: 2109`), a rerun reports `SKIP (proofs.lock.json fingerprint matched)` with zero TLC starts, and a clean regeneration leaves the ledger byte-identical (`cmp` clean).
- [x] T069 End-to-end tamper: hand-editing `SlotActor.tla` or `SlotActor.cfg` makes `--verify --check-lock` exit `1` with the `hand-edited` message.
- [x] T072 Give `repoRelative` an absolute fallback so `--tla-out` outside the repository cannot
      record a `../` path that `resolveAgainstRoot` would join back onto the root. RED:
      `TestRepoRelativeNeverEscapesRoot` fails with `"../002/gen/SlotActor.tla" should not contain ".."`.
      GREEN: an out-of-root artifact is recorded absolute and stays resolvable.

- [x] T070 `gofmt -l` clean, `go vet ./...` clean, `go test ./... -count=1` green.
- [x] T071 `go run ./scripts/check-go-quality.go` exits `0`.

## Post-slice note

`verification/tla/generated` intentionally ships empty: per design §2 line 50 the committed
`Merge*.tla` / `ProcessRegistry*.tla` / `MergeRegistryCluster*.tla` and the populated
`proofs.lock.json` belong to slices `127`–`129`, which introduce `contracts/actors`. The gate is
already forward-compatible: `scripts/verify-tla.sh` loops that directory and skips generation cleanly
while it is empty.

## Phase 11 — QC round 1 repairs

Every item below was found by review of the delivered slice and repaired Red → Green.

- [x] T073 **QC-001** `-metadir`: TLC 1.7.1 creates its metadata directory next to the spec and
      fails on a read-only mount, so `Runner.Verify` now creates a `sofa-tlc-meta-` scratch dir,
      mounts it read-write at `MetaDirMountPath`, passes `-metadir /tmp/tlc-meta`, and removes it.
      RED: dropping `-metadir` makes `TestFormal_PositiveSpecPassesSafetyAndLiveness` fail with
      TLC exit `1`; GREEN: the positive model reports 2109 distinct states and exit `0`.
- [x] T074 **QC-002** executable entry points: `scripts/verify-tla.sh` / `scripts/fetch-tla2tools.sh`
      are delivered with the executable bit in the worktree, and every script-to-script call goes
      through `bash` / `pwsh` so the gate does not depend on the committed mode.
      (Delivery note: this workspace mounts `.git` read-only with `core.filemode=false`, so the
      recorded mode cannot be changed from here; see `summary.md` §5 and T083.)
- [x] T075 **QC-003** shared ledger: `CheckDrift` split into `CheckModelDrift` (only the models passed
      in) and `CheckNoStaleRecords` (whole-set sweep); `--spec` became repeatable and both scripts run
      one invocation carrying every actor. RED: `TestCheckModelDriftAcceptsASubsetOfTheSharedLedger`,
      `TestSharedLedgerIsCheckedInOneInvocation`.
- [x] T076 **QC-004** generated Go in the gate: `ModelArtifact.GoFiles`, exported
      `AffectedModelNames` matching `*.gen.go`, and per-actor package resolution
      (`resolveActorGoPackage`) compared before any write. RED:
      `TestGeneratedGoChangesSelectTheAffectedModel`, `TestGoBackendsCompareProductionPackages`,
      `TestResolveActorGoPackageRejectsAmbiguity`.
- [x] T077 **QC-005** probe consumption: the report binds the concrete in-flight packet and removes
      exactly it, freeing the in-flight bound so the worker can be probed again. RED:
      `TestGenTLA_ProbeReportConsumesInFlightPacket`,
      `TestFormal_ProbeReportEnablesRedispatch` (as-generated model refutes `NoRedispatch`,
      the mutant that leaves the packet queued explores all 1704 states without refuting it).
- [x] T078 **QC-006** bounded loops: map writes are collected with receiver, write key and enclosing
      conditions and composed into one nested `EXCEPT`; sequence loops support filtering and other
      supported stages and fail closed otherwise. RED: `TestGenTLA_MapRangeComposesEveryWriteIntoOneComprehension`,
      `TestGenTLA_MapRangeRejectsWritesToAnotherMap`, `TestGenTLA_SequenceRangeSupportsFiltering`.
- [x] T079 **QC-007** outbox settlement: pop and keep are mutually exclusive disjuncts guarded by
      `m = Head(outbox)`, and retry is its own action. RED:
      `TestGenTLA_SettleBranchesAreMutuallyExclusive`.
- [x] T080 **QC-008** negative controls: the epoch-guard control asserts
      `Invariant Inv_SubscriptionCurrent is violated`, the wake control asserts
      `Temporal properties were violated` **and** that no invariant was refuted.
- [x] T081 Found while verifying T078: the module-level sequence fold referenced the action's
      existential binders without formals, so `RangeActor.tla` was a TLC `Unknown operator` semantic
      error. The fold now declares and passes every binder. RED:
      `TestGenTLA_SequenceRangeThreadsActionBinders`,
      `TestFormal_BoundedRangeModelPassesSafetyAndLiveness`.
- [x] T082 `gofmt -l` clean, `go vet ./...` clean, `go test ./... -count=1` green,
      `go run ./scripts/check-go-quality.go` exits `0`, and the whole formal suite (5 tests) passes
      through the shipped runner.

## Phase 12 — QC round 2 (documented entry point)

- [x] T083 **QC-010** recorded file mode: the workspace cannot write the Git index (`.git` is a
      read-only 9p mount) and the tree carries no mode information (`core.filemode=false`, every
      tracked path materialises as `0777`), so mode `100755` cannot be recorded from here. The
      operator accepted this as an environment constraint and kept `bash scripts/verify-tla.sh` as
      the documented entry point. All entry-point documentation (`scripts/verify-tla.sh` header,
      `quickstart.md` §5, `verification/tla/generated/README.md`, `plan.md`, this file) now uses
      that form, and every script-to-script call already goes through `bash` / `pwsh`, so the gate
      runs correctly regardless of the checkout's mode handling. Evidence is recorded in
      `summary.md` §5; no script contents changed for this item.
