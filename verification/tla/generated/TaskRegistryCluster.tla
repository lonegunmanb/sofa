---- MODULE TaskRegistryCluster ----
EXTENDS Naturals, FiniteSets

Claims == {"c1", "c2"}
Workers == {"w1", "w2"}

\* Declared reply domains: ClaimSlot in {"Granted"}, ReleaseSlot in {"Freed"}

VARIABLES pending, canceled, closed, close_reason, reserved,
          lease_pool, rpc_inflight, issued, release_acked

vars == <<pending, canceled, closed, close_reason, reserved,
          lease_pool, rpc_inflight, issued, release_acked>>

NONE == "none"
ClosedReasons == {"Freed", "Reservation", "Closed"}

Ops == {"ClaimSlot", "ReleaseSlot"}
ReplyValues == {"Freed", "Granted", "none"}

LeaseRecords == [claim : Claims, worker : Workers]
LeaseOf(c) == { l \in lease_pool : l.claim = c }
Leased(c) == LeaseOf(c) # {}
ReservedOf(c) == { r \in reserved : r.claim = c }
HasReservation(c) == ReservedOf(c) # {}
ReservedWorkers(c) ==
    { w \in Workers : \E r \in reserved : r.claim = c /\ r.worker = w }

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

\* ---------------------------------------------------------------------------
\* TaskActor: enqueues locally, requests a registry reservation, accepts the
\* granted lease, and releases either a held lease or a cancelled claim.
\* ---------------------------------------------------------------------------

TaskEnqueue(c) ==
    /\ c \notin closed
    /\ c \notin canceled
    /\ c \notin release_acked
    /\ c \notin pending
    /\ ~HasReservation(c)
    /\ LeaseOf(c) = {}
    /\ pending' = pending \cup {c}
    /\ UNCHANGED <<canceled, closed, close_reason, reserved,
                   lease_pool, rpc_inflight, issued, release_acked>>

TaskCancel(c) ==
    /\ c \notin closed
    /\ c \notin canceled
    /\ (c \in pending \/ HasReservation(c) \/ Leased(c))
    /\ canceled' = canceled \cup {c}
    /\ UNCHANGED <<pending, closed, close_reason, reserved,
                   lease_pool, rpc_inflight, issued, release_acked>>

TaskRequestClaim(c) ==
    /\ c \in pending
    /\ ~HasReservation(c)
    /\ c \notin canceled
    /\ c \notin closed
    /\ LeaseOf(c) = {}
    /\ ClaimRequest(c) \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}
    /\ issued' = issued \cup {c}
    /\ UNCHANGED <<pending, canceled, closed, close_reason, reserved,
                   lease_pool, release_acked>>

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
    /\ UNCHANGED <<canceled, closed, close_reason, issued, release_acked>>

TaskRequestRelease(c) ==
    /\ (c \in canceled \/ Leased(c))
    /\ c \notin closed
    /\ ReleaseRequest(c) \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {ReleaseRequest(c)}
    /\ UNCHANGED <<pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, release_acked>>

TaskAcceptFreed(c) ==
    /\ ReleaseReply(c, "Freed") \in rpc_inflight
    /\ rpc_inflight' = rpc_inflight \ {ReleaseReply(c, "Freed")}
    /\ release_acked' = release_acked \cup {c}
    /\ UNCHANGED <<pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued>>

\* A retry of the original ClaimSlot can arrive after a normal lease release.
\* The ClosedClaims tombstone must reject it; if the release path forgot to
\* write that tombstone the duplicate re-reserves and re-leases the claim, and
\* the closure invariants below witness the missing normal-release tombstone.
NetworkReplayClaim(c) ==
    /\ c \in issued
    /\ c \in release_acked
    /\ ~Leased(c)
    /\ ~HasReservation(c)
    /\ ClaimRequest(c) \notin rpc_inflight
    /\ \A w \in Workers : ClaimReply(c, w, "Granted") \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}
    /\ UNCHANGED <<pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, release_acked>>

