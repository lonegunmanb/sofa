# Implementation Plan: `feat-issue66-codex-harness-env-passthrough`

## Investigation

- `internal/server/server.go:OpenSession` builds the child env as
  `mergeEnv(sanitizeChildEnv(os.Environ()), auth.ExtraEnv)` and then merges
  `CODEX_HOME`/`RUST_LOG`/`RUST_BACKTRACE`. `req.GetHarnessEnv()` is only read by
  `resolveAuth` (`hostCredentialEnv`, `hostCodexHome`) and by
  `scrubberForSession`, never merged into the child env.
- `internal/server/env.go` already owns the scrub lists (`scrubbedEnvPrefixes`,
  `scrubbedEnvExact`, `isScrubbedEnvKey`) and `mergeEnv`.
- `internal/server/config.go` renders no `[shell_environment_policy]` table; codex
  therefore applies its default `inherit = "core"` policy, which cannot see
  `HTTP_PROXY`.
- `plugins/sofa-harness-claude/src/sofa_harness_claude/auth.py` is the reference:
  non-sensitive `harness_env` entries are copied into `child_env` while
  `PROXY_MANAGED_ENV_KEYS` + `CLAUDE_CONFIG_DIR` stay harness-owned.

## Change list

1. `plugins/sofa-harness-codex/internal/server/env.go`
   - Add `forwardHarnessEnv(map[string]string) map[string]string`: keeps
     non-credential entries, drops `isScrubbedEnvKey` keys and `CODEX_HOME`, drops
     empty/unsafe keys and NUL values.
2. `plugins/sofa-harness-codex/internal/server/server.go`
   - `OpenSession`: merge `forwardHarnessEnv(req.GetHarnessEnv())` into the child env
     **before** `auth.ExtraEnv` and the session `CODEX_HOME`.
3. `plugins/sofa-harness-codex/internal/server/config.go`
   - Add `codexShellEnvInherit` (`"all"`) and `codexShellEnvExcludes`; render the
     `[shell_environment_policy]` table from `render()` and the equivalent
     `-c shell_environment_policy.*` flags from `overrideArgs()`.
4. `plugins/sofa-harness-codex/internal/server/fakecodex_test.go`
   - Add `fakeEnvDumpEnv` so the fake app server records its real `os.Environ()`.
5. `plugins/sofa-harness-codex/internal/server/harness_env_test.go` (new)
   - RED-first unit tests for `forwardHarnessEnv`, the rendered policy, and two
     end-to-end `OpenSession` cases (forwarded proxies; credential/`CODEX_HOME`
     governance) plus the unchanged `auth_mode=host` conflict rejection.

## Security analysis

- Credential keys are excluded by the existing case-insensitive scrub lists, which
  already cover `OPENAI_`, `AZURE_OPENAI_`, `CODEX_`, `SOFA_CODEX_`, `SOFA_API_`,
  `PLUGIN_` prefixes and the exact API-key/token entries.
- `auth.ExtraEnv` and the resolved `CODEX_HOME` are merged last, so a forwarded entry
  can never override a resolved credential or redirect codex state.
- `shell_environment_policy` carries names/globs only, never values, so no secret can
  leak through `config.toml` or through `ps aux`-visible `-c` flags.
- `SOFA_TOOL_*` is deliberately not excluded so the out-of-band tool IPC channel
  (Stage 9 Track C) keeps working inside codex child shells.

## Constitution Check

- **I Spec-first**: `spec.md`, `plan.md`, `tasks.md` authored under
  `specs/feat-issue66-codex-harness-env-passthrough/`.
- **II TDD**: failing tests written before the production change (evidence in
  `tasks.md`).
- **III–IV Minimal diff**: two source files plus tests inside one plugin module; no
  actor, scheduler, MCP, CLI, or UI change; zero Stage 7 Track A coupling.
- **V Never re-implement upstream**: reuses `mergeEnv`, `isScrubbedEnvKey`, codex's
  native `shell_environment_policy` table instead of new filtering logic.
- **VI Verification**: `go test -race ./...` in the plugin module and the repo-wide
  `go run ./scripts/check-go-quality.go`.
