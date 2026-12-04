# Requirements Checklist: `internal/third_party/wontonsched` Device Models + `DeviceAccounter`

**Feature Directory**: `specs/059-wontonsched-device-accounter/`

## Specification quality

- [x] Goal names the downstream consumers (slices `060`, `063`, `064`, `066`) and the
      deterministic, atomic lease outcome.
- [x] Non-goals explicitly exclude HCL decoding (`060`), host probing (`063`), CDI mounts
      (`065`), registry wiring (`066`), any web/UI change, any new dependency and any
      `LICENSE` change.
- [x] Frozen invariants cover isolation, licence, built-in attribute precedence,
      determinism, atomicity, panic-freedom and API freeze.
- [x] Every acceptance scenario is independently testable and names its concrete assertion
      (`["GPU-2","GPU-3"]`, `memory >= 40g` ⇒ H100, `is_mig` discrimination, `(nil,false)`
      on insufficient count, etc.).
- [x] Edge/failure cases cover empty/4-segment/empty-segment names, `Count <= 0`, zero
      instances, duplicate IDs, nil slices and malformed constraints.
- [x] Field names required by slice `066` (`Name`, `Count`, `Constraints`, `Affinities`,
      `DeviceIDs`, `Vendor`, `Type`, `Model`, `Attributes`, `Instances`, `ID`, `Healthy`,
      `HealthDesc`) are frozen verbatim in `data-model.md` and `contracts/`.

## Constitution alignment

- [x] **I. Spec-First**: `spec.md`, `research.md`, `data-model.md`, `contracts/`,
      `quickstart.md`, `checklists/requirements.md`, `plan.md` and `tasks.md` exist before
      any production Go file.
- [x] **II. TDD**: every story in `tasks.md` lists failing test tasks (with the recorded RED
      compile error) before its implementation tasks.
- [x] **III. Pure core**: the package is standard-library only, no `internal/...` imports,
      no I/O; all tests are Tier 1.
- [x] **IV. Runtime enforcement**: health filtering, feasibility, ranking and atomicity are
      code and grep checks, not prompt text.
- [x] **V. Parity**: the accounter is stateless between calls except for its occupied set,
      so standalone and distributed modes share identical semantics.
- [x] **VI. Surgical sizing**: two files in one package, one purpose.
- [x] **NO `golden` capability re-implemented**: no HCL schema, DAG,
      `for_each`/`depends_on`/`dynamic` or `golden.Meta*` behaviour is touched; the ported
      allocator consumes already-decoded values only.
- [x] **No new dependency**: `go.mod`/`go.sum` are byte-identical (stdlib only).
- [x] **No `LICENSE` change**: `internal/third_party/wontonsched/LICENSE` is untouched.
- [x] **No `web/` change**: no frontend file is modified.
- [x] **Write boundaries**: only `internal/third_party/wontonsched/{devices.go,devices_test.go,device_accounter.go,device_accounter_test.go}`
      and `specs/059-wontonsched-device-accounter/` are written.
- [x] **No Git mutation by the agent**: the sofa host owns checkpoints/commits/pushes; the
      agent writes ordinary files only.

## Licence

- [x] Every new `.go` file (production and test) starts with the exact four-line
      SPDX/copyright header before `package wontonsched`.
- [x] Root repository remains MIT — no root licence file was touched.
- [x] Directory `LICENSE` remains the canonical MPL-2.0 text (unchanged).

## Traceability

| Requirement | Test |
|-------------|------|
| Hierarchical name grammar | `TestParseDeviceName`, `TestNodeDeviceGroupMatchesName` |
| Built-in/group attribute merge & no aliasing | `TestNodeDeviceGroupDeviceAttributes` |
| Constraint filtering incl. malformed | `TestNodeDeviceGroupSatisfies` |
| JSON round-trip with `omitempty` | `TestDeviceInstanceJSON` |
| Partial lease skips allocated IDs | `TestAssignPartialLeaseSkipsAllocated` |
| Hard `memory >= 40g` selects H100 | `TestAssignMixedModelsConstraint` |
| Soft affinity prefers H100 | `TestAssignMixedModelsAffinity` |
| MIG + full card coexist | `TestAssignMIGAndFullGPUCoexist` |
| Unhealthy card skipped | `TestAssignSkipsUnhealthy` |
| Insufficient healthy count atomic | `TestAssignInsufficientHealthyCount` |
| No double allocation within one call | `TestAssignNoDoubleAllocationWithinRequest` |
| Atomic failure leaves no reservation | `TestAssignAtomicFailureNoMutation` |
| Invalid count/name rejected | `TestAssignRejectsInvalidCountAndName` |
| Deterministic output | `TestAssignDeterministic` |
| Nil/empty/duplicate safety | `TestNewDeviceAccounterNoPanic` |
