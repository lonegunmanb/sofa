# Tasks — Slice 052b: `trap "github_pr"` poll handler

TDD order: failing tests before implementation. Every item is ticked and the Red/Green/gate
evidence is recorded in the verification log at the end.

Blueprint: `docs/stage5/052-trap-polling-probe-and-github-pr.md` §1.3, §2, §3.1, §3.3 and §4.
The 052a `PollHandler`/`PollOutcome` contract and the `049` GitHub REST client are reused;
reminders, `AfterStepRecord`, `DecisionKindTrapPRClosed` cards and `AdvanceForRework` stay in
052c.

## Phase 1 — Spec Kit artifacts

- [x] **T001** `spec.md`: purpose, hard scope boundary (052c deferred), US1–US5 with
  Given/When/Then scenarios, FR-001..FR-014, non-goals, measurable success criteria.
- [x] **T002** `plan.md`: technical approach, Constitution Check I–VI, Complexity Tracking
  justifying the additive `049` client extension and the three zero-value `PollOutcome`
  fields.
- [x] **T003** `research.md`: R1–R8 with file/line evidence (client gaps, frozen
  `TrapConfig` fields, `caller.commit_sha`, GitHub payload shapes, 052c ownership, redaction).
- [x] **T004** `data-model.md`: `GitHubPRHandler`, options, consumer-boundary interface,
  client result types, `githubPRCheckFailure`, outcome mapping table, invariants.
- [x] **T005** `contracts/github-pr-poll-contract.md`: exact interfaces, endpoint table,
  outcome table, output shapes, Markdown report format, error/redaction rules.
- [x] **T006** `quickstart.md`: how 052c constructs the handler and consumes
  `PR_CLOSED`/`Updated*`/`Details`.

## Phase 2 — RED (tests only)

- [x] **T007** Create `internal/trap/runtime/github_pr_handler_test.go` with a mutable
  `httptest.Server` fixture (`githubPRTestServer` guarded by `sync.Mutex`), a bearer-token
  assertion on every request, and injected `LookupEnv`/`ResolveSourceCred` seams.
- [x] **T008** `TestGitHubPRHandlerDefaultPollIntervalIsOneMinute` — omitted/zero interval
  yields `time.Minute == trapspec.DefaultPollInterval`; explicit `30s` is preserved.
- [x] **T009** `TestGitHubPRHandlerWaitsForAllChecksBeforeAggregatedRework` — tick 1
  (`failure` + 2 × `in_progress`) → `WAITING` naming failed/pending counts, no error and no
  `REWORK`; tick 2 → `REWORK` on `checks_failed` containing both failures with names,
  links and summaries.
- [x] **T010** `TestGitHubPRHandlerChecksFailFastReturnsImmediately` — with
  `ChecksFailFast = true` the same tick-1 state returns `REWORK` with only the known failure.
- [x] **T011** `TestGitHubPRHandlerChangesRequestedExtractsReviewAndInlineComments` — review
  body plus two inline comments (`path:line`) appear in the summary; `ReworkName` is the
  declared block, `ReworkOn = "changes_requested"`.
- [x] **T012** `TestGitHubPRHandlerClosedUnmergedReturnsPRClosedDecision` — `PollPRClosed`,
  nil error, `Details` with `decision_kind=trap_pr_closed`, `pr_number`, `url`, `reason` and
  both `continue_rework`/`abort_run` options; `LastObserved = "closed"`; not `REWORK`.
- [x] **T013** `TestGitHubPRHandlerMergedPassesAndAdvancesUpstream` — `PASS`, `Updated* ==
  (source.url, base.ref, merge_commit_sha)`, output has exactly the 7 frozen keys.
- [x] **T014** `TestGitHubPRHandlerIgnoresStaleHeadSHA` — a failed check run from an older
  `head_sha` plus current-SHA successes and `checks_passed` in `pass_on` → `PASS`.
- [x] **T015** `TestGitHubPRHandlerPassesApprovedReview` — latest `APPROVED`, no
  `CHANGES_REQUESTED`, `approved` in `pass_on` → `PASS` with `outcome=approved`.
- [x] **T016** `TestGitHubPRHandlerRequiresTokenAndSource` — missing token names both fixes
  without leaking a value, `ssh_key_ref`-only rejected, non-source block rejected, unknown
  `pr_number` rejected.
