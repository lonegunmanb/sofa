# Contract — built-in `git_push` action

## 1. Registration

```go
func NewGitPushHandler(adapter git.Adapter) Handler // Type() == actionspec.TypeGitPush
func BuiltinHandlers(adapter git.Adapter) []Handler // []Handler{NewGitPushHandler(adapter)}
```

`Type()` MUST return `internal/action/spec.TypeGitPush`; the string literal `"git_push"` is only
permitted inside error messages. `BuiltinHandlers` returns exactly one handler in this slice;
049b/049c append their own.

## 2. Config schema

```hcl
config {
  from             = worker.implement      # required, code-producing object
  into             = source.repo           # required, source object
  ref              = "refs/heads/review"   # required, spec.ValidateBranchName rules
  force_with_lease = true                  # optional bool, default false
}
```

`from` attributes consumed: `kind`, `name`, `work_branch`, `commit_sha`.
`into` attributes consumed: `kind`, `url`, and optional `token_ref` / `ssh_key_ref`.
Unknown `config` attributes are rejected; unknown attributes inside `from`/`into` are tolerated
because those are whole published block values (`address`, `branch`, `artifact`, ...).

## 3. Validation order

| # | Check | Error |
| --- | --- | --- |
| 1 | `Config` is a known, non-null object | `git_push config must be an object` |
| 2 | no unknown `config` attribute (sorted, first offender) | `git_push config: unsupported argument %q` |
| 3 | `from` present and non-null | `git_push config requires from` |
| 4 | `from` known object exposing `kind`/`name`/`work_branch`/`commit_sha`, `kind != "source"` | `git_push from must be a code-producing object` |
| 5 | `from.commit_sha` known non-empty and `git.IsValidCommitSHA` | `git_push from.commit_sha %q is not a valid commit SHA` |
| 6 | `into` present and non-null | `git_push config requires into` |
| 7 | `into` known object, `kind == "source"` | `git_push into must be a source object` |
| 8 | `into.url` known non-empty string | `git_push into.url must not be empty` |
| 9 | `into.token_ref`/`into.ssh_key_ref` are strings when present and non-null | `git_push config: into.token_ref must be a string` / `... ssh_key_ref ...` |
| 10 | not both credential refs | `git_push config: into.token_ref and into.ssh_key_ref are mutually exclusive` |
| 11 | `ref` present | `git_push config requires ref` |
| 12 | `ref` string | `git_push config: ref must be a string` |
| 13 | `ref` passes `spec.ValidateBranchName` | `git_push config: <original message>` |
| 14 | `force_with_lease` known bool when present | `git_push config: force_with_lease must be a bool` |

Steps 1–14 run before any git call. An invalid `ref` therefore cannot mutate a remote.

## 4. Execution

```
fetchBranch := from.work_branch if known & non-empty else ref
auth        := {TokenRef: into.token_ref, SSHKeyRef: into.ssh_key_ref}

PrepareWorkspace(ctx, into.url, fetchBranch, from.commit_sha, req.WorkDir, auth)
if force_with_lease:
    leaseSHA := ResolveBranchSHA(ctx, into.url, ref, auth)
    # an absent remote branch (adapter reports "branch ... not found on repository")
    # resolves to leaseSHA == "" so the first push may create the ref
    PushCommit(ctx, req.WorkDir, into.url, ref, from.commit_sha, leaseSHA, auth)
else:
    PushCommit(ctx, req.WorkDir, into.url, ref, from.commit_sha, "", auth)
```

- `PrepareWorkspace` fetches `fetchBranch` into an isolated repo at `req.WorkDir` and checks out
  `from.commit_sha`, so `PushCommit` can resolve the object locally.
- A non-empty `expectedOldRemoteSHA` yields `--force-with-lease=<fullRef>:<sha>` inside
  `git.CLIAdapter.PushCommit`; an empty value yields an ordinary (non-force) push.
- The handler never touches the run workspace and never persists credentials.

## 5. Lease semantics

| Situation | `force_with_lease` | Push argument | Outcome |
| --- | --- | --- | --- |
| Branch absent | `false` | `""` | Fast-forward creation; succeeds |
| Branch absent | `true` | `""` | Creation still succeeds (empty lease) |
| Branch at SHA `S` | `true` | `S` | Succeeds and advances to `from.commit_sha` |
| Branch moved to `S'` after resolution | `true` | `S` | Rejected by git; remote ref unchanged |
| Branch at any SHA | `false` | `""` | Ordinary push rules apply (no lease protection) |

Lease resolution failures other than "branch not found" abort the attempt with
`git_push resolve lease: <err>`.

## 6. Output

```go
cty.ObjectVal(map[string]cty.Value{
    "url":        cty.StringVal(into.url),
    "ref":        cty.StringVal(ref),
    "commit_sha": cty.StringVal(from.commit_sha),
})
```

The resulting type MUST equal the 048a plan-time type:

```go
cty.Object(map[string]cty.Type{
    "url":        cty.String,
    "ref":        cty.String,
    "commit_sha": cty.String,
})
```

(`newActionValue` also publishes `address`/`kind`/`type`/`name` at plan time; those are the
block's plan-time envelope and are **not** part of the runtime `Result.Output` contract.)

## 7. Secret hygiene

`token_ref` / `ssh_key_ref` are environment-variable **names**, never values. The handler passes
them to `git.AuthConfig` untouched and never includes them, or any resolved secret, in an error
message. Wrapped git errors come from the adapter, which already redacts executed secrets.

## 8. Error catalogue

| Condition | Message |
| --- | --- |
| no scratch dir | `git_push requires a per-attempt workspace directory` |
| fetch/prepare failure | `git_push prepare workspace: <err>` |
| lease resolution failure | `git_push resolve lease: <err>` |
| push failure | `git_push push: <err>` |
| config faults | see §3 |
