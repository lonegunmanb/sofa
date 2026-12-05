# Contract — batch anchor (git CLI / wire shape)

## Go API

```go
type BranchAnchorSpec struct {
    CommitSHA      string `json:"commit_sha"`
    TargetBranch   string `json:"target_branch"`
    ExpectedOldSHA string `json:"expected_old_sha,omitempty"`
}

func (a *CLIAdapter) AnchorBranchAtCommit(
    ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth AuthConfig,
) error

func (a *CLIAdapter) AnchorBranchesAtCommits(
    ctx context.Context, repoURL string, specs []BranchAnchorSpec, auth AuthConfig,
) error
```

`AnchorBranchAtCommit` is exactly `AnchorBranchesAtCommits` with one spec.

## Validation

| Input | Rule | Violation |
| --- | --- | --- |
| `repoURL` | non-empty, no leading `-`, no whitespace/control | error |
| `specs` | may be empty → no-op (`nil`) | — |
| `CommitSHA` | `IsValidCommitSHA` (40-hex lowercase) | `ErrInvalidBaseSHA`-style error naming the SHA |
| `TargetBranch` | `NormalizeBranchName` + managed prefix | error naming the branch |
| managed prefixes | `sofa/base/`, `sofa/work/`, `sofa/ckpt/` | anything else (incl. `main`, `source/*`, tags) rejected |
| `ExpectedOldSHA` | empty (create-only) or `IsValidCommitSHA` | `ErrInvalidBaseSHA`-style error naming the SHA |
| batch targets | one commit per `TargetBranch` | conflicting SHAs for one ref rejected by name |
| authorization | when `CLIAdapterOptions.Ledger` is configured, every target must pass `Ledger.EnsureWritable` before any mutation | `ErrUnregisteredBranch` / `ErrProtectedSourceBranch` |

A managed prefix is **not** authorization: a source branch may literally be named
`sofa/work/run-1/example`, so the configured `Ledger` (registration + protected-source refusal)
decides whether the adapter may write each target ref.

`auth` is resolved through the existing `buildAuthEnv`; secrets never appear on the command line.

## Re-pin semantics (`ExpectedOldSHA`)

An anchor is created once per `(run, node)` and then only moved by a ledger-authorised epoch
advance (merge-conflict rework, `current_epoch` bump). The new commit need not be a descendant of
the current anchor tip, so a plain push would be rejected as non-fast-forward and — because anchor
publication is mandatory before dispatch — would fail the Run.

| `ExpectedOldSHA` | Command | Semantics |
| --- | --- | --- |
| empty | `--force-with-lease=refs/heads/<branch>:` (a lease naming **no** tip) | create-only: the ref must be absent |
| set | `--force-with-lease=refs/heads/<branch>:<sha>` | compare-and-swap from the tip the ledger authorised the move from |

Create-only is an explicit compare-and-swap against "ref absent", not "whatever push the remote
accepts": a plain `git push` fast-forwards an existing ref, and inside one batch the current tip can
already be in the scratch repository because another target asked the single `fetch --depth=1` for
it. Every target's current tip is therefore resolved by exactly one `git ls-remote <repoURL>` probe
*before* any mutation, and classified as:

| Observed tip | Action |
| --- | --- |
| absent | publish with the empty (create-only) lease |
| equals the requested `CommitSHA` | skipped — an identical-tip replay is a no-op success (crash recovery re-runs confirmed pushes) |
| any other tip, `ExpectedOldSHA` empty | error `... must not be advanced without an authorised re-pin lease`; nothing is mutated |
| any other tip, `ExpectedOldSHA` mismatch | error `refusing a stale re-pin`; nothing is mutated |
| any other tip, `ExpectedOldSHA` match | publish with the matching lease |

The RunActor takes the expected tip from `Ledger.Lookup(repoURL, anchorRef)` *before*
`Ledger.Register` advances the epoch, so the lease always describes the ledger's authorised prior
state and a concurrent, unrecorded advance of the same ref still loses.

## Command shape (exact)

Given `specs` whose first-seen unique SHAs are `s1..sn` and branches `b1..bm`:

```
git init --bare                            (temporary minimal BARE repo, dedicated helper)
git config user.name/user.email/...        (existing helper)
git ls-remote <repoURL> refs/heads/<b1> refs/heads/<b2> ...   # exactly ONE probe, before any mutation
git fetch --depth=1 <repoURL> s1 s2 ... sn                    # exactly ONE fetch
git push --force-with-lease=refs/heads/<b1>:<old1|empty> \
         --force-with-lease=refs/heads/<b2>:<old2|empty> \
    <repoURL> s1:refs/heads/<branch> s2:refs/heads/<branch> ...   # exactly ONE push
```

When the probe shows every target already serving its requested commit, no temporary repository is
created at all (the replay is a no-op).

- The temp repo is created under the OS temp dir and removed on return (success or failure).
- Duplicate SHAs appear once in `fetch`; duplicate `(sha, branch)` pairs appear once in `push`.
- Order is first-seen, so the assertion is deterministic.

## Wire representation

`BranchAnchorSpec` is the JSON payload 075d will forward; fields are `commit_sha` and
`target_branch` and are `lower_snake_case` per repository convention.

## Error semantics

- Any validation error aborts before a temp repo is created.
- Any refused target (unleased existing tip, stale lease) aborts the whole batch before the temp
  repository exists, so a rejected batch never half-publishes its other targets.
- A failed `fetch` aborts before `push` (no partial ref set).
- A failed `push` aborts; already-updated refs stay (git is not transactional across refs), so
  callers may retry — the operation is idempotent for identical anchors.
