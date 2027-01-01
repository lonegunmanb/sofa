--------------------------- MODULE RunActorWritablePaths ---------------------------
(* Standalone L3 model for RunActor GrantedWritablePaths forensic invariants.

   Issue #208 fixed MergeRework dropping temporary writable_paths grants across an
   epoch advance. Issue #209 extends the proof obligation to every node re-entry
   transition: MergeRework, TrapRework, Resume, and Diverge (Rerun).

   The model tracks, per node:
     epoch[n]             current execution epoch
     status[n]            node lifecycle status
     grants[n]            retained grants (replaces rec.GrantedWritablePaths)
     grantEpoch[n]        epoch fence (replaces rec.GrantedWritablePathsEpoch)
     grantedAt[n][ep]     every path approved for node n during epoch ep
     lastDispatched[n]    effective allowlist dispatched in epoch[n] ({} until dispatched)

   Effective(n) mirrors session.ComputeEffectiveWritablePaths(initial, active):
     StaticPaths(n) \cup (IF grantEpoch[n] = epoch[n] THEN grants[n] ELSE {})
   and ActiveGrantedWritablePaths mirrors rec.activeGrantedWritablePaths().
*)
EXTENDS Naturals, FiniteSets, TLC

CONSTANT MaxEpoch

Nodes == {1, 2}
Statuses == {"Running", "Paused", "Succeeded", "Failed", "Parked", "Pending"}
GrantablePaths == {"gen/", "tmp/"}

StaticPaths(n) == IF n = 1 THEN {"src/"} ELSE {"tests/"}
AllPaths == StaticPaths(1) \cup StaticPaths(2) \cup GrantablePaths

VARIABLES epoch, status, grants, grantEpoch, grantedAt, lastDispatched

vars == <<epoch, status, grants, grantEpoch, grantedAt, lastDispatched>>

(* rec.activeGrantedWritablePaths(): grants only when owned by the current epoch. *)
ActiveGrantedWritablePaths(n) ==
    IF grantEpoch[n] = epoch[n] THEN grants[n] ELSE {}

(* session.ComputeEffectiveWritablePaths(initial, active). *)
Effective(n) == StaticPaths(n) \cup ActiveGrantedWritablePaths(n)

(* Whether node n was ever approved path p in any epoch. *)
GrantedBy(n, p) == \E ep \in 1..MaxEpoch : p \in grantedAt[n][ep]

(* Every path granted to node n in an epoch strictly earlier than its current epoch. *)
PriorGrants(n) ==
    {p \in GrantablePaths : \E ep \in 1..MaxEpoch : (ep < epoch[n]) /\ (p \in grantedAt[n][ep])}

Init ==
    /\ epoch = [n \in Nodes |-> 1]
    /\ status = [n \in Nodes |-> "Running"]
    /\ grants = [n \in Nodes |-> {}]
    /\ grantEpoch = [n \in Nodes |-> 0]
    /\ grantedAt = [n \in Nodes |-> [ep \in 1..MaxEpoch |-> {}]]
    /\ lastDispatched = [n \in Nodes |-> StaticPaths(n)]

(* Issue #167 grant approval while the node has a resolved scope. *)
Grant(n, p) ==
    /\ status[n] \in {"Running", "Paused", "Pending"}
    /\ p \in GrantablePaths
    /\ p \notin grants[n]
    /\ LET base == IF grantEpoch[n] = epoch[n] THEN grants[n] ELSE {}
       IN  /\ grants' = [grants EXCEPT ![n] = base \cup {p}]
           /\ grantEpoch' = [grantEpoch EXCEPT ![n] = epoch[n]]
           /\ grantedAt' = [grantedAt EXCEPT
                               ![n] = [grantedAt[n] EXCEPT
                                          ![epoch[n]] = grantedAt[n][epoch[n]] \cup {p}]]
           /\ UNCHANGED <<epoch, status, lastDispatched>>

(* Dispatch the node in its current epoch, recording the effective allowlist. *)
Dispatch(n) ==
    /\ status[n] = "Pending"
    /\ lastDispatched[n] = {}
    /\ lastDispatched' = [lastDispatched EXCEPT ![n] = Effective(n)]
    /\ status' = [status EXCEPT ![n] = "Running"]
    /\ UNCHANGED <<epoch, grants, grantEpoch, grantedAt>>

