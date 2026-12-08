# Spec: Slice 129 — `--compose` cross-actor cluster compilation (M2b)

**Feature**: `specs/129-specgen-compose-merge-registry-cluster/`
**Blueprint**: `docs/stage9/129-specgen-compose-merge-registry-cluster.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md` (§2 joint protocols, §5.2 verification gates)
**Depends on**: `122` (`hookspurity`), `123` (`actorspec`/`actorrt`), `124` (specgen IR + validator),
`125` (`gen_go.go`), `126` (`gen_tla.go` + `tlcrunner` + `proofs.lock.json`), `127` (`MergeActor` spec),
`128` (`ProcessRegistryActor` spec)

## 1. Problem statement

Slices 125–128 made a *single* actor's state machine provable: one `contracts/actors/*_spec.go`
renders one Go state machine and one `<Module>.tla`, and `proofs.lock.json` fingerprints both. That
is not where the control plane actually breaks. The expensive defects live *between* two actors: the
registry leases claim `c1` to `MergeActor`, the reply packet is still travelling back when the worker
dies, the owner therefore ignores the `OnWorkerDead(c1)` notice (it is not yet in flight), and then
it accepts the stale `ClaimGranted(c1)` and dispatches onto a dead machine. A single-actor model
cannot express that window, and no amount of per-actor TLC will refute it.

Slice 129 is M2b: a second compiler entry point, `sofa-spec-gen --compose`, folds the two existing,
unmodified participant specs into one joint state graph `MergeRegistryCluster.tla`, and the CI gate
learns to re-verify that cluster exactly when one of its participants changes.

Three constraints shape every decision below:

- **No collapsing RPCs into one atomic conjunct.** `A /\ B` for "the owner calls the registry" would
  delete the entire in-flight window that this slice exists to prove. The joint model must carry an
  explicit `rpc_inflight` packet buffer with a separate caller step (request), callee step (serve) and
  caller step (consume the reply).
- **The outbox must be consumed, not accumulated.** If the `REGISTRY_TO_OWNER` notice is modelled as an
  ever-growing set, a "the notice is still around" safety disjunct becomes vacuously true and the
  invariant proves nothing. The joint model therefore drains the registry outbox head-of-line and
  removes the packet on delivery, modelling an `AckOutbox` relay.
- **The participant specs stay frozen.** `merge_spec.go` and `registry_spec.go` belong to slices
  127/128. If the cluster needs a different projection, the cluster says so in its own declaration; a
  single-actor spec is never bent to serve the cluster.

## 2. User stories

- **US1 — the cluster is generated from typed wiring, not prose.** As the maintainer of the control
  plane I declare the three synchronous edges and the one notice route once, in Go, with the real
  `MergeEffects` methods and the real `ProcessRegistryActor` handlers. Renaming `OnReleaseSlot`, or
  deleting `ReportSuspect`, breaks `go build ./contracts/...` instead of silently producing a model
  that discusses an RPC nobody runs.
- **US2 — a claim can never be lost between the two actors.** At every reachable cluster state, if the
  owner is running a ticket on claim `c` then either the registry still leases `c`, or `c` is already
  queued for compensation. This is `ClusterInv_InFlightClaimConsistent`, and it must be refutable: a
  grant that answers `Granted` without leasing is caught by TLC.
- **US3 — an idle cluster holds no leases.** Once no new ticket is injected and every channel has
  drained, no claim stays leased. This is `ClusterLive_NoLeakedClaimWhenIdle`, it is non-vacuous (its
  antecedent does *not* require the compensation set to be empty), and a registry that answers a
  release without clearing the lease is caught as a *temporal* violation with every safety invariant
  still holding.
- **US4 — a transient transport error cannot strand a lease.** `ReleaseClaim` may answer `ReleaseFailed`
  without ever reaching the registry. The model must still drain the claim through the
  `PendingReleases` compensation chain, so free-capacity loss is temporary, never permanent.
- **US5 — the gate re-verifies the cluster exactly when it must.** `--check-lock` fails in under a
  second when a spec changed without a refreshed ledger, and TLC re-runs for `MergeRegistryCluster`
  (and only for the models it must) when a participant changed — and never for a pure `domain/` edit.

## 3. Functional requirements

- **FR-001** `internal/actorspec/compose.go` provides the compile-time wiring API: `ClusterCtx`,
  `WireRPC(caller, callee any, opts ...WireOption)`, `WireOutbox(from, boundary, to, handler)`,
  `AllowTransientError(bool)`, and the predicate markers `InFlightRPC`, `UnconsumedOutbox`,
  `SingleFlightPC`, `AllClaimsReleased`, `TicketClaim`. Every helper is nil-safe and never executes
  cross-actor code.
- **FR-002** `contracts/actors/merge_registry_compose.go` is the single cluster declaration: the
  `//sofa:compose name=… specs=…` header, the shared `Workers`/`Tickets`/`Claims` model sets, the
  bounds, one `//tla:wire_reply` per RPC, the typed wiring function, and the two cluster predicates.
  Nothing the renderer emits may be absent from this file.
- **FR-003** `internal/specgen.ParseComposeFile` resolves the declaration into a `ComposeUnit`:
  participant specs and their `//sofa:actor type=`, model sets/bounds, reply domains, wires (with the
  modelled op derived from the **callee** handler: `OnReleaseSlot` → `ReleaseSlot`), outbox routes and
  the ticket↔claim pairing. It fails closed on anything missing, duplicated or unresolved.
- **FR-004** `internal/specgen.GenerateCompose` renders `<Module>.tla` and `<Module>.cfg`
  deterministically from that unit alone. The cluster-specific parts (module name, model sets, bounds,
  reply domains, ops, ticket↔claim cases, initial queue) are substituted into a frozen, hand-verified
  module skeleton; no Go AST of an actor spec reaches the renderer.
