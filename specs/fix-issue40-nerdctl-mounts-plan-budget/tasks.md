# Tasks: Plan-time nerdctl mount-label budget (Issue #40)

**Feature Directory**: `specs/fix-issue40-nerdctl-mounts-plan-budget/`

## Phase 1 — Red: Tier 1 tests first

- [x] T001 `internal/sandbox/spec/mount_budget_test.go`: fail-first estimator tests —
      under-budget (2 writable dirs) stays below 4096; 20 distinct writable dirs exceed 4096;
      duplicate top-level dirs count once; root wildcard collapses to one workspace mount;
      `sandbox.mount` sources contribute; `katacontainer` adds its sidecar mounts and omits the
      plugin socket mount (FR-1–FR-4).
- [x] T002 `internal/sandbox/spec/mount_budget_test.go`: validator tests — over-budget
      `nerdctl`/`katacontainer` returns `*MountBudgetExceededError` whose message names the
      runtime, 4096, `nerdctl/mounts`, estimated bytes, `writable_paths`, and
      `docker`/`podman`; `docker`/`podman`/`host`/`kirk` return nil for the same input (FR-5, FR-6).
- [x] T003 `internal/planner/mount_budget_test.go`: real `RunPlan` tests — nerdctl and
      katacontainer pass with 2 writable dirs and fail with 20; docker/podman/host pass with 20;
      a `dynamic_worker` with nerdctl and 20 evaluated `writable_paths` fails (FR-5–FR-7).

## Phase 2 — Green: implementation

- [x] T004 `internal/sandbox/spec/mount_budget.go`: constants, nerdctl-compatible
      `MountPoint` JSON, fixed/role/sandbox/workspace mount model,
      `NerdctlMountBudget`, `ValidateNerdctlMountBudget`, `NerdctlMountBudgetApplies`.
- [x] T005 `internal/planner/mount_budget.go`: deterministic post-plan walk over
      `GetVertices()` covering `worker`, `dynamic_worker`, `serialized_worker`, resolving the
      bound sandbox block via `workerspec.BlockAddress`.
- [x] T006 `internal/planner/config.go`: `RunPlan` invokes the mount-budget validation after
      `validateTrapReworkChains()`.

## Phase 3 — Refactor & verify

- [x] T007 `gofmt -l internal/sandbox/spec internal/planner`, `go vet ./...`,
      `go test ./... -count=1`, and `go run ./scripts/check-go-quality.go` all pass.
- [x] T008 Write `/.sofa/artifacts/summary.md` with the change summary and verification evidence;
      tick every task in this file.

## Verification evidence

- `gofmt -l internal/sandbox/spec internal/planner` → no output.
- `go vet ./...` → clean (via the quality gate).
- `go test ./... -count=1` → all packages pass (via the quality gate).
- `go run ./scripts/check-go-quality.go` → exit 0.
- Estimator calibration (host path budget 110 B): `nerdctl` 0/1/2/3/20 writable entries →
  3353/3786/4004/4222/7928 label bytes; `katacontainer` → 3477/3910/4128/4346/8052;
  docker/podman/host/kirk return no budget and are never restricted. The 20-entry `nerdctl`
  estimate (7928 B) matches the 7918 B containerd failure in issue #40.
