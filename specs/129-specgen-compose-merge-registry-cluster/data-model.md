# Data model — Slice 129 `MergeRegistryCluster`

The cluster model has no Go runtime type: it exists only as `ComposeUnit` (the parsed declaration) at
generation time and as the 12 TLA+ variables below at verification time. This file is the contract
between those two halves.

## 1. `ComposeUnit` (generation-time, `internal/specgen/compose.go`)

| Field | JSON key | Source | Consumed by |
| :--- | :--- | :--- | :--- |
| `Name` | `name` | `//sofa:compose name=` | `%MODULE%`, `.cfg` filename, ledger key |
| `File` | `file` | the declaration path | diagnostics |
| `Specs` | `specs` | `//sofa:compose specs=` (resolved against the declaration) | participant resolution, ledger `source_specs` |
| `Participants` | `participants` | each participant's `//sofa:actor type=` | ledger `actors` (the interaction graph) |
| `ModelSets` | `model_sets` | `//tla:model_set` | `%DIRECTIVES%`, `Init`, `TypeOK`, all `\E` quantifiers |
| `ModelBounds` | `model_bounds` | `//tla:bound` | `%DIRECTIVES%` |
| `ReplyDomains` | `reply_domains` | `//tla:wire_reply` | `%REPLY_VALUES%`, `%REPLY_DOMAINS%`, `ReplyValues` |
| `Wires` | `wires` | `actorspec.WireRPC` calls | `%OPS%`, `Ops`, per-op actions |
| `Outboxes` | `outboxes` | `actorspec.WireOutbox` call | `Notices`, the notice-drain actions |
| `TicketClaims` | `ticket_claims` | `actorspec.TicketClaim` | `%TICKET_CLAIM%`, `TicketClaim(t)` |

Every field is required by the renderer, so `validate()` rejects a unit with a missing model set, a
missing bound, an unwired op, a reply domain whose values are unknown to the skeleton, a duplicated op,
an unresolved participant or a ticket without a claim. That fail-closed set is what the 8 mutation cases
of `gen_compose_test.go` pin.

## 2. TLA+ variables (12)

| Variable | Domain | Owner (actor) | Written by |
| :--- | :--- | :--- | :--- |
| `queue` | `Seq(Tickets)`, `Len ≤ MaxQueue` | merge | `Init`, `MergeLaunchAccepted`, `MergeConsumeNoticeInFlight` |
| `in_flight` | `Tickets ∪ {NONE}` | merge | same three writers |
| `in_flight_claim` | `Claims ∪ {NONE}` | merge | same three writers |
| `pending_releases` | `SUBSET Claims` | merge | `MergeLaunchRejected`, `MergeCompleteCandidate`, `MergeConsumeNotice(InFlight)`, `MergeReleaseResponse` |
| `merge_outbox` | `Seq(Results)`, `Len ≤ MaxOutbox` | merge | `MergeCompleteCandidate` (append), `MergeSettleAckOutbox` (head) |
| `registry_outbox` | `Seq(Notices)`, `Len ≤ MaxOutbox` | registry | `RegistryEnqueueNotice` (append), `MergeConsumeNotice(InFlight)` (head) |
| `worker_status` | `[Workers → {HEALTHY, SUSPECT, DEAD}]` | registry | `RegistryServeSuspect`, `RegistryRetireWorker` |
| `claim_held` | `[Claims → BOOLEAN]` | registry | `RegistryGrantClaim`, `RegistryServeRelease` |
| `claim_worker` | `[Claims → Workers ∪ {NONE}]` | registry | `RegistryGrantClaim`, `RegistryServeRelease` |
| `rpc_inflight` | `SUBSET RPCSet` | shared channel | producer/consumer steps (see §3) |
| `fault_budget` | `0..MaxFaults` | environment | `RegistryFailRelease` |
| `quiet` | `BOOLEAN` | environment | `Quiesce` |

`StatusOf(w)` is a *total* accessor (`IF w ∈ Workers THEN worker_status[w] ELSE NONE`) so a
`claim_worker` of `NONE` never indexes the map out of domain — TLC aborts on an undefined map
application, and `MergeConsumeNotice` legitimately observes a freed claim.

## 3. The packet type (the core of the slice)

```
RPCSet = RPCRequestSet ∪ RPCReplySet
RPCRequestSet = [op : Ops, claim : Claims, worker : Workers, phase : {"REQ"}, res : {"none"}]
RPCReplySet   = [op : Ops, claim : Claims, worker : Workers, phase : {"RESP"}, res : ReplyValues]
```

- `phase` is the two-step marker: `REQ` = "the callee has not served it", `RESP` = "the caller has not
  consumed it". Both are ordinary states, so TLC explores the window between them.
- The sets are disjoint by construction (`{"none"}` vs `ReplyValues`), which keeps `rpc_inflight` a set
  and makes `Cardinality(ClaimHandshakes) ≤ 1` meaningful.
