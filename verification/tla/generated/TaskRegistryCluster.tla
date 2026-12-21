---- MODULE TaskRegistryCluster ----
EXTENDS Naturals, FiniteSets

Claims == {"c1", "c2", "c3"}
Workers == {"w1", "w2"}

\* Declared reply domains: ClaimSlot in {"Granted"}, ReleaseSlot in {"Freed"}

VARIABLES pending, canceled, closed, close_reason, reserved,
          lease_pool, rpc_inflight, issued, release_acked,
          queued, paused, drain_holder, superseded

vars == <<pending, canceled, closed, close_reason, reserved,
          lease_pool, rpc_inflight, issued, release_acked,
          queued, paused, drain_holder, superseded>>

NONE == "none"
ClosedReasons == {"Freed", "Reservation", "Closed", "Superseded"}

Ops == {"ClaimSlot", "ReleaseSlot"}
ReplyValues == {"Freed", "Granted", "none"}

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
