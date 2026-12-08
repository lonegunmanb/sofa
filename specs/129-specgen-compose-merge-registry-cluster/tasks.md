# Tasks — 129 `--compose`: `MergeActor` × `ProcessRegistryActor` cluster

Strict Red → Green → Refactor. Tests are never optional: every story lists failing test tasks before
implementation tasks. All tasks below are complete.

## Phase 1 — Investigate the frozen pipeline and the two participants (no code)

- [x] T001 Read `docs/stage9/README.md`, `docs/stage9/model-driven-actor-codegen-design.md` and
  `docs/stage9/129-specgen-compose-merge-registry-cluster.md` end to end (twice), plus slice 127/128 as
  the participants this slice must compose.
- [x] T002 Inspect the existing single-actor pipeline: `internal/specgen/{ir,parser,validate,gen_tla}.go`,
  `cmd/sofa-spec-gen/{main,tla}.go`, `internal/tlcrunner/{smart,runner}.go`,
  `verification/tla/generated/ProcessRegistry.{tla,cfg}` and `proofs.lock.json`.
- [x] T003 Record two predecessor deviations that constrain this slice: slice 127 shipped **no** `Merge.tla`
  (its T029–T031 are `BLOCKED`, it delivered a `//sofa:compose_only` spec instead) and slice 128 shipped
  `internal/actor/process/` rather than `internal/actor/registry/` (`research.md` §R1, deviations D1/D7).
- [x] T004 Read `scripts/verify-tla.{sh,ps1}` and `internal/specgen/formal_negative_control_test.go` to fix the
  exact gate surface (`--verify`, `--check-lock`, `--update-lock`, `--force`, `--base-ref`) and the reusable
  container helpers the new formal tests must share (`research.md` §R9).

## Phase 2 — Red: the cluster wiring API does not exist (US1)

- [x] T005 Write `internal/actorspec/compose_test.go` first: `TestWireRPCRecordsTypedEdge`,
  `TestWireRPCDefaultsToNoTransientError`, `TestWireRPCWithoutContextIsANoop`,
  `TestWireOutboxRecordsConsumingRoute`, `TestPredicateMarkersAreFalseAtRuntime`,
  `TestAllClaimsReleased`, `TestTicketClaim`.
- [x] T006 Capture the Red: `go test ./internal/actorspec/` → `undefined: actorspec.ClusterCtx`,
  `undefined: actorspec.WireRPC`, `undefined: actorspec.WireOption`, `undefined: actorspec.WireOutbox`,
  `undefined: actorspec.InFlightRPC`, `undefined: actorspec.UnconsumedOutbox`, `undefined: actorspec.AllClaimsReleased`,
  `undefined: actorspec.TicketClaim`.

## Phase 3 — Green: the composable marker surface (US1)

- [x] T007 Implement `internal/actorspec/compose.go`: `ClusterCtx` (nil-safe carrier), `WireRecord`,
  `OutboxWire`, `WireOption`, `AllowTransientError`, nil-safe `WireRPC`/`WireOutbox`, `OutboxWire.Sender`,
  the predicate markers `InFlightRPC`/`UnconsumedOutbox`/`SingleFlightPC` (false at runtime), `AllClaimsReleased`,
  `TicketClaim` and `callableName` (reflect + `runtime.FuncForPC`, `-fm` suffix stripped so method *values*
  resolve to their declaring method).
- [x] T008 Confirm `go test ./internal/actorspec/ -count=1` is green and that every marker is a compile-time
  no-op (no `init`, no globals) so production actors stay byte-identical.

## Phase 4 — Red → Green: the participants must parse, the declaration must not (US1/US2)

- [x] T009 Refactor `internal/specgen/parser.go` for reuse without behaviour change: extract
  `parseModelSetLiteral`/`parseModelBoundValue` from the `//tla:model` scanner and add `//sofa:compose_only`
  detection into `ir.Spec.ComposeOnly`.
- [x] T010 Confirm the refactor is behaviour-preserving: `go test ./internal/specgen/ ./cmd/sofa-spec-gen/ -count=1`
  stays green with the pre-existing fixtures untouched.
- [x] T011 Write `contracts/actors/merge_spec.go` as a `//sofa:compose_only` participant: `MergeCtrl{Queue,
  InFlight, InFlightClaim, PendingReleases}`, `MergeDomain`, `MergeEffects{ClaimSlot, ReleaseClaim, ReportSuspect,
  LaunchWorker}` with `//tla:rpc target=ProcessRegistryActor.On*`, actions `OnEnqueue`/`OnLaunchWorker`/`OnWorkerDead`,
  `Inv_PendingReleasesBounded`, `Live_PendingReleasesDrain`.
