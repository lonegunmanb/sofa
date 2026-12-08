# Contract — `internal/actor/process/domain` (pure scheduler core)

`hookspurity`-clean (`HP001`–`HP005`, zero findings) and free of `context`, `time`, `os`, Dapr, and
`wontonsched` mutation. Every method is a **value receiver** returning `(State, verdict)`; nothing
blocks, nothing logs, nothing reads a clock.

## 1. Types

```go
type Status string // NONE | HEALTHY | SUSPECT | DEAD (DEAD is absorbing)

type Resources struct { MilliCPU, MemoryBytes int64; GPUCount int; Devices []string }
func (r Resources) Tuple() wontonsched.ResourceTuple
func (r Resources) Add(other Resources) Resources

type ProcessRecord struct { ProcessID string; Status Status; MaxConcurrency int; Allocatable Resources;
    RegisteredAt, LastHeartbeatAt int64; Reason, Architecture string; Labels map[string]string }
func (p ProcessRecord) Clone() ProcessRecord

type SlotLease struct { LeaseID, ClaimKey, ProcessID string; Resources Resources; Devices []string; GrantedAt int64 }
type PendingClaim struct { ClaimKey, ProcessID string; Resources Resources; RequestedAt int64 }
type DrainReservation struct { Claim, ProcessID string; Epoch uint64; ReservedAt int64 }
type DeadNotice struct { MessageID, OwnerType, OwnerID, ProcessID, LeaseID string; CreatedAt int64 }

func DeadNoticeID(ownerType, ownerID, processID, leaseID string) string // "dead|<ownerType>|<ownerID>|<processID>|<leaseID>"
```

## 2. Requests

```go
type RegisterRequest struct { ProcessID string; MaxConcurrency int; Allocatable Resources; Architecture string; Labels map[string]string }
type ClaimRequest    struct { ClaimKey, ProcessID string; Resources Resources }
type ReleaseRequest  struct { ClaimKey, ProcessID string }
type DrainRequest    struct { ClaimKey, ProcessID string }
type ProbeRequest    struct { ProcessID string; Nonce uint64; Healthy bool }
type PlaceRequest    struct { ClaimKey string; Resources Resources; RequireGPU bool }
type PlaceResult     struct { ProcessID string; Placed bool; Reason string } // placed | no_capacity | no_healthy_worker
type ListResult      struct { ProcessIDs []string; DrainPhase string; DrainEpoch uint64 } // sorted
```

## 3. Transitions (total; one verdict per outcome)

| Method | Verdicts | Post-condition |
| :--- | :--- | :--- |
| `Register(req, now)` | `RegisterAccepted` · `RegisterRefreshed` · `RegisterDeadRejected` | `DEAD` is absorbing; accepted seeds `MaxConcurrency`/`Allocatable`/`RegisteredAt`; refresh overwrites capacity and heals `SUSPECT → HEALTHY` |
| `Heartbeat(processID, now)` | `HeartbeatAccepted` · `HeartbeatUnknown` · `HeartbeatDeadRejected` | accepted heals `SUSPECT → HEALTHY` and bumps `ProbeNonce` |
| `Suspect(processID, reason, now)` | `SuspectMarked` · `SuspectIgnored` | only `HEALTHY → SUSPECT`; bumps `ProbeNonce` |
| `Claim(req, now)` | `ClaimGranted` · `ClaimIdempotent` · `ClaimDrainBlocked` · `ClaimRejected` | status/slot/drain only (resource fit lives in `Place`); append-only leases; `NextLeaseSeq++` |
| `Release(req, now)` | `ReleaseFreed` · `ReleaseReservation` · `ReleaseAlreadyEmpty` | a reservation release closes `Drain` and bumps `DrainEpoch` |
| `ReserveDrain(req, now)` | `DrainReserved` · `DrainRejected` | one global fence; requires a `HEALTHY` worker and an unheld claim; bumps `DrainEpoch` |
| `Probe(req, now)` | `ProbeHealed` · `ProbeFailed` · `ProbeStale` · `ProbeNoop` | `ProbeStale` when `req.Nonce != record.ProbeNonce`; failure retires the worker, drops its leases into `DeadNotices` and closes a fenced drain |
| `SweepDrain(epoch)` | `SweepApplied` · `SweepSkipped` | applies only for `Drain.Epoch == epoch` and an open fence |
| `AckNotice(messageID)` | `AckDelivered` · `AckStale` | removes one `DeadNotice` |

## 4. Reads

| Method | Contract |
| :--- | :--- |
| `PendingNotices()` | copy of `DeadNotices`, stable order |
| `ListProcesses()` | `ProcessIDs` sorted lexicographically, plus the drain projection |
| `Place(req)` | wraps `wontonsched.SelectCandidate(req, candidates, wontonsched.ScoringBinPack)`; only `HEALTHY` records become candidates; **never mutates** |
| `SortedLeaseIDs()` | deterministic lease iteration for tests/reports |

## 5. Invariants the tests pin

1. `DEAD` is absorbing for `Register`, `Heartbeat`, `Suspect`, `Claim`, `ReserveDrain`.
2. `MaxConcurrency` is dynamic: `SetSlots(10)` grants 10, a later `Register(MaxConcurrency: 1)` shrinks
   the pool and blocks the 2nd claim.
3. Claim is idempotent per `(claim, process)` and rejects a cross-owner replay.
4. Heartbeat rotates `ProbeNonce`; a probe with an old nonce is `ProbeStale` and mutates nothing.
5. A probe failure clears load, appends one `DeadNotice` per dropped lease, and `AckNotice` removes it.
6. An open drain reservation blocks **every** claim regardless of worker; `SweepDrain` closes only the
   reminded epoch.
7. `Place` reproduces `wontonsched`'s bin-pack choice (deterministic tie-break: lower id) and skips
   non-`HEALTHY` workers.
8. `Clone()` is deep: mutating a clone's maps/records/slices never touches the original.

## 6. Purity rules

- `HP001`: no goroutines, channels, `sync`, `atomic`.
- `HP002`: no `context`, `os`, `syscall`, `unsafe`, `reflect`, `net`, `runtime`, `log`, no
  `internal/actorrt`/`daprhost`/`actor/relay`.
- `HP004`: no `time.Now`/`time.Since`; callers pass `nowUnixNano int64`.
- `HP005`: no pointer receiver anywhere in the package (`State` holds maps and slices and must stay a
  value type).
