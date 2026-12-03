# Contract — `trap "github_pr"` poll handler

Package: `github.com/lonegunmanb/sofa/internal/trap/runtime`.

## Interfaces

```go
func NewGitHubPRHandler(opts GitHubPRHandlerOptions) (*GitHubPRHandler, error)
func (h *GitHubPRHandler) TrapType() string // trapspec.TypeGitHubPR == "github_pr"
func (h *GitHubPRHandler) Poll(ctx context.Context, req PollRequest) (PollOutcome, error)
```

`GitHubPRHandlerOptions` and `GitHubPRClient` are frozen in `data-model.md`.

`Poll` error shape (every branch):

```text
trap <address> github_pr: <detail>
```

Errors are never returned as `WAITING`, and no diagnostic contains a token value.

## Endpoint table

| Method | Endpoint | Returns |
| --- | --- | --- |
| `GetPullRequest` | `GET /repos/{o}/{r}/pulls/{number}` | `*GitHubPullRequest` (`merged`, `merge_commit_sha`, `head.sha`, `base.ref`, `state`, `html_url`) |
| `ListCheckRuns` | `GET /repos/{o}/{r}/commits/{ref}/check-runs?per_page=100` | `[]GitHubCheckRun` |
| `ListCommitStatuses` | `GET /repos/{o}/{r}/commits/{ref}/status` | `[]GitHubCommitStatus` (the `statuses` array) |
| `ListReviews` | `GET /repos/{o}/{r}/pulls/{number}/reviews?per_page=100` | `[]GitHubReview` |
| `ListReviewComments` | `GET /repos/{o}/{r}/pulls/{number}/comments?per_page=100` | `[]GitHubReviewComment` |

Every request carries `Authorization: Bearer <token>`, `Accept: application/vnd.github+json`,
`X-GitHub-Api-Version: 2022-11-28` and the sofa `User-Agent`. All five calls go through the
same private transport helper as the `049` methods. Pagination is a single page of 100 items;
no `Link` following is implemented.

Error classification is inherited unchanged: `429`, `408` and `5xx` are retryable; every
other non-2xx is `Permanent`.

## Rule order

```text
merged
  └─ closed && !merged
       └─ changes_requested
            └─ CI checks (fail / pending / success)
                 └─ checks_passed
                      └─ approved
                           └─ WAITING
```

## Outcome table

| Condition | `State` | `Summary` | `Details` | `Output` | `Updated*` |
| --- | --- | --- | --- | --- | --- |
| merged, sha set, `merged ∈ pass_on` | `PASS` | — | — | merged 7-key | url / base.ref / merge sha |
| merged otherwise | `WAITING` | — | — | `cty.NilVal` | empty |
| `state=closed`, `!merged` | `PR_CLOSED` | rejection reason | 5 keys | `cty.NilVal` | empty |
| latest review `CHANGES_REQUESTED`, rework declares it | `REWORK` | review Markdown | — | `cty.NilVal` | empty |
| latest review `CHANGES_REQUESTED`, no rework | `WAITING` | — | — | `cty.NilVal` | empty |
| failures + fail-fast | `REWORK` | checks Markdown | — | `cty.NilVal` | empty |
| failures + pending + !fail-fast | `WAITING` | — | — | `cty.NilVal` | empty |
| failures, terminal, no rework | `WAITING` | — | — | `cty.NilVal` | empty |
| no failures, no pending, seen, `checks_passed ∈ pass_on` | `PASS` | — | — | non-merged 7-key, `outcome=checks_passed` | empty |
| no checks/statuses | `WAITING` | — | — | `cty.NilVal` | empty |
| `approved ∈ pass_on`, approved latest, none CR | `PASS` | — | — | non-merged 7-key, `outcome=approved` | empty |
| otherwise | `WAITING` | — | — | `cty.NilVal` | empty |

`LastObserved` is always populated:

| Situation | Value |
| --- | --- |
| merged, not passed | `merged` |
| closed unmerged | `closed` |
| changes requested, not reworked | `changes_requested` |
| failures waited on | `checks: <f> failed, <p> pending` |
| failures, no rework block | `checks_failed` |
| checks seen but not passing / not configured | `checks: <f> failed, <p> pending` or `checks_passed` |
| no checks | `no checks reported` |
| pass | the outcome (`merged`, `checks_passed`, `approved`) |

## Output shapes

Merged PASS (exactly seven attributes):

```hcl
{
  pr_number        = <number>
  outcome          = "merged"
  state            = "merged"
  merge_commit_sha = <pr.MergeCommitSHA>
  url              = <source.url>
  branch           = <pr.BaseRef>
  commit_sha       = <pr.MergeCommitSHA>
}
```

Non-merged PASS (exactly the same seven keys):

```hcl
{
  pr_number        = <number>
  outcome          = "checks_passed" | "approved"
  state            = <pr.State>   # "open" fallback
  merge_commit_sha = ""
  url              = <source.url>
  branch           = <pr.BaseRef>
  commit_sha       = <pr.HeadSHA>
}
```

## Markdown report formats

Checks (Rule B), failures sorted by `(name, url)`:

```markdown
## Failed CI checks for PR #<n>

- **<name>** — [details](<url>)
  <summary>

- **<name>** — [details](<url>)
  <summary>
```

The whole report is capped at 16000 bytes on a UTF-8 boundary; when truncated it ends with
`\n\n… (report truncated)`. A missing link renders `no link` and a missing summary renders
`no details`.

Reviews (Rule C), reviews sorted by `(author, id)`, comments by `(path, line, id)`:

```markdown
## Review feedback for PR #<n>

### Changes requested by @<author>
<body>

### Inline comments
- `path:line` — @<author>: <body>
```

`line` falls back to `original_line` when absent/zero. Empty bodies render
`(no comment body)` / `(no body)`.

## Redaction and safety

- Token values are resolved through the injected lookup and passed only to
  `GitHubClientOptions.Token`; the client redacts them from transport errors.
- Handler-owned diagnostics name the env reference or `source` address, never a value.
- The handler never reads `os.Environ`, never sleeps, never registers reminders/cards,
  never persists a record and never enforces `timeout`.