- Derived views: `ClaimHandshakes` (**every** `ClaimSlot` packet, request *and* unconsumed reply — the
  single-flight gate and the invariant both quantify over this set), `ReleasePackets(c)` (any packet
  for claim `c`, request or reply — the retry guard waits for both to be gone).
- `ReplyValues` also contains `none` because the packet's `res` field ranges over one flat set in
  `TypeOK`.

## 4. Action table (21 actions)

| Action | Actor step | Effect |
| :--- | :--- | :--- |
| `RegistryGrantClaim` | callee serve | `REQ ClaimSlot` → `RESP Granted`; leases the claim |
| `RegistrySaturateClaim` | callee serve | `REQ ClaimSlot` → `RESP Saturated` (already held or worker unhealthy) |
| `RegistryServeRelease` | callee serve | `REQ ReleaseSlot` → `RESP Freed`; clears `claim_held`/`claim_worker` |
| `RegistryFailRelease` | transport fault | `REQ ReleaseSlot` → `RESP Failed`; **no lease change**, `fault_budget - 1` |
| `RegistryServeSuspect` / `RegistryAckSuspect` | callee serve | `REQ ReportSuspect` → `RESP Marked`; marks `SUSPECT` (or acks an already-suspect worker) |
| `RegistryRetireWorker` | callee | `SUSPECT → DEAD` |
| `RegistryEnqueueNotice` | egress | append `OnWorkerDead(c)` for a held claim of a `DEAD` worker (bounded, deduplicated) |
| `MergeTryDispatch` | caller step A | enqueue `REQ ClaimSlot(TicketClaim(head), w)` when no claim request is outstanding |
| `MergeLaunchAccepted` | caller step C | consume `Granted`, dequeue the ticket, set `in_flight`/`in_flight_claim` (requires healthy worker *and* matching owner) |
| `MergeLaunchRejected` | caller step C | consume a stale `Granted`, compensate the claim, release, and report the worker suspect when it is not healthy |
| `MergeClaimSaturated` | caller step C | consume `Saturated`, leave the ticket at the head |
| `MergeCompleteCandidate` | merge | finish the ticket, append the result, compensate and release the claim |
| `MergeReleaseResponse` | caller step C | consume `Freed`, clear the compensation entry |
| `MergeReleaseFailed` | caller step C | consume `Failed`, keep the compensation entry |
| `MergeRetryPendingReleases` | merge | re-issue `REQ ReleaseSlot(c)` when no packet for `c` exists |
| `MergeSuspectResponse` | caller step C | consume `Marked` |
| `MergeConsumeNotice` / `MergeConsumeNoticeInFlight` | ingress | pop the notice head; compensate, and requeue the in-flight ticket when the notice names it |
| `MergeSettleAckOutbox` | merge | pop the result head (`AckOutbox` relay) |
| `Quiesce` | environment | set `quiet` once |

## 5. Invariants and liveness

```
ClusterInv_InFlightClaimConsistent ==
    /\ (in_flight = NONE) <=> (in_flight_claim = NONE)
    /\ (in_flight_claim = NONE \/ claim_held[in_flight_claim] \/ in_flight_claim \in pending_releases)
    /\ Cardinality(ClaimHandshakes) <= 1

ClusterLive_NoLeakedClaimWhenIdle ==
    (quiet /\ in_flight = NONE /\ Len(queue) = 0
           /\ Len(merge_outbox) = 0 /\ Len(registry_outbox) = 0
           /\ rpc_inflight = {})
        ~> (\A c \in Claims : claim_held[c] = FALSE)
```

The proofs are in `research.md` §R7 (safety, inductive) and §R8 (liveness, with the reachability and
stability arguments for the antecedent). The `.cfg` lists `TypeOK` and
`ClusterInv_InFlightClaimConsistent` under `INVARIANTS` and `ClusterLive_NoLeakedClaimWhenIdle` under
`PROPERTIES`.

## 6. State-space budget

`Workers = {w1}`, `Tickets = {t1, t2}`, `Claims = {c1, c2}`, `MaxQueue = 2` (= `|Tickets|`),
`MaxOutbox = 2` (= `|Claims|`), `MaxFaults = 2`.

`MaxQueue = |Tickets|` is sufficient because `MergeLaunchRejected` never requeues (the ticket stays at the
head) and `MergeConsumeNoticeInFlight` only requeues when a ticket is already in flight, so at most
`|Tickets| - 1` tickets can sit in the queue when one is running. `MaxOutbox = |Claims|` is sufficient
because the notice append deduplicates against the queue and there is one notice per claim at most.

`rpc_inflight` is a subset of `RPCSet` (3 ops × 2 claims × 1 worker × 7 reply values ≈ 42 packets), but
TLC only enumerates the reachable subsets — at most a handful of packets can be outstanding at once
because `MergeTryDispatch` is gated on an empty `ClaimHandshakes` (a `ClaimSlot` request *or* an
unconsumed `ClaimSlot` reply both block a new dispatch, so the handshake is single-flight). The real
distinct-state count is stamped
by the first containerised run (`research.md` §R9).
