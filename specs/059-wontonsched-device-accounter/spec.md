# Feature Specification: `internal/third_party/wontonsched` Device Models + `DeviceAccounter`

**Feature Directory**: `specs/059-wontonsched-device-accounter/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/059-wontonsched-device-accounter.md` (verbatim authority)

## Goal

Port and trim OpenWonton's device data model and `DeviceAccounter` into the isolated,
pure-compute `internal/third_party/wontonsched` package so the multi-dimensional
`ProcessRegistryActor` scheduler (slice `066`) can:

1. **Track exact device leases** — a physical GPU UUID or MIG slice UUID is never handed to
   two in-flight `ClaimSlot` calls, including across repeated `Assign` calls and across
   groups that share an instance ID.
2. **Match device names hierarchically** — `"gpu"` (any vendor), `"nvidia/gpu"`,
   `"apple/gpu"`, and `"nvidia/gpu/<Model>"` (exact model) resolve against
   `NodeDeviceGroup{Vendor, Type, Model}`.
3. **Filter by device-level `Constraint`** — reusing slice `058`'s `Constraint.Evaluate`
   over a merged attribute table (`vendor`/`type`/`model` built-ins plus group attributes
   such as `memory` and `is_mig`).
4. **Rank by device-level `Affinity`** — reusing `058`'s `Affinity.Score`, so a node with
   mixed card models prefers the operator's chosen model deterministically.
5. **Skip dead cards** — `DeviceInstance.Healthy == false` instances are never allocated;
   an insufficient healthy count makes the whole request unsatisfiable.

The accounter is therefore **deterministic and atomic**: identical inputs always yield the
same assignments, and a failed call reserves nothing.

## Non-Goals

- **No HCL decoding.** Registering `resources.device` / device `constraint` / device
  `affinity` blocks is slice `060`; this package only consumes already-decoded values.
- **No host probing.** No `os/exec`, no `nvidia-smi`, no `system_profiler`, no MIG
  enumeration — that is slice `063`.
- **No CDI/OCI device mounts.** Slice `065`.
- **No Actor/registry/Dapr wiring.** `ProcessRegistryActor`, `ClaimSlot` and drain
  reservation are slice `066`.
- **No web/UI change.** No `web/` file is modified.
- **No new module dependency.** Standard library only; `github.com/hashicorp/go-version` is
  already present via slice `058`.
- **No CGo, goroutines, clocks, randomness, filesystem or network.**
- **No `golden` re-implementation.** No HCL schema, DAG, `for_each`/`depends_on`/`dynamic`
  behaviour is touched.
- **No `LICENSE` change.** `internal/third_party/wontonsched/LICENSE` stays byte-identical.

## User / Operator Stories

### Story 1 — A GPU is never double-leased

As an operator running concurrent workflows I need the scheduler to treat every physical
GPU UUID and MIG slice UUID as a single logical device, so two in-flight `ClaimSlot` calls
can never be told they own the same card.

**Acceptance scenarios**

1. A node with 8 GPUs (`GPU-0`…`GPU-7`) and two active leases (`GPU-0`, `GPU-1`); a new
   `{Name: "gpu", Count: 2}` request returns exactly `["GPU-2","GPU-3"]` and never
   `GPU-0`/`GPU-1`.
2. Two requests in **one** `Assign` call against a 4-card node (`Count: 2` each) return four
   distinct IDs, disjoint across the two assignments.
3. An instance ID that appears in more than one group is handed out at most once.

### Story 2 — The right card model is chosen

As an operator with mixed cards (`RTX 4090` 24 GiB + `H100` 80 GiB) I expect a hard
`memory >= 40g` constraint to select only an H100, and a soft
`affinity { model regexp "H100" weight 80 }` to prefer an H100 over a
lexicographically-earlier RTX ID.

**Acceptance scenarios**

1. `{Name: "gpu", Count: 1, Constraints: [memory >= 40g]}` yields an H100 ID only.
2. With no hard constraint and `Affinity{Constraint: {model regexp H100}, Weight: 80}` the
   chosen ID belongs to the H100 group even when RTX IDs sort earlier.
3. `"nvidia/gpu/NVIDIA H100 80GB HBM3"` matches only the exact model; `"nvidia/gpu/WRONG"`
   and `"amd/gpu"` never match.

### Story 3 — MIG slices and full cards coexist

As an operator with MIG-enabled A100s I need `is_mig = "true"` requests to land on MIG
slices and `is_mig = "false"` requests on whole cards, with both tracked in one global
allocated set.

**Acceptance scenarios**

