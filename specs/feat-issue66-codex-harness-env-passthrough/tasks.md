# Tasks — Issue #66: codex harness_env passthrough

Legend: `[x]` done. TDD ordering is strict: every implementation task is preceded by
its failing test task.

## Phase 1 — Investigation & Spec-First artifacts

- [x] T001 Inspect `plugins/sofa-harness-codex/internal/server/auth.go` (`resolveAuth`,
      `hostCredentialEnv`, `hostCodexHome`) and record the credential matrix.
- [x] T002 Inspect `server.go` `OpenSession` / `sanitizeChildEnv` / `mergeEnv` and confirm
      `req.GetHarnessEnv()` is only consumed for credential preflight and scrubber
      registration — non-credential entries are dropped.
- [x] T003 Inspect `config.go` and confirm no `[shell_environment_policy]` is rendered nor
      passed through `-c` override args.
- [x] T004 Compare with `plugins/sofa-harness-claude/src/sofa_harness_claude/auth.py`, which
      copies non-sensitive `harness_env` entries into `child_env`.
- [x] T005 Write `specs/feat-issue66-codex-harness-env-passthrough/spec.md`
      (problem, US-1..US-3, FR-001..FR-006, SC-001..SC-003).
- [x] T006 Write `specs/feat-issue66-codex-harness-env-passthrough/plan.md`
      (change list, security analysis, Constitution Check).

## Phase 2 — RED (failing tests first)

- [x] T007 Add `SOFA_FAKE_ENV_DUMP` hook to `fakecodex_test.go` so the fake
      `codex app-server` can persist its own `os.Environ()` for assertions.
- [x] T008 Add `TestForwardHarnessEnvKeepsOnlyNonCredentialEntries` — unit-level: proxies,
      `no_proxy` and custom non-sensitive keys survive; credentials/`CODEX_HOME` drop.
- [x] T009 Add `TestRenderConfigDeclaresCredentialSafeShellEnvironmentPolicy` — rendered
      `config.toml` carries `[shell_environment_policy]` with proxy-permitting inherit and
      credential excludes.
- [x] T010 Add `TestOverrideArgsDeclareCredentialSafeShellEnvironmentPolicy` — the same
      policy is delivered through `-c` override args.
- [x] T011 Add `TestOpenSessionForwardsProxyHarnessEnvToCodexChild` — end-to-end: the real
      child process env dump contains `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` and the custom
      non-sensitive entry, and contains no forwarded credential or forged `CODEX_HOME`.
- [x] T012 Add `TestOpenSessionRejectsHostModeWithForwardedHarnessCredentials` — forwarding
      must not open a credential bypass; `auth_mode = "host"` + harness credentials still
      fails `OpenSession`.
- [x] T013 Run the suite and confirm RED for the expected reason
      (`undefined: forwardHarnessEnv` compile failure).

## Phase 3 — GREEN (minimal implementation)

- [x] T014 `env.go`: add `authGovernedEnvKeys` + `isAuthGovernedEnvKey`
      (`OPENAI_API_KEY`, `OPENAI_BASE_URL`, `AZURE_OPENAI_API_KEY`, `CODEX_API_KEY`,
      `SOFA_CODEX_*` provider credentials, `CODEX_HOME`, plus the existing scrub list).
- [x] T015 `env.go`: add `forwardHarnessEnv(env map[string]string) map[string]string` that
      drops empty keys, keys containing `=`/NUL, scrubbed/auth-governed keys and NUL values,
      returning `nil` when nothing survives.
- [x] T016 `server.go`: `OpenSession` merges `forwardHarnessEnv(req.GetHarnessEnv())` into the
      child env **before** `auth.ExtraEnv` and the `CODEX_HOME` merge, so `resolveAuth`
      keeps exclusive ownership of credential keys and the codex home directory.
- [x] T017 `config.go`: add `codexShellEnvInherit = "all"`, `codexShellEnvExcludes`
      (credential keys, `*_KEY`, `*_TOKEN`, `*_SECRET`, `CODEX_HOME`) and
      `shellEnvironmentPolicy()`.
- [x] T018 `config.go`: render `[shell_environment_policy]` in `render()` and emit
      `shell_environment_policy.inherit` / `ignore_default_excludes` /
      `exclude` in `overrideArgs()`.
- [x] T019 Verify `SOFA_TOOL_*` is intentionally *not* excluded (Stage 9 Track C out-of-band
      tool IPC depends on it) and document that decision in `plan.md`.
- [x] T020 Re-run the targeted tests; all five pass GREEN.

## Phase 4 — Refactor & verification

- [x] T021 `gofmt` all touched files; confirm `gofmt -l plugins/sofa-harness-codex` is empty.
- [x] T022 `cd plugins/sofa-harness-codex && go test -race -count=1 ./...` passes
      (`internal/appserver`, `internal/bridge`, `internal/server`).
- [x] T023 Repo-wide quality gate `go run ./scripts/check-go-quality.go` passes
      (gofmt walk + `go vet ./...` + `go test ./... -count=1 -p 1`).
- [x] T024 Confirm the worktree carries no test/build artifacts (temp state lives in
      `t.TempDir()`).
- [x] T025 Write `/.sofa/artifacts/summary.md` with the change summary and verification
      evidence.
