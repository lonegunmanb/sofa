---- MODULE MergeRegistryCluster ----
EXTENDS Naturals, Sequences, FiniteSets

Claims == {"c1", "c2"}
Tickets == {"t1", "t2"}
Workers == {"w1"}

MaxFaults == 2
MaxOutbox == 2
MaxQueue == 2

\* Declared reply domains: ClaimSlot in {"Granted", "Saturated"}, ReleaseSlot in {"Freed", "Failed"}, ReportSuspect in {"Marked"}

NONE == "none"

Ops == {"ClaimSlot", "ReleaseSlot", "ReportSuspect"}
ReplyValues == {"Failed", "Freed", "Granted", "Marked", "Saturated", "none"}

TicketClaim(t) ==
    CASE t = "t1" -> "c1"
  [] t = "t2" -> "c2"

StatusOf(w) == IF w \in Workers THEN worker_status[w] ELSE NONE

Notices == [op : {"OnWorkerDead"}, claim : Claims]
Results == [op : {"MergeResult"}, ticket : Tickets]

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

VARIABLES queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
          registry_outbox, worker_status, claim_held, claim_worker,
          rpc_inflight, fault_budget, quiet

vars == <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
          registry_outbox, worker_status, claim_held, claim_worker,
          rpc_inflight, fault_budget, quiet>>

TypeOK ==
    /\ queue \in Seq(Tickets)
    /\ Len(queue) <= MaxQueue
    /\ in_flight \in Tickets \cup {NONE}
    /\ in_flight_claim \in Claims \cup {NONE}
    /\ pending_releases \in SUBSET Claims
    /\ merge_outbox \in Seq(Results)
    /\ Len(merge_outbox) <= MaxOutbox
    /\ registry_outbox \in Seq(Notices)
    /\ Len(registry_outbox) <= MaxOutbox
    /\ worker_status \in [Workers -> {"HEALTHY", "SUSPECT", "DEAD"}]
    /\ claim_held \in [Claims -> BOOLEAN]
    /\ claim_worker \in [Claims -> Workers \cup {NONE}]
    /\ rpc_inflight \in SUBSET RPCSet
    /\ fault_budget \in 0..MaxFaults
    /\ quiet \in BOOLEAN

Init ==
    /\ queue = << "t1", "t2" >>
    /\ in_flight = NONE
    /\ in_flight_claim = NONE
    /\ pending_releases = {}
    /\ merge_outbox = <<>>
    /\ registry_outbox = <<>>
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
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, fault_budget, quiet>>

RegistrySaturateClaim(c, w) ==
    /\ RPCRequest("ClaimSlot", c, w) \in rpc_inflight
    /\ claim_held[c] \/ worker_status[w] # "HEALTHY"
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ClaimSlot", c, w)}) \cup {RPCReply("ClaimSlot", c, w, "Saturated")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, claim_held, claim_worker, fault_budget, quiet>>

RegistryServeRelease(c, w) ==
    /\ RPCRequest("ReleaseSlot", c, w) \in rpc_inflight
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ReleaseSlot", c, w)}) \cup {RPCReply("ReleaseSlot", c, w, "Freed")}
    /\ claim_held' = [claim_held EXCEPT ![c] = FALSE]
    /\ claim_worker' = [claim_worker EXCEPT ![c] = NONE]
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, fault_budget, quiet>>

RegistryFailRelease(c, w) ==
    /\ RPCRequest("ReleaseSlot", c, w) \in rpc_inflight
    /\ fault_budget > 0
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ReleaseSlot", c, w)}) \cup {RPCReply("ReleaseSlot", c, w, "Failed")}
    /\ fault_budget' = fault_budget - 1
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, claim_held, claim_worker, quiet>>

RegistryServeSuspect(c, w) ==
    /\ RPCRequest("ReportSuspect", c, w) \in rpc_inflight
    /\ worker_status[w] = "HEALTHY"
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ReportSuspect", c, w)}) \cup {RPCReply("ReportSuspect", c, w, "Marked")}
    /\ worker_status' = [worker_status EXCEPT ![w] = "SUSPECT"]
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, claim_held, claim_worker, fault_budget, quiet>>

RegistryAckSuspect(c, w) ==
    /\ RPCRequest("ReportSuspect", c, w) \in rpc_inflight
    /\ worker_status[w] # "HEALTHY"
    /\ rpc_inflight' = (rpc_inflight \ {RPCRequest("ReportSuspect", c, w)}) \cup {RPCReply("ReportSuspect", c, w, "Marked")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, claim_held, claim_worker, fault_budget, quiet>>

