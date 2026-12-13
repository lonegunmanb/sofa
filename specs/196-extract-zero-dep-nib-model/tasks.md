# Tasks — Slice 196: extract zero-dependency `nib/model`

## Phase 1 — Failing tests first

- [x] T001 Add `nib/model/task_test.go` covering `TaskSpec`/`OwnerRef`/`SecretRef` JSON
      round-trip, validation rejection paths, closed `TaskStatus` enum, and deterministic
      `TaskID`.
- [x] T002 Add `nib/model/taints_test.go` covering token grammar, normalization/dedupe/cap, the
      tolerance predicate, and `Issue` validation.
- [x] T003 Add `nib/model/retry_test.go` covering `DefaultRetryPolicy` and `MergeRetry`
      validation/merge behavior.
- [x] T004 Add `nib/model/deps_test.go` asserting `go list -deps ./nib/model` only contains
      standard-library packages.
- [x] T005 Run the new tests and confirm they fail because `nib/model` does not yet exist.

## Phase 2 — Implement `nib/model`

- [x] T006 Create `nib/model/task.go` with `OwnerRef`, `SecretRef`, `TaskSpec`,
      `ResourceRequest`, `ArtifactRef`, `TaskStatus`, and `TaskID`.
- [x] T007 Create `nib/model/device.go` with `AllocatedDevice`.
- [x] T008 Create `nib/model/retry.go` with `RetryOverride`, `RetryPolicy`,
      `DefaultRetryPolicy`, and `MergeRetry`.
- [x] T009 Create `nib/model/taints.go` with `MaxTaintsPerEntity`, `TaintTokenPattern`,
      `ValidateTaintToken`, `NormalizeTaints`, `ToleratesAll`, and `Issue`.

## Phase 3 — Compatibility aliases and forwards

- [x] T010 Replace `nib/spec/taints.go` pure primitives with aliases/forwards while keeping
      `EvalTolerationsValue`.
- [x] T011 Replace `nib/spec/response.go` `Issue` definition with `type Issue = model.Issue`.
- [x] T012 Replace `nib/provider/retry.go` definitions with aliases and one-line forwards.
- [x] T013 Replace `nib/sandbox/spec/schema.go` `AllocatedDevice` with an alias to
      `nib/model.AllocatedDevice`.

## Phase 4 — Verification

- [x] T014 Run `go test ./nib/model/... -count=1` and confirm green.
- [x] T015 Run `go run ./scripts/check-go-quality.go` and confirm gofmt, vet, nibboundary,
      golangci-lint (`funlen <= 80`, `gocognit <= 30`), and `go test ./...` all pass.
- [x] T016 Confirm no `tests/chaos/**` path changed and write `/.sofa/artifacts/summary.md`.

## Phase 5 — Architecture snapshot alignment

- [x] T017 Regenerate `tests/arch/testdata/nib_dependency_snapshot.json` after the new
      `nib/model` package and intended compatibility imports, and confirm the arch test passes.
