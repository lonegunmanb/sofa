# Data Model: 056b-remove-merge-target-branch

## Removed fields (before → after)

| Struct | Field | Before | After | Notes |
|--------|-------|--------|-------|-------|
| `merge.Config` | `TargetBranch` | `*string` | _removed_ | HCL `target_branch` hard-rejected |
| `merge.spec.mergeAttributes` | `"target_branch"` | present | _removed_ | unknown-argument rejection |
| `planner.encodeMergeConfig` | `"target_branch"` | `optionalStringPtrVal(cfg.TargetBranch)` | _removed_ | `.sofaplan` no longer carries it |
| `applyeval.MaterializedMerge` | `TargetBranch` | `*string` | _removed_ | apply-time eval drops it |
| `merge.persistedMergeState` | `SharedTargetBranch` | `bool` | _removed_ | always Run-exclusive |
| `merge.CandidateTicket` | `TargetBranch` | `string` | `string` (kept) | now always the managed branch |
| `merge.CandidateTicket` | `ExplicitTarget` | `*string` | _removed_ | no explicit target |
| `merge.CandidateTicket` | `SharedTargetBranch` | `bool` | _removed_ | always false |
| `merge.EnqueueCandidateReq` | `TargetBranch` | `*string` | _removed_ | derived from RunID+addr |
| `merge.EnqueueCandidateReq` | `BranchPreRegistered` | `bool` | `bool` (kept) | always true for merge |
| `merge.MergeCandidateNotification` | `SharedTargetBranch` | `bool` | _removed_ | — |
| `merge.MergeCandidateNotification` | `MergedIntoSharedBranch` | `bool` | _removed_ | — |
| `merge.GetMergeStateResp` | `SharedTargetBranch` | `bool` | _removed_ | — |
| `run.nodeStateRecord` | `TargetBranch` | `string` | `string` (kept) | managed branch |
| `run.nodeStateRecord` | `SharedTargetBranch` | `bool` | _removed_ | — |
| `run.nodeStateRecord` | `MergedIntoSharedBranch` | `bool` | _removed_ | — |
| `run.nodeStateRecord` | `ExternalMergedBranch` | `string` | `string` (kept) | external-PR irreversibility |
| `run.nodeStateRecord` | `ExternalMergedSHA` | `string` | `string` (kept) | external-PR irreversibility |
| `run.NodeRunSummary` | `MergedIntoSharedBranch` | `bool` | _removed_ | listing DTO |
| `run.RerunNodeResp` | `AlreadyMergedSharedBranch` | `bool` | _removed_ | generic CONFLICT |
| `run.fallbackCancelMerge` | `TargetBranch` | `string` (`json:"target_branch"`) | `string` (`json:"merge_branch,omitempty"`) | tag renamed |
| `run.enqueueMergeAction` | `sharedTarget` | `bool` | _removed_ | — |
| `daemon.RunMergeCandidateRequest` | `TargetBranch` | `*string` | _removed_ | worker derives managed branch |
| `runner.MergeCandidateRequest` | `TargetBranch` | `*string` | _removed_ | worker derives managed branch |
| `web.NodeRunSummary` | `merged_into_shared_branch` | `boolean?` | _removed_ | — |

## Removed error codes / sentinels

| Symbol | Before | After |
|--------|--------|-------|
| `run.ErrCodeAlreadyMergedSharedBranch` | `"ALREADY_MERGED_SHARED_BRANCH"` | _deleted_ |
| `run.ErrAlreadyMergedSharedBranch` | `errors.New(...)` | _deleted_ |
| `run.ErrCodeConflict` | `"CONFLICT"` | _kept_ (now the external-PR refusal code) |
| `run.ErrRunConflict` | `errors.New("run: state conflict")` | _kept_ (maps to HTTP 409) |

## Helper rename

| Before | After |
|--------|-------|
| `mergedIntoSharedBranch(rec) bool` | `externallyMerged(rec) bool` → `rec != nil && (rec.ExternalMergedBranch != "" \|\| rec.ExternalMergedSHA != "")` |
| `anyMergedIntoSharedBranch(st, addrs) bool` | `anyExternallyMerged(st, addrs) bool` (preserves dynamic/serialized child expansion) |
| — | `firstExternallyMerged(st, addrs) *nodeStateRecord` (new, for the refusal message) |

## `EffectiveTargetBranch` signature

```go
// Before
func EffectiveTargetBranch(runID, mergeNodeCanonicalAddr string, explicitTarget *string) (branch string, shared bool, err error)

// After
func EffectiveTargetBranch(runID, mergeNodeCanonicalAddr string) (string, error)
```
