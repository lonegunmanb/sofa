# Plan: Slice 142 — Web UI `WorkersView` Runtime Capabilities & Nested-Virtualization Badge/Filter

**Feature**: `specs/142-web-ui-workers-runtime-and-nested-virt/`
**Blueprint**: `docs/stage9/142-web-ui-workers-runtime-and-nested-virt.md`

## 1. Scope and file plan

| Action | Path | Purpose |
| :---: | :--- | :--- |
| Modify | `web/src/api/types.ts` | `WorkerView.{supported_runtimes,nested_virt}` optional fields |
| Modify | `web/src/views/WorkersView.vue` | `nestedVirtOnly` state, `runtimeTokens` typed-array consumption, `supportsNestedVirt`, nested-virt-only filter, `nested-virt-badge` / `nested-virt-filter` markup, `virt-pill` theming |
| Modify | `web/src/views/WorkersView.spec.ts` | Red-first Vitest coverage for typed runtimes, empty-array fidelity, badge classes, and the three filter paths |

Out of scope: every `.go` file (`141` already shipped the projection), `internal/actor/*`, and
`internal/third_party/wontonsched`.

## 2. Design decisions

### 2.1 `Array.isArray` is the compatibility boundary, not emptiness

The blueprint is explicit that `supported_runtimes: []` is a **decision** by the backend (a worker that
advertises no container runtime), while a missing field means the control plane predates `141`. So
`runtimeTokens` branches on `Array.isArray(worker.supported_runtimes)` rather than on
`worker.supported_runtimes?.length`. A `length`-based check would resurrect the stale
`attributes.runtime` string for genuinely runtime-less workers — the exact regression the slice forbids
— so the empty-array case is pinned by its own assertion (`.runtime-pill` count `0` even though
`attributes.runtime = 'podman'` is present).

### 2.2 `host` normalisation must stay single-instance

`host` is a scheduling capability expressed by `allow_host_sandbox`, not a container runtime.
`runtimeTokens` therefore drops a literal `host` token when `allow_host_sandbox` is true, and
`runtimePills` appends `host-sandbox` guarded by `includes`. Because the drop happens on the token list
while the append happens on the pill list, a fixture of `['docker', 'host', 'podman']` renders
`['docker', 'podman', 'host-sandbox']` — never both `host` and `host-sandbox`, and never a duplicate
`host-sandbox` when the backend already emitted it.

### 2.3 The badge is a separate CSS class family

`WorkersView.spec.ts` asserts the runtime pill list with `findAll('.runtime-pill')` and an exact
`toEqual` array. Giving the nested-virt badge `.runtime-pill` would break that contract, so the badge
uses `.virt-pill` with `is-enabled` / `is-disabled` modifiers. `is-enabled` reuses `var(--ok, #2ea043)`
so the color tracks both the existing dark and light themes without a new CSS variable.

### 2.4 Capability falls back to the raw attribute

`nested_virt` is typed, but a pre-`141` payload only carries `attributes["cpu.nested_virt"] = "true" |
"false"`. `supportsNestedVirt` prefers the boolean when it *is* a boolean (so an explicit `false` is not
mistaken for "absent") and otherwise normalises the string, mirroring slice `141`'s
`strings.EqualFold(strings.TrimSpace(...), "true")`.

### 2.5 Search covers capabilities, not just identity

`visibleWorkers` already builds a lower-cased haystack from identity and meta attributes. It now also
contributes every runtime pill token plus the literal triple
`nested-virt nested_virt cpu.nested_virt` for capable workers, which satisfies the blueprint's
"search `katacontainer`, `gvisor`, `nested-virt`" requirement without adding a second matching pass.

### 2.6 Filtering order

Runtime filter first (unchanged), then the nested-virt gate, then the keyword pass. The nested-virt
gate is placed immediately after the runtime filter so a worker rejected by the capability toggle never
reaches haystack construction.

## 3. Test strategy (Tier 1, zero external dependencies)

Vitest + Vue Test Utils with `vi.stubGlobal('fetch', ...)` and a local `capabilityWorker` fixture
factory, so the new tests are independent of `workersFixture()` and cannot shift the existing
`cpu-1` / `gpu-1` expectations.

- Red: new tests fail because `[data-testid="nested-virt-badge"]` and
  `[data-testid="nested-virt-filter"]` do not exist and typed runtimes are ignored.
- Green: implement `types.ts` + `WorkersView.vue`.
- Refactor: extract `supportsNestedVirt` / `runtimePills` as pure functions so the template reads as a
  single expression per affordance.

No `//go:build integration` work is needed — this slice touches no runtime adapter.

## 4. Verification commands

```bash
npm --prefix web test -- --run src/views/WorkersView.spec.ts
npm --prefix web test -- --run
npm --prefix web run typecheck
npm --prefix web run build
go test ./internal/webui/... -count=1
go run ./scripts/check-go-quality.go
git diff --exit-code internal/
```
