# Contract: `internal/actor/merge/domain`

Pure decision logic for the merge queue. `cmd/hookspurity` enforces purity: no
`sync`, `context`, `os`, `time.Now`, package-level vars, or actor-runtime
imports (HP001–HP005). Only `fmt` and `strings` are used.

```go
type TicketKey struct {
    RunID, MergeNodeAddr string
    MergeEpoch           uint64
    SourceNodeAddr       string
    SourceEpoch          uint64
}

func NormalizeKey(k TicketKey) TicketKey
func (k TicketKey) Matches(other TicketKey) bool

type CancelFilter struct{ RunID, MergeNodeAddr, SourceNodeAddr string }

func (f CancelFilter) Matches(k TicketKey) bool

func ClaimKey(actorID, requestID string, attempt uint64) string
func NextClaimKey(actorID, requestID string, committedAttempts uint64) string

func LatestStamp(noticeEpoch, latestEpoch uint64, latestSHA, noticeSHA string, succeeded bool) (string, bool)
func AdvanceLatestTarget(latestEpoch uint64, latestSHA string, ticketEpoch uint64, candidateSHA string) (uint64, string)
```

## Guarantees

1. **Totality.** No function panics or returns an error; every input maps to an
   output (that is what lets the same code be modelled in TLA+).
2. **Determinism.** Equal inputs give equal outputs; no clock, entropy, map
   iteration or global state is consulted.
3. **No aliasing.** All values are scalars or immutable strings; no slice/map is
   accepted or returned.
4. **Wildcard semantics.** `CancelFilter` treats an empty (or whitespace-only)
   `MergeNodeAddr`/`SourceNodeAddr` as "any"; `RunID` is only wildcard when the
   caller passes an empty string, which `CancelByRun` rejects before the call.
5. **Stamping scope.** `LatestStamp` re-stamps only same-epoch successes with a
   non-blank authoritative tip; it never mutates its arguments.

## Behaviour pinned by the Actor

- `MergeActor.findActiveOrTerminalTicket` uses guarantee 2 for dedup across
  in-flight → queue → terminal history (newest first).
- `MergeActor`'s `mergePendingLeaseKey` uses `NextClaimKey`, so the key exists
  before the registry answers (guarantee 1).
- `MergeActor.ReportCandidateResult` uses `AdvanceLatestTarget` for both the
  success and the rework branch.
