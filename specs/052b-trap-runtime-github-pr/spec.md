# Feature Specification — 052b `trap "github_pr"` poll handler

## Purpose

Add the second `PollHandler` of Stage 5 `052`: the stateless `trap "github_pr"` handler
inside `internal/trap/runtime`. One poll tick reads a pull request through the `049` GitHub
REST client and maps its state onto the frozen `052a` `PollOutcome` contract:

- **Rule A** — merged → `PASS` plus the upstream `(url, branch, sha)` tuple;
- **Rule B** — CI settlement with `checks_fail_fast`, a stale-`head_sha` guard and an
  aggregated Markdown rework report;
- **Rule C** — `CHANGES_REQUESTED` rework and closed-unmerged `PR_CLOSED` intervention.

The handler is pure orchestration. It never registers reminders, never sleeps, never
enforces `timeout`, never persists an `AfterStepRecord`, never creates a decision card and
never calls `AdvanceForRework` — all of that is slice `052c`.

## Mandatory reading

- `docs/stage5/052-trap-polling-probe-and-github-pr.md` §1.3, §2, §3.1, §3.3 and §4.
- `docs/stage5/051-trap-schema-and-human-timer-traps.md` §3.1/§3.3 (frozen `github_pr`
  fields and `rework` semantics).
- `docs/stage5/049-action-runtime-tool-and-git-github-builtins.md` §3.3 (GitHub REST client
  and token rules).
- `specs/052a-trap-runtime-poller-and-probe/{spec.md,contracts/poll-contract.md,data-model.md}`.
- `.specify/memory/constitution.md` Principles I–VI.
- Source truth: `internal/trap/runtime/{poller.go,probe_handler.go}`,
  `internal/trap/spec/{schema.go,github_pr.go}`,
  `internal/action/runtime/{github_client.go,github_pr_handler.go}`,
  `internal/source/schema.go`.

## Scope boundary (hard)

In scope:

- NEW `internal/trap/runtime/github_pr_handler.go`.
- NEW `internal/trap/runtime/github_pr_handler_test.go`.
- ADDITIVE `internal/action/runtime/github_client.go`: `GitHubPullRequest.Merged` /
  `MergeCommitSHA`, `GetPullRequest`, `ListCheckRuns`, `ListCommitStatuses`,
  `ListReviews`, `ListReviewComments`, the four exported result types, and a NEW
  `internal/action/runtime/github_client_test.go`.
- ADDITIVE `PollOutcome.UpdatedURL` / `UpdatedBranch` / `UpdatedSHA` zero-value fields.
- `specs/052b-trap-runtime-github-pr/`.

Out of scope — MUST NOT be edited:

- `internal/worker/daemon/**` (`PollTrap` endpoint), `internal/actor/run/**` and
  `internal/actor/node/**` (`after_chain`, reminders, `DecisionKindTrapPRClosed` cards,
  `AdvanceForRework`) — **052c**.
- `internal/trap/spec/**` (frozen schema), `docs/**`, `README.md`, HCL contract files, new
  Go dependencies — 052c / 055 close documentation.

## User stories

### US1 — Default interval and config validation

As the scheduler, I want the handler to validate its frozen config and expose the unified
`1m` default so that `github_pr` polling matches `probe`.

Acceptance scenarios:

- **Given** a `TrapConfig` with `PollInterval == nil`, **when** `PollInterval(cfg)` runs,
  **then** it returns `time.Minute` and `trapspec.DefaultPollInterval`.
- **Given** an explicit `30s`, **when** `PollInterval(cfg)` runs, **then** it returns `30s`.
- **Given** `cfg.Type` set to another type, **when** `Poll` runs, **then** it errors.
- **Given** `cfg.Source` that is not a `source` block reference, **when** `Poll` runs,
  **then** it errors.
- **Given** `pr_number` that is `cty.NilVal`, unknown, non-numeric or not a positive whole,
  **when** `Poll` runs, **then** it errors with a clear message.
- **Given** a token in `cfg.EnvRefs["GITHUB_TOKEN"]` or in `source.token_ref`, **when**
  `Poll` runs, **then** the REST request carries `Authorization: Bearer <token>`.
- **Given** no token, **when** `Poll` runs, **then** the error tells the operator to set
  `env_refs["GITHUB_TOKEN"]` or `source.token_ref` and never echoes a value.

### US2 — Rule A: merged passes and advances upstream

As the run runtime, when the PR merged I want the step to pass and publish the merge commit
so downstream workers build on the new trunk.

Acceptance scenarios:

- **Given** `merged=true`, a non-empty `merge_commit_sha`, `base.ref=main`, `head.sha=abc`
  and `"merged"` in `pass_on`, **when** `Poll` runs, **then** `State == PASS`,
  `UpdatedURL == source.url`, `UpdatedBranch == "main"`, `UpdatedSHA == <merge sha>`, and
  `Output` has exactly `pr_number, outcome, state, merge_commit_sha, url, branch,
  commit_sha` with `outcome=state="merged"`.
- **Given** the same PR but `"merged"` absent from `pass_on`, **when** `Poll` runs, **then**
  it returns `WAITING` with `LastObserved == "merged"` and no error.

### US3 — Rule B: CI aggregation, fail-fast and stale-SHA guard

As an operator I want one deterministic rework report covering every failed check on the
expected commit, without stale results from an older push triggering rework.

Acceptance scenarios:

- **Given** tick 1 has `c1=failure`, `c2/c3=in_progress` and `checks_fail_fast=false`,
  **when** `Poll` runs, **then** it returns `WAITING` (never `REWORK`) and `LastObserved`
  states the failed/pending counts.