- [x] T012 Prove the participant is legal: `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --check`
  → `[SPEC001]`–`[SPEC007]` clean (`3 action(s), 4 ctrl field(s)`), and that `--go-out internal/actor/merge` is
  rejected/never used because `internal/actor/merge` is hand-written (deviation D3).
- [x] T013 Write `contracts/actors/merge_registry_compose.go`: `//sofa:compose name=MergeRegistryCluster
  specs=merge_spec.go,registry_spec.go`, model sets `Workers={w1}` / `Tickets={t1,t2}` / `Claims={c1,c2}`,
  bounds `MaxQueue=2` / `MaxOutbox=2` / `MaxFaults=2`, three `//tla:wire_reply` outcomes,
  `RegistryActorBindings` anchors, `ClusterEnv{Quiet}`, `ClusterTicketClaim`, `ComposeMergeAndRegistry`
  (3 `WireRPC` + 1 `WireOutbox`), `ClusterInv_InFlightClaimConsistent`, `ClusterLive_NoLeakedClaimWhenIdle`.

## Phase 5 — Red: no compose parser/renderer exists (US2)

- [x] T014 Write `internal/specgen/gen_compose_test.go` first: `TestParseComposeFileReadsTypedInteractionGraph`
  (name, participants, model sets/bounds, three typed edges with `Caller`/`Callee`/`Op`, the consuming
  `OnWorkerDead` route, three reply domains, two ticket-claim pairs),
  `TestGenerateComposeRendersDeterministicClusterModule`, `TestGenerateComposeFailsClosedOnDriftedDeclaration`,
  `TestParseComposeFileRejectsNonComposeDeclaration`.
- [x] T015 Capture the Red: `undefined: specgen.ComposeUnit`, `undefined: specgen.ParseComposeFile`,
  `undefined: specgen.GenerateCompose`.

## Phase 6 — Green: fail-closed parser, deterministic renderer (US2)

- [x] T016 Implement `internal/specgen/compose.go`: `ComposeUnit`/`ComposeWire`/`ComposeParticipant`/`ComposeOutbox`/
  `TicketClaimPair`, `ParseComposeFile`, `resolveComposeParticipants`, `participantActor`, `collectComposeWiring`,
  `composeWire`, `composeOutbox`, `composeTicketClaims`, `selectorName`/`selectorText`/`stringLiteral`, `validate()`.
- [x] T017 Fix the three defects the Red run surfaced: an op derived from the *caller* method (`merge.ReleaseClaim`)
  instead of the callee handler (`ReleaseSlot`), `selectorName(optCall)` called on the `*ast.CallExpr` instead of
  `optCall.Fun` (so `AllowTransientError(true)` never registered), and an unused helper shadowing `strings.Contains`.
- [x] T018 Implement the frozen module in `internal/specgen/gen_compose_template.go` and the renderer in
  `internal/specgen/gen_compose.go` (`%MODULE% %DIRECTIVES% %OPS% %REPLY_VALUES% %TICKET_CLAIM% %INIT_QUEUE%
  %REPLY_DOMAINS%`), plus `renderConfig` with `SPECIFICATION Spec` / `INVARIANTS TypeOK ClusterInv_InFlightClaimConsistent` /
  `PROPERTIES ClusterLive_NoLeakedClaimWhenIdle`.
- [x] T019 Hand-render once to learn the SANY rules, then delete the scratch file: `Spec == Init` must be its own
  line with every later `/\` aligned at column 4, continuation lines deeper than the bullet, and `status of NONE`
  needs the total `StatusOf` accessor.
- [x] T020 Confirm the module declares exactly the 12 lane variables (`VARIABLES`/`vars` agree), enumerates 21
  actions in `Next`, and defines both the invariant and the liveness property the config refers to.
- [x] T021 Run the Tier 1 gate: `go test ./internal/specgen/ -run TestParseComposeFile\|TestGenerateCompose -count=1`
  → green, including the 8 fail-closed mutations (missing reply domain, unknown reply value, duplicate operator,
  missing outbox route, unknown participant, empty model set, missing bound, ticket claim on an unknown claim).
- [x] T021b Add the static lane gate `TestGenerateComposeConstrainsEveryVariableInEveryAction`: every action
  listed in `Next` must either update each of the 12 lanes (`lane' = …`) or list it in its `UNCHANGED <<…>>`, and
  `Spec` must carry exactly one `WF_vars` clause per action. This is the Tier 1 stand-in for the `TypeOK` lane check
  TLC performs, so a template edit cannot leave a lane unconstrained on a host without the jar.
