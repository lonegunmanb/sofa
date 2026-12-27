package specgen

// composeModuleTemplate is the frozen joint module for the M2b cluster. Every
// `%PLACEHOLDER%` is substituted from the ComposeUnit; the action bodies, the
// fairness list and the two cross-actor predicates are hand-verified against
// the participant specs and must not be edited per cluster.
//
// The model deliberately shrinks each actor to the projection the cluster
// question needs:
//
//   - %OWNER_ACTOR% keeps queue / in_flight / in_flight_claim / pending_releases
//     and a consuming %RESULT_OP% outbox.
//   - ProcessRegistryActor keeps worker_status / claim_held / claim_worker and
//     a head-ordered REGISTRY_TO_OWNER notice outbox.
//   - The RPC boundary is a single packet set with a phase discriminator, so a
//     reply can never be confused with a request and every packet carries the
//     claim and worker it is about.
//
// Two obligations shape the model:
//
//  1. Two-step in-flight RPC. ClaimSlot is dispatched under a single-flight
//     gate over *every* ClaimSlot packet on the wire (ClaimHandshakes = {}), so
//     at most one claim handshake -- request *or* unconsumed reply -- is ever
//     outstanding; the reply is what promotes the ticket to in-flight.
//  2. Consuming OnWorkerDead outbox. The registry publishes notices about
//     claims that died with a worker, and %OWNER_ACTOR% drains them head-of-line,
//     releasing the claim and requeueing the interrupted ticket.
//
// A transient registry failure is modelled as a bounded fault budget rather
// than as an unconstrained drop: an unbounded drop action would let a weakly
// fair schedule drop replies forever and would make the liveness obligation
// vacuously satisfiable. `quiet` (set once by Quiesce) stands for "no new
// ticket is injected", which is what makes "eventually no claim is held" a
// stable obligation instead of a transient coincidence.
const composeModuleTemplate = `---- MODULE %MODULE% ----
EXTENDS Naturals, Sequences, FiniteSets

%DIRECTIVES%

\* Declared reply domains: %REPLY_DOMAINS%

VARIABLES queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
          %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker,
          rpc_inflight, fault_budget, quiet

vars == <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
          %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker,
          rpc_inflight, fault_budget, quiet>>

NONE == "none"

Ops == %OPS%
ReplyValues == %REPLY_VALUES%

TicketClaim(t) ==
    %TICKET_CLAIM%

StatusOf(w) == IF w \in Workers THEN worker_status[w] ELSE NONE

Notices == [op : {"%NOTICE_OP%"}, claim : Claims]
Results == [op : {"%RESULT_OP%"}, ticket : Tickets]

RPCRequestSet == [op : Ops, claim : Claims, worker : Workers, phase : {"REQ"}, res : {"none"}]
RPCReplySet == [op : Ops, claim : Claims, worker : Workers, phase : {"RESP"}, res : ReplyValues]
RPCSet == RPCRequestSet \cup RPCReplySet

RPCRequest(op, c, w) == [op |-> op, claim |-> c, worker |-> w, phase |-> "REQ", res |-> NONE]
RPCReply(op, c, w, r) == [op |-> op, claim |-> c, worker |-> w, phase |-> "RESP", res |-> r]

\* Every ClaimSlot packet occupying the claim handshake, request *and* reply.
\* The single-flight gate and the invariant both quantify over this whole set:
\* an unconsumed reply still occupies the handshake, so a gate that only counted
\* requests would let a second request be dispatched while the first reply is
\* still on the wire.
ClaimHandshakes == { q \in rpc_inflight : q.op = "ClaimSlot" }
ReleasePackets(c) == { q \in rpc_inflight : q.op = "ReleaseSlot" /\ q.claim = c }

TypeOK ==
    /\ queue \in Seq(Tickets)
    /\ Len(queue) <= MaxQueue
    /\ in_flight \in Tickets \cup {NONE}
    /\ in_flight_claim \in Claims \cup {NONE}
    /\ pending_releases \in SUBSET Claims
    /\ %OWNER_OUTBOX% \in Seq(Results)
    /\ Len(%OWNER_OUTBOX%) <= MaxOutbox
    /\ %REGISTRY_OUTBOX% \in Seq(Notices)
    /\ Len(%REGISTRY_OUTBOX%) <= MaxOutbox
    /\ worker_status \in [Workers -> {"HEALTHY", "SUSPECT", "DEAD"}]
    /\ claim_held \in [Claims -> BOOLEAN]
    /\ claim_worker \in [Claims -> Workers \cup {NONE}]
    /\ rpc_inflight \in SUBSET RPCSet
    /\ fault_budget \in 0..MaxFaults
    /\ quiet \in BOOLEAN

Init ==
    /\ queue = %INIT_QUEUE%
    /\ in_flight = NONE
    /\ in_flight_claim = NONE
    /\ pending_releases = {}
    /\ %OWNER_OUTBOX% = <<>>
    /\ %REGISTRY_OUTBOX% = <<>>
    /\ worker_status = [w \in Workers |-> "HEALTHY"]
    /\ claim_held = [c \in Claims |-> FALSE]
    /\ claim_worker = [c \in Claims |-> NONE]
    /\ rpc_inflight = {}
    /\ fault_budget = MaxFaults
    /\ quiet = FALSE

\* ---------------------------------------------------------------------------
\* ProcessRegistryActor: serves the three monitored RPCs, retires workers and
\* publishes one REGISTRY_TO_OWNER notice per leased claim of a dead worker.
\* ---------------------------------------------------------------------------

RegistryGrantClaim(c, w) ==
    /\ RPCRequest("ClaimSlot", c, w) \in rpc_inflight
    /\ ~claim_held[c]
    /\ worker_status[w] = "HEALTHY"
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ClaimSlot", c, w)}) \cup {RPCReply("ClaimSlot", c, w, "Granted")}
    /\ claim_held' = [claim_held EXCEPT ![c] = TRUE]
    /\ claim_worker' = [claim_worker EXCEPT ![c] = w]
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, fault_budget, quiet>>

RegistrySaturateClaim(c, w) ==
    /\ RPCRequest("ClaimSlot", c, w) \in rpc_inflight
    /\ claim_held[c] \/ worker_status[w] # "HEALTHY"
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ClaimSlot", c, w)}) \cup {RPCReply("ClaimSlot", c, w, "Saturated")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker, fault_budget, quiet>>

RegistryServeRelease(c, w) ==
    /\ RPCRequest("ReleaseSlot", c, w) \in rpc_inflight
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ReleaseSlot", c, w)}) \cup {RPCReply("ReleaseSlot", c, w, "Freed")}
    /\ claim_held' = [claim_held EXCEPT ![c] = FALSE]
    /\ claim_worker' = [claim_worker EXCEPT ![c] = NONE]
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, fault_budget, quiet>>

RegistryFailRelease(c, w) ==
    /\ RPCRequest("ReleaseSlot", c, w) \in rpc_inflight
    /\ fault_budget > 0
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ReleaseSlot", c, w)}) \cup {RPCReply("ReleaseSlot", c, w, "Failed")}
    /\ fault_budget' = fault_budget - 1
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker, quiet>>

RegistryServeSuspect(c, w) ==
    /\ RPCRequest("ReportSuspect", c, w) \in rpc_inflight
    /\ worker_status[w] = "HEALTHY"
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ReportSuspect", c, w)}) \cup {RPCReply("ReportSuspect", c, w, "Marked")}
    /\ worker_status' = [worker_status EXCEPT ![w] = "SUSPECT"]
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, claim_held, claim_worker, fault_budget, quiet>>

RegistryAckSuspect(c, w) ==
    /\ RPCRequest("ReportSuspect", c, w) \in rpc_inflight
    /\ worker_status[w] # "HEALTHY"
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ReportSuspect", c, w)}) \cup {RPCReply("ReportSuspect", c, w, "Marked")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker, fault_budget, quiet>>

RegistryRetireWorker(w) ==
    /\ worker_status[w] = "SUSPECT"
    /\ worker_status' = [worker_status EXCEPT ![w] = "DEAD"]
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

RegistryEnqueueNotice(c) ==
    /\ claim_held[c]
    /\ claim_worker[c] \in Workers
    /\ StatusOf(claim_worker[c]) = "DEAD"
    /\ Len(%REGISTRY_OUTBOX%) < MaxOutbox
    /\ [op |-> "%NOTICE_OP%", claim |-> c] \notin { %REGISTRY_OUTBOX%[i] : i \in DOMAIN %REGISTRY_OUTBOX% }
    /\ %REGISTRY_OUTBOX%' = Append(%REGISTRY_OUTBOX%, [op |-> "%NOTICE_OP%", claim |-> c])
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   worker_status, claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

\* ---------------------------------------------------------------------------
\* %OWNER_ACTOR%: dispatches under the single-flight claim gate, launches, completes
\* and compensates, and drains the registry notice outbox head-of-line.
\* ---------------------------------------------------------------------------

%OWNER_PREFIX%TryDispatch(t, w) ==
    /\ Len(queue) > 0
    /\ Head(queue) = t
    /\ in_flight = NONE
    /\ ClaimHandshakes = {}
    /\ rpc_inflight' = rpc_inflight \cup {RPCRequest("ClaimSlot", TicketClaim(t), w)}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker, fault_budget, quiet>>

%OWNER_PREFIX%LaunchAccepted(t, w) ==
    /\ Len(queue) > 0
    /\ Head(queue) = t
    /\ in_flight = NONE
    /\ RPCReply("ClaimSlot", TicketClaim(t), w, "Granted") \in rpc_inflight
    /\ worker_status[w] = "HEALTHY"
    /\ claim_worker[TicketClaim(t)] = w
    /\ rpc_inflight' = rpc_inflight \ {RPCReply("ClaimSlot", TicketClaim(t), w, "Granted")}
    /\ queue' = Tail(queue)
    /\ in_flight' = t
    /\ in_flight_claim' = TicketClaim(t)
    /\ UNCHANGED <<pending_releases, %OWNER_OUTBOX%, %REGISTRY_OUTBOX%, worker_status,
                   claim_held, claim_worker, fault_budget, quiet>>

%OWNER_PREFIX%LaunchRejected(t, w) ==
    /\ Len(queue) > 0
    /\ Head(queue) = t
    /\ in_flight = NONE
    /\ RPCReply("ClaimSlot", TicketClaim(t), w, "Granted") \in rpc_inflight
    /\ (worker_status[w] # "HEALTHY" \/ claim_worker[TicketClaim(t)] # w)
    /\ rpc_inflight' = (rpc_inflight \ {RPCReply("ClaimSlot", TicketClaim(t), w, "Granted")})
                       \cup {RPCRequest("ReleaseSlot", TicketClaim(t), w)}
                       \cup (IF worker_status[w] = "HEALTHY" THEN {} ELSE {RPCRequest("ReportSuspect", TicketClaim(t), w)})
    /\ pending_releases' = pending_releases \cup {TicketClaim(t)}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, %OWNER_OUTBOX%, %REGISTRY_OUTBOX%,
                   worker_status, claim_held, claim_worker, fault_budget, quiet>>

%OWNER_PREFIX%ClaimSaturated(t, w) ==
    /\ Len(queue) > 0
    /\ Head(queue) = t
    /\ in_flight = NONE
    /\ RPCReply("ClaimSlot", TicketClaim(t), w, "Saturated") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {RPCReply("ClaimSlot", TicketClaim(t), w, "Saturated")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker, fault_budget, quiet>>

%OWNER_PREFIX%CompleteCandidate(t) ==
    /\ in_flight = t
    /\ in_flight_claim # NONE
    /\ claim_held[in_flight_claim]
    /\ claim_worker[in_flight_claim] \in Workers
    /\ StatusOf(claim_worker[in_flight_claim]) = "HEALTHY"
    /\ Len(%OWNER_OUTBOX%) < MaxOutbox
    /\ in_flight' = NONE
    /\ in_flight_claim' = NONE
    /\ pending_releases' = pending_releases \cup {in_flight_claim}
    /\ %OWNER_OUTBOX%' = Append(%OWNER_OUTBOX%, [op |-> "%RESULT_OP%", ticket |-> t])
    /\ rpc_inflight' = rpc_inflight \cup {RPCRequest("ReleaseSlot", in_flight_claim, claim_worker[in_flight_claim])}
    /\ UNCHANGED <<queue, %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker, fault_budget, quiet>>

%OWNER_PREFIX%ReleaseResponse(c, w) ==
    /\ RPCReply("ReleaseSlot", c, w, "Freed") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {RPCReply("ReleaseSlot", c, w, "Freed")}
    /\ pending_releases' = pending_releases \ {c}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, %OWNER_OUTBOX%, %REGISTRY_OUTBOX%,
                   worker_status, claim_held, claim_worker, fault_budget, quiet>>

%OWNER_PREFIX%ReleaseFailed(c, w) ==
    /\ RPCReply("ReleaseSlot", c, w, "Failed") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {RPCReply("ReleaseSlot", c, w, "Failed")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker, fault_budget, quiet>>

%OWNER_PREFIX%RetryPendingReleases(c, w) ==
    /\ c \in pending_releases
    /\ ReleasePackets(c) = {}
    /\ rpc_inflight' = rpc_inflight \cup {RPCRequest("ReleaseSlot", c, w)}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker, fault_budget, quiet>>

%OWNER_PREFIX%SuspectResponse(c, w) ==
    /\ RPCReply("ReportSuspect", c, w, "Marked") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {RPCReply("ReportSuspect", c, w, "Marked")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker, fault_budget, quiet>>

%OWNER_PREFIX%ConsumeNotice(c) ==
    /\ Len(%REGISTRY_OUTBOX%) > 0
    /\ Head(%REGISTRY_OUTBOX%) = [op |-> "%NOTICE_OP%", claim |-> c]
    /\ in_flight_claim # c
    /\ %REGISTRY_OUTBOX%' = Tail(%REGISTRY_OUTBOX%)
    /\ pending_releases' = IF claim_held[c] THEN pending_releases \cup {c} ELSE pending_releases
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, %OWNER_OUTBOX%, worker_status,
                   claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

%OWNER_PREFIX%ConsumeNoticeInFlight(c) ==
    /\ Len(%REGISTRY_OUTBOX%) > 0
    /\ Head(%REGISTRY_OUTBOX%) = [op |-> "%NOTICE_OP%", claim |-> c]
    /\ in_flight_claim = c
    /\ in_flight \in Tickets
    /\ Len(queue) < MaxQueue
    /\ %REGISTRY_OUTBOX%' = Tail(%REGISTRY_OUTBOX%)
    /\ queue' = Append(queue, in_flight)
    /\ in_flight' = NONE
    /\ in_flight_claim' = NONE
    /\ pending_releases' = IF claim_held[c] THEN pending_releases \cup {c} ELSE pending_releases
    /\ UNCHANGED <<%OWNER_OUTBOX%, worker_status, claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

%OWNER_PREFIX%SettleAckOutbox ==
    /\ Len(%OWNER_OUTBOX%) > 0
    /\ %OWNER_OUTBOX%' = Tail(%OWNER_OUTBOX%)
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %REGISTRY_OUTBOX%,
                   worker_status, claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

\* Quiesce marks the environment assumption "no new ticket is injected", which
\* is what the cluster liveness property quantifies over.
Quiesce ==
    /\ quiet = FALSE
    /\ quiet' = TRUE
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, %OWNER_OUTBOX%,
                   %REGISTRY_OUTBOX%, worker_status, claim_held, claim_worker,
                   rpc_inflight, fault_budget>>

Next ==
    \/ \E c \in Claims, w \in Workers : RegistryGrantClaim(c, w)
    \/ \E c \in Claims, w \in Workers : RegistrySaturateClaim(c, w)
    \/ \E c \in Claims, w \in Workers : RegistryServeRelease(c, w)
    \/ \E c \in Claims, w \in Workers : RegistryFailRelease(c, w)
    \/ \E c \in Claims, w \in Workers : RegistryServeSuspect(c, w)
    \/ \E c \in Claims, w \in Workers : RegistryAckSuspect(c, w)
    \/ \E w \in Workers : RegistryRetireWorker(w)
    \/ \E c \in Claims : RegistryEnqueueNotice(c)
    \/ \E t \in Tickets, w \in Workers : %OWNER_PREFIX%TryDispatch(t, w)
    \/ \E t \in Tickets, w \in Workers : %OWNER_PREFIX%LaunchAccepted(t, w)
    \/ \E t \in Tickets, w \in Workers : %OWNER_PREFIX%LaunchRejected(t, w)
    \/ \E t \in Tickets, w \in Workers : %OWNER_PREFIX%ClaimSaturated(t, w)
    \/ \E t \in Tickets : %OWNER_PREFIX%CompleteCandidate(t)
    \/ \E c \in Claims, w \in Workers : %OWNER_PREFIX%ReleaseResponse(c, w)
    \/ \E c \in Claims, w \in Workers : %OWNER_PREFIX%ReleaseFailed(c, w)
    \/ \E c \in Claims, w \in Workers : %OWNER_PREFIX%RetryPendingReleases(c, w)
    \/ \E c \in Claims, w \in Workers : %OWNER_PREFIX%SuspectResponse(c, w)
    \/ \E c \in Claims : %OWNER_PREFIX%ConsumeNotice(c)
    \/ \E c \in Claims : %OWNER_PREFIX%ConsumeNoticeInFlight(c)
    \/ %OWNER_PREFIX%SettleAckOutbox
    \/ Quiesce

Spec == Init
    /\ [][Next]_vars
    /\ WF_vars(\E c \in Claims, w \in Workers : RegistryGrantClaim(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : RegistrySaturateClaim(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : RegistryServeRelease(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : RegistryFailRelease(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : RegistryServeSuspect(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : RegistryAckSuspect(c, w))
    /\ WF_vars(\E w \in Workers : RegistryRetireWorker(w))
    /\ WF_vars(\E c \in Claims : RegistryEnqueueNotice(c))
    /\ WF_vars(\E t \in Tickets, w \in Workers : %OWNER_PREFIX%TryDispatch(t, w))
    /\ WF_vars(\E t \in Tickets, w \in Workers : %OWNER_PREFIX%LaunchAccepted(t, w))
    /\ WF_vars(\E t \in Tickets, w \in Workers : %OWNER_PREFIX%LaunchRejected(t, w))
    /\ WF_vars(\E t \in Tickets, w \in Workers : %OWNER_PREFIX%ClaimSaturated(t, w))
    /\ WF_vars(\E t \in Tickets : %OWNER_PREFIX%CompleteCandidate(t))
    /\ WF_vars(\E c \in Claims, w \in Workers : %OWNER_PREFIX%ReleaseResponse(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : %OWNER_PREFIX%ReleaseFailed(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : %OWNER_PREFIX%RetryPendingReleases(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : %OWNER_PREFIX%SuspectResponse(c, w))
    /\ WF_vars(\E c \in Claims : %OWNER_PREFIX%ConsumeNotice(c))
    /\ WF_vars(\E c \in Claims : %OWNER_PREFIX%ConsumeNoticeInFlight(c))
    /\ WF_vars(%OWNER_PREFIX%SettleAckOutbox)
    /\ WF_vars(Quiesce)

\* The owner never runs a ticket on a claim that is neither held nor awaiting
\* release, and at most one claim handshake is outstanding at any time.
ClusterInv_InFlightClaimConsistent ==
    /\ (in_flight = NONE) <=> (in_flight_claim = NONE)
    /\ (in_flight_claim = NONE \/ claim_held[in_flight_claim] \/ in_flight_claim \in pending_releases)
    /\ Cardinality(ClaimHandshakes) <= 1

\* Once the cluster is quiet with every channel empty, no claim may stay leased.
\* The antecedent deliberately does not require pending_releases = {}: a leaked
\* lease is exactly what leaves a compensation entry behind, so requiring it to
\* be empty would make the obligation vacuous on the states it must catch. An
\* empty rpc_inflight still pins the instant, because the release chain always
\* has a packet in flight while it is making progress.
ClusterLive_NoLeakedClaimWhenIdle ==
    (quiet /\ in_flight = NONE /\ Len(queue) = 0
           /\ Len(%OWNER_OUTBOX%) = 0 /\ Len(%REGISTRY_OUTBOX%) = 0
           /\ rpc_inflight = {})
        ~> (\A c \in Claims : claim_held[c] = FALSE)

====
`

