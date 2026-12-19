# Plan: Enable `gocritic` Linter

## Approach

1. Configure root `.golangci.yml`:
   - add `gocritic` to `linters.enable`;
   - add `linters.settings.gocritic.enabled-checks: [deferInLoop]`;
   - add exclusion rule matching `path: contracts/actors/`, `linters: [gocritic]`,
     `text: assignOp`.
2. Run `golangci-lint run ./...` and fix every reported issue at its source.
3. Keep spec files' action bodies structurally untouched so `sofa-spec-gen` reproduces
   byte-identical TLA+/Go artifacts. For the two spec-file findings whose only clean fix
   would alter generated models (high complexity action body and De Morgan rewrite inside
   a `BranchRequire` guard), use narrowly targeted, explained `//nolint` directives.
4. Deduplicate `.agents/skills/golang-safety/SKILL.md` by removing rule #6.
5. Verify lint, targeted tests, spec-gen checks, and record summary.

## Old-Path Parity Table

This change does not replace CLI flags, REST handlers, or wire fields; the table records
every changed behavior/entrypoint and its destination to prove parity.

| Old flag / caller / field | New destination |
| --- | --- |
| `.golangci.yml` `linters.enable` (no gocritic) | `linters.enable` adds `gocritic` |
| `.golangci.yml` default gocritic checks only | `linters.settings.gocritic.enabled-checks: [deferInLoop]` |
| `contracts/actors` TLA `x = x + 1` parsing | Preserved via `contracts/actors/` `gocritic` `assignOp` exclusion rule |
| `cmd/sofa-ui-demo` `main` `defer stop()` + `os.Exit` | `stop()` called explicitly before `os.Exit` (no defer) |
| `internal/mcpserver/resources.go` `artifactPayload` per-loop `defer rc.Close()` | Extracted `readArtifactPayloadEntry` helper; existing signature/behavior preserved |
| `internal/diverge/merge_eval.go` `diags` append aliasing | `slices.Concat(guardDiags, selfDiags)` preserving diagnostics order |
| `internal/legacy/node/actor.go` `ClearCheckpoints` if/else chain | Equivalent `switch` preserving branch order/side effects |
| `internal/server/handlers.go` upsert entries if/else chain | Equivalent `switch` preserving responses |
| `internal/applyeval/context.go` result branch if/else chain | Equivalent `switch` preserving cty result values |
| `internal/worker/runner/skills.go` duplicate frontmatter fallback branch | Equal fallback returned once |
| `nib/sysinfo/ip.go` `defaultRouteDial` wrapper | Direct `net.DialTimeout` seam assignment |
| `internal/cli/workers_cmd_test.go` `strings.Index` slicing | `strings.Cut` with found assertion |
| `internal/sandbox/runtime/backend_test.go` whitespace map key case | Struct-slice test table preserving `" PodMan "` normalization case |
| `tests/integration/sofa_dual_mode_test.go` `done chan error` receives | `done chan struct{}` synchronization channel; ignored wait error explicit |
| `tests/chaos/outbox_contract_test.go` unused tagged helper | Moved `decodeChaosSubmitVerdict` into `//go:build chaos` `pending_scenarios_test.go` |
| `.agents/skills/golang-safety/SKILL.md` 7 rules incl. defer-in-loop | 6 rules; old rule #7 becomes #6 |

## Risks & Mitigation

- `contracts/actors` edits could alter generated TLA+ fingerprints: avoid AST changes in
  action bodies; verify with `sofa-spec-gen --check` and generated diff.
- Test-only type change (`done chan error` -> `chan struct{}`) could affect wait behavior:
  same buffered capacity 1 and single send/consume semantics preserved.
