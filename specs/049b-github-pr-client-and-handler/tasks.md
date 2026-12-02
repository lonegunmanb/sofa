# Tasks — Slice 049b: GitHub PR client + built-in `github_pr`

**Input**: `spec.md`, `plan.md`, `data-model.md`, `contracts/github-pr-action.md`,
`contracts/source-credentials.md`
**Rule**: every test task precedes its implementation task (Red → Green → Refactor).

## Phase 1 — Spec-first artifacts

- [x] T000 Author `spec.md`, `plan.md`, `research.md`, `data-model.md`, `quickstart.md`,
      `contracts/github-pr-action.md`, `contracts/source-credentials.md`.

## Phase 2 — URL parsing + REST client (Tier 1)

- [x] T001 Write `TestGitHubPRParseRepoURL` table test (github.com HTTPS/`.git`/trailing `/`, SCP,
      `ssh://` with port, GHES HTTPS, SCP GHES; rejections: empty, missing repo, extra segment,
      credentials, `file://`, query, fragment) — red because `ParseGitHubRepoURL` is absent.
- [x] T002 Write `TestGitHubPRClientHeadersAndAPIBaseOverride` (`httptest.Server`; verbatim
      `APIBase`, `Authorization: Bearer`, `Accept`, `X-GitHub-Api-Version`, `User-Agent`) — red.
- [x] T003 Implement `github_client.go` URL parsing and client (`FindOpenPullRequest`,
      `UpdatePullRequest`, `CreatePullRequest`, `WebPullRequestURL`, retry classification,
      token redaction) until T001–T002 pass.

## Phase 3 — Config decoding and validation (Tier 1)

- [x] T004 Write `TestGitHubPRConfigValidation` table (nil/non-object config, unknown argument,
      missing/non-object `from`, bad SHA, missing/non-object `into`, empty/bad URL, defaults for
      `head_branch`/`base_branch`, missing/blank title, equal branches, bad head/base names,
      invalid draft, invalid body type, unknown value) — red.
- [x] T005 Write `TestGitHubPRTruncateBody` (70 KB ASCII, multi-byte rune straddling 60000,
      invalid UTF-8) — red.
- [x] T006 Implement `github_pr_handler.go` config decoding, `githubPRTruncateBody`, and
      `ArtifactBodyReader`/`githubPRArtifactReader` until T004–T005 pass.

## Phase 4 — Token precedence and artifact body (Tier 1)

- [x] T007 Write `TestGitHubPRTokenPrecedence` (`EnvVars` wins over resolver; resolver used when
      `EnvVars` empty; SSH-only exact `Permanent` error; token never echoed) — red.
- [x] T008 Write `TestGitHubPRArtifactBody` (`body = artifact` object read through injected
      `ArtifactBodyReader`, Markdown placed verbatim in the POST payload) — red.
- [x] T009 Implement credential resolution, scoped lookup, artifact body wiring and body
      truncation until T007–T008 pass.

## Phase 5 — Push + protect + idempotent upsert (Tier 1)

- [x] T010 Write `TestGitHubPRActionCreatesThenUpdatesPR` (first run: one push, one POST; second
      run: existing PR, one PATCH, zero POSTs; identical output `pr_number == 1`) — red.
- [x] T011 Write `TestGitHubPRSkipsPushWhenRemoteHeadMatches` (`ResolveBranchSHA` equals
      `from.commit_sha` → `PushCommit` not called) — red.
- [x] T012 Write `TestGitHubPRRegistersProtectedBranchFirst` (callback receives
      `(into.url, head_branch)`, runs before first REST request; callback error fails the run;
      nil callback safe) — red.
- [x] T013 Write `TestActionExecutorGitHubPRRetry` (500 then 200 → `Attempts == 2`; 422 → one
      attempt; injected instant `Sleep`) — red.
- [x] T014 Write `TestGitHubPROutputTypeIdentity` (type equals the 5-attribute object; value
      equals expected; no extra attributes) — red.
- [x] T015 Implement push/resolve/register/upsert ordering and the exact output object until
      T010–T014 pass.

## Phase 6 — Tier 2 integration

- [x] T016 Write `github_pr_handler_integration_test.go` (`//go:build integration`): seed `main`,
      first run pushes `feat/049` and creates PR #1; advance `main` with a second commit and re-run
      → bare-repo `feat/049` ref equals the new SHA and the server sees `PATCH` (not `POST`); skip
      when the git binary is absent.
- [x] T017 Run `go test -tags integration ./internal/action/runtime/... -count=1` green.

## Phase 7 — Gates

- [x] T018 `gofmt -l .` clean, `go vet ./...` clean, `go test ./... -count=1` green,
      `go test ./internal/action/runtime/ -run 'TestActionExecutor|TestGitPush' -count=1` green.
- [x] T019 Confirm `BuiltinHandlers`, `executor.go`, `internal/worker/daemon` untouched.