1. A full-card group (`is_mig="false"`, `GPU-0`/`GPU-1`) and a MIG group
   (`is_mig="true"`, `MIG-GPU-0`/`MIG-GPU-1`) on one node: an `is_mig = "true"` request
   yields a `MIG-*` ID and an `is_mig = "false"` request yields a `GPU-*` ID, both disjoint
   from already-allocated IDs.

### Story 4 — Dead cards are excluded, failures are atomic

As an operator I need a card flagged `Healthy == false` (e.g. `"ecc error"`) to be skipped,
and a request that cannot be satisfied to reserve nothing so a later smaller request still
succeeds.

**Acceptance scenarios**

1. `GPU-2` unhealthy, `GPU-0`/`GPU-1` allocated, `Count: 2` ⇒ `["GPU-3","GPU-4"]`.
2. Only 2 healthy free cards but `Count: 3` ⇒ `(nil, false)`; a subsequent `Count: 2` on
   the same accounter still succeeds.
3. A request list whose second element is impossible returns `(nil, false)` and leaves
   `Allocated()` unchanged; a subsequent valid `Count: 2` returns the original two
   lexicographically-smallest free IDs.
4. `Count: 0`, `Count: -1`, `Name: ""` and `Name: "nvidia/gpu/x/y"` each return
   `(nil, false)` with no state mutation.

## Frozen Invariants

1. **Isolation**: the new files import only the standard library (plus the package's own
   `058` types); no `os/exec`, `os`, `net`, `time`, `math/rand`, no CGo.
2. **Licence**: every new `.go` file starts with the four-line MPL-2.0 SPDX/copyright
   header; `LICENSE` is untouched.
3. **Built-in attribute precedence**: `vendor`, `type`, `model` are authoritative and win
   over colliding `NodeDeviceGroup.Attributes` entries; `DeviceAttributes()` returns a fresh
   map per call (no aliasing).
4. **Determinism**: ranking is group affinity score desc → group index asc → instance ID
   asc; returned `DeviceIDs` are sorted ascending. No map iteration decides order.
5. **Atomicity**: `Assign` either commits every chosen ID or mutates nothing.
6. **Panic-freedom**: `MatchesName`, `DeviceAttributes`, `Satisfies`, `Assign` and
   `Allocated` are total over nil/empty/duplicate/malformed inputs.
7. **API freeze**: exported names/fields match `contracts/device-accounter.md` exactly;
   slice `066` compiles against them unchanged.

## Measurable Acceptance Scenarios (from blueprint §4)

| # | Blueprint requirement | Verification |
|---|-----------------------|--------------|
| A1 | Partial lease skips allocated IDs exactly | `TestAssignPartialLeaseSkipsAllocated` |
| A2 | Hard `memory >= 40g` selects only H100 | `TestAssignMixedModelsConstraint` |
| A3 | Soft affinity prefers H100 over ID order | `TestAssignMixedModelsAffinity` |
| A4 | MIG and full-card coexist, disjoint | `TestAssignMIGAndFullGPUCoexist` |
| A5 | Unhealthy card skipped, no gap-fill | `TestAssignSkipsUnhealthy` |
| A6 | Insufficient healthy count is atomic | `TestAssignInsufficientHealthyCount` |
| A7 | No double allocation within one request | `TestAssignNoDoubleAllocationWithinRequest` |
| A8 | Atomic failure leaves no reservation | `TestAssignAtomicFailureNoMutation` |
| A9 | Invalid count/name rejected | `TestAssignRejectsInvalidCountAndName` |
| A10 | Deterministic output | `TestAssignDeterministic` |
| A11 | Nil/empty/duplicate inputs never panic | `TestNewDeviceAccounterNoPanic` |
| A12 | Hierarchical name grammar | `TestParseDeviceName`, `TestNodeDeviceGroupMatchesName` |
| A13 | Built-in/group attribute merge, no aliasing | `TestNodeDeviceGroupDeviceAttributes` |
| A14 | Constraint filtering incl. malformed | `TestNodeDeviceGroupSatisfies` |
| A15 | JSON round-trip with `omitempty` | `TestDeviceInstanceJSON` |

## Edge / Failure Cases

- Empty `Name`, 4+ segments, empty segments (`"/gpu"`, `"nvidia//gpu"`, `"gpu/"`,
  `"nvidia/gpu/"`) never match and never panic.
- A single-segment name is `<type>` only; `"nvidia"` is a *type*, not a vendor.
- `req.Count <= 0` is rejected (blueprint `060` rejects `count = 0`).
- A group with zero instances contributes nothing; duplicate IDs across groups collapse to
  one logical device.
- Nil `groups` / nil `allocatedDeviceIDs` are safe; nil receiver is not required.
- Malformed constraints evaluate `false` (guaranteed by `058`), so they never match.
