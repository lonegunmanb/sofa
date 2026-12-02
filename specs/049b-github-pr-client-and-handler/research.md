# Research — Slice 049b

Evidence gathered before sizing the slice (AGENTS.md §2 / Constitution Principle VI).

## 1. `internal/git.Adapter` — push half already exists

`internal/git/adapter.go` exposes:

```go
ResolveBranchSHA(ctx, repoURL, branch, auth) (string, error)
PrepareWorkspace(ctx, repoURL, fetchBranch, pinSHA, destDir, auth) error
PushCommit(ctx, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA, auth) error
```

- `CLIAdapter.ResolveBranchSHA` returns `branch %q not found on repository` for an absent ref
  (`internal/git/cli.go`), which is exactly what 049a's `isMissingRemoteBranch` matches.
- `CLIAdapter.PrepareWorkspace` fetches `fetchBranch`, verifies `pinSHA` is an ancestor and checks
  it out into the isolated workspace, so `PushCommit` can push the object.
- `AuthConfig{TokenRef, SSHKeyRef}` are environment-variable **names**; `buildAuthEnv` rejects
  both being set at once. The handler therefore must not set both.

Conclusion: no new git plumbing; the handler composes the three existing calls.

## 2. `internal/planner/export.go` — source credentials are plan-node config

```go
func encodeSourceConfig(cfg sourcespec.SourceConfig) cty.Value {
    return cty.ObjectVal(map[string]cty.Value{
        "url":         cty.StringVal(cfg.URL),
        "branch":      cty.StringVal(cfg.Branch),
        "token_ref":   optionalStringPtrVal(cfg.TokenRef),
        "ssh_key_ref": optionalStringPtrVal(cfg.SSHKeyRef),
    })
}
```

Runtime `into` values published by `internal/applyeval` / `internal/worker/spec` contain only
`address, kind, name, url, branch, commit_sha` (064/048a published source shape). 049a's `Request`
has no plan-node field and `executor.go` belongs to 049d, so credentials must be injected through
`ResolveSourceCred(address)`. This is a documented, additive contract (`contracts/source-credentials.md`).

## 3. `internal/artifact/service.go` — run-scoped blob key

```go
id := "art_" + uuid.NewString()
blobKey := fmt.Sprintf("runs/%s/artifacts/%s.zip", runID, id)
```

- Artifact cty values (`internal/worker/spec/artifact.go`) carry `id`, `rel_path`, `kind`, etc.,
  but no blob key and no run ID.
- `blob.Store` (`internal/blob/store.go`) supports `Get/ Put/ Stat/ Delete/ DeletePrefix` only — no
  enumeration. Hence the production `ArtifactBodyReader` needs the attempt run ID, supplied via
  `GitHubPRHandlerOptions.RunID` (additive field, see `plan.md` §7).
- Packed entries: file artifacts use the zip entry name `payload`; directory artifacts use
  `tree/<rel>`. The reader prefers a `rel_path` match and otherwise falls back to the single
  non-directory entry.

## 4. `docs/hcl-contract.md` §6 — frozen runtime output

`github_pr` publishes exactly `pr_number` (number), `pr_url`, `head_branch`, `base_branch`,
`head_sha` (strings) at plan time and `config {}` is never evaluated at plan time. The blueprint
§3.3 adds `from`, `into`, `head_branch`, `base_branch`, `title`, `body`, `draft` as runtime
arguments. `update_upstream` is **not** part of the frozen type and must not appear.

## 5. `internal/spec.ValidateBranchName`

Returns messages such as `branch name "bad..ref" must not contain '..'`. The handler therefore
wraps as `github_pr config: head_branch %q is not a valid branch name: <err>` without duplicating
the rules.

## 6. Standard library only

`net/http`, `net/url`, `encoding/json`, `archive/zip`, `unicode/utf8` cover the whole slice;
`go.mod`/`go.sum` stay untouched and no third-party GitHub SDK is introduced.

## 7. Blueprint §4 test mapping

| Blueprint requirement | Test |
| --- | --- |
| First run pushes and creates PR #1 | T007 / T012 |
| Rework commit updates the same PR via PATCH | T007 / T012 |
| `body = caller.artifact.summary` reads Markdown | T005 |
| HTTPS/SCP/GHES URL parsing, missing token, 5xx retry | T001, T004, T010 |
