# Data Model — 052b `trap "github_pr"` poll handler

## Handler

```go
type GitHubPRClient interface {
    GetPullRequest(ctx context.Context, number int) (*actionruntime.GitHubPullRequest, error)
    ListCheckRuns(ctx context.Context, ref string) ([]actionruntime.GitHubCheckRun, error)
    ListCommitStatuses(ctx context.Context, ref string) ([]actionruntime.GitHubCommitStatus, error)
    ListReviews(ctx context.Context, number int) ([]actionruntime.GitHubReview, error)
    ListReviewComments(ctx context.Context, number int) ([]actionruntime.GitHubReviewComment, error)
}

type GitHubPRHandlerOptions struct {
    APIBase           string
    HTTPClient        *http.Client
    LookupEnv         func(string) (string, bool)
    ResolveSourceCred func(address string) (tokenRef *string, sshKeyRef *string, ok bool)
    NewClient         func(repo actionruntime.GitHubRepo, opts actionruntime.GitHubClientOptions) GitHubPRClient
}

type GitHubPRHandler struct {
    opts GitHubPRHandlerOptions // immutable, including the resolved LookupEnv default
}
```

`NewGitHubPRHandler` never fails for a nil option set (the production defaults are valid);
the `error` return is reserved for future wiring checks and keeps the constructor uniform
with `NewProbeHandler`.

## Extended `PollOutcome`

| Field | Type | Set by 052b when | Consumer |
| --- | --- | --- | --- |
| `UpdatedURL` | `string` | Rule A merged pass: `source.url` | 052c → `AfterStepRecord.UpdatedURL` |
| `UpdatedBranch` | `string` | Rule A: `pr.BaseRef` | 052c → `AfterStepRecord.UpdatedBranch` |
| `UpdatedSHA` | `string` | Rule A: `pr.MergeCommitSHA` | 052c → `AfterStepRecord.UpdatedSHA` |

Zero values mean "no upstream advance"; `probe` and every waiting outcome leave them empty.

## Extended client types

```go
type GitHubPullRequest struct {
    // existing fields …
    Merged         bool   // json "merged"
    MergeCommitSHA string // json "merge_commit_sha"
}

type GitHubCheckRun struct {
    Name, HeadSHA, Status, Conclusion, HTMLURL, OutputTitle, OutputSummary string
}

type GitHubCommitStatus struct {
    Context, State, Description, TargetURL, SHA string
}

type GitHubReview struct {
    ID   int64
    User string // user.login
    State, Body string
}

type GitHubReviewComment struct {
    ID, OriginalLine int64
    Line             int
    Path, Body, User, HTMLURL string
}
```

Check-run pending statuses: `queued`, `in_progress`. Failed conclusions: `failure`,
`timed_out`, `cancelled`, `action_required`. Failed statuses: `failure`, `error`; pending
status: `pending`.

## Internal model

```go
type githubPRCheckFailure struct {
    Name    string // check-run name or status context
    URL     string // html_url or target_url
    Summary string // output title/summary or status description
}

type githubPRCheckReport struct {
    Seen     int                  // expected-SHA checks observed
    Pending  int                  // expected-SHA checks not terminal
    Failures []githubPRCheckFailure // deterministically sorted
}

func (r githubPRCheckReport) failed() bool
```

Review reduction:

```go
type githubPRReviewState struct {
    Author string
    State  string // latest non-empty state
    ID     int64  // tie-break / ordering
}
```

`latestGitHubPRReviewStates` keeps the last review seen per author (API is chronological,
ties broken by id); empty states are ignored. `CHANGES_REQUESTED` detection and `APPROVED`
passing both use this reduced view.

## Outcome mapping

| Observation | `State` | `Details` / `Output` | Other fields |
| --- | --- | --- | --- |
| `merged && merge_sha != "" && "merged" ∈ pass_on` | `PASS` | 7-key merged object | `UpdatedURL/Branch/SHA`, `LastObserved="merged"` |
| `merged` otherwise (missing sha or `pass_on`) | `WAITING` | — | `LastObserved="merged"` |
| `state=="closed" && !merged` | `PR_CLOSED` | 5-key `Details` | `Summary=reason`, `LastObserved="closed"` |
| latest review state `CHANGES_REQUESTED` and rework declares it | `REWORK` | `cty.NilVal` | `ReworkOn="changes_requested"`, `ReworkName`, Markdown `Summary` |
| latest review state `CHANGES_REQUESTED` and no matching rework | `WAITING` | — | `LastObserved="changes_requested"` |
| failures and `checks_fail_fast` | `REWORK` | `cty.NilVal` | `ReworkOn="checks_failed"`, Markdown `Summary` |
| failures, not fail-fast, pending > 0 | `WAITING` | — | `LastObserved="checks: <n> failed, <m> pending"` |
| failures, no matching rework | `WAITING` | — | `LastObserved="checks_failed"` |
| no failures, no pending, checks seen, `"checks_passed" ∈ pass_on` | `PASS` | 7-key non-merged object | `outcome="checks_passed"` |
| no checks at all | `WAITING` | — | `LastObserved="no checks reported"` |
| `"approved" ∈ pass_on`, latest has `APPROVED`, none `CHANGES_REQUESTED` | `PASS` | 7-key non-merged object | `outcome="approved"` |
| otherwise | `WAITING` | — | `LastObserved` describes the last check state |

Non-merged PASS objects use `url=source.url`, `branch=pr.BaseRef`,
`commit_sha=pr.HeadSHA`, `merge_commit_sha=""`, `state=pr.State` (fallback `"open"`), and
the live `pr_number`.

`PR_CLOSED.Details` keys: `decision_kind="trap_pr_closed"`, `pr_number`,
`url=pr.HTMLURL`, `reason="PR #<n> was closed without being merged"`,
`options="continue_rework,abort_run"`.

## Invariants

1. Statelessness: `GitHubPRHandler` has no mutable fields; every tick builds locals only.
2. No direct environment access: only `req.LookupEnv` / `opts.LookupEnv` is read.
3. No secret leakage: the token never appears in an error, `Summary`, `Details` or output.
4. Determinism: identical GitHub responses produce identical `State`, `Summary`,
   `Details` and `Output`; failures and comments are sorted by stable keys.
5. The frozen `TrapConfig` is never mutated.
6. An error is never converted into `WAITING`.
7. `timeout`, reminders, cards, records and rework execution are absent.
8. Rule order is fixed: merged → closed-unmerged → changes_requested → CI → checks_passed →
   approved → waiting.
