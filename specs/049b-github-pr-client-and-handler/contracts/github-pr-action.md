# Contract — built-in `github_pr` action

## 1. Registration

```go
func NewGitHubPRHandler(opts GitHubPRHandlerOptions) Handler // Type() == actionspec.TypeGitHubPR
```

`BuiltinHandlers(adapter)` is **not** modified by this slice; 049d appends the handler.

## 2. `config {}` schema

| Name | Type | Required | Default | Validation / error |
| --- | --- | --- | --- | --- |
| `from` | object | yes | — | object; `commit_sha` passes `git.IsValidCommitSHA` → `github_pr from.commit_sha %q is not a valid commit SHA` |
| `into` | source object | yes | — | object; `url` non-empty → `github_pr into.url must not be empty`; `ParseGitHubRepoURL` |
| `head_branch` | string | no | `from.work_branch` | `github_pr config requires head_branch or from.work_branch`; `spec.ValidateBranchName` → `github_pr config: head_branch %q is not a valid branch name: <err>` |
| `base_branch` | string | no | `into.branch` | `github_pr config requires base_branch or into.branch`; `spec.ValidateBranchName` → `github_pr config: base_branch %q is not a valid branch name: <err>` |
| `title` | string | yes | — | `github_pr config requires title`; `github_pr config: title must not be empty` |
| `body` | string \| artifact object | no | `""` | `github_pr config: body must be a string or an artifact object`; artifact read via `ArtifactBodyReader`, UTF-8 only → `github_pr config: body artifact %q is not valid UTF-8` |
| `draft` | bool | no | `false` | `github_pr config: draft must be a bool` |

Unknown keys: `github_pr config: unsupported argument %q`. Nil/non-object config:
`github_pr config is required`. Unknown/`cty.DynamicVal` members:
`github_pr config: <name> must be known at runtime`. `head_branch == base_branch`:
`github_pr config: head_branch %q must differ from base_branch %q`.

## 3. Token precedence

1. `req.EnvVars["GITHUB_TOKEN"]` (materialised from `action.env_refs["GITHUB_TOKEN"]`). The git
   token ref becomes the literal `"GITHUB_TOKEN"`.
2. `ResolveSourceCred(into.address).tokenRef`, resolved through `req.EnvVars` first and then
   `req.LookupEnv`; the same ref is used for both REST and Git HTTP auth. A ref that is configured
   but resolves to an empty value fails with
   `github_pr token_ref "<ref>" on source "<into.address>" is not set or empty` (`Permanent`).
3. Otherwise (SSH-only or nothing):
   `github_pr requires a GitHub API token for <Host>: set env_refs["GITHUB_TOKEN"] on the action, or token_ref on source "<into.address>"; an SSH key alone cannot authenticate the REST API`
   wrapped in `Permanent`.

Control-plane tokens, `GH_TOKEN` and ambient `os.Environ` values are never consulted.

## 4. Push → protect → upsert sequence

```
ResolveBranchSHA(into.url, head_branch, auth)
   ├─ missing branch ────────────────► push required
   ├─ remote head != from.commit_sha ► push required
   └─ else ─────────────────────────► skip push
if push required:
    PrepareWorkspace(into.url, fetch=from.work_branch|base_branch, from.commit_sha, WorkDir, auth)
    PushCommit(WorkDir, into.url, head_branch, from.commit_sha, "", auth)
    RegisterProtected(into.url, head_branch)          # before REST
FindOpenPullRequest(head_branch, base_branch)
   ├─ found → UpdatePullRequest(pr.number, title, body)   [PATCH /repos/o/r/pulls/{n}]
   └─ none  → CreatePullRequest({title, body, head, base, draft}) [POST /repos/o/r/pulls]
```

## 5. REST endpoints

| Operation | Request |
| --- | --- |
| find | `GET {APIBase}/repos/{owner}/{repo}/pulls?state=open&head={owner}:{head}&base={base}` |
| update | `PATCH {APIBase}/repos/{owner}/{repo}/pulls/{number}` `{title, body}` |
| create | `POST {APIBase}/repos/{owner}/{repo}/pulls` `{title, body, head, base, draft}` |

Headers on every request: `Authorization: Bearer <token>`, `Accept:
application/vnd.github+json`, `X-GitHub-Api-Version: 2022-11-28`, `User-Agent`.

## 6. Output

| Attribute | Type | Value |
| --- | --- | --- |
| `pr_number` | number | created/updated PR number |
| `pr_url` | string | `html_url` from GitHub |
| `head_branch` | string | resolved `head_branch` |
| `base_branch` | string | resolved `base_branch` |
| `head_sha` | string | `from.commit_sha` |

No `updated_upstream` or any extra attribute.

## 7. Retry policy

| Condition | Classification |
| --- | --- |
| 2xx | success |
| 408, 429, >=500 | retryable (plain error) |
| other 4xx | `Permanent` |
| transport error | retryable |
| config / token / artifact | `Permanent` |
| git resolve / push / register | retryable |

Error text: `github_pr <operation> pull request: HTTP <status>: <body≤512 bytes>`. Bodies are
truncated to 512 bytes and any token substring is redacted before the error escapes.
