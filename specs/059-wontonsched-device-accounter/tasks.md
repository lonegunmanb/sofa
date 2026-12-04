# Tasks: `internal/third_party/wontonsched` Device Models + `DeviceAccounter`

**Feature Directory**: `specs/059-wontonsched-device-accounter/`

**Prerequisite**: `specs/059-wontonsched-device-accounter/{spec.md,research.md,data-model.md,contracts/device-accounter.md,quickstart.md,checklists/requirements.md,plan.md}`

Legend: every story lists failing test tasks **before** implementation tasks (Constitution II).
Each RED task records the verbatim failure reason observed before the implementation file
existed.

## Story 0 — Licence & package skeleton

### Implementation

- [x] T0.1 Reuse the existing `internal/third_party/wontonsched/LICENSE` (canonical
      MPL-2.0, 360 lines) and the four-line SPDX/copyright header already established by
      slice `058`. No licence text was added or changed; `git diff --stat
      internal/third_party/wontonsched/LICENSE` is empty.

## Story 1 — Device models & hierarchical name matching (`devices.go`)

### Tests first (RED)

- [x] T1.1 `devices_test.go`: `TestParseDeviceName` table — `"gpu"` → type `"gpu"`,
      `"nvidia"` → type `"nvidia"` (single segment is a type, not a vendor),
      `"nvidia/gpu"` → vendor+type, `"apple/gpu"` → vendor+type,
      `"nvidia/gpu/NVIDIA A100-SXM4-80GB"` → vendor+type+model; rejected: `""`,
      `"nvidia/gpu/model/extra"` (4 segments), `"/gpu"`, `"nvidia//gpu"`, `"gpu/"`,
      `"nvidia/gpu/"`.
- [x] T1.2 `devices_test.go`: `TestNodeDeviceGroupMatchesName` — bare `"gpu"` matches
      nvidia+apple groups; `"nvidia/gpu"` matches only nvidia; `"apple/gpu"` only apple;
      `"nvidia/gpu/NVIDIA H100 80GB HBM3"` exact model; `"nvidia/gpu/WRONG"` false;
      `"amd/gpu"` false; every malformed name false.
- [x] T1.3 `devices_test.go`: `TestNodeDeviceGroupDeviceAttributes` — built-ins
      `vendor`/`type`/`model` present; group `memory`/`is_mig` merged; colliding group
      `vendor`/`type`/`model` entries do **not** override the built-ins; two calls return
      independent maps (mutating one is invisible to the other and to `g.Attributes`).
- [x] T1.4 `devices_test.go`: `TestNodeDeviceGroupSatisfies` — `memory >= 40g` true on
      H100 (80g) and false on RTX 4090 (24g); `is_mig = "true"` discriminates MIG vs
      full-card; malformed constraint false with no panic; name mismatch false.
- [x] T1.5 `devices_test.go`: `TestDeviceInstanceJSON` — `health_desc,omitempty` absent
      when empty, present when set; round-trip `reflect.DeepEqual`.
- [x] T1.6 RED run: `go test ./internal/third_party/wontonsched/ -count=1` —
      **recorded failure**:
      ```
      # github.com/lonegunmanb/sofa/internal/third_party/wontonsched [github.com/lonegunmanb/sofa/internal/third_party/wontonsched.test]
      internal/third_party/wontonsched/device_accounter_test.go:13:67: undefined: NodeDeviceGroup
      internal/third_party/wontonsched/device_accounter_test.go:14:22: undefined: DeviceInstance
      internal/third_party/wontonsched/device_accounter_test.go:16:33: undefined: DeviceInstance
      internal/third_party/wontonsched/device_accounter_test.go:18:9: undefined: NodeDeviceGroup
      internal/third_party/wontonsched/device_accounter_test.go:27:20: undefined: NodeDeviceGroup
      internal/third_party/wontonsched/device_accounter_test.go:28:11: undefined: NodeDeviceGroup
      internal/third_party/wontonsched/device_accounter_test.go:33:9: undefined: NewDeviceAccounter
      internal/third_party/wontonsched/device_accounter_test.go:35:34: undefined: RequestedDevice
      internal/third_party/wontonsched/device_accounter_test.go:53:14: undefined: NodeDeviceGroup
      internal/third_party/wontonsched/device_accounter_test.go:57:9: undefined: NewDeviceAccounter
      internal/third_party/wontonsched/device_accounter_test.go:57:9: too many errors
      FAIL	github.com/lonegunmanb/sofa/internal/third_party/wontonsched [build failed]
      FAIL
      ```