RegistryRetireWorker(w) ==
    /\ worker_status[w] = "SUSPECT"
    /\ worker_status' = [worker_status EXCEPT ![w] = "DEAD"]
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

RegistryEnqueueNotice(c) ==
    /\ claim_held[c]
    /\ claim_worker[c] \in Workers
    /\ StatusOf(claim_worker[c]) = "DEAD"
    /\ Len(registry_outbox) < MaxOutbox
    /\ [op |-> "OnWorkerDead", claim |-> c] \notin { registry_outbox[i] : i \in DOMAIN registry_outbox }
    /\ registry_outbox' = Append(registry_outbox, [op |-> "OnWorkerDead", claim |-> c])
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   worker_status, claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

\* ---------------------------------------------------------------------------
\* MergeActor: dispatches under the single-flight claim gate, launches, completes
\* and compensates, and drains the registry notice outbox head-of-line.
\* ---------------------------------------------------------------------------

MergeTryDispatch(t, w) ==
    /\ Len(queue) > 0
    /\ Head(queue) = t
    /\ in_flight = NONE
    /\ ClaimHandshakes = {}
    /\ rpc_inflight' = rpc_inflight \cup {RPCRequest("ClaimSlot", TicketClaim(t), w)}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, claim_held, claim_worker, fault_budget, quiet>>

MergeLaunchAccepted(t, w) ==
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
    /\ UNCHANGED <<pending_releases, merge_outbox, registry_outbox, worker_status,
                   claim_held, claim_worker, fault_budget, quiet>>

