# Implementation Plan — Slice 049b

**Feature**: `specs/049b-github-pr-client-and-handler/`
**Blueprint authority**: `docs/stage5/049-action-runtime-tool-and-git-github-builtins.md` §2, §3.3, §4

## 1. Package / file layout

```
internal/action/runtime/
  github_client.go                     # GitHubRepo, ParseGitHubRepoURL, GitHubClient,
                                       #   GitHubClientOptions, GitHubPullRequest(Input)
  github_pr_handler.go                 # NewGitHubPRHandler, GitHubPRHandlerOptions,
                                       #   ArtifactBodyReader, config decoder, body truncation
  github_pr_handler_test.go            # Tier 1: URL parsing, headers, config validation,
                                       #   token precedence, artifact body, truncation, upsert,
                                       #   protected branch, executor retry, output identity
  github_pr_handler_integration_test.go# Tier 2 (`//go:build integration`): real bare repo + git
specs/049b-github-pr-client-and-handler/
  spec.md plan.md research.md data-model.md quickstart.md tasks.md
  contracts/github-pr-action.md contracts/source-credentials.md
```

Deliberately untouched: `executor.go`, `git_push_handler.go`, their tests, `tool_handler.go`
(049c), `internal/worker/daemon` (049d), `BuiltinHandlers` (must keep listing only
`NewGitPushHandler`).

## 2. Execution pipeline

```
githubPRHandler.Execute(ctx, req)
  ├─ decodeConfig: unsupported key → Permanent; ordered validation (from → into → head → base
  │                → title → body → draft); body artifact read via ArtifactBodyReader
  ├─ resolveCredentials:
  │    1. req.EnvVars["GITHUB_TOKEN"]                 → token, TokenRef = "GITHUB_TOKEN"
  │    2. ResolveSourceCred(into.address).tokenRef    → scoped EnvVars/LookupEnv lookup
  │    3. otherwise → Permanent(actionable token error)
  ├─ adapter := opts.Git | req.Git | git.NewCLIAdapter; adapter = GitFactory(adapter)
  ├─ ResolveBranchSHA(into.url, head_branch, auth)
  │    missing branch / head != from.commit_sha → push required
  │    other error → "github_pr resolve remote head <branch>: <err>"
  ├─ if push required:
  │    PrepareWorkspace(into.url, fetchBranch=from.work_branch|base_branch,
  │                     from.commit_sha, req.WorkDir, auth)
  │    PushCommit(req.WorkDir, into.url, head_branch, from.commit_sha, "", auth)
  │    RegisterProtected(ctx, into.url, head_branch)          ← before REST
  ├─ FindOpenPullRequest(head, base)
  │    found → UpdatePullRequest(number, title, body)   (PATCH)
  │    none  → CreatePullRequest({title, body, head, base, draft}) (POST)
  └─ Result{Output: {pr_number, pr_url, head_branch, base_branch, head_sha}}