### Implementation

- [x] T1.7 `devices.go`: `NodeDeviceGroup`, `DeviceInstance`, `RequestedDevice` with the
      frozen JSON tags; `parseDeviceName` (1–3 segments, any empty segment rejects);
      `MatchesName`; `DeviceAttributes` (fresh copy, built-ins written last);
      `Satisfies` (name + every `Constraint.Evaluate`).
- [x] T1.8 GREEN run: `go test ./internal/third_party/wontonsched/ -run 'TestParseDeviceName|TestNodeDeviceGroup|TestDeviceInstanceJSON' -count=1`.

## Story 2 — `DeviceAccounter` allocation (`device_accounter.go`)

### Tests first (RED)

- [x] T2.1 `device_accounter_test.go`: `TestAssignPartialLeaseSkipsAllocated` — 8-card
      node, `GPU-0`/`GPU-1` allocated, `count = 2` ⇒ exactly `["GPU-2","GPU-3"]`.
- [x] T2.2 `device_accounter_test.go`: `TestAssignMixedModelsConstraint` — RTX 4090 (24g)
      + H100 (80g), `memory >= 40g` ⇒ only an H100 ID.
- [x] T2.3 `device_accounter_test.go`: `TestAssignMixedModelsAffinity` — no hard
      constraint, `affinity { model regexp H100 weight 80 }` ⇒ H100 ID `GPU-2` preferred
      over lexicographically-earlier RTX IDs `GPU-0`/`GPU-1`.
- [x] T2.4 `device_accounter_test.go`: `TestAssignMIGAndFullGPUCoexist` — full-card group
      (`is_mig="false"`, `GPU-0`/`GPU-1`) + MIG group (`is_mig="true"`,
      `MIG-GPU-0`/`MIG-GPU-1`); `is_mig="true"` ⇒ `MIG-GPU-0`, `is_mig="false"` ⇒
      `GPU-0`, disjoint from pre-allocated `GPU-1`.
- [x] T2.5 `device_accounter_test.go`: `TestAssignSkipsUnhealthy` — `GPU-2` unhealthy
      (`"ecc error"`), `GPU-0`/`GPU-1` allocated, `count = 2` ⇒ `["GPU-3","GPU-4"]`.
- [x] T2.6 `device_accounter_test.go`: `TestAssignInsufficientHealthyCount` — only 2
      healthy free cards, `count = 3` ⇒ `(nil,false)`; then `count = 2` on the same
      accounter still succeeds.
- [x] T2.7 `device_accounter_test.go`: `TestAssignNoDoubleAllocationWithinRequest` — two
      `count = 2` requests in one call against a 4-card node ⇒ 4 distinct IDs.
- [x] T2.8 `device_accounter_test.go`: `TestAssignAtomicFailureNoMutation` — 3-card node,
      `[{count 2 ok}, {Name "nvidia/gpu/WRONG", count 1}]` ⇒ `(nil,false)`,
      `Allocated()` unchanged, then a single `count = 2` succeeds with `["GPU-0","GPU-1"]`.
- [x] T2.9 `device_accounter_test.go`: `TestAssignRejectsInvalidCountAndName` —
      `Count: 0`, `Count: -1`, `Name: ""`, `Name: "nvidia/gpu/x/y"` each ⇒ `(nil,false)`
      with no state mutation.
- [x] T2.10 `device_accounter_test.go`: `TestAssignDeterministic` — two fresh accounters
      from identical inputs produce identical assignments across 5 runs.
- [x] T2.11 `device_accounter_test.go`: `TestNewDeviceAccounterNoPanic` — nil groups, nil
      allocated list, group with zero instances, duplicate IDs across groups (ID handed out
      at most once).