- [x] **T017** `TestGitHubPRHandlerSurfacesAPIErrors` — HTTP 500 surfaces an error, never
  `WAITING`.
- [x] **T018** Create `internal/action/runtime/github_client_test.go`:
  `TestGitHubClientGetPullRequestDecodesMergedFields`,
  `TestGitHubClientListEndpointsDecodeAndBoundPagination` (query paths and
  `per_page=100`), `TestGitHubClientNewEndpointsReuseErrorClassification` (4xx permanent /
  5xx+429 retryable).
- [x] **T019** Run the RED suite and record the expected missing-symbol failures in the
  verification log.

## Phase 3 — GREEN

- [x] **T020** `internal/action/runtime/github_client.go`: `GitHubPullRequest.Merged` /
  `MergeCommitSHA`; `GitHubCheckRun`, `GitHubCommitStatus`, `GitHubReview`,
  `GitHubReviewComment`; `GetPullRequest`, `ListCheckRuns`, `ListCommitStatuses`,
  `ListReviews`, `ListReviewComments`; all five reuse the private `do`/`doResource` path
  (auth headers, API version, body cap, token redaction, error classification).
- [x] **T021** `internal/trap/runtime/poller.go`: additive zero-value `UpdatedURL`,
  `UpdatedBranch`, `UpdatedSHA` on `PollOutcome` (052c persists them).
- [x] **T022** `internal/trap/runtime/github_pr_handler.go`: `GitHubPRClient`,
  `GitHubPRHandlerOptions`, `NewGitHubPRHandler`, `TrapType`, `Poll`; type/source/pr_number/
  token validation; address-scoped errors `trap <address> github_pr: ...`.
- [x] **T023** Rule A: merged + non-empty `merge_commit_sha` + `merged` in `pass_on` → PASS,
  `Updated*` and the 7-key output; merged without the outcome → `WAITING`
  (`LastObserved = "merged"`).
- [x] **T024** Rule C closed-unmerged → `PollPRClosed` with the frozen `Details` map and
  reason summary; no card/rework call.
- [x] **T025** Rule C `CHANGES_REQUESTED` → REWORK with deterministic review/inline-comment
  Markdown, matched rework block, `ReworkOn = "changes_requested"`; no matching block →
  `WAITING`.
- [x] **T026** Rule B: expected SHA from `req.Caller.commit_sha` else `pr.HeadSHA`; stale
  results ignored; failure/pending aggregation; `checks_fail_fast`; aggregated capped
  Markdown report; no checks → WAITING.
- [x] **T027** `checks_passed` and `approved` PASS paths with the shared 7-key output.

## Phase 4 — Refactor and verification

- [x] **T028** Remove leftover scaffolding (`math/big` helper), collapse redundant
  `resolveToken` suffix logic, tighten the empty-expected-SHA match so a missing expected SHA
  never adopts non-empty stale results.
- [x] **T029** Run and record gates 1–5 (below).

## Verification log

### RED — handler suite (before `github_pr_handler.go` existed)

```
$ go test ./internal/action/runtime/... ./internal/trap/runtime/... -count=1
# github.com/lonegunmanb/sofa/internal/trap/runtime [github.com/lonegunmanb/sofa/internal/trap/runtime.test]
internal/trap/runtime/github_pr_handler_test.go:241:85: undefined: GitHubPRHandlerOptions
internal/trap/runtime/github_pr_handler_test.go:241:111: undefined: GitHubPRHandler
internal/trap/runtime/github_pr_handler_test.go:243:10: undefined: GitHubPRHandlerOptions
internal/trap/runtime/github_pr_handler_test.go:247:18: undefined: NewGitHubPRHandler
internal/trap/runtime/github_pr_handler_test.go:252:46: undefined: GitHubPRHandler
internal/trap/runtime/github_pr_handler_test.go:265:18: undefined: NewGitHubPRHandler
internal/trap/runtime/github_pr_handler_test.go:265:37: undefined: GitHubPRHandlerOptions
internal/trap/runtime/github_pr_handler_test.go:527:63: undefined: GitHubPRHandlerOptions
internal/trap/runtime/github_pr_handler_test.go:580:7: undefined: GitHubPRClient
FAIL	github.com/lonegunmanb/sofa/internal/trap/runtime [build failed]
```