```

## 3. Design decisions

### 3.1 Why `ResolveSourceCred` exists

The published `source` cty value only exposes `address`, `kind`, `name`, `url`, `branch`,
`commit_sha`. `token_ref` / `ssh_key_ref` live exclusively in the plan node config produced by
`internal/planner/export.go::encodeSourceConfig`, and slice 049a's `Request` is frozen (it has no
plan-node field; `executor.go` belongs to 049d). Credentials for `into` therefore enter through a
consumer-boundary callback `ResolveSourceCred(address) (tokenRef, sshKeyRef *string, ok bool)`.
049d wires it to the run/plan node inventory. Contract: `contracts/source-credentials.md`.

### 3.2 Why `ArtifactBodyReader` exists and why the production reader needs `RunID`

Artifact cty values (`internal/worker/spec/artifact.go::artifactValueForRuntime`) carry only
`id`, `name`, `kind`, `type`, `path`, `rel_path`, and flags — the blob key is run-scoped
(`runs/<runID>/artifacts/<id>.zip`, `internal/artifact/service.go:138`). `blob.Store` has no
listing API, so the run ID cannot be derived from the artifact value. `GitHubPRHandlerOptions`
therefore adds one additive field, `RunID string`, alongside the fields named by the slice brief;
049d supplies the attempt's run ID. Tier 1 tests inject an in-memory `ArtifactBodyReader`, so the
production ZIP path stays behind a single boundary and no test needs a blob store.

### 3.3 `GitFactory`

The parsed repository identity (`into.url`) must be a real GitHub/GHES URL for API calls, but
integration tests must push to a local bare repository. `GitFactory(func(git.Adapter) git.Adapter)`
wraps the resolved adapter so tests (and future hosts) can redirect repository URLs; production
leaves it nil.

### 3.4 Retry classification (owned by `ActionExecutor`)

| Condition | Error kind | Retried? |
| --- | --- | --- |
| HTTP 2xx | — | success |
| HTTP 408 / 429 | plain `fmt.Errorf` | yes, when policy allows |
| HTTP >= 500 | plain `fmt.Errorf` | yes |
| transport error (DNS, reset, timeout) | plain `fmt.Errorf` | yes |
| other HTTP 4xx | `Permanent(...)` | no |
| config / credential / artifact errors | `Permanent(...)` | no |
| git resolve/push/register errors | plain `fmt.Errorf` | yes |

`ResolveBranchSHA` failures other than "branch not found on repository" wrap as
`github_pr resolve remote head <branch>: <err>` (retryable). Push failures wrap as
`github_pr push %q: <err>` (retryable).

### 3.5 Error catalogue

| Condition | Message |
| --- | --- |
| missing config | `github_pr config is required` |
| unknown key | `github_pr config: unsupported argument %q` |
| missing `from` | `github_pr config requires from` |
| non-object `from` | `github_pr from must be an object` |
| bad SHA | `github_pr from.commit_sha %q is not a valid commit SHA` |
| missing `into` | `github_pr config requires into` |
| non-object `into` | `github_pr into must be an object` |
| empty URL | `github_pr into.url must not be empty` |
| unparsable URL | `parse GitHub remote URL %q: <reason>` (e.g. `URL must contain exactly owner/repo`) |
| bad URL | `parse GitHub remote URL %q: <reason>` |
| no head branch | `github_pr config requires head_branch or from.work_branch` |
| bad head | `github_pr config: head_branch %q is not a valid branch name: <err>` |
| no base branch | `github_pr config requires base_branch or into.branch` |
| bad base | `github_pr config: base_branch %q is not a valid branch name: <err>` |
| equal branches | `github_pr config: head_branch %q must differ from base_branch %q` |
| missing title | `github_pr config requires title` |
| blank title | `github_pr config: title must not be empty` |
| bad body type | `github_pr config: body must be a string or an artifact object` |
| bad body UTF-8 | `github_pr config: body artifact %q is not valid UTF-8` |
| bad draft | `github_pr config: draft must be a bool` |
| unknown value | `github_pr config: <name> must be known at runtime` |
| unresolved `token_ref` | `github_pr token_ref %q on source %q is not set or empty` |
| no token | `github_pr requires a GitHub API token for <Host>: set env_refs["GITHUB_TOKEN"] on the action, or token_ref on source "<into.address>"; an SSH key alone cannot authenticate the REST API` |
| no workspace | `github_pr requires a per-attempt workspace directory` |
| resolve failure | `github_pr resolve remote head <branch>: <err>` |
| workspace failure | `github_pr prepare workspace: <err>` |
| push failure | `github_pr push %q: <err>` |
| protected failure | `github_pr register protected branch %q: <err>` |
| REST failure | `github_pr <operation> pull request: HTTP <status>: <body≤512>` |

## 4. Reuse map (no re-implementation)

| Need | Reused from |
| --- | --- |
| Remote resolve/fetch/push | `git.Adapter` (`ResolveBranchSHA`, `PrepareWorkspace`, `PushCommit`) |
| Missing branch detection | 049a `isMissingRemoteBranch` |
| Commit SHA validity | `git.IsValidCommitSHA` |
| Branch-name rules | `internal/spec.ValidateBranchName` |
| Action type constant | `actionspec.TypeGitHubPR` |
| Permanence marker | 049a `Permanent` / `IsPermanent` |
| Artifact blob key | `internal/artifact/service.go` convention `runs/<runID>/artifacts/<id>.zip` |
| Blob access | `blob.Store.Get` |
| Credential scoping | `Request.EnvVars` then `Request.LookupEnv` (049a semantics) |

## 5. Golden isomorphism

Nothing here touches HCL decoding, block registration, meta-arguments, DAG construction or
plan/apply traversal. `github_pr` keeps its 048a plan-time output type; the runtime `Result.Output`
is exactly that five-attribute object.

## 6. Constitution Check (Principles I–VI)

| Principle | Assessment |
| --- | --- |
| **I. Spec-first, single-purpose slices** | ✅ Spec/plan/research/data-model/contracts/tasks authored before production code; one responsibility (GitHub PR upsert). |
| **II. Strict TDD** | ✅ T001–T012 exist; each test was run red before implementation. |
| **III. Pure core & real-dependency boundaries** | ✅ Tier 1 uses `httptest.Server`, fake `git.Adapter`, in-memory artifact reader; real git/bare repo lives in `//go:build integration`. |
| **IV. Runtime enforcement** | ✅ Protected-branch registration happens in the trusted host before any REST mutation; no prompt or agent text is trusted. |
| **V. Parity & traceability** | ✅ The single handler API and error catalogue are shared by standalone and Dapr modes (049d only wires them). |
| **VI. Research-first & surgical sizing** | ✅ `internal/git`, `internal/planner/export.go`, `internal/artifact/service.go`, `blob.Store` and `docs/hcl-contract.md` §6 were read before designing; no `golden`/`internal/git` behaviour duplicated. |

