# Tasks: Slice 141 — Worker `supported_runtimes` / `nested_virt` API, CLI and Demo Projection

**Feature**: `specs/141-workers-api-and-cli-runtime-nested-virt/`
**Legend**: `TDD` = the test was written and observed failing before the implementation task that follows it.

## Phase A — Red: pin the projection contract

- [x] **T001** (TDD) `internal/server/workers_test.go`: add `"cpu.nested_virt": "true"` to the
  `gpu-1` fixture attributes and `"cpu.nested_virt": "false"` to `cpu-1`. (FR-003, FR-004)
- [x] **T002** (TDD) `workers_test.go` `TestListWorkersSnapshot`: assert
  `[]string{"docker", "host", "podman"}` / `NestedVirt == true` / `attributes["cpu.nested_virt"] == "true"`
  for `gpu-1`, and `[]string{"docker"}` / `NestedVirt == false` / `"false"` for `cpu-1`. (FR-001, FR-002, FR-004)
- [x] **T003** (TDD) `workers_test.go` `TestListWorkersDeadFiltering`: assert `dead-1`
  (`--include_dead=true`, no `runtime` attribute) has a non-`nil`, empty `SupportedRuntimes`, and
  the raw body contains `"supported_runtimes":[]` but never `"supported_runtimes":null`. (FR-002)
- [x] **T004** (TDD) `internal/cli/workers_cmd_test.go`: update the `TestWorkersListTable` header
  expectation to include `RUNTIMES NESTED_VIRT` after `STATUS`. (FR-005)
- [x] **T005** (TDD) `workers_cmd_test.go`: add `TestWorkersListRuntimesAndNestedVirt` (typed
  `["gvisor","katacontainer","nerdctl"]` + `nested_virt: true` renders `gvisor,katacontainer,nerdctl`
  and `yes`; `["docker"]` + `false` renders `docker` and `no`),
  `TestWorkersListRuntimesFallbackToLegacyAttributes` (no typed fields → legacy `runtime` split plus
  `host` from `allow_host_sandbox`, and `no` for a missing `cpu.nested_virt`), and
  `TestWorkersListJSONPassesThroughRuntimeFields` (`--json` keeps the array and booleans). (FR-006, FR-007, FR-008)
- [x] **T006** (TDD) Run `go test ./internal/server/ ./internal/cli/ -count=1` and record the Red
  failure: `gpu.SupportedRuntimes undefined` / `gpu.NestedVirt undefined` (`[build failed]`), the
  old table header mismatch, and the shifted column offsets (`"3.5"`/`"/"` where runtimes and
  nested-virt were expected).

## Phase B — Green: server projection

- [x] **T007** `internal/server/workers_handlers.go`: add `WorkerView.SupportedRuntimes`
  (`json:"supported_runtimes"`) and `WorkerView.NestedVirt` (`json:"nested_virt"`) between
  `AllowHostSandbox` and `Attributes`. (FR-001)
- [x] **T008** `workers_handlers.go`: add `resolveSupportedRuntimes(attrs, allowHostSandbox)`
  splitting on `,`/`;`, trimming, dropping empty tokens, de-duplicating, folding in `host`, sorting
  ascending, and returning a non-`nil` empty slice. (FR-002)
- [x] **T009** `workers_handlers.go`: fill both fields in `buildWorkerView`, computing
  `NestedVirt` from the raw record attribute with `strings.EqualFold`/`TrimSpace`. (FR-003)
- [x] **T010** `workers_handlers.go`: extend the `sanitizedAttributes` allow-list with the literal
  `cpu.nested_virt` key only. (FR-004)

## Phase C — Green: CLI columns

- [x] **T011** `internal/cli/workers_cmd.go`: add `workerListEntry.SupportedRuntimes` and
  `workerListEntry.NestedVirt` with the shared JSON tags. (FR-005)
- [x] **T012** `workers_cmd.go`: add `workerRuntimes` (typed field first, legacy `attributes["runtime"]`
  split + `host` fallback, `-` when empty) and `workerNestedVirt` (`yes`/`no`, legacy string
  fallback). (FR-006, FR-007)
- [x] **T013** `workers_cmd.go`: insert `RUNTIMES` and `NESTED_VIRT` between `STATUS` and
  `CPU (USED/ALLOC)` in both the header and the row `Fprintf`. (FR-005)

## Phase D — Green: demo fleet fixture

- [x] **T014** `internal/uidemo/workers.go`: rewrite `gpuNode.Attributes` to
  `os`/`arch`/`hostname`/`ip`/`runtime = "docker,gvisor,katacontainer,nerdctl,podman"`/
  `cpu.nested_virt = "true"`/`meta.region`/`meta.pool`. (FR-009, US5)
- [x] **T015** `internal/uidemo/workers.go`: rewrite `cpuNode.Attributes` (`docker,host,nerdctl,podman`,
  `cpu.nested_virt = "false"`, `meta.region`, `meta.pool`). (FR-009, US5)
- [x] **T016** `internal/uidemo/workers.go`: rewrite `suspectNode.Attributes` (`darwin`/`arm64`,
  `runtime = "host,podman"`, `cpu.nested_virt = "false"`, `meta.region`, `meta.pool`). (FR-009, US5)
- [x] **T017** (TDD) Temporary `internal/uidemo/zz_slice141_tmp_test.go` against the real demo HTTP
  server asserted the three projected worker records (`docker,gvisor,katacontainer,nerdctl,podman`
  / `docker,host,nerdctl,podman` / `host,podman`, `nested_virt` true/false/false, `ip`, `os`,
  `hostname`, `meta.region` all surviving the sanitizer); the throwaway file was deleted afterwards.

## Phase E — Verify

- [x] **T018** `gofmt -s -l internal/server internal/cli internal/uidemo` prints nothing.
- [x] **T019** `git diff --exit-code internal/actor/ web/` is empty (no Actor or frontend change).
- [x] **T020** `go vet ./...` passes.
- [x] **T021** `go test -race ./internal/server/... ./internal/cli/... ./internal/mcpserver/... -count=1`
  passes, including MCP `sofa://workers/capacity` (`go test ./... -count=1` also passes).
- [x] **T022** `go run ./scripts/check-go-quality.go` exits `0`.