MergeLaunchRejected(t, w) ==
    /\ Len(queue) > 0
    /\ Head(queue) = t
    /\ in_flight = NONE
    /\ RPCReply("ClaimSlot", TicketClaim(t), w, "Granted") \in rpc_inflight
    /\ (worker_status[w] # "HEALTHY" \/ claim_worker[TicketClaim(t)] # w)
    /\ rpc_inflight' = (rpc_inflight \ {RPCReply("ClaimSlot", TicketClaim(t), w, "Granted")})
                       \cup {RPCRequest("ReleaseSlot", TicketClaim(t), w)}
                       \cup (IF worker_status[w] = "HEALTHY" THEN {} ELSE {RPCRequest("ReportSuspect", TicketClaim(t), w)})
    /\ pending_releases' = pending_releases \cup {TicketClaim(t)}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, merge_outbox, registry_outbox,
                   worker_status, claim_held, claim_worker, fault_budget, quiet>>

MergeClaimSaturated(t, w) ==
    /\ Len(queue) > 0
    /\ Head(queue) = t
    /\ in_flight = NONE
    /\ RPCReply("ClaimSlot", TicketClaim(t), w, "Saturated") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {RPCReply("ClaimSlot", TicketClaim(t), w, "Saturated")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, claim_held, claim_worker, fault_budget, quiet>>

MergeCompleteCandidate(t) ==
    /\ in_flight = t
    /\ in_flight_claim # NONE
    /\ claim_held[in_flight_claim]
    /\ claim_worker[in_flight_claim] \in Workers
    /\ StatusOf(claim_worker[in_flight_claim]) = "HEALTHY"
    /\ Len(merge_outbox) < MaxOutbox
    /\ in_flight' = NONE
    /\ in_flight_claim' = NONE
    /\ pending_releases' = pending_releases \cup {in_flight_claim}
    /\ merge_outbox' = Append(merge_outbox, [op |-> "MergeResult", ticket |-> t])
    /\ rpc_inflight' = rpc_inflight \cup {RPCRequest("ReleaseSlot", in_flight_claim, claim_worker[in_flight_claim])}
    /\ UNCHANGED <<queue, registry_outbox, worker_status, claim_held, claim_worker, fault_budget, quiet>>

MergeReleaseResponse(c, w) ==
    /\ RPCReply("ReleaseSlot", c, w, "Freed") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {RPCReply("ReleaseSlot", c, w, "Freed")}
    /\ pending_releases' = pending_releases \ {c}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, merge_outbox, registry_outbox,
                   worker_status, claim_held, claim_worker, fault_budget, quiet>>

MergeReleaseFailed(c, w) ==
    /\ RPCReply("ReleaseSlot", c, w, "Failed") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {RPCReply("ReleaseSlot", c, w, "Failed")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, claim_held, claim_worker, fault_budget, quiet>>

MergeRetryPendingReleases(c, w) ==
    /\ c \in pending_releases
    /\ ReleasePackets(c) = {}
    /\ rpc_inflight' = rpc_inflight \cup {RPCRequest("ReleaseSlot", c, w)}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, claim_held, claim_worker, fault_budget, quiet>>

MergeSuspectResponse(c, w) ==
    /\ RPCReply("ReportSuspect", c, w, "Marked") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {RPCReply("ReportSuspect", c, w, "Marked")}
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, claim_held, claim_worker, fault_budget, quiet>>

MergeConsumeNotice(c) ==
    /\ Len(registry_outbox) > 0
    /\ Head(registry_outbox) = [op |-> "OnWorkerDead", claim |-> c]
    /\ in_flight_claim # c
    /\ registry_outbox' = Tail(registry_outbox)
    /\ pending_releases' = IF claim_held[c] THEN pending_releases \cup {c} ELSE pending_releases
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, merge_outbox, worker_status,
                   claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

MergeConsumeNoticeInFlight(c) ==
    /\ Len(registry_outbox) > 0
    /\ Head(registry_outbox) = [op |-> "OnWorkerDead", claim |-> c]
    /\ in_flight_claim = c
    /\ in_flight \in Tickets
    /\ Len(queue) < MaxQueue
    /\ registry_outbox' = Tail(registry_outbox)
    /\ queue' = Append(queue, in_flight)
    /\ in_flight' = NONE
    /\ in_flight_claim' = NONE
    /\ pending_releases' = IF claim_held[c] THEN pending_releases \cup {c} ELSE pending_releases
    /\ UNCHANGED <<merge_outbox, worker_status, claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

MergeSettleAckOutbox ==
    /\ Len(merge_outbox) > 0
    /\ merge_outbox' = Tail(merge_outbox)
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, registry_outbox,
                   worker_status, claim_held, claim_worker, rpc_inflight, fault_budget, quiet>>

\* Quiesce marks the environment assumption "no new ticket is injected", which
\* is what the cluster liveness property quantifies over.
Quiesce ==
    /\ quiet = FALSE
    /\ quiet' = TRUE
    /\ UNCHANGED <<queue, in_flight, in_flight_claim, pending_releases, merge_outbox,
                   registry_outbox, worker_status, claim_held, claim_worker,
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
    \/ \E t \in Tickets, w \in Workers : MergeTryDispatch(t, w)
    \/ \E t \in Tickets, w \in Workers : MergeLaunchAccepted(t, w)
    \/ \E t \in Tickets, w \in Workers : MergeLaunchRejected(t, w)
    \/ \E t \in Tickets, w \in Workers : MergeClaimSaturated(t, w)
    \/ \E t \in Tickets : MergeCompleteCandidate(t)
    \/ \E c \in Claims, w \in Workers : MergeReleaseResponse(c, w)
    \/ \E c \in Claims, w \in Workers : MergeReleaseFailed(c, w)
    \/ \E c \in Claims, w \in Workers : MergeRetryPendingReleases(c, w)
    \/ \E c \in Claims, w \in Workers : MergeSuspectResponse(c, w)
    \/ \E c \in Claims : MergeConsumeNotice(c)
    \/ \E c \in Claims : MergeConsumeNoticeInFlight(c)
    \/ MergeSettleAckOutbox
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
    /\ WF_vars(\E t \in Tickets, w \in Workers : MergeTryDispatch(t, w))
    /\ WF_vars(\E t \in Tickets, w \in Workers : MergeLaunchAccepted(t, w))
    /\ WF_vars(\E t \in Tickets, w \in Workers : MergeLaunchRejected(t, w))
    /\ WF_vars(\E t \in Tickets, w \in Workers : MergeClaimSaturated(t, w))
    /\ WF_vars(\E t \in Tickets : MergeCompleteCandidate(t))
    /\ WF_vars(\E c \in Claims, w \in Workers : MergeReleaseResponse(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : MergeReleaseFailed(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : MergeRetryPendingReleases(c, w))
    /\ WF_vars(\E c \in Claims, w \in Workers : MergeSuspectResponse(c, w))
    /\ WF_vars(\E c \in Claims : MergeConsumeNotice(c))
    /\ WF_vars(\E c \in Claims : MergeConsumeNoticeInFlight(c))
    /\ WF_vars(MergeSettleAckOutbox)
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
           /\ Len(merge_outbox) = 0 /\ Len(registry_outbox) = 0
           /\ rpc_inflight = {})
        ~> (\A c \in Claims : claim_held[c] = FALSE)

====