## 7. Complexity Tracking

| Deviation | Why | Principle |
| --- | --- | --- |
| `GitHubPRHandlerOptions` adds `RunID string` beyond the slice brief sketch | Artifact cty values carry only `id`; blob keys are run-scoped and `blob.Store` cannot enumerate keys. The production reader cannot be implemented otherwise. Additive only — 049d wiring sets it. | III |
| Integration test redirects the parsed HTTPS remote to a local bare repo via `GitFactory` | `ParseGitHubRepoURL` must reject local paths by contract, while Tier 2 must push to a real local repository. | III |
| Tier 2 file named `github_pr_handler_integration_test.go` instead of `github_pr_handler_test.go` | Keeps `go test ./...` free of real `git` processes (AGENTS.md §4). | III |

## 8. Verification gates

Measured on delivery:

```
$ gofmt -l .
(no output)
$ go vet ./...
(no output)
$ go test ./... -count=1
ok  	github.com/lonegunmanb/sofa/internal/action/runtime	0.076s
... every other package ok / no test files
$ go test -tags integration ./internal/action/runtime/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/action/runtime	0.427s
$ go test ./internal/action/runtime/ -run 'TestActionExecutor|TestGitPush' -count=1
ok  	github.com/lonegunmanb/sofa/internal/action/runtime	0.017s
```

Targeted suite: `go test ./internal/action/runtime/ -run GitHubPR -count=1` → `ok ... 0.018s`
(every named T001–T014 scenario plus the unresolved `token_ref` case). Tier 2 ran `TestGitHubPRIntegrationPushesAndUpsertsSinglePullRequest`
against a real bare repository: first run pushed `feat/049` and POSTed PR #1, the re-run advanced
the bare ref to the new `main` SHA and PATCHed `/repos/acme/widgets/pulls/1` with the POST count
still `1`.

`git status --porcelain` shows only this slice's files; `BuiltinHandlers`, `executor.go`,
`git_push_handler.go` and `internal/worker/daemon/**` are unchanged.
