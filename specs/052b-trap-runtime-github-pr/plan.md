# Implementation Plan — 052b `trap "github_pr"` poll handler

## Technical approach

1. **Extend the `049` client, do not fork it.** Add five read methods to
   `internal/action/runtime/GitHubClient`. They reuse the existing private transport helper
   so auth headers, `X-GitHub-Api-Version`, token redaction, timeouts, retryable/permanent
   classification and the 1 MiB response bound stay in one place. Only the diagnostic noun
   ("pull request", "check runs", …) varies.
2. **Extend `PollOutcome` additively.** `UpdatedURL`, `UpdatedBranch` and `UpdatedSHA` are
   zero-value compatible strings. `052c` copies them into `AfterStepRecord`; `052b` only
   fills them for Rule A.
3. **Implement one stateless handler.** `GitHubPRHandler` stores only immutable options. Each
   `Poll` validates the frozen `TrapConfig`, resolves the token through the injected
   resolver, builds one client, performs the reads and evaluates a fixed rule order:
   `merged → closed && !merged → changes_requested → CI checks → checks_passed → approved →
   WAITING`.
4. **Keep all policy in pure helpers** (`githubPRNumber`, `resolveGitHubPRSource`,
   `resolveGitHubPRToken`, `callerCommitSHA`, `evaluateGitHubPRChecks`,
   `latestGitHubPRReviewStates`, `renderGitHubPRReviewReport`,
   `renderGitHubPRCheckReport`, `matchGitHubPRRework`). They take values, return values and
   are trivially unit-testable through `Poll`.
5. **Red first.** The handler test file is written and executed before the handler exists;
   the compile failure is recorded in `tasks.md`.

## Constitution Check

| Principle | Assessment |
| --- | --- |
| I. Spec-First Delivery | `spec.md`, this plan, `research.md`, `data-model.md`, `contracts/`, `quickstart.md` and `tasks.md` precede code. |
| II. Strict TDD | `github_pr_handler_test.go` and `github_client_test.go` are authored first; Red output, Green output and every gate are pasted into `tasks.md`. |
| III. Pure Core & Real-Dependency Boundaries | The handler is pure policy over an injected `GitHubPRClient` interface. The real REST client stays at the `049` adapter boundary and is exercised with a real `httptest.Server`, not a mock of CLI output. |
| IV. Runtime Enforcement Over Prompt Trust | PASS/REWORK/PR_CLOSED are computed deterministically from GitHub JSON; nothing is inferred from agent prose. |
| V. Single-Node & Distributed Parity | The handler is transport-agnostic and stateless, so standalone and Dapr modes observe identical semantics once `052c` invokes it. |
| VI. Research-First & Surgical Task Sizing | `research.md` records file/line evidence; the slice covers exactly one handler plus additive client reads. No schema, actor, daemon, UI or docs change. |

## Complexity Tracking

| Addition | Why it is justified | Rejected alternative |
| --- | --- | --- |
| Five new methods + four result types on `GitHubClient` | `049` already owns URL parsing, credentials, retry classification and redaction. A second client would duplicate security-sensitive code. | A new `internal/trap/runtime` REST client (duplication, two redaction paths). |
| Parameterising the private transport helper with a resource noun | Lets checks/statuses/reviews produce `github_pr list check runs: …` instead of a misleading `… list-checks pull request: …` while preserving every existing message byte-for-byte. | A second transport function (two auth paths). |
| Three `PollOutcome` string fields | `052c` must persist Rule A's advance target. Adding fields is zero-value compatible and does not change existing `probe` behavior. | A side channel or a new outcome subtype (would break the frozen 052a contract). |
| Fetching reviews before CI even when no rework declares `changes_requested` | Needed to report `LastObserved="changes_requested"` and to evaluate `approved` in the same tick. | A second reviews round-trip later in the tick (more API calls, inconsistent snapshot). |

No architectural exception requires maintainer approval.

## TDD task order

1. Spec artifacts (this directory).
2. RED: `internal/trap/runtime/github_pr_handler_test.go` and
   `internal/action/runtime/github_client_test.go`.
3. GREEN: client additions, then handler.
4. Gates: `gofmt`, `go vet`, targeted tests, `-race`, full suite.
5. Record evidence in `tasks.md` and write the artifact summary.
