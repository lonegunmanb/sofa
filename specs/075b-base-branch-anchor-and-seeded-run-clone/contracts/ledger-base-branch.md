# Contract — ledger base-branch invariants

## Naming

```go
git.KindBaseBranch = "base_branch"
git.BaseBranchName(runID, canonicalNodeAddr) string
// => "sofa/base/" + sanitizeRefSegment(runID) + "/" + sanitizeNodeKey(canonicalNodeAddr)
```

Guarantees:

1. Deterministic for a given `(runID, canonicalNodeAddr)`.
2. Distinct `(runID, node)` pairs do not collide (`sanitizeNodeKey` appends a SHA-256 prefix).
3. Only characters valid in a git ref; never contains `..`, `~`, `^`, `:`, space or `@{`.
4. Always starts with `sofa/base/`.

## Registration

`Ledger.Register(repoURL, BaseBranchName(...), baseSHA, KindBaseBranch, nodeAddr, epoch)`

| Case | Result |
| --- | --- |
| `(repoURL, branch, baseSHA)` already registered | `nil`, entry unchanged (idempotent, any epoch) |
| Same branch, different `baseSHA`, `epoch > existing.Epoch` | entry advances to the new `baseSHA`/`epoch` |
| Same branch, different `baseSHA`, `epoch <= existing.Epoch` | error: immutable anchor |
| Branch owned by another node or kind | `ErrBranchOwnershipConflict` |
| `baseSHA` not 40-hex lowercase | `ErrInvalidBaseSHA` |
| Branch matches a protected source | `ErrProtectedSourceBranch` |
| `KindBaseBranch` passed to `isValidBranchKind` | `true` |

Base anchors never satisfy a checkpoint/work lookup by name — they only pin reachability.

## Cleanup

`Ledger.PlanCleanup(sources, preserves)`:

- Lists every registered `sofa/base/...` entry as a `BranchTarget`, sorted by
  `(normalized repoURL, branch)`.
- Omits anchors that match a protected source, a run source, or an evaluated preserve.
- `DeleteRun` therefore deletes `sofa/base/<run-1>/...` together with `sofa/work/...`,
  `sofa/ckpt/...` and merge branches, and a diverged Run's own anchors
  (`sofa/base/<run-2>/...`) are untouched by the parent's deletion.

## Non-goals

- The ledger does not verify that the anchor exists on the remote; `AnchorBranchesAtCommits` does.
- The ledger does not auto-create anchors; 075d decides when to anchor.
