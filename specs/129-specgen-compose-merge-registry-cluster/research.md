# Research — Slice 129 `--compose` cluster compilation

Every finding below was produced by reading the shipped code, not by assuming what the blueprint
intended. Where the blueprint and the repository disagree, the disagreement is recorded as an explicit
deviation (`plan.md` §4).

## R1. What do the participants actually provide?

- `contracts/actors/merge_spec.go` (slice 127) is a `//sofa:compose_only` spec. It declares
  `MergeCtrl{Queue, InFlight, InFlightClaim, PendingReleases}`, `MergeDomain`, `MergeEffects`
  (`ClaimSlot`, `ReleaseClaim`, `ReportSuspect`, `LaunchWorker`), three actions (`OnEnqueue`,
  `OnLaunchWorker`, `OnWorkerDead`) and two predicates. Slice 127 marked its `Merge.tla` codegen tasks
  **blocked**, because the frozen single-actor backends cannot emit the two-step RPC window.
- `contracts/actors/registry_spec.go` (slice 128) is a full spec with 11 actions and 11 ctrl fields, and
  it already ships `verification/tla/generated/ProcessRegistry.{tla,cfg}` with
  `distinct_states: 107364`.
- Consequently the cluster's model can only be derived from the *declarations* (ctrl projections, model
  sets, reply outcomes, edges), never from the participant `.tla` files: there is no `Merge.tla`.
  That is why `proofs.lock.json` will hold two models, not the three the blueprint's §2 table lists.

## R2. Why a frozen skeleton plus substitution instead of composing the two modules?

Composing `Merge.tla` × `ProcessRegistry.tla` mechanically (module instantiation, `INSTANCE`, or
`EXTENDS` with renaming) would need both modules to be machine-generated from the *same* variable
namespace and to expose stable operator interfaces. Neither holds: the registry module binds
`state.claim_held`-style maps and the merge side has no module at all.

The alternative — deriving every action from the two specs' ASTs — is a full compiler for interleaved
concurrency, and every cluster-specific decision (which reply values a caller must handle, how a packet
is shaped, what "quiet" means) would then be inferred rather than declared.

The chosen design substitutes exactly the cluster-specific data into a hand-verified skeleton:

| Placeholder | Source in `ComposeUnit` |
| --- | --- |
| `%MODULE%` | `//sofa:compose name=` |
| `%DIRECTIVES%` | model sets + bounds |
| `%OPS%` | `Wires[].Op` |
| `%REPLY_VALUES%` | `ReplyDomains` (+ sentinel `none`) |
| `%TICKET_CLAIM%` | `TicketClaims` from `actorspec.TicketClaim` |
| `%INIT_QUEUE%` | `Tickets` model set |
| `%REPLY_DOMAINS%` | `ReplyDomains` (as a comment) |

Everything else (21 actions, 12 variables, both cluster predicates) is frozen text. A cluster that
declares a reply value the skeleton cannot handle fails generation instead of producing a model with an
unreachable branch.

## R3. The modelled op name must come from the callee

The blueprint wires `mExt.ReleaseClaim` to `reg.OnReleaseSlot`. If the op were named after the caller
the module would talk about `ReleaseClaim`, and the registry actions that consume the packet would be
keyed on an operator name no actor exposes. `specgen.composeWire` therefore derives
`Op = strings.TrimPrefix(calleeMethodName, "On")` and keeps the caller only for provenance. A duplicate
op (two edges collapsing onto the same handler) is rejected, otherwise two different calls would share
one packet type.

## R4. Two-step packets, and why the packet carries `worker`

A packet is `[op, claim, worker, phase ∈ {REQ, RESP}, res]`.

- `phase` distinguishes "callee has not served" from "caller has not consumed"; a reply can only be
  created from a matching request, so the in-flight window is explicit.
- `worker` is required by the blueprint's dead-worker rule (`LaunchWorker` on a `DEAD` worker must be
  rejected) and by `ReportSuspect`, which is keyed by both claim and worker.
- `res` is `"none"` for a request, so `RPCRequestSet` and `RPCReplySet` are disjoint by construction and
  `rpc_inflight` remains a set.