Complete(n) ==
    /\ status[n] = "Running"
    /\ status' = [status EXCEPT ![n] = "Succeeded"]
    /\ UNCHANGED <<epoch, grants, grantEpoch, grantedAt, lastDispatched>>

Fail(n) ==
    /\ status[n] = "Running"
    /\ status' = [status EXCEPT ![n] = "Failed"]
    /\ UNCHANGED <<epoch, grants, grantEpoch, grantedAt, lastDispatched>>

ParkTrap(n) ==
    /\ status[n] = "Running"
    /\ status' = [status EXCEPT ![n] = "Parked"]
    /\ UNCHANGED <<epoch, grants, grantEpoch, grantedAt, lastDispatched>>

Pause(n) ==
    /\ status[n] = "Running"
    /\ status' = [status EXCEPT ![n] = "Paused"]
    /\ UNCHANGED <<epoch, grants, grantEpoch, grantedAt, lastDispatched>>

ResumePaused(n) ==
    /\ status[n] = "Paused"
    /\ status' = [status EXCEPT ![n] = "Running"]
    /\ UNCHANGED <<epoch, grants, grantEpoch, grantedAt, lastDispatched>>

(* Merge rework: source epoch advances and the active grants must be re-owned. *)
MergeRework(n) ==
    /\ status[n] = "Succeeded"
    /\ epoch[n] < MaxEpoch
    /\ LET nextEpoch == epoch[n] + 1
           keepMerge == (grantEpoch[n] = epoch[n]) /\ (grants[n] # {})
       IN  /\ epoch' = [epoch EXCEPT ![n] = nextEpoch]
           /\ grants' = [grants EXCEPT ![n] = IF keepMerge THEN grants[n] ELSE {}]
           /\ grantEpoch' = [grantEpoch EXCEPT ![n] = IF keepMerge THEN nextEpoch ELSE 0]
           /\ status' = [status EXCEPT ![n] = "Pending"]
           /\ lastDispatched' = [lastDispatched EXCEPT ![n] = {}]
           /\ UNCHANGED grantedAt

(* Trap rework: caller/target resets into the next epoch and must keep active grants. *)
TrapRework(n) ==
    /\ status[n] = "Parked"
    /\ epoch[n] < MaxEpoch
    /\ LET nextEpoch == epoch[n] + 1
           keepTrap == (grantEpoch[n] = epoch[n]) /\ (grants[n] # {})
       IN  /\ epoch' = [epoch EXCEPT ![n] = nextEpoch]
           /\ grants' = [grants EXCEPT ![n] = IF keepTrap THEN grants[n] ELSE {}]
           /\ grantEpoch' = [grantEpoch EXCEPT ![n] = IF keepTrap THEN nextEpoch ELSE 0]
           /\ status' = [status EXCEPT ![n] = "Pending"]
           /\ lastDispatched' = [lastDispatched EXCEPT ![n] = {}]
           /\ UNCHANGED grantedAt

(* Failed-node resume: prepareResumeFailedNode advances the epoch and must carry grants. *)
Resume(n) ==
    /\ status[n] = "Failed"
    /\ epoch[n] < MaxEpoch
    /\ LET nextEpoch == epoch[n] + 1
           keepResume == (grantEpoch[n] = epoch[n]) /\ (grants[n] # {})
       IN  /\ epoch' = [epoch EXCEPT ![n] = nextEpoch]
           /\ grants' = [grants EXCEPT ![n] = IF keepResume THEN grants[n] ELSE {}]
           /\ grantEpoch' = [grantEpoch EXCEPT ![n] = IF keepResume THEN nextEpoch ELSE 0]
           /\ status' = [status EXCEPT ![n] = "Pending"]
           /\ lastDispatched' = [lastDispatched EXCEPT ![n] = {}]
           /\ UNCHANGED grantedAt

(* Operator divergence/rerun: reset a finished node into a fresh epoch with its grants. *)
Diverge(n) ==
    /\ status[n] \in {"Succeeded", "Failed"}
    /\ epoch[n] < MaxEpoch
    /\ LET nextEpoch == epoch[n] + 1
           keepDiverge == (grantEpoch[n] = epoch[n]) /\ (grants[n] # {})
       IN  /\ epoch' = [epoch EXCEPT ![n] = nextEpoch]
           /\ grants' = [grants EXCEPT ![n] = IF keepDiverge THEN grants[n] ELSE {}]
           /\ grantEpoch' = [grantEpoch EXCEPT ![n] = IF keepDiverge THEN nextEpoch ELSE 0]
           /\ status' = [status EXCEPT ![n] = "Pending"]
           /\ lastDispatched' = [lastDispatched EXCEPT ![n] = {}]
           /\ UNCHANGED grantedAt

Next ==
    \/ \E n \in Nodes, p \in GrantablePaths : Grant(n, p)
    \/ \E n \in Nodes : Dispatch(n)
    \/ \E n \in Nodes : Complete(n)
    \/ \E n \in Nodes : Fail(n)
    \/ \E n \in Nodes : ParkTrap(n)
    \/ \E n \in Nodes : Pause(n)
    \/ \E n \in Nodes : ResumePaused(n)
    \/ \E n \in Nodes : MergeRework(n)
    \/ \E n \in Nodes : TrapRework(n)
    \/ \E n \in Nodes : Resume(n)
    \/ \E n \in Nodes : Diverge(n)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ epoch \in [Nodes -> 1..MaxEpoch]
    /\ status \in [Nodes -> Statuses]
    /\ grants \in [Nodes -> SUBSET GrantablePaths]
    /\ grantEpoch \in [Nodes -> 0..MaxEpoch]
    /\ grantedAt \in [Nodes -> [1..MaxEpoch -> SUBSET GrantablePaths]]
    /\ lastDispatched \in [Nodes -> SUBSET AllPaths]
    /\ \A n \in Nodes : grantEpoch[n] <= epoch[n]
    /\ \A n \in Nodes : lastDispatched[n] \subseteq StaticPaths(n) \cup GrantablePaths

(* For every node n and every dispatched epoch ep2 > ep1, every path granted to n in
   ep1 remains present in the effective writable_paths dispatched in ep2.

   grantedAt is the per-epoch grant log and PriorGrants(n) is the union of every
   grant approved in an epoch strictly before epoch[n]. lastDispatched[n] is the
   effective allowlist dispatched in epoch[n], so requiring PriorGrants(n) to be a
   subset of lastDispatched[n] at every state captures the pairwise ep1 < ep2
   obligation over every reachable dispatch. *)
GrantedWritablePathsMonotonicAcrossEpochs ==
    \A n \in Nodes :
        (lastDispatched[n] # {}) => (PriorGrants(n) \subseteq lastDispatched[n])

(* A grant approved for node n1 never leaks into any sibling node n2 # n1. *)
GrantedWritablePathsNodeIsolated ==
    \A n1 \in Nodes :
        \A n2 \in Nodes :
            (n1 # n2) =>
                (\A p \in GrantablePaths :
                    ((GrantedBy(n1, p) /\ ~GrantedBy(n2, p)) =>
                        ((p \notin Effective(n2)) /\ (p \notin grants[n2]) /\
                         (p \notin lastDispatched[n2]))))

(* Negated witnesses enabled individually by the Go harness to prove non-vacuity. *)
NoCrossEpochGrantedDispatch ==
    ~(\E n \in Nodes : (epoch[n] > 1) /\ (PriorGrants(n) # {}) /\ (lastDispatched[n] # {}))

NoCrossEpochSingleNodeGrant ==
    ~(\E n \in Nodes :
        (epoch[n] > 1) /\ (lastDispatched[n] # {}) /\
        (PriorGrants(n) \subseteq lastDispatched[n]) /\ (Cardinality(PriorGrants(n)) >= 1))

NoSiblingIsolationWitness ==
    ~(\E n1, n2 \in Nodes, p \in GrantablePaths :
        (n1 # n2) /\ (GrantedBy(n1, p)) /\ (~GrantedBy(n2, p)) /\
        (p \in lastDispatched[n1]) /\ (epoch[n2] > 1) /\
        (lastDispatched[n2] # {}) /\ (p \notin lastDispatched[n2]))

=============================================================================
