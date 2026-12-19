# Spec: Slice 215c — Delete `internal/legacy` Stack and Transitional Aliases

## 1. Goal

Complete Stage 13's structural cleanup by deleting the old handwritten `NodeActor`
(`internal/legacy/node`), legacy `WorkerDaemon` (`internal/legacy/worker/daemon`),
legacy four-verb executor stack (`internal/legacy/worker/executor`), and every
transitional `alias_nib.go` / bridge that references them. After this slice the repository
contains zero `internal/legacy` references and all production paths run exclusively on
the new `nib` work plane / `TaskWorker` / `SofaWorkerExecutor` stack.

## 2. Non-Goals / Forbidden Areas

- MUST NOT change any `nib` protocol semantics or add new scheduler/executor features.
- MUST NOT hand-edit generated `internal/actor/gen/**` or `nib/actor/gen/**` files.
- MUST NOT add production test backdoors or relax `.golangci.yml` (`funlen <= 80`,
  `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`,
  `nolintlint`).
- MUST NOT delete valid new-architecture tests to obtain a green gate; legacy-only tests
  may be rewritten to canonical new-stack tests or removed with justification.
- MUST NOT introduce `[NIB001]`/`[NIB002]` or `hookspurity` violations.

## 3. Scope of Changes

| Action | Path | Scope |
| :---: | :--- | :--- |
| Create | `specs/215c-delete-internal-legacy-stack-and-aliases/{spec,plan,tasks}.md` | Spec-First artifacts with `## Old-Path Parity Table` and negative/compat tests |
| Delete | `internal/legacy/node/`, `internal/legacy/worker/` | Delete legacy `NodeActor`, `WorkerDaemon`, four-verb executor and their legacy tests |
| Delete | `internal/legacybridge/`, `internal/cli/alias_nib.go`, `internal/examples/minimal_domain/alias_nib.go`, `internal/server/alias_nib.go` | Delete every transitional legacy constructor bridge |
| Modify | `internal/cli/worker_cmd.go`, `internal/cli/worker_cmd_test.go` | Wire `sofa worker` to `nib/worker.TaskWorker` + `SofaWorkerExecutor`/`SofaMergeTaskExecutor`; preserve all existing flags and capture seam behavior |
| Modify | `internal/cli/server_cmd.go`, `internal/cli/server_cmd_test.go` | Remove co-located legacy `WorkerDaemon` construction/registration and legacy `NodeActor` factory; embedded `--dev` worker goes exclusively through `nib/worker.TaskWorker` |
| Modify | `internal/examples/minimal_domain/` | Migrate runtime/backend/executor to canonical new-stack types so `TestMinimalDomainEndToEnd` remains green without legacy |
| Modify | `internal/actor/run/`, `internal/server/`, `internal/worker/runner/` tests | Remove `legacybridge` usages; migrate canonical compatibility/behavior tests to `TaskWorker` + nib server/generated actor seams and real-Dapr restart/streaming coverage |
| Modify | `internal/actor/run/legacy_decouple_215b_test.go` | Tighten boundary tests `TestSlice215cNoLegacyStackOrAliases`/`TestSlice215bNoNibInternalImports` to assert removed paths are absent and zero `internal/legacy` references remain repo-wide |
| Modify | `scripts/deadcode-allowlist.txt`, `internal/gatequality/deadcode_test.go`, `.agents/skills/slice-sizing/SKILL.md` | Remove stale legacy references and justify post-deletion retained runtime/test surface so quality gate stays green |
| Modify | `tests/arch/testdata/nib_dependency_snapshot.json` (if required) | Remove deleted legacy package entries so architecture snapshot remains reproducible |

## 4. Core Contracts & Acceptance Criteria

1. `rg -n 'internal/legacy'` (excluding spec docs) reports zero references, and
   `internal/legacy/` no longer exists.
2. Existing CLI flags and JSON/REST contracts are preserved:
   `--max-concurrency`, `--state-dir`, `--temp-dir`, `--runtime-bin`, `--memory-reserve`,
   `--cpu-reserve`, `--meta`, `--ignored-gpu-ids`, `--disable-gpu`, `--allow-host-sandbox`,
   `--advertise-ip`, `--nested-virt`, `--taint`, `--plugin-dir`, blob flags, `--listen`,
   `--app-id`, Dapr port/token env behavior, and dev-server worker flags continue to
   validate and flow into the worker capacity/taints/attributes/devices/device-health options.
3. Negative/adversarial and backward-compatibility tests cover:
   - boundary isolation: zero `internal/legacy` references and zero `nib/` → `sofa/internal`
     imports;
   - fail-closed legacy removal: `sofa worker`/`server --dev` reject invalid metadata,
     reserve, advertise-IP, nested-virt, and taint inputs before side effects;
   - rerun/idempotency/backward compatibility: existing DTO JSON fields, task identity, and
     CLI flags remain stable after bridge deletion.
4. Gates pass:
   - `go build ./...`
   - `go test ./...` (without external-container tags)
   - `go run ./cmd/nibboundary ./nib/...`
   - `go run ./cmd/hookspurity ./nib/...`
   - `go run scripts/check-go-quality.go`
