# Contract: `UpstreamRef` (`045-upstream-replaces-based-source`)

The contract below is frozen for slice 045. `worker` and `merge` share it verbatim.

## 1. Grammar

```hcl
# Form A — code-producing block reference
upstream = source.<name>          # URL + branch/commit from the source block
upstream = worker.<name>          # work_branch + commit_sha + url from the worker value
upstream = merge.<name>           # work_branch + commit_sha + url from the merge value
upstream = dynamic_worker.<name>.workers["<key>"]

# Form B — explicit fallback (branch or tag)
upstream = { source = source.<name>, ref = "<branch_or_tag>" }

# Form C — Apply-time deferred expression (module/local roots only)
upstream = module.<name>.<output>
upstream = local.<name>
```

`upstream` is **required** on every `worker` and `merge` block. `based_source` is rejected by the schema allow-list.

## 2. Acceptance rules

### 2.1 Form-independent rejections

- `cty.NilVal`, `null`.
- Primitive `string` (including the legacy `"main"` and `source.repo.branch` forms) — message MUST say an upstream
  *reference* (not a branch name) is required and MUST hint `upstream = source.<name>` instead of
  `upstream = source.<name>.branch`.
- `number`, `bool`, list/tuple/set/map-of-non-object.

### 2.2 Form A

| Producing object | Rule |
|---|---|
| `kind = "source"` | `url` and `branch` MUST be known non-empty; `commit_sha` may be unknown/empty. |
| `kind = "worker"` / `"merge"` | MUST expose `work_branch` and `commit_sha` attributes (values may be unknown at plan); `url`/`address` optional. |
| no `kind` | Accepted only when both `work_branch` and `commit_sha` attributes exist (worker value or `dynamic_worker.x.workers["k"]` element). |
| `kind = "dynamic_worker"` | Rejected; the message points at `dynamic_worker.<name>.workers["<key>"]`. |
| `kind` ∈ `{sandbox,harness,model_provider,preserve,tool,...}` | Rejected: not a code-producing block. |
| `kind` ∈ `{worker,merge}` but neither `work_branch` nor `commit_sha` | Rejected: malformed producing object. |

### 2.3 Form B

- Exactly the keys `source` and `ref`.
- `source` MUST pass `ValidateBlockReference(value, "source", scope+" source")` and expose a known non-empty `url`.
- `ref` MUST be a known non-empty string passing `ValidateBranchName`; branches and tags are both legal.
- `{ source = source.x }` alone and `{ ref = "x" }` alone are rejected.

### 2.4 Form C

- Only reachable through `ParseUpstreamExpr`.
- Accepted only when the evaluated value is not usable as a typed object AND every variable root of the expression is
  `module` or `local`. Any other unknown root fails at plan time.
- `UpstreamSpec.Expression` MUST preserve the HCL text; `deferred = true`.

## 3. Read contract exposed by producing blocks

`source` value: `{ address, kind="source", name, url, branch, commit_sha }`.

`worker` value: `{ work_branch, commit_sha, artifact [, result] , url }` (no `kind`).

`dynamic_worker` value: `{ address, kind="dynamic_worker", name, workers = map({ work_branch, commit_sha, artifact
[, result], url }), work_branches }`.

`merge` value: `{ address, kind="merge", name, work_branch, commit_sha, url }`.

Consumers MUST NOT require `kind` on a worker-producing object.

## 4. `.sofaplan` keys

| Key | Type | Meaning |
|---|---|---|
| `upstream` | cty object | raw Form A/B value (unknown-preserving) |
| `upstream_expr` | string | HCL text for Apply-time re-evaluation |
| `upstream_url` | string | plan-time resolved repository URL |
| `upstream_ref` | string | plan-time resolved branch/tag |
| `upstream_commit_sha` | string | plan-time known pinned SHA (often empty) |
| `source_url` | string | final repository provenance used by credentials/display |

`based_source` / `based_source_expr` MUST NOT appear in any plan.

## 5. Apply-time rules

1. Re-evaluate `upstream_expr` when the stored `upstream` value is not wholly known.
2. `ParseUpstreamValue` is re-run (Form C → Form A/B).
3. A non-empty `Ref` or `CommitSHA` is required.
4. `ValidateBranchName(Ref)` runs only when `CommitSHA == ""`.
5. `ResolvedUpstream.CommitSHA != ""` ⇒ `BaseSHA = CommitSHA` directly.
6. Otherwise resolve through `resolveBranchBaseSHA` and, last, `GitAdapter.ResolveBranchSHA(repoURL, ref, auth)`.
   `ref` may be a branch or a tag; annotated tags peel to the target commit SHA.
7. RPC/daemon `BasedSource` carries `ResolvedUpstream.Ref`; the field name is intentionally unchanged.
