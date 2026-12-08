# Plan: Slice 135 — Sandbox Schema for Isolated-Kernel Runtimes and `cpu.nested_virt` Demand

**Feature**: `specs/135-sandbox-schema-and-nested-virt-demand/`
**Spec**: [spec.md](./spec.md) · **Tasks**: [tasks.md](./tasks.md)
**Blueprint**: `docs/stage9/135-sandbox-schema-and-nested-virt-demand.md`

## 1. Approach

One package, two orthogonal changes, both pure functions of a `SandboxConfig`:

```
HCL sandbox block
   │  golden.Decode
   ▼
containerNestingSpec()        defaults: podman | docker | docker (isolated, docker:27-dind)
   │  ExecuteDuringPlan
   ▼
SandboxConfig.Validate()
   ├─ validateContainerNesting()  outer runtime allowlist + isolated ⇒ nested docker
   └─ runtime/network branch      isolated ⇒ network == "bridge" only
                                  allowlist gains cpu.nested_virt
   ▼
SchedulerDemandFor()
   └─ mergeConstraints(implicitSystemConstraints(rt), MapConstraints(user))
        docker|nerdctl|katacontainer|gvisor ⇒ runtime set_contains, nothing else
```

Ordering matters in three places and is fixed by the tests:

1. `validateContainerNesting()` runs before the outer runtime branch, so a `host`/`kirk` sandbox with
   `container_nesting` still gets the nesting message.
2. The isolated-kernel network gate sits **after** the `none|bridge|host` enum check, so an invalid
   enum still reports `sandbox network must be none, bridge, or host`.
3. The isolated nested-engine gate sits **after** the `podman|docker` enum check, so
   `container_nesting { runtime = "nerdctl" }` keeps reporting
   `sandbox container_nesting runtime must be podman or docker`.

## 2. Red → Green → Refactor

| Phase | Action | Evidence |
| --- | --- | --- |
| Red | Add `TestSandboxKataAndGVisorValidation` (schema_test.go) + `TestSchedulerDemandForImplicitRuntimeAndExplicitNestedVirtConstraints` (demand_test.go); update the four legacy nesting message assertions | `go test ./internal/sandbox/spec/... -count=1` fails: unknown runtime / missing symbols / old message text |
| Green | Extend constants, `IsIsolatedKernelRuntime`, `Validate`, `nodeConstraintAttributes`, `validateContainerNesting`, `containerNestingSpec`, and `SchedulerDemandFor` exactly as blueprint Steps 2–3 | same command passes |
| Refactor | Collapse literals to the new runtime constants, keep one helper per rule; no behaviour change | `gofmt -s -w ./internal/sandbox/spec`, `go vet ./...` |

## 3. Design decisions

- **Constants over literals**: `KataRuntime`/`GVisorRuntime` are exported so slices `136`–`141` do not
  re-spell the runtime names and cannot drift.
- **`IsIsolatedKernelRuntime` normalises** (`ToLower` + `TrimSpace`) so probe output
  (`"KataContainer"`) still matches; the schema itself only ever stores the canonical literal.
- **No implicit `cpu.nested_virt`**: the design document §3 pins that two parallel L1 MicroVMs need no
  host nested virtualization. Silently locking `cpu.nested_virt = "true"` would make every
  `katacontainer` task unschedulable on a correctly-provisioned worker. `cpu.nested_virt` is instead
  an allowlisted *user* attribute (FR-008/FR-010).
- **Dedup by struct equality** rather than by `LTarget`: a user may legitimately combine
  `runtime set_contains katacontainer` with `runtime is_set`; only an exact repeat is dropped.
- **`mergeConstraints` never mutates its inputs** and returns `nil` for the empty case, preserving the
  `assert.Empty` shape of existing tests.

## 4. Risks and mitigations

| Risk | Mitigation |
| --- | --- |
| Existing `podman` stub tests break because an implicit constraint appeared | `podman`/`host`/empty are excluded from `implicitSystemConstraints` (US6) |
| Plan-time `network` gate mis-orders and masks the enum error | gate placed after the enum `switch`; covered by existing `TestSandboxConfigValidate` |
| Isolated nesting default drifts from the `140` sidecar contract | single source `containerNestingSpec()` + `DefaultNestedIsolatedDockerImg`, asserted in test 5 |
| Unintended edits outside the slice | ±4 files only; `git diff --stat` reviewed |

## 5. Verification

```bash
gofmt -s -l ./internal/sandbox/spec
go vet ./...
go test -race -count=1 ./internal/sandbox/spec/...
go test ./... -count=1
go run ./scripts/check-go-quality.go
```