`rpc_inflight` is a set, not a sequence, because the participants are different actors: the registry
serves each request in its own turn and the ordering between two outstanding requests is irrelevant to
both predicates. The notice channel is a sequence precisely because `AckOutbox` is head-of-line.

## R5. The transient-failure branch must not touch the registry

`RegistryFailRelease` decrements a bounded `fault_budget` (`MaxFaults = 2`) and rewrites the request into
a `Failed` reply without changing `claim_held`/`claim_worker`. The owner then keeps the claim in
`pending_releases` and `MergeRetryPendingReleases` re-issues the request once `ReleasePackets(c)` is
empty.

The budget is bounded on purpose. With an unbounded fault source, TLC can starve the release chain
forever in a fair-looking behaviour, and the liveness obligation would then be *false* for a reason that
has nothing to do with a leak. Bounding it keeps the failure mode reachable (the branch is exercised)
while making progress obligatory.

## R6. `MergeLaunchRejected` is the only guard against a dead-worker dispatch

`MergeLaunchAccepted` requires three things: a `Granted` reply for `(claim, w)`, `worker_status[w] =
"HEALTHY"`, and `claim_worker[claim] = w`. The third is what makes a stale reply harmless: the registry
clears `claim_worker` when it serves a release, so after a leash drops, the pending `Granted` packet can
only be rejected. `MergeLaunchRejected` does **not** requeue the ticket (the ticket never left the head
of the queue) — it removes the stale reply, adds `claim` to `pending_releases`, and issues a release plus
(if the worker is no longer healthy) a suspect report.

## R7. Safety argument (`ClusterInv_InFlightClaimConsistent`)

Three conjuncts:

1. `(in_flight = NONE) ⇔ (in_flight_claim = NONE)`. Both variables are only written by
   `MergeLaunchAccepted` (both non-`NONE`), `MergeCompleteCandidate` and `MergeConsumeNoticeInFlight`
   (both `NONE`). No action writes one without the other, so the equivalence is inductive.
2. `in_flight_claim = NONE ∨ claim_held[in_flight_claim] ∨ in_flight_claim ∈ pending_releases`.
   `in_flight_claim` becomes `c` only in `MergeLaunchAccepted`, whose guard `claim_worker[c] = w` can only
   hold while the registry leases `c` (only `RegistryGrantClaim` sets `claim_worker`, only
   `RegistryServeRelease` clears it, and a cleared claim makes the guard false). The two actions that
   clear `claim_held[c] = FALSE` (`RegistryServeRelease`) are only reachable from a release request, and
   both request sources (`MergeLaunchRejected`, `MergeCompleteCandidate`) simultaneously insert `c` into
   `pending_releases`. So whenever `in_flight_claim = c` and the lease is gone, `c` is compensating.
3. `Cardinality(ClaimHandshakes) ≤ 1`, over **both** packet phases. `MergeTryDispatch` is the only producer
   of a `ClaimSlot` request and it requires `ClaimHandshakes = {}`; `RegistryGrantClaim` and
   `RegistrySaturateClaim` answer a request in place (remove `REQ`, add `RESP`), and the three reply
   consumers (`MergeLaunchAccepted`, `MergeLaunchRejected`, `MergeClaimSaturated`) remove the `RESP`
   without adding a `ClaimSlot` packet. So the cardinality never rises above one.
   The phase filter matters: `MergeTryDispatch` clears `in_flight` semantics only *after* the reply is
   consumed, so while a granted reply is waiting, `in_flight = NONE` and a request-only view would be
   empty — a second request could then be dispatched and two handshakes would occupy the wire. Counting
   every `ClaimSlot` packet closes that window (QC-001).

The blueprint's §3.2 wording lists "the notice is still in `outbox_registry` or in `network`" as a
disjunct. The shipped model does not need it: the notice only matters for a *dead* worker, and a dead
worker can never pass `MergeLaunchAccepted`. Keeping the disjunct would have weakened the invariant
(a notice in the outbox would excuse a lost lease), so it is deliberately omitted.

## R8. Liveness argument (`ClusterLive_NoLeakedClaimWhenIdle`)