// taskRegistryModuleTemplate is the deterministic (clock-free) TaskActor x
// ProcessRegistryActor pattern. pending is the task's local queue, reserved is
// the registry's admitted-but-unaccepted reservation and lease_pool is the
// accepted lease. queued is the registry's PendingQueue and drain_holder is the
// single ActiveDrain reservation owner; both are needed to model pause/resume,
// same-owner generation superseding, and release of an unreached pending claim.
const taskRegistryModuleTemplate = `---- MODULE %MODULE% ----
EXTENDS Naturals, FiniteSets

%DIRECTIVES%

\* Declared reply domains: %REPLY_DOMAINS%

VARIABLES pending, canceled, closed, close_reason, reserved,
          lease_pool, rpc_inflight, issued, release_acked,
          queued, paused, drain_holder, superseded

vars == <<pending, canceled, closed, close_reason, reserved,
          lease_pool, rpc_inflight, issued, release_acked,
          queued, paused, drain_holder, superseded>>

NONE == "none"
ClosedReasons == {"Freed", "Reservation", "Closed", "Superseded"}

Ops == %OPS%
ReplyValues == %REPLY_VALUES%

\* Same-owner generation relation: c1 (s025 g3) and c2 (s025 g4) share an
\* owner so c2 supersedes c1; c3 belongs to an unrelated owner (s026 g1).
ClaimOwner(c) == CASE c = "c1" -> "s025" [] c = "c2" -> "s025" [] OTHER -> "s026"
ClaimGen(c) == CASE c = "c1" -> 3 [] c = "c2" -> 4 [] OTHER -> 1
SameOwner(a, b) == (ClaimOwner(a) = ClaimOwner(b))
Supersedes(newer, older) == SameOwner(newer, older) /\ (ClaimGen(newer) > ClaimGen(older))

LeaseRecords == [claim : Claims, worker : Workers]
LeaseOf(c) == { l \in lease_pool : l.claim = c }
Leased(c) == LeaseOf(c) # {}
ReservedOf(c) == { r \in reserved : r.claim = c }
HasReservation(c) == ReservedOf(c) # {}
ReservedWorkers(c) ==
    { w \in Workers : \E r \in reserved : r.claim = c /\ r.worker = w }
BusyWorkers ==
    { r.worker : r \in reserved } \cup { l.worker : l \in lease_pool }
FreeWorkers == { w \in Workers : w \notin BusyWorkers }

HasNewerActiveOrQueued(c) ==
    \E newer \in Claims :
        Supersedes(newer, c) /\ (Leased(newer) \/ HasReservation(newer) \/ newer \in queued)

SupersededQueuedBy(c) ==
    { old \in queued : Supersedes(c, old) }

NextDrainHolder(Q) ==
    IF Q = {} THEN NONE ELSE CHOOSE x \in Q : TRUE

Packet(op, c, phase, res) == [op |-> op, claim |-> c, phase |-> phase, res |-> res]
ClaimRequest(c) == Packet("ClaimSlot", c, "REQ", NONE)
ClaimReply(c, w, r) ==
    [op |-> "ClaimSlot", claim |-> c, worker |-> w, phase |-> "RESP", res |-> r]
ReleaseRequest(c) == Packet("ReleaseSlot", c, "REQ", NONE)
ReleaseReply(c, r) == Packet("ReleaseSlot", c, "RESP", r)

RPCRequestSet == { ClaimRequest(c) : c \in Claims } \cup { ReleaseRequest(c) : c \in Claims }
RPCReplySet == { ClaimReply(c, w, r) : c \in Claims, w \in Workers, r \in ReplyValues }
               \cup { ReleaseReply(c, r) : c \in Claims, r \in ReplyValues }
RPCSet == RPCRequestSet \cup RPCReplySet

TypeOK ==
    /\ pending \in SUBSET Claims
    /\ canceled \in SUBSET Claims
    /\ closed \in SUBSET Claims
    /\ close_reason \in [Claims -> {"none"} \cup ClosedReasons]
    /\ reserved \in SUBSET LeaseRecords
    /\ lease_pool \in SUBSET LeaseRecords
    /\ rpc_inflight \in SUBSET RPCSet
    /\ issued \in SUBSET Claims
    /\ release_acked \in SUBSET Claims
    /\ queued \in SUBSET Claims
    /\ paused \in SUBSET Claims
    /\ drain_holder \in Claims \cup {NONE}
    /\ superseded \in SUBSET Claims

Init ==
    /\ pending = {}
    /\ canceled = {}
    /\ closed = {}
    /\ close_reason = [c \in Claims |-> "none"]
    /\ reserved = {}
    /\ lease_pool = {}
    /\ rpc_inflight = {}
    /\ issued = {}
    /\ release_acked = {}
    /\ queued = {}
    /\ paused = {}
    /\ drain_holder = NONE
    /\ superseded = {}

\* ---------------------------------------------------------------------------
\* TaskActor: enqueues locally, requests a registry reservation, accepts the
\* granted lease, pauses a queued claim, and releases either a held lease, a
\* paused/cancelled claim, or an unreached pending registry claim.
\* ---------------------------------------------------------------------------

TaskEnqueue(c) ==
    /\ c \notin closed
    /\ c \notin canceled
    /\ c \notin release_acked
    /\ c \notin pending
    /\ c \notin queued
    /\ ~HasReservation(c)
    /\ LeaseOf(c) = {}
    /\ pending' = pending \cup {c}
    /\ UNCHANGED <<superseded, canceled, closed, close_reason, reserved,
                   lease_pool, rpc_inflight, issued, release_acked,
                   queued, paused, drain_holder>>

TaskCancel(c) ==
    /\ c \notin closed
    /\ c \notin canceled
    /\ (c \in pending \/ HasReservation(c) \/ Leased(c) \/ c \in queued)
    /\ canceled' = canceled \cup {c}
    /\ paused' = paused \ {c}
    /\ UNCHANGED <<superseded, pending, closed, close_reason, reserved,
                   lease_pool, rpc_inflight, issued, release_acked,
                   queued, drain_holder>>

TaskPause(c) ==
    /\ c \in queued
    /\ c \notin paused
    /\ c \notin closed
    /\ paused' = paused \cup {c}
    /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, reserved,
                   lease_pool, rpc_inflight, issued, release_acked,
                   queued, drain_holder>>

TaskRequestClaim(c) ==
    /\ c \in pending
    /\ c \notin queued
    /\ ~HasReservation(c)
    /\ c \notin canceled
    /\ c \notin closed
    /\ LeaseOf(c) = {}
    /\ ClaimRequest(c) \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}
    /\ issued' = issued \cup {c}
    /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, reserved,
                   lease_pool, release_acked, queued, paused, drain_holder>>

TaskAcceptGrant(c, w) ==
    /\ ClaimReply(c, w, "Granted") \in rpc_inflight
    /\ [claim |-> c, worker |-> w] \in reserved
    /\ c \notin canceled
    /\ c \notin closed
    /\ LeaseOf(c) = {}
    /\ rpc_inflight' = rpc_inflight \ {ClaimReply(c, w, "Granted")}
    /\ reserved' = reserved \ {[claim |-> c, worker |-> w]}
    /\ pending' = pending \ {c}
    /\ lease_pool' = lease_pool \cup {[claim |-> c, worker |-> w]}
    /\ paused' = paused \ {c}
    /\ UNCHANGED <<superseded, canceled, closed, close_reason, issued, release_acked,
                   queued, drain_holder>>

TaskRequestRelease(c) ==
    /\ ((c \in canceled \/ Leased(c)) \/ c \in paused)
    /\ c \notin closed
    /\ ReleaseRequest(c) \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {ReleaseRequest(c)}
    /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, release_acked, queued, paused,
                   drain_holder>>

TaskAcceptFreed(c) ==
    /\ ReleaseReply(c, "Freed") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {ReleaseReply(c, "Freed")}
    /\ release_acked' = release_acked \cup {c}
    /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, queued, paused, drain_holder>>

\* A retry of the original ClaimSlot can arrive after a normal lease release.
\* The ClosedClaims tombstone must reject it; if the release path forgot to
\* write that tombstone the duplicate re-reserves and re-leases the claim, and
\* the closure invariants below witness the missing normal-release tombstone.
NetworkReplayClaim(c) ==
    /\ c \in issued
    /\ c \in release_acked
    /\ c \notin queued
    /\ ~Leased(c)
    /\ ~HasReservation(c)
    /\ ClaimRequest(c) \notin rpc_inflight
    /\ \A w \in Workers : ClaimReply(c, w, "Granted") \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}
    /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, release_acked, queued, paused,
                   drain_holder>>

\* A duplicate ClaimSlot retry is an ordinary network event. It can arrive
\* while a reservation or its grant reply is still outstanding, so the registry
\* may hold competing reservations for one claim on distinct workers. The
\* single-live-lease guard lives in TaskAcceptGrant, not in the number of
\* in-flight handshakes.
NetworkDuplicateClaim(c) ==
    /\ c \in issued
    /\ c \notin canceled
    /\ c \notin closed
    /\ c \notin queued
    /\ LeaseOf(c) = {}
    /\ ReservedWorkers(c) # Workers
    /\ ClaimRequest(c) \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}
    /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, release_acked, queued, paused,
                   drain_holder>>

\* Network / stale Dapr reminder replay of an older same-owner generation (e.g.
\* c1 = g3) AFTER a newer generation (c2 = g4) already holds an active lease or
\* reservation. Deliberately omits the issued guard (which would make this edge
\* inductively unreachable whenever c2 already evicted queued c1).
NetworkReplayStaleGenClaim(c) ==
    /\ c \notin closed
    /\ c \notin queued
    /\ ~Leased(c)
    /\ ~HasReservation(c)
    /\ \E newer \in Claims : Supersedes(newer, c) /\ (Leased(newer) \/ HasReservation(newer))
    /\ ClaimRequest(c) \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}
    /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, release_acked, queued, paused,
                   drain_holder>>

\* ---------------------------------------------------------------------------
\* ProcessRegistryActor: admits a reservation when capacity is free, queues a
\* PendingClaim with an ActiveDrain reservation when saturated, evicts and
\* tombstones an older same-owner queued claim on a newer generation, grants the
\* queued head once a worker frees, and closes through the distinct release
\* traces - including a queued claim that never held a lease.
\* ---------------------------------------------------------------------------

RegistryReserveClaim(c, w) ==
    /\ ClaimRequest(c) \in rpc_inflight
    /\ c \notin closed
    /\ c \notin queued
    /\ w \in FreeWorkers
    /\ ~HasNewerActiveOrQueued(c)
    /\ (drain_holder = NONE \/ drain_holder = c \/ Supersedes(c, drain_holder))
    /\ [claim |-> c, worker |-> w] \notin reserved
    /\ LeaseOf(c) = {}
    /\ LET evicted == SupersededQueuedBy(c)
           nextQueued == queued \ evicted
       IN
       /\ rpc_inflight' = (rpc_inflight \ {ClaimRequest(c)}) \cup {ClaimReply(c, w, "Granted")}
       /\ reserved' = reserved \cup {[claim |-> c, worker |-> w]}
       /\ queued' = nextQueued
       /\ drain_holder' = IF drain_holder \in evicted THEN NextDrainHolder(nextQueued) ELSE drain_holder
       /\ pending' = pending \ evicted
       /\ closed' = closed \cup evicted
       /\ close_reason' = [x \in Claims |-> IF x \in evicted THEN "Superseded" ELSE close_reason[x]]
       /\ superseded' = superseded \cup evicted
       /\ paused' = paused \ evicted
    /\ UNCHANGED <<canceled, lease_pool, issued, release_acked>>

RegistryRejectClosed(c) ==
    /\ ClaimRequest(c) \in rpc_inflight
    /\ c \in closed
    /\ rpc_inflight' = rpc_inflight \ {ClaimRequest(c)}
    /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, release_acked, queued, paused,
                   drain_holder>>

RegistryRejectSuperseded(c) ==
    /\ ClaimRequest(c) \in rpc_inflight
    /\ c \notin closed
    /\ ~Leased(c)
    /\ ~HasReservation(c)
    /\ HasNewerActiveOrQueued(c)
    /\ LET nextQueued == queued \ {c}
       IN
       /\ rpc_inflight' = rpc_inflight \ {ClaimRequest(c)}
       /\ pending' = pending \ {c}
       /\ queued' = nextQueued
       /\ drain_holder' = IF drain_holder = c THEN NextDrainHolder(nextQueued) ELSE drain_holder
       /\ closed' = closed \cup {c}
       /\ close_reason' = [close_reason EXCEPT ![c] = "Superseded"]
       /\ superseded' = superseded \cup {c}
    /\ paused' = paused \ {c}
    /\ UNCHANGED <<canceled, reserved, lease_pool, issued, release_acked>>

RegistryQueueClaim(c) ==
    /\ ClaimRequest(c) \in rpc_inflight
    /\ c \notin closed
    /\ c \notin canceled
    /\ ~HasReservation(c)
    /\ LeaseOf(c) = {}
    /\ c \notin queued
    /\ ~HasNewerActiveOrQueued(c)
    /\ (FreeWorkers = {} \/ (drain_holder /= NONE /\ drain_holder # c /\ ~Supersedes(c, drain_holder)))
    /\ LET evicted == SupersededQueuedBy(c)
           nextQueued == (queued \ evicted) \cup {c}
       IN
       /\ rpc_inflight' = rpc_inflight \ {ClaimRequest(c)}
       /\ queued' = nextQueued
       /\ drain_holder' = IF drain_holder = NONE \/ drain_holder \in evicted
                          THEN c
                          ELSE drain_holder
       /\ pending' = pending \ evicted
       /\ closed' = closed \cup evicted
       /\ close_reason' = [x \in Claims |-> IF x \in evicted THEN "Superseded" ELSE close_reason[x]]
       /\ superseded' = superseded \cup evicted
       /\ paused' = paused \ evicted
    /\ UNCHANGED <<canceled, reserved, lease_pool, issued, release_acked>>

RegistryPromoteQueued(c, w) ==
    /\ c \in queued
    /\ drain_holder = c
    /\ w \in FreeWorkers
    /\ c \notin closed
    /\ ~HasNewerActiveOrQueued(c)
    /\ [claim |-> c, worker |-> w] \notin reserved
    /\ LeaseOf(c) = {}
    /\ LET nextQueued == queued \ {c}
       IN
       /\ rpc_inflight' = rpc_inflight \cup {ClaimReply(c, w, "Granted")}
       /\ reserved' = reserved \cup {[claim |-> c, worker |-> w]}
       /\ queued' = nextQueued
       /\ drain_holder' = NextDrainHolder(nextQueued)
    /\ UNCHANGED <<superseded, pending, canceled, closed, close_reason, lease_pool, issued,
                   release_acked, paused>>

RegistryCloseFreed(c) ==
    /\ ReleaseRequest(c) \in rpc_inflight
    /\ Leased(c)
    /\ rpc_inflight' = (rpc_inflight \ {ReleaseRequest(c)}) \cup {ReleaseReply(c, "Freed")}
    /\ lease_pool' = { l \in lease_pool : l.claim # c }
    /\ reserved' = { r \in reserved : r.claim # c }
    /\ pending' = pending \ {c}
    /\ closed' = closed \cup {c}
    /\ close_reason' = [close_reason EXCEPT ![c] = "Freed"]
    /\ paused' = paused \ {c}
    /\ UNCHANGED <<superseded, canceled, issued, release_acked, queued, drain_holder>>

RegistryCloseReservation(c) ==
    /\ ReleaseRequest(c) \in rpc_inflight
    /\ HasReservation(c)
    /\ ~Leased(c)
    /\ rpc_inflight' = (rpc_inflight \ {ReleaseRequest(c)}) \cup {ReleaseReply(c, "Freed")}
    /\ reserved' = { r \in reserved : r.claim # c }
    /\ pending' = pending \ {c}
    /\ closed' = closed \cup {c}
    /\ close_reason' = [close_reason EXCEPT ![c] = "Reservation"]
    /\ paused' = paused \ {c}
    /\ UNCHANGED <<superseded, canceled, lease_pool, issued, release_acked, queued,
                   drain_holder>>

RegistryCloseQueued(c) ==
    /\ ReleaseRequest(c) \in rpc_inflight
    /\ c \in queued
    /\ ~HasReservation(c)
    /\ ~Leased(c)
    /\ LET nextQueued == queued \ {c}
       IN
       /\ rpc_inflight' = (rpc_inflight \ {ReleaseRequest(c)}) \cup {ReleaseReply(c, "Freed")}
       /\ queued' = nextQueued
       /\ drain_holder' = IF drain_holder = c THEN NextDrainHolder(nextQueued) ELSE drain_holder
       /\ pending' = pending \ {c}
       /\ closed' = closed \cup {c}
       /\ close_reason' = [close_reason EXCEPT ![c] = "Closed"]
    /\ paused' = paused \ {c}
    /\ UNCHANGED <<superseded, canceled, reserved, lease_pool, issued, release_acked>>

RegistryCloseUnreached(c) ==
    /\ ReleaseRequest(c) \in rpc_inflight
    /\ c \in pending
    /\ c \notin queued
    /\ ~HasReservation(c)
    /\ ~Leased(c)
    /\ rpc_inflight' = (rpc_inflight \ {ReleaseRequest(c)}) \cup {ReleaseReply(c, "Freed")}
    /\ pending' = pending \ {c}
    /\ closed' = closed \cup {c}
    /\ close_reason' = [close_reason EXCEPT ![c] = "Closed"]
    /\ paused' = paused \ {c}
    /\ UNCHANGED <<superseded, canceled, reserved, lease_pool, issued, release_acked,
                   queued, drain_holder>>

Next ==
    \/ \E c \in Claims : TaskEnqueue(c)
    \/ \E c \in Claims : TaskCancel(c)
    \/ \E c \in Claims : TaskPause(c)
    \/ \E c \in Claims : TaskRequestClaim(c)
    \/ \E c \in Claims, w \in Workers : RegistryReserveClaim(c, w)
    \/ \E c \in Claims : RegistryRejectClosed(c)
    \/ \E c \in Claims : RegistryRejectSuperseded(c)
    \/ \E c \in Claims : RegistryQueueClaim(c)
    \/ \E c \in Claims, w \in Workers : RegistryPromoteQueued(c, w)
    \/ \E c \in Claims, w \in Workers : TaskAcceptGrant(c, w)
    \/ \E c \in Claims : TaskRequestRelease(c)
    \/ \E c \in Claims : RegistryCloseFreed(c)
    \/ \E c \in Claims : RegistryCloseReservation(c)
    \/ \E c \in Claims : RegistryCloseQueued(c)
    \/ \E c \in Claims : RegistryCloseUnreached(c)
    \/ \E c \in Claims : TaskAcceptFreed(c)
    \/ \E c \in Claims : NetworkReplayClaim(c)
    \/ \E c \in Claims : NetworkDuplicateClaim(c)
    \/ \E c \in Claims : NetworkReplayStaleGenClaim(c)

Spec == Init
    /\ [][Next]_vars
    /\ (\A c \in Claims : WF_vars(\E w \in Workers : RegistryPromoteQueued(c, w)))
    /\ (\A c \in Claims : WF_vars(\E w \in Workers : TaskAcceptGrant(c, w)))
    /\ (\A c \in Claims : WF_vars(TaskRequestRelease(c)))
    /\ (\A c \in Claims : WF_vars(RegistryCloseFreed(c)))
    /\ (\A c \in Claims : WF_vars(RegistryCloseReservation(c)))
    /\ (\A c \in Claims : WF_vars(RegistryCloseQueued(c)))
    /\ (\A c \in Claims : WF_vars(RegistryCloseUnreached(c)))

\* Negative control: FaultyTaskAcceptGrant is the positive grant without the
\* single-live-lease guard. It is reachable only under ClusterFaultySpec, where
\* two competing reservations on distinct workers can both become leases and
\* violate ClusterInv_UniqueLease. The verified Next never drops that guard.
FaultyTaskAcceptGrant(c, w) ==
    /\ ClaimReply(c, w, "Granted") \in rpc_inflight
    /\ [claim |-> c, worker |-> w] \in reserved
    /\ c \notin canceled
    /\ c \notin closed
    /\ rpc_inflight' = rpc_inflight \ {ClaimReply(c, w, "Granted")}
    /\ reserved' = reserved \ {[claim |-> c, worker |-> w]}
    /\ pending' = pending \ {c}
    /\ lease_pool' = lease_pool \cup {[claim |-> c, worker |-> w]}
    /\ UNCHANGED <<superseded, canceled, closed, close_reason, issued, release_acked,
                   queued, paused, drain_holder>>

ClusterFaultyNext ==
    \/ Next
    \/ \E c \in Claims, w \in Workers : FaultyTaskAcceptGrant(c, w)

ClusterFaultySpec == Init /\ [][ClusterFaultyNext]_vars

\* 1. A ClaimKey can never hold more than one valid lease at a time. Competing
\*    reservations on distinct workers are reachable; TaskAcceptGrant's
\*    LeaseOf(c) = {} guard is what keeps this check non-vacuous.
ClusterInv_UniqueLease ==
    \A c \in Claims : Cardinality(LeaseOf(c)) <= 1

\* 2. A closed ClaimKey is never pending, queued, reserved or leased again.
ClusterInv_ClosedNeverReopened ==
    \A c \in Claims : (c \in closed \/ c \in release_acked) =>
        (LeaseOf(c) = {} /\ c \notin pending /\ ~HasReservation(c) /\
         c \notin queued /\ drain_holder # c)

\* 3. Freed, Reservation and Unreached closures share one post-state and a
\*    recorded reason, so no close path can silently differ.
ClusterInv_ReleaseConsistent ==
    \A c \in Claims :
        /\ (c \in closed => close_reason[c] \in ClosedReasons)
        /\ (c \notin closed => close_reason[c] = "none")
        /\ (c \in closed => LeaseOf(c) = {})
        /\ (c \in closed => c \notin pending)
        /\ (c \in closed => c \notin queued)
        /\ (c \in closed => ~HasReservation(c))
        /\ (c \in closed => drain_holder # c)
        /\ (c \in release_acked => c \in closed)
        /\ (c \in release_acked => close_reason[c] \in ClosedReasons)
        /\ (c \in release_acked => LeaseOf(c) = {})
        /\ (c \in release_acked => c \notin pending)
        /\ (c \in release_acked => c \notin queued)
        /\ (c \in release_acked => ~HasReservation(c))
        /\ (c \in release_acked => drain_holder # c)

\* 4. ActiveDrain is owned only by the single queued pending claim, never by a
\*    leased/reserved/closed claim, never shared by two same-owner generations,
\*    and a superseding generation replaces the older queued owner.
ClusterInv_DrainOwnership ==
    /\ \A c \in Claims : (drain_holder = c) => (c \in queued)
    /\ (drain_holder /= NONE) => (drain_holder \in queued)
    /\ (queued # {}) => (drain_holder /= NONE /\ drain_holder \in queued)
    /\ \A c \in queued : ~Leased(c) /\ ~HasReservation(c) /\ c \notin closed /\ c \notin release_acked
    /\ \A a, b \in queued : (a # b) => ~SameOwner(a, b)
    /\ \A c \in Claims : (c \in closed \/ c \in release_acked) => (c \notin queued /\ drain_holder # c)

\* 5. A superseded generation is durably tombstoned: once evicted it stays
\*    closed and can never return to queued/reserved/leased via a stale retry.
ClusterInv_SupersededStaysClosed ==
    \A c \in Claims : (c \in superseded) =>
        (c \in closed /\ close_reason[c] = "Superseded" /\
         c \notin pending /\ c \notin queued /\ ~HasReservation(c) /\
         ~Leased(c) /\ drain_holder # c)

\* 6. Every cancelled claim eventually reaches a zero-lease closed state.
ClusterLive_NoLeaseAfterCancel ==
    \A c \in Claims : (c \in canceled) ~> (c \in closed /\ LeaseOf(c) = {})

\* 7. An ActiveDrain reservation cannot remain stuck forever: once free
\*    capacity exists the queued claim is promoted, or a release clears it.
ClusterLive_DrainEventuallyClears ==
    (drain_holder /= NONE) ~> (drain_holder = NONE)

\* 8. Neither PendingQueue nor ActiveDrain may ever hold a generation superseded
\*    by a newer same-owner claim in lease_pool, reserved, or queued.
ClusterInv_NoSupersededPendingOrDrain ==
    \A c \in Claims :
        (c \in queued \/ drain_holder = c) => ~HasNewerActiveOrQueued(c)

\* 9. Anti-ghost-drain starvation: any non-superseded, non-canceled, non-paused
\*    queued claim (such as unrelated task c3 = #138) is never permanently
\*    blocked in QUEUED_SLOT when capacity becomes free. Because TaskCancel and
\*    TaskPause have NO WF_vars, a ghost drain holding ActiveDrain will genuinely
\*    violate this liveness obligation instead of vacuously cancelling c3.
ClusterLive_NoGhostDrainStarvation ==
    \A c \in Claims :
        (c \in queued /\ c \notin canceled /\ c \notin paused /\ ~HasNewerActiveOrQueued(c))
            ~> (HasReservation(c) \/ Leased(c) \/ c \in canceled \/ c \in paused \/ c \in closed)

====
`

