# Feature Specification — Slice 049b: GitHub PR client + built-in `github_pr`

**Feature directory**: `specs/049b-github-pr-client-and-handler/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/049-action-runtime-tool-and-git-github-builtins.md` §2, §3.3, §4 (verbatim authority)
**Parent contract**: `docs/hcl-contract.md` §6 `action "<type>" "<name>"` (output type frozen by `specs/048a-action-spec-registry-and-decoding/contracts/action-values.md` §4)
**Depends on (merged)**: `specs/049a-action-executor-and-git-push/` — `Handler`, `Request`, `Result`, `Permanent`, `isMissingRemoteBranch`
**Out of scope**: `action "tool"` (`tool_handler.go`, slice 049c); `BuiltinHandlers` registration, worker/daemon surface and runtime resolvers (slice 049d)

## 1. Summary

`internal/action/spec` already freezes the `github_pr` declaration and plan-time output type. This
slice delivers the trusted-host execution half:

1. A standard-library-only GitHub REST client (`github_client.go`) that parses GitHub/GitHub
   Enterprise remotes and performs the idempotent PR upsert.
2. The built-in `github_pr` handler (`github_pr_handler.go`) that validates the runtime-evaluated
   `config {}`, resolves credentials, pushes the produced commit when the remote head differs,
   registers the opened branch as protected, and then PATCHes or POSTs exactly one pull request.

No DAG, HCL decoding, schema or `golden` capability is re-implemented. The handler consumes the
already caller-bound `config` object and reuses `internal/git`, `internal/spec` and
`internal/blob` through their existing interfaces.

## 2. User stories

### US1 — Publish a produced commit as one reviewable Pull Request

**As** a workflow author **I want** `action "github_pr" "<name>"` to push
`from.commit_sha` to `head_branch` and open a PR into `base_branch` **so that** a worker result
becomes reviewable without an operator running git by hand.

**Acceptance (deterministic)**
- AC1.1 `from` is required, must be an object, and `from.commit_sha` must pass
  `git.IsValidCommitSHA`.
- AC1.2 `into` is required, must be a source object with a non-empty `url`; the URL must parse as
  GitHub/GitHub Enterprise (HTTPS, SCP or `ssh://`).
- AC1.3 `head_branch` defaults to `from.work_branch`; `base_branch` defaults to `into.branch`;
  both are validated with `spec.ValidateBranchName` and must differ.
- AC1.4 `title` is required and non-blank; `draft` defaults to `false`.
- AC1.5 When the remote `head_branch` is absent or not equal to `from.commit_sha`, the handler
  fetches `from.work_branch` (fallback `base_branch`), pins `from.commit_sha`, and pushes it to
  `head_branch`. When the remote head already equals `from.commit_sha`, no push happens.
- AC1.6 The success output is exactly `{pr_number, pr_url, head_branch, base_branch, head_sha}`
  and its `cty` type is identical to the 048a plan-time type.

### US2 — Re-running the action updates one PR instead of creating duplicates

**As** an operator **I want** a second execution to update the same pull request **so that**
rework commits never spawn duplicate PRs.

**Acceptance (deterministic)**
- AC2.1 Before creating, the handler issues
  `GET /repos/{owner}/{repo}/pulls?state=open&head={owner}:{head}&base={base}`.
- AC2.2 A non-empty result is updated with `PATCH /repos/{owner}/{repo}/pulls/{number}` carrying
  `{title, body}`; no `POST` is issued.
- AC2.3 An empty result is created with exactly one `POST /repos/{owner}/{repo}/pulls` carrying
  `{title, body, head, base, draft}`.
- AC2.4 `pr_number` equals the existing PR number on both paths.

### US3 — Workflow authors can use an artifact as the PR body

**As** a workflow author **I want** `body = caller.artifact.summary` **so that** generated
Markdown becomes the PR description without user-written file scripts.

**Acceptance (deterministic)**
- AC3.1 A `cty.String` body is used verbatim.
- AC3.2 An object with `kind == "artifact"` and a non-empty `id` is read through the injected
  `ArtifactBodyReader`; the production reader loads blob key
  `runs/<runID>/artifacts/<artifactID>.zip` from `blob.Store` and selects the entry at
  `rel_path` (fallback: the single non-directory entry).
