# Implementation Plan — Slice 186

## Technical Context

- Module: `github.com/lonegunmanb/sofa`
- New package: `nib/worker/daemon`
- Transitional package: `internal/worker/daemon`
- Dependencies: `nib/worker/executor`, `nib/actor/registry`,
  `nib/sandbox/{runtime,spec}`, `nib/harness/runtime`, `nib/blob{,/presigned}`,
  `nib/daprhost`, `nib/session`, `nib/plan`, `nib/provider`, `nib/protocol`,
  `nib/redact`, `nib/devicehealth`, and `nib/sched`
- Verification: targeted daemon tests, `go run ./cmd/nibboundary ./nib/...`, and
  `go run ./scripts/check-go-quality.go`

## Constitution Check

- **I. Spec-First**: this directory contains `spec.md`, `plan.md`, and `tasks.md`.
- **II. TDD**: the existing daemon suite is the safety net; it moves with the
  implementation and must stay green after the import rewrite.
- **III. Pure Core & Boundaries**: the daemon depends only on nib SPIs and leaf
  infrastructure packages; Git/action/trap implementations stay injected.
- **IV. Runtime Enforcement**: fencing, heartbeat and lease logic are relocated
  verbatim, not reimplemented.
- **V. Single-Node & Distributed Parity**: both paths keep using the same daemon
  implementation through real aliases.
- **VI. Surgical Sizing**: one package move plus its facade and tests; actors,
  merge, web, and unrelated packages remain untouched.

## Design Decisions

1. **Move implementation verbatim, rewrite imports only.** All files in
   `internal/worker/daemon` except the facade move to `nib/worker/daemon`.
2. **Keep aliases in `internal/worker/daemon`.** The facade uses true aliases and
   function/value forwards so current callers keep compiling until slice 191.
3. **Remove action/trap schema imports from the substrate.** The daemon only needs
   the frozen wire strings `tool`, `probe`, and `github_pr`; local private constants
   replace imports of sofa-specific action/trap schema packages.
4. **Test the daemon boundary with nib SPI fakes.** Moved tests keep daemon
   validation/redaction/wire assertions while concrete sofa action/trap behavior
   remains covered by its existing internal runtime suites.
5. **No actor or web changes.** Actor imports continue to point at the transitional
   daemon facade in this slice.

## Blast Radius

| Area | Risk | Mitigation |
| --- | --- | --- |
| Dapr RPC JSON compatibility | High | Move DTOs verbatim; wire-shape tests run from nib |
| Heartbeat/lease/self-fence logic | High | Copy implementation unchanged and run existing tests |
| Internal callers | Medium | Real aliases and forwards in the facade |
| Sidecar concurrency | High | No edits to `opMu` paths; moved sidecar tests remain green |
| Nib boundary | High | `nibboundary` plus direct `go list` assertion |

## Verification

- `go test ./nib/worker/daemon ./internal/worker/daemon -count=1`
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./scripts/check-go-quality.go`