- **Given** tick 2 has `c1=failure`, `c3=failure` and everything terminal, **when** `Poll`
  runs, **then** it returns `REWORK` on `checks_failed` naming the declared rework block and
  its `Summary` contains both failures (names, links and summaries) and no passing check.
- **Given** tick 1 again but `checks_fail_fast=true`, **when** `Poll` runs, **then** it
  returns `REWORK` immediately with only the currently failed check.
- **Given** a failed check run whose `head_sha` is older than the caller/PR head and all
  current-SHA checks succeed, **when** `checks_passed` is in `pass_on`, **then** it returns
  `PASS` with `outcome="checks_passed"`.
- **Given** no checks or statuses at all, **when** `Poll` runs, **then** it never passes
  vacuously.
- **Given** failures but no `rework` block declaring `checks_failed`, **when** `Poll` runs,
  **then** it returns `WAITING` with `LastObserved == "checks_failed"`.

### US4 — Rule C: `CHANGES_REQUESTED` rework and closed-unmerged intervention

As the runtime I want reviewer feedback turned into a rework request and a rejected PR turned
into a human intervention hand-off.

Acceptance scenarios:

- **Given** a latest `CHANGES_REQUESTED` review with body `B`, two inline comments and a
  `rework` block declaring `changes_requested`, **when** `Poll` runs, **then** it returns
  `REWORK` with `ReworkOn="changes_requested"`, the declared block name, and a `Summary`
  containing `B` and every `path:line` comment.
- **Given** the same review but no rework block declaring `changes_requested`, **when**
  `Poll` runs, **then** it returns `WAITING` with `LastObserved="changes_requested"`.
- **Given** `state=closed`, `merged=false`, **when** `Poll` runs, **then** it returns
  `PR_CLOSED` with no error, `Summary` explaining the rejection, and `Details` carrying
  `decision_kind=trap_pr_closed`, `pr_number`, `url`, `reason` and
  `options=continue_rework,abort_run`; the outcome is never `REWORK` or an error.
- **Given** the same PR, **when** the handler returns, **then** it has created no card, no
  record and no rework action (those are asserted absent by `052c`).

### US5 — `approved` pass

As an operator who configured `pass_on = ["approved"]`, when a reviewer approved the latest
revision and nobody currently requests changes, the step passes.

Acceptance scenario:

- **Given** `"approved"` in `pass_on`, an `APPROVED` review and no `CHANGES_REQUESTED`
  state, **when** `Poll` runs, **then** it returns `PASS` with `outcome="approved"` and the
  same 7-key output shape as `checks_passed`.

## Functional requirements

- **FR-001** `NewGitHubPRHandler` returns a handler whose `TrapType()` is
  `trapspec.TypeGitHubPR`; construction validates only wiring and never performs I/O.
- **FR-002** `Poll` rejects a non-empty `cfg.Type` that is not `github_pr`; address/name
  fallbacks reuse `probeAddress` / `probeTrapName`.
- **FR-003** `cfg.Source` is validated with `corespec.ValidateBlockReference(source,
  "source", scope)`; `url` and `address` are read from the reference.
- **FR-004** `cfg.PRNumber` must be a known positive whole number.
- **FR-005** Token precedence is `cfg.EnvRefs["GITHUB_TOKEN"]` → `ResolveSourceCred`
  `token_ref` → error. `ssh_key_ref`-only sources are rejected for the REST API.
- **FR-006** `PollInterval(cfg)` is `1m` for nil/zero/negative and preserves a positive
  explicit value; the handler never mutates `cfg`.
- **FR-007** Rule A emits the 7-key merged output and the three `Updated*` fields.
- **FR-008** Rule C closed-unmerged emits `PR_CLOSED` with the five required `Details` keys.
- **FR-009** `CHANGES_REQUESTED` reduction uses each author's latest non-empty state; the
  rework Markdown deterministically orders reviews and inline comments and uses
  `original_line` when `line` is absent.
- **FR-010** CI evaluation considers only check runs whose `head_sha` equals the expected
  SHA (empty matches) and statuses whose `sha` equals it; the expected SHA is
  `req.Caller.commit_sha` when known and non-empty, else `pr.HeadSHA`.
- **FR-011** Failed check-run conclusions are `failure`, `timed_out`, `cancelled`,
  `action_required`; failed statuses are `failure` and `error`; pending check runs are
  `queued` and `in_progress`; pending statuses are `pending`.
- **FR-012** `checks_fail_fast=false` waits while any expected-SHA check is pending, then
  aggregates every failure into one Markdown report; `true` reworks immediately with the
  failures known at that tick. Reports are capped at 16000 bytes with a truncation notice.
- **FR-013** `approved` passes only when at least one latest review state is `APPROVED` and
  none is `CHANGES_REQUESTED`.
- **FR-014** The handler never reads `os.Environ` directly, never sleeps, never registers a
  reminder, never applies `timeout`, never contains mutable shared state, and never echoes a
  token in any error, summary or detail.

## Non-goals

- Reminder registration, `ArmedAt`/`timeout` enforcement, daemon `PollTrap`, `after_chain`,
  `AfterStepRecord` persistence, `DecisionKindTrapPRClosed` cards and `AdvanceForRework`
  answers — **052c**.
- Any schema, planner, UI, documentation or module-dependency change.
- Pagination beyond the documented single page of 100 items.

## Measurable success criteria

1. All nine required handler tests and the focused client tests pass with
   `go test ./internal/action/runtime/... ./internal/trap/runtime/... -count=1`.
2. `go test -race ./internal/trap/runtime/...` passes, proving statelessness.
3. `gofmt -l .` prints nothing and `go vet ./...` exits 0.
4. `go test ./... -count=1` passes, proving the `049` client additions broke nothing.
5. A grep of the new handler shows zero references to reminders, actors, daemon packages or
   `os.Environ`.