- [x] T021c Red-proof the gate: dropping `quiet` from one `UNCHANGED` list makes it fail with
  `MergeSettleAckOutbox leaves "quiet" unconstrained`; restoring the list returns it to green.

## Phase 7 — CLI wiring (US3)

- [x] T022 Replace the single-value `--spec` flag storage with a `stringList{flag, values}` so `--spec` is
  repeatable while every other flag keeps its declaration; add the repeatable `--compose` flag and reject
  `--go-out` combined with `--compose` (a cluster has no Go backend).
- [x] T023 Extend `discoverContracts` and `buildTLAModels`/`writeTLABackend` in `cmd/sofa-spec-gen/tla.go`:
  compose units become `ModelArtifact`s with `Kind:"compose"`, participants are parsed once each, and
  `ComposeOnly` specs are skipped by the Go backend so no `*_actor.gen.go` is emitted for `merge_spec.go`.
- [x] T024 Update the CLI tests: replace the old `reserved backends fail closed on presence` subtest with five
  `--compose` cases (`--compose=` empty value rejected, `--go-out` conflict rejected, `--check` accepts the real
  cluster and prints `MergeRegistryCluster: … 3 wire(s)`, a drifted declaration is an `exitFinding`, `--tla-out`
  writes `MergeRegistryCluster.{tla,cfg}`) and confirm `go test ./cmd/sofa-spec-gen/ -count=1` is green.

- [x] T024b Keep `absent reserved backends stay accepted` green: `--spec <valid> --check` must still exit `exitOK`
  with empty stderr, proving the new flag never made the old path stricter.

## Phase 8 — Red → Green: an unproven ledger record must be re-verified (US4)

- [x] T025 Write `TestUnprovenLedgerRecordIsReverified` in `internal/tlcrunner/smart_test.go` first: a committed
  record with `distinct_states: 0` must be *selected* for verification rather than skipped by the fingerprint match.
- [x] T026 Capture the Red: the test reports the model as `SKIP` because `SelectAffectedModels` only compared
  fingerprints; repair the two pre-existing fixtures that omitted `distinct_states`.
- [x] T027 Add `case recorded.DistinctStates <= 0:` to `SelectAffectedModels` in `internal/tlcrunner/smart.go` with
  the "proofs.lock.json records no TLC state count yet" reason, and keep `UpdateLock` merging only freshly verified
  records so a real count can never be silently downgraded.

## Phase 9 — Regenerate and stamp the committed artefacts (US3/US5)

- [x] T028 Regenerate: `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec
  contracts/actors/registry_spec.go --compose contracts/actors/merge_registry_compose.go --tla-out
  verification/tla/generated` → `MergeRegistryCluster.{tla,cfg}` written (332-line module) and
  `ProcessRegistry.{tla,cfg}` byte-identical.
- [x] T029 Stamp the shared ledger through the real `buildTLAModels` path (a throwaway `zz_stamp_test.go`, deleted
  afterwards — never hand-edit `proofs.lock.json`): `kind: compose`, actors `[MergeActor, ProcessRegistryActor]`,
  source specs `[merge_registry_compose.go, merge_spec.go, registry_spec.go]`, real
  `artifact_sha256 = bf3270bb…`, `distinct_states: 0` (placeholder, see §QC).
- [x] T030 Add `TestCommittedLedgerCoversTheComposeModel` to `cmd/sofa-spec-gen/main_test.go` as the permanent
  guard that the committed record still describes the regenerated model (kind, participants, sorted source specs,
  both file names, fingerprint, and the `DistinctStates == 0` placeholder).

## Phase 10 — Strengthen the liveness predicate (US5)

- [x] T031 Re-read the property as written and find the vacuity hole: an antecedent containing
  `pending_releases = {}` is *satisfied* by a leaked claim, so the property could never observe the bug it claims
  to rule out.
- [x] T032 Rewrite `ClusterLive_NoLeakedClaimWhenIdle` to `quiet ∧ in_flight = NONE ∧ Len(queue) = 0 ∧
  Len(merge_outbox) = 0 ∧ Len(registry_outbox) = 0 ∧ rpc_inflight = {}` with an explanatory comment, and mirror the
  same antecedent in the Go-level `ClusterLive_` marker in `contracts/actors/merge_registry_compose.go`
  (`env.Quiet && merge.InFlight == "none" && len(merge.Queue) == 0`, no `PendingReleases` emptiness).
- [x] T033 Regenerate and confirm the module bytes and fingerprint change coherently while
  `ProcessRegistry.{tla,cfg}` stay byte-identical, then re-stamp the ledger record.