Antecedent: `quiet ∧ in_flight = NONE ∧ Len(queue) = 0 ∧ Len(merge_outbox) = 0 ∧
Len(registry_outbox) = 0 ∧ rpc_inflight = {}`.

The first draft required `pending_releases = {}` instead of the channel-empty conjuncts, which made the
obligation **vacuous exactly on the states it must catch**: a leaked lease is what keeps a compensation
entry alive forever. The shipped antecedent is reachable and stable:

- no `ClaimSlot` request can appear (`MergeTryDispatch` needs a non-empty queue, and the queue only grows
  in `MergeConsumeNoticeInFlight`, which needs `in_flight ∈ Tickets ≠ NONE`), so no new lease is granted;
- every held claim satisfies `c ∈ pending_releases` or `in_flight_claim = c`, by the safety argument, and
  `in_flight_claim = NONE` here, so every held claim is compensating;
- `MergeRetryPendingReleases` becomes enabled as soon as `ReleasePackets(c) = {}`, which is reached after
  the last reply for `c` is consumed; `WF_vars` then forces the retry, `RegistryServeRelease` (also
  `WF_vars`, guard = "a request packet exists") forces the answer, and `MergeReleaseResponse` forces the
  compensation entry to clear.
- Third-party interleavings cannot resurrect a claim: `RegistryEnqueueNotice` only *adds* a
  compensation entry, and `RegistryRetireWorker` only changes status.

Both mutants in `formal_compose_test.go` are chosen so that exactly one predicate is falsified: a grant
without a lease violates the invariant (with `TypeOK` intact), and a release without clearing the Lease
violates the temporal property while every invariant still holds.

## R9. Ledger without a container

Nowhere in this environment can `tla2tools.jar` run: there is no Java, no Podman/Docker and no network,
so `tools/tla/` only holds `.gitignore`. The ledger record for `MergeRegistryCluster` therefore carries
the **real** `artifact_sha256` (computed by `tlcrunner.ComputeModelArtifactSHA256` over the exact
generated bytes) and `distinct_states: 0`.

That is only safe because of a rule added in this slice: `SelectAffectedModels` treats
`distinct_states <= 0` as "not yet proven" and re-verifies the model on every run. Without it, a
placeholder would be skipped forever (the ledger is a fingerprint cache) and would silently pose as a
proof. `TestUnprovenLedgerRecordIsReverified` and `TestCommittedLedgerCoversTheComposeModel` pin both
halves.

## R10. Interaction-graph selection and the "contagion" direction

`AffectedModelNames` marks a model affected when its own inputs changed, when its regenerated fingerprint
moved against the committed or baseline ledger, or when it names an actor whose **single** model changed.
Compose models are receivers only: `kind = compose` never exports its actors into `changedActors`, so a
cluster edit re-verifies the cluster without dragging in every participant. The existing synthetic test
`TestSmartRunner_CRLFNormalizedFingerprintAndAffectedGraph` covers exactly this (`A` change ⇒ `A` +
`ABCluster`, `B` skipped).

## R11. Alternatives rejected

| Alternative | Why rejected |
| --- | --- |
| Generate the cluster from the two participant `.tla` modules via `INSTANCE` | No `Merge.tla` exists (slice 127 blocker) and the registry module is single-actor shaped. |
| Hand-write `MergeRegistryCluster.tla` | Forbidden: generated artefacts must be reproducible from the declaration; the fail-closed substitution is the compromise. |
| Model the RPC as one atomic step | Explicitly forbidden by the blueprint red line: it deletes the in-flight race the slice exists to prove. |
| Model the notice outbox as an ever-growing set | Makes the "notice still around" disjunct vacuously true; a consumed sequence models `AckOutbox` faithfully. |
| Per-model `--tla-out` directories (blueprint §4 gate 1) | `proofs.lock.json` is a single shared ledger; one directory keeps the fingerprint gate coherent (`plan.md` §4 D2). |
| Make the script default to `--update-lock` (blueprint §2 row) | A gate that stamps by default hides drift; the default stays `--check-lock`, and `--update-lock` is one flag away (`plan.md` §4 D6). |