- AC3.3 Bodies longer than 60000 bytes are cut at the last valid UTF-8 rune boundary at or below
  the limit and suffixed with exactly
  `\n\n---\n\n_Truncated: artifact body exceeded the 60000-byte PR body limit._`.
- AC3.4 Invalid UTF-8 is rejected with `github_pr config: body artifact %q is not valid UTF-8`.

### US4 — Opened branches are protected before GitHub is mutated

**As** an operator **I want** the opened branch registered as protected **so that** run cleanup
never deletes a branch that is backing an open PR.

**Acceptance (deterministic)**
- AC4.1 After a successful push and before the first REST call, the handler invokes
  `RegisterProtected(ctx, into.url, head_branch)`; a nil callback is a no-op.
- AC4.2 A registration error fails the attempt with
  `github_pr register protected branch %q: <err>` and no REST call is made.

## 3. Functional requirements

- FR-001 `github_client.go` uses only the standard library (`net/http`, `net/url`, `encoding/json`)
  and MUST NOT add `go.mod`/`go.sum` entries or depend on `github.com/google/go-github`.
- FR-002 `ParseGitHubRepoURL` accepts HTTPS, SCP and `ssh://` remotes for `github.com` and any
  GitHub Enterprise host, strips one `.git`, and rejects credentials, query strings, fragments,
  `file://` and relative paths. `Host == "github.com"` yields `APIBase =
  https://api.github.com`; every other host yields `https://<host>/api/v3`.
- FR-003 `GitHubClient` always sends `Authorization: Bearer <token>`,
  `Accept: application/vnd.github+json`, `X-GitHub-Api-Version: 2022-11-28` and `User-Agent`.
  `APIBase` overrides the parsed API base verbatim so `httptest.Server` can be used.
- FR-004 Retry classification: `429`, `408`, `>=500` and transport errors are plain errors; all
  other `4xx` are `Permanent`; `2xx` decodes the JSON body.
- FR-005 Every client error reads
  `github_pr <operation> pull request: HTTP <status>: <body>` with the body truncated to 512
  bytes, and no error may contain the token.
- FR-006 Token precedence is exactly: materialised `req.EnvVars["GITHUB_TOKEN"]`, then the
  `token_ref` returned by `ResolveSourceCred(into.address)` resolved through the scoped
  `EnvVars`/`LookupEnv` lookup. An SSH-key-only (or absent) configuration fails with the
  actionable `github_pr requires a GitHub API token for <Host>: ...` message wrapped in
  `Permanent`.
- FR-007 The handler is exported as `NewGitHubPRHandler(GitHubPRHandlerOptions) Handler`;
  `BuiltinHandlers` MUST NOT be modified (registration is slice 049d).
- FR-008 `GitHubPRHandlerOptions.GitFactory` wraps the resolved adapter so hosts and tests can
  redirect the parsed HTTPS remote to a local path without changing the parsed repository
  identity.
- FR-009 `Result.Output` MUST NOT include `updated_upstream` or any extra attribute; `Attempts`
  and `Duration` are owned by `ActionExecutor`.

## 4. Out of scope

- Registering the handler in `BuiltinHandlers` / worker daemon surface (slice 049d).
- Resolving source credentials from the exported plan node config (slice 049d owns the resolver
  implementation; this slice only consumes the callback contract in
  `contracts/source-credentials.md`).
- `action "tool"` (slice 049c) and `after` chain execution (slice 050).

## 5. Success metrics

| Metric | Evidence |
| --- | --- |
| Every acceptance scenario is covered by a named test | `tasks.md` T001–T012 |
| No 049a regression | `go test ./internal/action/runtime/ -run 'TestActionExecutor|TestGitPush'` |
| Quality gates clean | `gofmt -l .`, `go vet ./...`, `go test ./... -count=1` |
| Real-dependency push/upsert verified | `go test -tags integration ./internal/action/runtime/...` |