## Phase 11 — Formal-tagged tests (US5)

- [x] T034 Write `internal/specgen/formal_compose_test.go` behind `//go:build formal`: `loadComposeModel`,
  `mutateComposeModule` (asserts exactly one occurrence so a mutant can never silently no-op),
  `TestFormal_ComposeClusterPassesSafetyAndLiveness`,
  `TestFormal_ComposeNegativeControlMissingLeaseCaughtByTLC`,
  `TestFormal_ComposeNegativeControlLeakedClaimCaughtByTLC`.
- [x] T035 Make the mutants isolate one predicate each: `![c] = TRUE` (grant that answers `Granted` without leasing)
  must be refuted by `Invariant ClusterInv_InFlightClaimConsistent is violated`, while `![c] = FALSE`
  (release that immediately re-leases) must be refuted only by `Temporal properties were violated` with no
  invariant refuted.
- [x] T036 Confirm `go vet -tags formal ./internal/specgen/` is clean and that all three tests *skip* cleanly (never
  fail) on a host without Java/container/network, keeping `go test ./...` zero-external-dependency.

## Phase 12 — Gates and CI (US6)

- [x] T037 Rewrite `scripts/verify-tla.sh`: argument parser (`--ci`, `--update-lock`, `--force`/`--all`,
  `--base-ref <ref>`/`--base-ref=<ref>`, legacy `UPDATE_LOCK`/`FORCE`/`BASE_REF` env knobs), pass
  `--spec contracts/actors/*_spec.go` **and** `--compose contracts/actors/*_compose.go`, keep `--check-lock` as the
  default (deviation D6), `bash -n` clean, executable bit preserved.
- [x] T038 Patch `scripts/verify-tla.ps1` analogously (`-CI` switch, `$composes` glob loop) so the two shells stay
  behaviourally identical.
- [x] T039 Add `.github/workflows/formal-actor-specs.yml`: full `paths` list (including `internal/actor/merge/**`,
  `internal/actor/registry/**`, `internal/actor/process/**`), `fetch-depth: 0`, `BASE_REF: origin/${{ github.base_ref || 'main' }}`,
  and the step chain hookspurity → fetch pinned jar → `--verify --check-lock --base-ref` → formal negative controls,
  with `permissions: contents: read`, a concurrency group and a 45-minute timeout.
- [x] T040 Confirm the compose-aware incrementality at unit level:
  `TestGeneratedGoChangesSelectTheAffectedModel` proves a `internal/actor/A/**` change selects both `A` and the
  `ABCluster` protocol, and `TestUnprovenLedgerRecordIsReverified` proves an unproven cluster is re-verified; the
  end-to-end `bash scripts/verify-tla.sh --force` invocation parses its flags and then stops cleanly on this host
  (`Pinned TLC jar missing; fetching it now` → `curl: (16)` and `neither podman nor docker is available on PATH`),
  i.e. it reports the missing prerequisite instead of claiming a proof.

## Phase 13 — Spec-First artefacts

- [x] T041 Author `specs/129-specgen-compose-merge-registry-cluster/spec.md` (user stories US1–US6, requirements,
  success criteria) and `research.md` (R1–R11, including the hand proofs for safety §R7 and liveness §R8).
- [x] T042 Author `plan.md` (steps 1–14, file design, risks, deviations D1–D7) and `data-model.md`
  (12 variables, the packet type, the 21-action table, both invariant arguments, the state-space budget).
- [x] T043 Author `contracts/{compose-declaration.md,composed-tla-model.md,cli-and-gates.md,incremental-verification.md}`
  and `quickstart.md`.

## Phase 14 — Final verification

- [x] T044 Run `gofmt -l internal cmd contracts` (silent), `go vet ./...` (clean), `go vet -tags formal ./internal/specgen/`
  (clean) and `go run ./cmd/hookspurity ./internal/actor/...` (zero findings).
- [x] T045 Run `go test ./internal/specgen/ ./internal/actorspec/ ./cmd/sofa-spec-gen/ ./internal/tlcrunner/ ./contracts/... -count=1`
  and `go test -tags with_tla ./internal/actor/merge/... ./internal/actor/process/... -count=1` (all green).
- [x] T046 Run `go run ./scripts/check-go-quality.go` → exit `0` (`internal/specgen` 24 s, linter suite green).
- [x] T047 Confirm the hard guardrails: `git status --short` touches neither `internal/actor/{run,node,config,mcpjournal}`
  nor `internal/third_party/wontonsched` nor any suspended Stage 7 Track A (082–093) IM surface, and no
  `*.gen.go` / `*.tla` / `*.cfg` was hand-edited (the cluster artefacts are regenerated output only).
