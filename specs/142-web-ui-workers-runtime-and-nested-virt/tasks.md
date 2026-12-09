# Tasks: Slice 142 — Web UI `WorkersView` Runtime Capabilities & Nested-Virtualization Badge/Filter

**Feature**: `specs/142-web-ui-workers-runtime-and-nested-virt/`
**Legend**: `TDD` = the test was written and observed failing before the implementation task that follows it.

## Phase A — Red: pin the capability contract in Vitest

- [x] **T001** (TDD) `web/src/views/WorkersView.spec.ts`: add a local `capabilityWorker` fixture factory
  plus `fleetFixture(workers)` so the new cases never touch `workersFixture()`. (FR-001)
- [x] **T002** (TDD) Add
  `it('renders supported_runtimes (including katacontainer & gvisor) and nested virtualization badge')`
  asserting `kata-1` (`.runtime-pill` → `['gvisor','katacontainer','nerdctl']`) and `cpu-1`
  (`['docker','podman','host-sandbox']`, no bare `host`) plus `Nested Virt: On` / `is-enabled` and
  `Nested Virt: Off` / `is-disabled` badges. (FR-002, FR-003, FR-004, FR-005, FR-006)
- [x] **T003** (TDD) In the same case assert empty-array fidelity: a worker with
  `supported_runtimes: []`, `allow_host_sandbox: false` and a stale `attributes.runtime = 'podman'`
  renders **zero** `.runtime-pill` elements. (FR-002, US2)
- [x] **T004** (TDD) Add
  `it('filters workers by Nested Virt Only toggle and runtime dropdown for katacontainer')`: the
  `nested-virt-filter` checkbox leaves only `kata-1`, the `runtime-filter` `katacontainer` option leaves
  only `kata-1`, and the `keyword-filter` `nested-virt` term leaves only `kata-1`. (FR-007, FR-008)
- [x] **T005** (TDD) Run `npm --prefix web test -- --run src/views/WorkersView.spec.ts` and record the
  Red failure: `Unable to get [data-testid="nested-virt-badge"]` / `nested-virt-filter` missing and the
  typed runtime array ignored.

## Phase B — Green: typed view model

- [x] **T006** `web/src/api/types.ts`: add `supported_runtimes?: string[]` and `nested_virt?: boolean` to
  `WorkerView` between `allow_host_sandbox` and `attributes`. (FR-001)
- [x] **T007** `web/src/views/WorkersView.vue`: add `const nestedVirtOnly = ref(false)` next to
  `runtimeFilter`. (FR-007)
- [x] **T008** `WorkersView.vue`: rewrite `runtimeTokens` to prefer
  `Array.isArray(worker.supported_runtimes)` (trim / drop-empty / drop-`host`-when-allowed / dedupe /
  sort) and only fall back to `attributes.runtime` when the typed field is absent; guard
  `runtimePills`' `host-sandbox` append with `includes`. (FR-002, FR-003, FR-004)
- [x] **T009** `WorkersView.vue`: add `supportsNestedVirt` (typed boolean first, then
  `attributes["cpu.nested_virt"]` normalised to `true`). (FR-005)

## Phase C — Green: filter and template

- [x] **T010** `WorkersView.vue`: gate `visibleWorkers` on `nestedVirtOnly.value &&
  !supportsNestedVirt(worker)` right after the runtime-filter check. (FR-008)
- [x] **T011** `WorkersView.vue`: extend the keyword `haystack` with `...runtimePills(worker)` and
  `supportsNestedVirt(worker) ? 'nested-virt nested_virt cpu.nested_virt' : ''`. (FR-008)
- [x] **T012** `WorkersView.vue`: add the `Nested Virt Only` checkbox
  (`data-testid="nested-virt-filter"`) to `.workers-controls`. (FR-007)
- [x] **T013** `WorkersView.vue`: render `data-testid="nested-virt-badge"` inside the
  `runtime-pills` row as `pill virt-pill` + `is-enabled`/`is-disabled` with the exact
  `Nested Virt: On` / `Nested Virt: Off` labels — never `.runtime-pill`. (FR-006)
- [x] **T014** `WorkersView.vue`: append `.virt-pill.is-enabled` (`var(--ok, #2ea043)` + `font-weight:
  600`) and `.virt-pill.is-disabled` (`opacity: 0.72`) to `<style scoped>`. (FR-009)

## Phase D — Verify

- [x] **T015** `npm --prefix web test -- --run src/views/WorkersView.spec.ts` → all tests green,
  including the pre-existing `['docker', 'podman', 'host-sandbox']` contract.
- [x] **T016** `npm --prefix web test -- --run` → whole Vitest suite green.
- [x] **T017** `npm --prefix web run typecheck` and `npm --prefix web run build` → both clean.
- [x] **T018** `go test ./internal/webui/... -count=1` and `go run ./scripts/check-go-quality.go` → pass;
  `git diff --exit-code internal/` → empty. (FR-010)