\* A duplicate ClaimSlot retry is an ordinary network event. It can arrive
\* while a reservation or its grant reply is still outstanding, so the registry
\* may hold competing reservations for one claim on distinct workers. The
\* single-live-lease guard lives in TaskAcceptGrant, not in the number of
\* in-flight handshakes.
NetworkDuplicateClaim(c) ==
    /\ c \in issued
    /\ c \notin canceled
    /\ c \notin closed
    /\ LeaseOf(c) = {}
    /\ ReservedWorkers(c) # Workers
    /\ ClaimRequest(c) \notin rpc_inflight
    /\ rpc_inflight' = rpc_inflight \cup {ClaimRequest(c)}
    /\ UNCHANGED <<pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, release_acked>>

\* ---------------------------------------------------------------------------
\* ProcessRegistryActor: records an admitted reservation without touching the
\* task's local queue, rejects a closed claim, and closes through the three
\* distinct release traces.
\* ---------------------------------------------------------------------------

RegistryReserveClaim(c, w) ==
    /\ ClaimRequest(c) \in rpc_inflight
    /\ c \notin closed
    /\ [claim |-> c, worker |-> w] \notin reserved
    /\ LeaseOf(c) = {}
    /\ rpc_inflight' = (rpc_inflight \ {ClaimRequest(c)}) \cup {ClaimReply(c, w, "Granted")}
    /\ reserved' = reserved \cup {[claim |-> c, worker |-> w]}
    /\ UNCHANGED <<pending, canceled, closed, close_reason, lease_pool, issued,
                   release_acked>>

RegistryRejectClosed(c) ==
    /\ ClaimRequest(c) \in rpc_inflight
    /\ c \in closed
    /\ rpc_inflight' = rpc_inflight \ {ClaimRequest(c)}
    /\ UNCHANGED <<pending, canceled, closed, close_reason, reserved,
                   lease_pool, issued, release_acked>>

RegistryCloseFreed(c) ==
    /\ ReleaseRequest(c) \in rpc_inflight
    /\ Leased(c)
    /\ rpc_inflight' = (rpc_inflight \ {ReleaseRequest(c)}) \cup {ReleaseReply(c, "Freed")}
    /\ lease_pool' = { l \in lease_pool : l.claim # c }
    /\ reserved' = { r \in reserved : r.claim # c }
    /\ pending' = pending \ {c}
    /\ closed' = closed \cup {c}
    /\ close_reason' = [close_reason EXCEPT ![c] = "Freed"]
    /\ UNCHANGED <<canceled, issued, release_acked>>

RegistryCloseReservation(c) ==
    /\ ReleaseRequest(c) \in rpc_inflight
    /\ HasReservation(c)
    /\ ~Leased(c)
    /\ rpc_inflight' = (rpc_inflight \ {ReleaseRequest(c)}) \cup {ReleaseReply(c, "Freed")}
    /\ reserved' = { r \in reserved : r.claim # c }
    /\ pending' = pending \ {c}
    /\ closed' = closed \cup {c}
    /\ close_reason' = [close_reason EXCEPT ![c] = "Reservation"]
    /\ UNCHANGED <<canceled, lease_pool, issued, release_acked>>

RegistryCloseUnreached(c) ==
    /\ ReleaseRequest(c) \in rpc_inflight
    /\ c \in pending
    /\ ~HasReservation(c)
    /\ ~Leased(c)
    /\ rpc_inflight' = (rpc_inflight \ {ReleaseRequest(c)}) \cup {ReleaseReply(c, "Freed")}
    /\ pending' = pending \ {c}
    /\ closed' = closed \cup {c}
    /\ close_reason' = [close_reason EXCEPT ![c] = "Closed"]
    /\ UNCHANGED <<canceled, reserved, lease_pool, issued, release_acked>>