- [x] T048 Write `/.sofa/artifacts/summary.md` (implementation summary, file list, deviations, verification evidence).

## QC notes

- **QC-001 — `distinct_states: 0` is a placeholder, not a proof.** This host has no Java, no container runtime and
  no network, so the pinned `tla2tools.jar` cannot execute and the cluster's real state count is unknown. The
  ledger therefore records `0`, and three independent gates keep that honest: `SelectAffectedModels` re-verifies any
  record with `distinct_states <= 0` (`TestUnprovenLedgerRecordIsReverified`), `TestCommittedLedgerCoversTheComposeModel`
  fails the moment the record stops describing the generated bytes, and `--check-lock` fails on fingerprint drift. A
  single `bash scripts/verify-tla.sh --update-lock` on a containerised host replaces the placeholder with the measured
  count.
- **QC-002 — two negative controls, not one.** A safety-only mutant cannot demonstrate that the liveness property is
  load-bearing, so the suite pins both directions: grant-without-lease must trip the invariant, release-that-re-leases
  must trip *only* the temporal property.
- **QC-003 — the blueprint's §4 gate 1 is not runnable verbatim** (per-model `--tla-out` directories, deviation D2,
  and `--go-out internal/actor/merge` with a compose-only spec, deviation D3); the delivered gates keep the single
  shared `verification/tla/generated` ledger that `tlcrunner` requires and never emit a Go backend for a cluster.

## Phase 15 — QC repair round 1 (QC-001)

- [x] T049 Verify QC-001 against the generated module before editing: `MergeTryDispatch` gated on
  `ClaimRequests = {}` and `ClaimTryDispatch` never assigns `in_flight` (only `MergeLaunchAccepted` does), so
  after `RegistryGrantClaim` rewrites the request into `RPCReply(…, "Granted")` the gate is empty while the
  reply is still on the wire. Confirmed a real defect: two `ClaimSlot` packets can occupy `rpc_inflight`
  while `Cardinality(ClaimRequests) <= 1` still holds. (This also corrects an error in the round-1 accept
  rationale, which claimed the dispatcher stamped `in_flight`; it does not.)
- [x] T050 Replace the request-only view with `ClaimHandshakes == { q \in rpc_inflight : q.op = "ClaimSlot" }`
  (no phase filter), gate `MergeTryDispatch` on `ClaimHandshakes = {}`, and state clause (c) of
  `ClusterInv_InFlightClaimConsistent` as `Cardinality(ClaimHandshakes) <= 1`, so the model now asserts the
  contract's "at most one claim handshake outstanding".
- [x] T051 Update the template header comment to name the all-phase gate.
- [x] T052 Add the Tier 1 regression `TestGenerateComposeGatesSingleFlightOverEveryClaimPacket`: the module
  must not mention `ClaimRequests`, `ClaimHandshakes` must not filter on `phase`, `MergeTryDispatch` must be
  gated on `ClaimHandshakes = {}`, the invariant must bound `Cardinality(ClaimHandshakes)`, the only
  `ClaimSlot` producers must be the dispatcher plus the two in-place registry transitions, and those
  transitions must swap `REQ` for `RESP`.
- [x] T053 Red-proof the regression: re-adding `/\ q.phase = "REQ"` to `ClaimHandshakes` fails with
  `ClaimHandshakes must include unconsumed replies, but it filters on the packet phase`; removing it is green.
- [x] T054 Add the formal control `TestFormal_ComposeNegativeControlPipelinedClaimCaughtByTLC`, which restores
  the request-only gate inside `MergeTryDispatch` and requires TLC to report
  `Invariant ClusterInv_InFlightClaimConsistent is violated` (`go vet -tags formal` clean; the test skips
  cleanly on this jar-less host).
- [x] T055 Regenerate `MergeRegistryCluster.{tla,cfg}`, confirm `ProcessRegistry.{tla,cfg}` are byte-identical,
  and re-stamp the ledger record's `artifact_sha256` through the real `buildTLAModels` path
  (`bf3270bb…` → `da8c4c01…`, `distinct_states: 0` unchanged).
- [x] T056 Update `specs/…/spec.md` (new `FR-005a`), `research.md` §R7 clause 3, `data-model.md` and
  `contracts/composed-tla-model.md` §4 so the written contract matches the model.
- [x] T057 Re-run `gofmt`, `go vet ./...`, `go vet -tags formal ./internal/specgen/`, the specgen/actorspec/CLI/
  tlcrunner suites and `go run ./scripts/check-go-quality.go`.
