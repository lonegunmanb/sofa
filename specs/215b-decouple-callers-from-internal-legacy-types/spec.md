# Spec: Slice 215b — Decouple Callers from `internal/legacy` Types

## 1. Goal

Before `internal/legacy/{node,worker}` is deleted in Slice 215c, move every shared pure
DTO / struct definition that still has callers outside `internal/legacy` into its formal
owning package (`internal/actor/run`, `internal/server`, `internal/worker/runner`, or
`nib/model`), and mechanically rewrite all non-legacy imports so that every package
outside `internal/legacy/**` has zero references to `internal/legacy/...`.

This slice is purely structural: it MUST NOT change business logic, scheduling behavior,
actor state machines, JSON wire field names, or CLI behavior.

## 2. Non-Goals / Forbidden Areas

- MUST NOT delete or move `internal/legacy/node`, `internal/legacy/worker/daemon`, or
  `internal/legacy/worker/executor` directory contents (deferred to Slice 215c).
- MUST NOT change runtime behavior, state transitions, response fields, or CLI flags.
- MUST NOT add production test backdoors or relax `.golangci.yml` gates
  (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`,
  `durationcheck`, `nolintlint`).
- MUST NOT introduce `[NIB001]`/`[NIB002]` violations; `nib/` packages must remain free
  of `sofa/internal` imports.

## 3. Scope of Changes

| Action | Path | Scope |
| :---: | :--- | :--- |
| Create | `specs/215b-decouple-callers-from-internal-legacy-types/{spec,plan,tasks}.md` | Spec-First artifacts including `## Old-Path Parity Table` and negative/compat tests |
| Move | `internal/legacy/node/types.go` shared DTOs | Move pure DTOs/constants/errors needed by non-legacy callers into `internal/actor/run` or `internal/server` as appropriate; keep deprecated aliases or local imports inside `internal/legacy` so legacy still compiles |
| Move | `internal/legacy/worker/executor` shared DTOs | Move executor wire DTOs used outside legacy into `internal/worker/runner` (or `nib/model` when dependency-free) |
| Move | `internal/legacy/worker/daemon` shared DTOs | Move log/sidecar/request DTOs used outside legacy into `internal/server` or `internal/worker/runner` as appropriate |
| Modify | `internal/actor/{run,merge,mergeapi,gen/merge}` | Replace all `internal/legacy/...` imports with canonical destination packages; remove unused aliases |
| Modify | `internal/server`, `internal/mcpserver`, `internal/cli`, `internal/uidemo`, `internal/examples/minimal_domain` | Replace all `internal/legacy/...` imports with canonical destination packages |
| Modify | `internal/worker/runner`, `internal/trap/spec`, `internal/action/runtime`, `internal/git` | Replace all `internal/legacy/...` imports with canonical destination packages; update/remove transitional `alias_nib.go` references |
| Modify | Tests outside `internal/legacy/**` | Update imports/type references to canonical packages so repo-wide non-legacy reference count is zero |

## 4. Core Contracts & Acceptance Criteria

1. `rg -n 'internal/legacy/' --glob '*.go'` reports zero Go import/reference hits outside
   `internal/legacy/**` (except comments, if any; `*/alias_nib.go` has no legacy import
   once updated or removed), while `internal/legacy/**` continues to compile.
2. Every moved DTO keeps identical field names, JSON/HCL tags, constants, and method
   behavior. No response field, CLI flag, or error sentinel is dropped.
3. Negative/adversarial and backward-compatibility tests cover:
   - stale/invalid legacy-shaped request decoding and invalid decision/state rejection;
   - legacy JSON payload round-trip into the canonical DTO homes (field compatibility);
   - rerun/idempotent handling of moved request/response types where applicable;
   - boundary isolation: no `nib/` package imports `sofa/internal`, and no package outside
     `internal/legacy/**` imports `internal/legacy/...`.
4. Gates pass:
   - `go build ./...`
   - `go test ./internal/server/... ./internal/mcpserver/... ./internal/cli/... ./internal/uidemo/... ./internal/worker/runner/...`
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run scripts/check-go-quality.go`
5. `/.sofa/artifacts/summary.md` contains `## Production Wiring` and
   `## Rerun & Compat Tests` with exact file:line callers and test names.