Next ==
    \/ \E c \in Claims : TaskEnqueue(c)
    \/ \E c \in Claims : TaskCancel(c)
    \/ \E c \in Claims : TaskRequestClaim(c)
    \/ \E c \in Claims, w \in Workers : RegistryReserveClaim(c, w)
    \/ \E c \in Claims : RegistryRejectClosed(c)
    \/ \E c \in Claims, w \in Workers : TaskAcceptGrant(c, w)
    \/ \E c \in Claims : TaskRequestRelease(c)
    \/ \E c \in Claims : RegistryCloseFreed(c)
    \/ \E c \in Claims : RegistryCloseReservation(c)
    \/ \E c \in Claims : RegistryCloseUnreached(c)
    \/ \E c \in Claims : TaskAcceptFreed(c)
    \/ \E c \in Claims : NetworkReplayClaim(c)
    \/ \E c \in Claims : NetworkDuplicateClaim(c)

Spec == Init
    /\ [][Next]_vars
    /\ WF_vars(\E c \in Claims : TaskEnqueue(c))
    /\ WF_vars(\E c \in Claims : TaskCancel(c))
    /\ WF_vars(\E c \in Claims : TaskRequestClaim(c))
    /\ WF_vars(\E c \in Claims, w \in Workers : RegistryReserveClaim(c, w))
    /\ WF_vars(\E c \in Claims : RegistryRejectClosed(c))
    /\ WF_vars(\E c \in Claims, w \in Workers : TaskAcceptGrant(c, w))
    /\ WF_vars(\E c \in Claims : TaskRequestRelease(c))
    /\ WF_vars(\E c \in Claims : RegistryCloseFreed(c))
    /\ WF_vars(\E c \in Claims : RegistryCloseReservation(c))
    /\ WF_vars(\E c \in Claims : RegistryCloseUnreached(c))
    /\ WF_vars(\E c \in Claims : TaskAcceptFreed(c))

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
    /\ UNCHANGED <<canceled, closed, close_reason, issued, release_acked>>

ClusterFaultyNext ==
    \/ Next
    \/ \E c \in Claims, w \in Workers : FaultyTaskAcceptGrant(c, w)

ClusterFaultySpec == Init /\ [][ClusterFaultyNext]_vars

\* 1. A ClaimKey can never hold more than one valid lease at a time. Competing
\*    reservations on distinct workers are reachable; TaskAcceptGrant's
\*    LeaseOf(c) = {} guard is what keeps this check non-vacuous.
ClusterInv_UniqueLease ==
    \A c \in Claims : Cardinality(LeaseOf(c)) <= 1

\* 2. A closed ClaimKey is never pending, reserved or leased again.
ClusterInv_ClosedNeverReopened ==
    \A c \in Claims : (c \in closed \/ c \in release_acked) =>
        (LeaseOf(c) = {} /\ c \notin pending /\ ~HasReservation(c))

\* 3. Freed, Reservation and Unreached closures share one post-state and a
\*    recorded reason, so no close path can silently differ.
ClusterInv_ReleaseConsistent ==
    \A c \in Claims :
        /\ (c \in closed => close_reason[c] \in ClosedReasons)
        /\ (c \notin closed => close_reason[c] = "none")
        /\ (c \in closed => LeaseOf(c) = {})
        /\ (c \in closed => c \notin pending)
        /\ (c \in closed => ~HasReservation(c))
        /\ (c \in release_acked => c \in closed)
        /\ (c \in release_acked => close_reason[c] \in ClosedReasons)
        /\ (c \in release_acked => LeaseOf(c) = {})
        /\ (c \in release_acked => c \notin pending)
        /\ (c \in release_acked => ~HasReservation(c))

\* 4. Every cancelled claim eventually reaches a zero-lease closed state.
ClusterLive_NoLeaseAfterCancel ==
    \A c \in Claims : (c \in canceled) ~> (c \in closed /\ LeaseOf(c) = {})

====