### RED — client suite (tests against the pre-052b `049` client)

```
$ go test ./internal/action/runtime/... -count=1 -run GitHubClient
# github.com/lonegunmanb/sofa/internal/action/runtime [github.com/lonegunmanb/sofa/internal/action/runtime.test]
internal/action/runtime/github_client_test.go:43:22: client.GetPullRequest undefined (type *GitHubClient has no field or method GetPullRequest)
internal/action/runtime/github_client_test.go:121:22: client.ListCheckRuns undefined (type *GitHubClient has no field or method ListCheckRuns)
internal/action/runtime/github_client_test.go:124:19: undefined: GitHubCheckRun
internal/action/runtime/github_client_test.go:129:26: client.ListCommitStatuses undefined (type *GitHubClient has no field or method ListCommitStatuses)
internal/action/runtime/github_client_test.go:132:19: undefined: GitHubCommitStatus
internal/action/runtime/github_client_test.go:137:25: client.ListReviews undefined (type *GitHubClient has no field or method ListReviews)
internal/action/runtime/github_client_test.go:140:19: undefined: GitHubReview
internal/action/runtime/github_client_test.go:142:26: client.ListReviewComments undefined (type *GitHubClient has no field or method ListReviewComments)
internal/action/runtime/github_client_test.go:145:19: undefined: GitHubReviewComment
internal/action/runtime/github_client_test.go:188:21: client.GetPullRequest undefined (type *GitHubClient has no field or method GetPullRequest)
internal/action/runtime/github_client_test.go:188:21: too many errors
FAIL	github.com/lonegunmanb/sofa/internal/action/runtime [build failed]
```

Both failures are the expected missing symbols, not assertion failures.

### GREEN — required handler tests

```
$ go test ./internal/trap/runtime/... ./internal/action/runtime/... -count=1 -v -run 'GitHubPR|GitHubClient'
--- PASS: TestGitHubPRHandlerDefaultPollIntervalIsOneMinute (0.00s)
--- PASS: TestGitHubPRHandlerWaitsForAllChecksBeforeAggregatedRework (0.00s)
--- PASS: TestGitHubPRHandlerChecksFailFastReturnsImmediately (0.00s)
--- PASS: TestGitHubPRHandlerChangesRequestedExtractsReviewAndInlineComments (0.00s)
--- PASS: TestGitHubPRHandlerClosedUnmergedReturnsPRClosedDecision (0.00s)
--- PASS: TestGitHubPRHandlerMergedPassesAndAdvancesUpstream (0.00s)
--- PASS: TestGitHubPRHandlerIgnoresStaleHeadSHA (0.00s)
--- PASS: TestGitHubPRHandlerPassesApprovedReview (0.00s)
--- PASS: TestGitHubPRHandlerRequiresTokenAndSource (0.00s)
--- PASS: TestGitHubPRHandlerSurfacesAPIErrors (0.00s)
--- PASS: TestGitHubClientGetPullRequestDecodesMergedFields (0.00s)
--- PASS: TestGitHubClientListEndpointsDecodeAndBoundPagination (0.00s)
--- PASS: TestGitHubClientNewEndpointsReuseErrorClassification (0.00s)
```

### Gate 1 — `gofmt -l .`

```
$ gofmt -l .
[exit 0]
```

### Gate 2 — `go vet ./...`

```
$ go vet ./...
[exit 0]
```

### Gate 3 — targeted action + trap runtime tests

```
$ go test ./internal/action/runtime/... ./internal/trap/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/action/runtime	0.101s
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	0.031s
[exit 0]
```

### Gate 4 — race detector

```
$ go test -race ./internal/trap/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/trap/runtime	1.075s
[exit 0]
```

### Gate 5 — full regression

```
$ go test ./... -count=1
full suite exit=0
50 packages report ok; zero FAIL / --- FAIL lines
```

### Scope audit

```
$ git diff --name-only a762a3d -- internal/worker/daemon internal/actor internal/trap/spec docs
(empty)
```

No file under `internal/worker/daemon/**`, `internal/actor/**`, `internal/trap/spec/**` or
`docs/**` is modified by this slice.