- [x] T2.12 RED run: `go test ./internal/third_party/wontonsched/ -count=1` — **recorded
      failure**: `undefined: NodeDeviceGroup`, `undefined: DeviceInstance`,
      `undefined: NewDeviceAccounter`, `undefined: RequestedDevice`, then
      `too many errors` / `[build failed]` (verbatim block in T1.6).

### Implementation

- [x] T2.13 `device_accounter.go`: `DeviceAssignment`, `DeviceAccounter`,
      `NewDeviceAccounter` (deep copy of groups/instances/attributes, materialise the
      allocated set), `Assign` (per-request validation, candidate collection, affinity
      ranking, atomic commit), `Allocated` (sorted fresh slice), `deviceCandidate` +
      `candidates` (healthy ∧ unoccupied ∧ satisfies, dedupe by ID, rank by score desc →
      group index asc → ID asc).
- [x] T2.14 GREEN run: `go test ./internal/third_party/wontonsched/ -count=1 -race`
      ⇒ `ok github.com/lonegunmanb/sofa/internal/third_party/wontonsched 1.133s`.

## Story 3 — Refactor (tests stay green)

- [x] T3.1 Extract `copyDeviceGroup` and `deviceCandidate`/`candidates` so `Assign` stays a
      short, linear state machine; no behaviour change.
- [x] T3.2 Re-run the full package suite (including `-race`) after the refactor.

## Verification gates

| # | Command | Recorded result |
|---|---------|-----------------|
| G1 | `gofmt -l .` | PASS — printed nothing |
| G2 | `go vet ./...` | PASS — exit 0, no output |
| G3 | `go test ./internal/third_party/wontonsched/ -count=1 -race` | PASS — `ok github.com/lonegunmanb/sofa/internal/third_party/wontonsched 1.133s` |
| G4 | `go test ./... -count=1` | PASS — exit 0, every package `ok`, no regressions |
| G5 | `grep -L 'SPDX-License-Identifier: MPL-2.0' internal/third_party/wontonsched/{devices.go,devices_test.go,device_accounter.go,device_accounter_test.go}` | PASS — printed nothing |
| G6 | `git diff --stat go.mod go.sum internal/third_party/wontonsched/LICENSE` | PASS — empty (no dependency and no licence churn) |
| G7 | `grep -nE '"(os/exec|net|time|math/rand)"' internal/third_party/wontonsched/devices*.go internal/third_party/wontonsched/device_accounter*.go` | PASS — printed nothing |
| G8 | `go test ./internal/third_party/wontonsched/ -cover -count=1` | PASS — `coverage: 96.9% of statements` (≥ 90%) |
| G9 | `go list -f '{{join .Imports "\n"}}' ./internal/third_party/wontonsched/` | PASS — `fmt, github.com/hashicorp/go-version, math, math/big, regexp, sort, strconv, strings, unicode` (no `internal/...` import) |
| G10 | every task above ticked, zero unchecked task boxes | PASS — 0 open |

## Targeted test evidence

```text
--- PASS: TestAssignPartialLeaseSkipsAllocated (0.00s)
--- PASS: TestAssignMixedModelsConstraint (0.00s)
--- PASS: TestAssignMixedModelsAffinity (0.00s)
--- PASS: TestAssignMIGAndFullGPUCoexist (0.00s)
--- PASS: TestAssignSkipsUnhealthy (0.00s)
--- PASS: TestAssignInsufficientHealthyCount (0.00s)
--- PASS: TestAssignNoDoubleAllocationWithinRequest (0.00s)
--- PASS: TestAssignAtomicFailureNoMutation (0.00s)
--- PASS: TestAssignRejectsInvalidCountAndName (0.00s)
--- PASS: TestAssignDeterministic (0.00s)
--- PASS: TestNewDeviceAccounterNoPanic (0.00s)
--- PASS: TestParseDeviceName (0.00s)
--- PASS: TestNodeDeviceGroupMatchesName (0.00s)
--- PASS: TestNodeDeviceGroupDeviceAttributes (0.00s)
--- PASS: TestNodeDeviceGroupSatisfies (0.00s)
--- PASS: TestDeviceInstanceJSON (0.00s)
ok  	github.com/lonegunmanb/sofa/internal/third_party/wontonsched	0.005s
```