// controllerTaskModuleTemplate is the clocked upper Controller x lower TaskActor
// pattern. completion belongs to the lower task, adopted records the upper
// controller's durable result, and ACK is enabled only after adoption. The
// logical clock makes the first-admission SubmitDeadline and the 7-day
// ResultHorizon explicit, while reauthorized distinguishes an explicit reissue
// from a delayed original submission.
const controllerTaskModuleTemplate = `---- MODULE %MODULE% ----
EXTENDS Naturals, FiniteSets

%DIRECTIVES%

\* Declared reply domains: %REPLY_DOMAINS%

VARIABLES %CLOCK_NAME%, phase, status, task_state, task_record, canceled, receipt,
          adopted, acked, notice, executions, reauthorized

vars == <<%CLOCK_NAME%, phase, status, task_state, task_record, canceled, receipt,
          adopted, acked, notice, executions, reauthorized>>

NONE == "none"
Phases == {"UP", "CRASHED"}
Statuses == {"IDLE", "SUBMITTED", "DONE", "CANCELED", "UNKNOWN", "RESULT_UNKNOWN"}
TaskStates == {"IDLE", "SUBMITTED", "RUNNING", "DONE", "CANCELED"}
Receipts == {"none", "SUCCEEDED"}
Notices == {"none", "pending", "lost", "delivered"}

Ops == %OPS%
ReplyValues == %REPLY_VALUES%

TypeOK ==
    /\ %CLOCK_NAME% \in 0..%CLOCK_MAX%
    /\ phase \in Phases
    /\ status \in [Tasks -> Statuses]
    /\ task_state \in [Tasks -> TaskStates]
    /\ task_record \in [Tasks -> BOOLEAN]
    /\ canceled \in SUBSET Tasks
    /\ receipt \in [Tasks -> Receipts]
    /\ adopted \in SUBSET Tasks
    /\ acked \in SUBSET Tasks
    /\ notice \in [Tasks -> Notices]
    /\ executions \in [Tasks -> 0..MaxExecutions]
    /\ reauthorized \in SUBSET Tasks

Init ==
    /\ %CLOCK_NAME% = 0
    /\ phase = "UP"
    /\ status = [t \in Tasks |-> "IDLE"]
    /\ task_state = [t \in Tasks |-> "IDLE"]
    /\ task_record = [t \in Tasks |-> FALSE]
    /\ canceled = {}
    /\ receipt = [t \in Tasks |-> "none"]
    /\ adopted = {}
    /\ acked = {}
    /\ notice = [t \in Tasks |-> "none"]
    /\ executions = [t \in Tasks |-> 0]
    /\ reauthorized = {}

\* ---------------------------------------------------------------------------
\* Discrete logical time and the upper Controller.
\* ---------------------------------------------------------------------------

Tick ==
    /\ %CLOCK_NAME% < %CLOCK_MAX%
    /\ %CLOCK_NAME%' = %CLOCK_NAME% + 1
    /\ UNCHANGED <<phase, status, task_state, task_record, canceled, receipt, adopted, acked, notice, executions, reauthorized>>

ControllerSubmitTask(t) ==
    /\ phase = "UP"
    /\ status[t] = "IDLE"
    /\ task_state[t] = "IDLE"
    /\ t \notin canceled
    /\ %CLOCK_NAME% < SubmitDeadline
    /\ status' = [status EXCEPT ![t] = "SUBMITTED"]
    /\ task_state' = [task_state EXCEPT ![t] = "SUBMITTED"]
    /\ reauthorized' = reauthorized \ {t}
    /\ UNCHANGED <<%CLOCK_NAME%, phase, task_record, canceled, receipt, adopted, acked, notice, executions>>

ControllerCancelBeforeSubmit(t) ==
    /\ phase = "UP"
    /\ ~task_record[t]
    /\ status[t] \in {"IDLE", "SUBMITTED"}
    /\ task_state[t] \in {"IDLE", "SUBMITTED"}
    /\ t \notin canceled
    /\ receipt[t] = "none"
    /\ status' = [status EXCEPT ![t] = "CANCELED"]
    /\ task_state' = [task_state EXCEPT ![t] = "CANCELED"]
    /\ canceled' = canceled \cup {t}
    /\ UNCHANGED <<%CLOCK_NAME%, phase, task_record, receipt, adopted, acked, notice, executions, reauthorized>>

ControllerExpirePendingSubmit(t) ==
    /\ status[t] = "SUBMITTED"
    /\ ~task_record[t]
    /\ t \notin canceled
    /\ t \notin reauthorized
    /\ receipt[t] = "none"
    /\ %CLOCK_NAME% >= SubmitDeadline
    /\ status' = [status EXCEPT ![t] = IF %CLOCK_NAME% >= ResultHorizon THEN "RESULT_UNKNOWN" ELSE "UNKNOWN"]
    /\ UNCHANGED <<%CLOCK_NAME%, phase, task_state, task_record, canceled, receipt, adopted, acked, notice, executions, reauthorized>>

ControllerReauthorizeSubmit(t) ==
    /\ phase = "UP"
    /\ status[t] = "UNKNOWN"
    /\ ~task_record[t]
    /\ t \notin canceled
    /\ receipt[t] = "none"
    /\ %CLOCK_NAME% < ResultHorizon
    /\ status' = [status EXCEPT ![t] = "SUBMITTED"]
    /\ task_state' = [task_state EXCEPT ![t] = "SUBMITTED"]
    /\ reauthorized' = reauthorized \cup {t}
    /\ UNCHANGED <<%CLOCK_NAME%, phase, task_record, canceled, receipt, adopted, acked, notice, executions>>

ControllerAckTerminal(t) ==
    /\ phase = "UP"
    /\ t \in adopted
    /\ receipt[t] # "none"
    /\ t \notin acked
    /\ %CLOCK_NAME% < ResultHorizon
    /\ acked' = acked \cup {t}
    /\ UNCHANGED <<%CLOCK_NAME%, phase, status, task_state, task_record, canceled, receipt, adopted, notice, executions, reauthorized>>

ControllerCollectAckedTerminal(t) ==
    /\ phase = "UP"
    /\ t \in acked
    /\ receipt[t] # "none"
    /\ status' = [status EXCEPT ![t] = "DONE"]
    /\ receipt' = [receipt EXCEPT ![t] = "none"]
    /\ adopted' = adopted \ {t}
    /\ UNCHANGED <<%CLOCK_NAME%, phase, task_state, task_record, canceled, acked, notice, executions, reauthorized>>

ControllerCrash ==
    /\ phase = "UP"
    /\ phase' = "CRASHED"
    /\ UNCHANGED <<%CLOCK_NAME%, status, task_state, task_record, canceled, receipt, adopted, acked, notice, executions, reauthorized>>

ControllerRecover ==
    /\ phase = "CRASHED"
    /\ phase' = "UP"
\* Recovery performs the GetTask lookup against the retained terminal receipt:
\* a receipt that is still present means the result is known and must never be
\* reauthorized; a missing receipt before ResultHorizon is the documented
\* NOT_FOUND window in which ReauthorizeSubmit is allowed.
    /\ status' = [t \in Tasks |->
          IF t \in adopted THEN "DONE"
          ELSE IF receipt[t] = "SUCCEEDED" /\ %CLOCK_NAME% < ResultHorizon THEN "DONE"
          ELSE IF status[t] = "SUBMITTED" /\ ~task_record[t] /\ receipt[t] = "none"
                  /\ %CLOCK_NAME% >= SubmitDeadline
              THEN IF %CLOCK_NAME% >= ResultHorizon THEN "RESULT_UNKNOWN" ELSE "UNKNOWN"
          ELSE status[t]]
    /\ notice' = [t \in Tasks |->
          IF notice[t] = "lost" /\ receipt[t] = "SUCCEEDED" /\ %CLOCK_NAME% < ResultHorizon
          THEN "pending" ELSE notice[t]]
    /\ UNCHANGED <<%CLOCK_NAME%, task_state, task_record, canceled, receipt, adopted, acked, executions, reauthorized>>

\* The 7-day path retires an unacked terminal receipt. The lower task record is
\* already gone at completion, so this action is the receipt lookup turning
\* NOT_FOUND. If the upper controller already adopted the result, that durable
\* knowledge survives; otherwise the result is RESULT_UNKNOWN and cannot run.
ControllerExpireLiveRecord(t) ==
    /\ receipt[t] # "none"
    /\ t \notin acked
    /\ %CLOCK_NAME% >= ResultHorizon
    /\ status' = [status EXCEPT ![t] = IF t \in adopted THEN "DONE" ELSE "RESULT_UNKNOWN"]
    /\ receipt' = [receipt EXCEPT ![t] = "none"]
    /\ notice' = [notice EXCEPT ![t] = "none"]
    /\ UNCHANGED <<%CLOCK_NAME%, phase, task_state, task_record, canceled, adopted, acked, executions, reauthorized>>

\* ---------------------------------------------------------------------------
\* Lower TaskActor: creation, execution, completion and notice handling.
\* ---------------------------------------------------------------------------

TaskCreateRecord(t) ==
    /\ status[t] = "SUBMITTED"
    /\ task_state[t] = "SUBMITTED"
    /\ ~task_record[t]
    /\ t \notin canceled
    /\ receipt[t] = "none"
    /\ (t \in reauthorized => %CLOCK_NAME% < ResultHorizon)
    /\ (t \notin reauthorized => %CLOCK_NAME% < SubmitDeadline)
    /\ task_record' = [task_record EXCEPT ![t] = TRUE]
    /\ UNCHANGED <<%CLOCK_NAME%, phase, status, task_state, canceled, receipt, adopted, acked, notice, executions, reauthorized>>

TaskStartExecution(t) ==
    /\ task_state[t] = "SUBMITTED"
    /\ task_record[t]
    /\ t \notin canceled
    /\ receipt[t] = "none"
    /\ executions[t] < MaxExecutions
    /\ task_state' = [task_state EXCEPT ![t] = "RUNNING"]
    /\ executions' = [executions EXCEPT ![t] = executions[t] + 1]
    /\ UNCHANGED <<%CLOCK_NAME%, phase, status, task_record, canceled, receipt, adopted, acked, notice, reauthorized>>

TaskCompleteTask(t) ==
    /\ task_state[t] = "RUNNING"
    /\ t \notin canceled
    /\ receipt[t] = "none"
    /\ task_state' = [task_state EXCEPT ![t] = "DONE"]
    /\ task_record' = [task_record EXCEPT ![t] = FALSE]
    /\ receipt' = [receipt EXCEPT ![t] = "SUCCEEDED"]
    /\ notice' = [notice EXCEPT ![t] = "pending"]
    /\ UNCHANGED <<%CLOCK_NAME%, phase, status, canceled, adopted, acked, executions, reauthorized>>

TaskLoseCompletionNotice(t) ==
    /\ notice[t] = "pending"
    /\ notice' = [notice EXCEPT ![t] = "lost"]
    /\ UNCHANGED <<%CLOCK_NAME%, phase, status, task_state, task_record, canceled, receipt, adopted, acked, executions, reauthorized>>

ControllerDeliverCompletionNotice(t) ==
    /\ phase = "UP"
    /\ notice[t] = "pending"
    /\ receipt[t] = "SUCCEEDED"
    /\ %CLOCK_NAME% < ResultHorizon
    /\ notice' = [notice EXCEPT ![t] = "delivered"]
    /\ adopted' = adopted \cup {t}
    /\ status' = [status EXCEPT ![t] = "DONE"]
    /\ UNCHANGED <<%CLOCK_NAME%, phase, task_state, task_record, canceled, receipt, acked, executions, reauthorized>>

TaskCancelTask(t) ==
    /\ phase = "UP"
    /\ t \notin canceled
    /\ task_state[t] \notin {"DONE", "CANCELED"}
    /\ receipt[t] = "none"
    /\ status' = [status EXCEPT ![t] = "CANCELED"]
    /\ task_state' = [task_state EXCEPT ![t] = "CANCELED"]
    /\ canceled' = canceled \cup {t}
    /\ UNCHANGED <<%CLOCK_NAME%, phase, task_record, receipt, adopted, acked, notice, executions, reauthorized>>

Next ==
    \/ Tick
    \/ \E t \in Tasks : ControllerSubmitTask(t)
    \/ \E t \in Tasks : TaskCreateRecord(t)
    \/ \E t \in Tasks : ControllerCancelBeforeSubmit(t)
    \/ \E t \in Tasks : ControllerExpirePendingSubmit(t)
    \/ \E t \in Tasks : ControllerReauthorizeSubmit(t)
    \/ \E t \in Tasks : TaskStartExecution(t)
    \/ \E t \in Tasks : TaskCompleteTask(t)
    \/ \E t \in Tasks : TaskLoseCompletionNotice(t)
    \/ \E t \in Tasks : ControllerDeliverCompletionNotice(t)
    \/ \E t \in Tasks : ControllerAckTerminal(t)
    \/ \E t \in Tasks : ControllerCollectAckedTerminal(t)
    \/ \E t \in Tasks : TaskCancelTask(t)
    \/ ControllerCrash
    \/ ControllerRecover
    \/ \E t \in Tasks : ControllerExpireLiveRecord(t)

Spec == Init /\ [][Next]_vars

\* Negative control for the §4.3 retention mechanism. The verified Next never
\* drops a completed task's retained TerminalReceipt inside the 7-day window.
\* This fault action does exactly that, so ControllerFaultySpec can reach
\* UNKNOWN, reauthorize the already completed task and violate
\* ClusterInv_NoDuplicateExecutionOnReauthorization. It is deliberately absent
\* from Next.
ControllerLoseTerminalReceipt(t) ==
    /\ phase = "UP"
    /\ receipt[t] = "SUCCEEDED"
    /\ task_state[t] = "DONE"
    /\ t \notin adopted
    /\ t \notin acked
    /\ %CLOCK_NAME% < ResultHorizon
    /\ receipt' = [receipt EXCEPT ![t] = "none"]
    /\ UNCHANGED <<%CLOCK_NAME%, phase, status, task_state, task_record, canceled,
                   adopted, acked, notice, executions, reauthorized>>

ControllerFaultyNext ==
    \/ Next
    \/ \E t \in Tasks : ControllerLoseTerminalReceipt(t)

ControllerFaultySpec == Init /\ [][ControllerFaultyNext]_vars

\* Cancellation is sticky: no action can move a cancelled task back to a live
\* state.
ClusterInv_NoResurrectionAfterCancel ==
    \A t \in Tasks : t \in canceled => (status[t] = "CANCELED" /\ task_state[t] = "CANCELED")

\* The retained TerminalReceipt is what blocks ReauthorizeSubmit after a lost
\* notice or crash. Removing that retention makes recovery record UNKNOWN and
\* reauthorize an already completed task, so executions[t] exceeds one.
ClusterInv_NoDuplicateExecutionOnReauthorization ==
    \A t \in Tasks : executions[t] <= 1

====
`
