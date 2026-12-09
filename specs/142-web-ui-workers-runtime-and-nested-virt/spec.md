# Spec: Slice 142 — Web UI `WorkersView` Runtime Capabilities & Nested-Virtualization Badge/Filter

**Feature**: `specs/142-web-ui-workers-runtime-and-nested-virt/`
**Blueprint**: `docs/stage9/142-web-ui-workers-runtime-and-nested-virt.md`
**Design**: `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md` §1, §3, §5
**Depends on**: `141` (`GET /api/v1/workers` returns `supported_runtimes`, `nested_virt`, and the
whitelisted `attributes["cpu.nested_virt"]`)

## 1. Problem statement

Slice 141 made the control plane project each worker's container runtimes as a typed, sorted,
de-duplicated `supported_runtimes: []string` plus a `nested_virt: bool`, and un-blocked the
`cpu.nested_virt` hardware attribute from the sanitizer. The Vue 3 dashboard still reads only the
legacy comma-joined `attributes.runtime` string, so:

- a worker advertising `katacontainer` / `gvisor` renders those runtimes only because the probe happens
  to also write them into the legacy attribute, and the typed field is ignored entirely;
- `nested_virt` is not rendered anywhere, and the raw `cpu.nested_virt` attribute leaks into the
  generic `meta.*`-style attribute surface with no dedicated affordance;
- an operator cannot filter the fleet down to nested-virtualization-capable hosts, nor search for
  `katacontainer` / `gvisor` / `nested-virt` keywords.

The Web UI therefore cannot answer "which of my machines can run an L2 KVM workflow?" even though the
API already can.

## 2. User stories

- **US1 — Typed runtime pills**: as an operator opening `Workers`, every card's `.runtime-pill` row
  shows exactly the backend's `supported_runtimes` (including `gvisor`, `katacontainer`, `nerdctl`),
  with `host` folded into the single `host-sandbox` pill when `allow_host_sandbox` is true.
- **US2 — Empty-array fidelity**: as an operator, a worker that reports `supported_runtimes: []` shows
  **no** runtime pills even if a stale `attributes.runtime` value is still present; the dashboard never
  silently resurrects pre-`141` data by falling back when the typed array exists.
- **US3 — Nested-virtualization badge**: as an operator, every card carries a dedicated
  `Nested Virt: On` / `Nested Virt: Off` capability pill, visually distinct from the runtime pills, so
  L2-KVM-capable hosts are recognizable at a glance.
- **US4 — Nested Virt Only filter**: as an operator, a single `Nested Virt Only` toggle narrows the fleet
  to workers whose nested virtualization capability is on.
- **US5 — Keyword & runtime discovery**: as an operator, the runtime dropdown lists `katacontainer` /
  `gvisor` once a worker advertises them, and typing `katacontainer`, `gvisor`, or `nested-virt` in the
  search box matches the right workers.
- **US6 — Legacy compatibility**: as an operator running the dashboard against a pre-`141` control
  plane (no `supported_runtimes`, no `nested_virt`), pills derive from `attributes.runtime` and the badge
  derives from `attributes["cpu.nested_virt"]`, so nothing regresses.

## 3. Functional requirements

- **FR-001** `web/src/api/types.ts` `WorkerView` gains optional `supported_runtimes?: string[]` and
  `nested_virt?: boolean` between `allow_host_sandbox` and `attributes`, so every existing fixture that
  omits them keeps compiling.
- **FR-002** `runtimeTokens(worker)` uses `worker.supported_runtimes` **iff**
  `Array.isArray(worker.supported_runtimes)` is true — an explicit empty array is authoritative and MUST
  NOT fall back. Only when the field is `undefined` does it split `attributes.runtime` on `,` / `;`.
- **FR-003** Both paths trim tokens, drop empty tokens, drop the literal `host` token when
  `allow_host_sandbox` is true, de-duplicate, and sort ascending.
- **FR-004** `runtimePills(worker)` appends `host-sandbox` (once, guarded by `includes`) when
  `allow_host_sandbox` is true; the legacy `.runtime-pill` ordering contract
  (`['docker', 'podman', 'host-sandbox']`) is preserved.
- **FR-005** `supportsNestedVirt(worker)` returns the typed `nested_virt` boolean when it is a boolean,
  otherwise falls back to `attributes["cpu.nested_virt"]` trimmed and lower-cased equal to `true`.
- **FR-006** Every worker card renders a nested-virtualization capability pill
  `data-testid="nested-virt-badge"` with class `pill virt-pill` plus `is-enabled` / `is-disabled`, and
  text exactly `Nested Virt: On` / `Nested Virt: Off`. The pill MUST NOT carry the `.runtime-pill` class
  (existing `findAll('.runtime-pill')` assertions stay exact).
- **FR-007** `.workers-controls` gains a `Nested Virt Only` checkbox with
  `data-testid="nested-virt-filter"`, backed by `const nestedVirtOnly = ref(false)`.
- **FR-008** `visibleWorkers` drops any worker failing `supportsNestedVirt` while `nestedVirtOnly` is
  on, and the keyword haystack contains every `runtimePills(worker)` token plus
  `nested-virt nested_virt cpu.nested_virt` for capable workers.
- **FR-009** Dark/Light theming uses the existing CSS custom properties:
  `.virt-pill.is-enabled` takes `var(--ok, #2ea043)` border/colour at `font-weight: 600`, and
  `.virt-pill.is-disabled` drops to `opacity: 0.72`.
- **FR-010** No `.go` file, no `internal/actor/*`, and no `internal/third_party/wontonsched` file changes.

## 4. Acceptance criteria

1. `npm --prefix web test -- --run src/views/WorkersView.spec.ts` passes, including the new
   `supported_runtimes`, `nested-virt-badge`, `nested-virt-filter` and keyword tests.
2. `npm --prefix web test -- --run` passes (full Vitest suite).
3. `npm --prefix web run build` and `npm --prefix web run typecheck` pass.
4. `go test ./internal/webui/... -count=1` and `go run ./scripts/check-go-quality.go` pass.
5. `git diff --exit-code internal/` is empty for this slice.

## 5. Out of scope

- Any backend projection (`141` owns `internal/server`, `internal/cli`, `internal/uidemo`).
- Worker probing (`136`), engine dispatch (`137`), sidecar mTLS (`139`/`140`).
- Worker taints / `Drained` badges / inline taint editor (`151`).
