# Feature Specification — Slice 196: extract zero-dependency `nib/model`

## Summary

Create `nib/model`, a pure-Go, standard-library-only package that owns the frozen nib task
identity model, resource request DTOs, allocation/retry/taint primitives, and the shared
structured validation `Issue`. Original definition sites (`nib/spec`, `nib/provider`,
`nib/sandbox/spec`) keep real Go type aliases and function forwards so every existing caller
compiles and behaves exactly as before.

## Goals

- `nib/model` defines `OwnerRef`, `SecretRef`, `TaskSpec`, `ResourceRequest`, `ArtifactRef`,
  the closed 11-state `TaskStatus` enum, and a deterministic `TaskID` helper.
- `nib/model` defines `AllocatedDevice`, pure-Go `RetryPolicy`/`RetryOverride` with
  `DefaultRetryPolicy`/`MergeRetry`, and the pure taint primitives
  `MaxTaintsPerEntity`, `TaintTokenPattern`, `ValidateTaintToken`, `NormalizeTaints`,
  `ToleratesAll`, plus the shared `Issue` validation DTO.
- `TaskSpec`/`SecretRef` structurally carry only secret references; no plaintext secret field
  exists or is added.
- `go list -f '{{.Imports}}' ./nib/model` and `go list -deps ./nib/model` contain only Go
  standard-library packages.
- `nib/spec`, `nib/provider`, and `nib/sandbox/spec` retain aliases/forwards and every existing
  `sofa` and `nib` unit test passes unchanged.

## Non-Goals

- No scheduler, Actor state machine, protocol, or runtime behavior change.
- No relocation of HCL/DAG/Git packages (Stage C).
- No `tests/chaos/**` edits: that tree is owned by parallel Stage A branches s194-s195.
- No new test backdoor (no `FAKE_GPU`-style production branch).
- No third-party import inside `nib/model`, including `golden`, `hcl/v2`, `go-cty`, or
  `sofa/internal/...`.

## User Stories

### US1 — A standalone nib substrate can depend on the task model

As the author of the independent `nib` worker service, I can import `nib/model` without pulling
HCL, cty, DAG, Git, or sofa-private packages, so the future standalone module stays clean.

Acceptance:
- `go list -deps ./nib/model` reports only standard-library import paths.
- The model test asserts the stdlib-only invariant directly.

### US2 — Existing callers keep compiling and behaving identically

As a maintainer of the legacy stack, I see `spec.MaxTaintsPerEntity`,
`spec.NormalizeTaintSet`, `provider.RetryPolicy`, and `sandboxspec.AllocatedDevice` keep their
exact names, JSON tags, defaults, and error messages through aliases/forwards.

Acceptance:
- All existing aliases and forwards are real Go `type` aliases or one-line forwards.
- Existing `nib` and `internal` tests pass without modification.

### US3 — Task identity and validation are deterministic and safe

As an upper control plane, I can derive a stable `TaskID` from `(OwnerRef, Generation)` and
validate a `TaskSpec` before submission; validation rejects missing identity, negative
resources, malformed payload JSON, and invalid secret references or tolerations.

Acceptance:
- `TaskID` is stable across calls and changes when any identity field (except tracing-only
  `CorrelationID`) or generation changes.
- `TaskSpec.Validate` rejects each invalid case and accepts a fully-populated valid spec.

## Functional Requirements

- FR-001: `TaskStatus` is a closed enum of exactly `QUEUED`, `CLAIMING`, `LAUNCHING`,
  `RUNNING`, `WAITING_HUMAN`, `DECISION_ANSWERED`, `PAUSING`, `PAUSED`, `SUCCEEDED`, `FAILED`,
  `CANCELED`, with `Valid` and `IsTerminal` helpers.
- FR-002: `OwnerRef`, `SecretRef`, `TaskSpec`, `ResourceRequest`, and `ArtifactRef` JSON tags
  match the frozen design section 3.1 where specified.
- FR-003: `TaskSpec` contains `Payload json.RawMessage` and `SecretRefs []SecretRef` only; no
  raw secret value field.
- FR-004: `AllocatedDevice{Vendor,Type,ID}` is defined once in `nib/model/device.go` and
  aliased from `nib/sandbox/spec`.
- FR-005: `RetryPolicy` defaults remain `10` lifecycle retries, `5` model-call retries, `10s`
  interval, `180s` max interval, empty regex list; merge/validation behavior is unchanged.
- FR-006: Taint token grammar, 64-entry cap, dedupe/sort normalization, and tolerance predicate
  are unchanged and forwarded from `nib/spec`.
- FR-007: `Issue` keeps `id,omitempty`, `code`, `message`, `path,omitempty`,
  `repair_hint,omitempty` JSON shape and its required-field validation.

## Success Criteria

- `go run ./scripts/check-go-quality.go` passes (gofmt, vet, `nibboundary ./nib/...`,
  `golangci-lint` with `funlen <= 80`/`gocognit <= 30`, and `go test ./... -count=1 -p 1`).
- No touched path under `tests/chaos/`.
- No `//nolint` added to bypass complexity limits.