- **FR-005** The rendered module models every RPC as two steps through `rpc_inflight`: a caller request
  packet (`phase = "REQ"`), a callee serve step that rewrites it into a reply packet
  (`phase = "RESP", res = …`), and a caller consume step. A reply can only be produced by a request.
- **FR-005a** The `ClaimSlot` handshake is single-flight over **both** phases: `ClaimHandshakes` selects
  every `ClaimSlot` packet (request *or* unconsumed reply), `MergeTryDispatch` is gated on
  `ClaimHandshakes = {}`, and `ClusterInv_InFlightClaimConsistent` asserts
  `Cardinality(ClaimHandshakes) <= 1`. A request-only view is a defect: the reply occupies the handshake
  until it is consumed, so counting only requests would let a second request be dispatched past an
  outstanding reply.
- **FR-006** `AllowTransientError(true)` adds a *registry-free* failure branch: `RegistryFailRelease` may
  answer `Failed` from `fault_budget` without touching any lease, forcing the owner to keep the claim in
  `pending_releases` and retry.
- **FR-007** The registry notice channel is a consuming, head-ordered outbox: `RegistryEnqueueNotice`
  appends one `OnWorkerDead` notice per dead-worker lease, and `MergeConsumeNotice`/`…InFlight` remove
  the head on delivery, so an unconsumed notice cannot make a safety disjunct vacuously true.
- **FR-008** A dead worker can never accept a launch: `MergeLaunchAccepted` requires
  `worker_status[w] = "HEALTHY"` *and* the registry still naming `w` as the owner (`claim_worker`), so a
  stale `Granted` packet becomes `MergeLaunchRejected`, which requeues nothing, compensates the claim and
  reports the worker suspect.
- **FR-009** The cluster's liveness property carries the environment assumption in an explicit `quiet`
  variable set by `Quiesce`, plus per-action `WF_vars` on all 21 actions, because a cluster with an
  unconstrained fault source and no fairness can starve progress forever.
- **FR-010** `cmd/sofa-spec-gen` accepts a repeatable `--compose`; a bare `--verify` discovers
  `contracts/actors/*_spec.go` and `*_compose.go`; `--go-out` together with `--compose` is rejected,
  because a cluster has no Go backend; `//sofa:compose_only` participant specs are skipped by the Go and
  per-actor TLA backends.
- **FR-011** `internal/tlcrunner.SelectAffectedModels` treats `kind = "compose"` models as pure
  *receivers* of the interaction graph: a single-actor change propagates to every cluster naming that
  actor, and a cluster never spreads contagion to an unrelated actor.
- **FR-012** A ledger record with `distinct_states <= 0` is a placeholder, never a proof, and is
  re-verified on every run until a real TLC run stamps a positive count.
- **FR-013** `scripts/verify-tla.{sh,ps1}` pass `--compose contracts/actors/*_compose.go` and accept
  `--ci`/`--base-ref`/`--force` (plus the historical `UPDATE_LOCK`/`FORCE`/`BASE_REF` knobs).
- **FR-014** `.github/workflows/formal-actor-specs.yml` runs hookspurity → pinned jar fetch →
  `--verify --check-lock --base-ref origin/<base>` on a full checkout (`fetch-depth: 0`) for every path
  that can alter a verified artefact, and then the formal negative controls.
- **FR-015** Containerised TLC tests live under `//go:build formal`, so `go test ./...` stays
  zero-external-dependency.
- **FR-016** The other six control-plane actors (`run`, `node`, `config`, `mcpjournal`, plus the
  `merge`/`process` domain packages and `internal/third_party/wontonsched`) are untouched, and the
  suspended Stage 7 Track A (`082`–`093`) IM surface is neither imported nor referenced.

## 4. Non-goals

- Migrating `MergeActor` to generated Go (slice 127 recorded that as blocked; the cluster consumes its
  *spec*, not its generator output — see `research.md` §R1).
- A general-purpose N-ary compose compiler. The skeleton is a two-actor cluster with one callee and one
  consuming outbox route; a third participant is a new slice with its own skeleton and its own proof.
- Any runtime behaviour: `WireRPC`/`WireOutbox` are compile-time markers and are never called in
  production code.
- Touching `internal/specgen/gen_tla.go`'s single-actor output; the cluster renderer is a separate file
  and `ProcessRegistry.{tla,cfg}` regenerate byte-identically.

## 5. Success criteria

- `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --spec contracts/actors/registry_spec.go
  --compose contracts/actors/merge_registry_compose.go --tla-out verification/tla/generated` reports
  `MergeRegistryCluster: … OK (3 wire(s), 1 outbox route(s), 3 reply domain(s), 2 participant(s))` and
  leaves `ProcessRegistry.{tla,cfg}` byte-identical.
- `go test ./internal/specgen/ ./internal/actorspec/ ./cmd/sofa-spec-gen/ ./internal/tlcrunner/` is green,
  including 8 fail-closed mutation cases.
- `verification/tla/generated/proofs.lock.json` records `MergeRegistryCluster` with `kind=compose`, both
  participant actors, all three source specs and the real artifact fingerprint, and
  `TestCommittedLedgerCoversTheComposeModel` keeps that record honest.
- `go run ./cmd/hookspurity ./internal/actor/...` reports zero findings and
  `go run ./scripts/check-go-quality.go` exits `0`.
- Under `-tags formal` on a host with the pinned jar and a container runtime, TLC accepts the shipped
  cluster and refutes both mutants of `formal_compose_test.go`.
