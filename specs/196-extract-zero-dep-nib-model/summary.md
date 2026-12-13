# Slice 196 — `nib/model` zero-dependency extraction

## Delivered

- Added `nib/model` (standard library only): `task.go` (`OwnerRef`, `SecretRef`, `TaskSpec`,
  `ResourceRequest`, `Affinity`, `ArtifactRef`, closed 11-state `TaskStatus`, deterministic
  `TaskID`), `device.go` (`AllocatedDevice`), `retry.go` (`RetryOverride`, `RetryPolicy`,
  `DefaultRetryPolicy`, `MergeRetry`), and `taints.go` (`MaxTaintsPerEntity`,
  `TaintTokenPattern`, `ValidateTaintToken`, `NormalizeTaints`, `ToleratesAll`, shared `Issue`).
- Kept 100% source compatibility via real aliases/forwards:
  `nib/spec/taints.go` (`NormalizeTaintSet` retained as forward), `nib/spec/response.go`
  (`type Issue = model.Issue`), `nib/provider/retry.go`, and
  `nib/sandbox/spec/schema.go` (`type AllocatedDevice = model.AllocatedDevice`).
- `TaskSpec`/`SecretRef` expose references only; no plaintext secret field exists.
- Regenerated `tests/arch/testdata/nib_dependency_snapshot.json` (documented `-update` flow)
  because `nib/model` is intentionally new and three compatibility layers now import it.

## Verification

- `go list -f '{{.Imports}}' ./nib/model` → only `crypto/sha256`, `encoding/hex`,
  `encoding/json`, `fmt`, `io`, `regexp`, `sort`, `strconv`, `strings`, `time`.
- `go list -deps` shows no third-party dependency for `nib/model` (`deps_test.go` enforces it).
- `go test ./nib/model/ ./nib/spec/ ./nib/provider/ ./nib/sandbox/spec/ -count=1` green.
- `gopls check` on all changed Go files: no diagnostics.
- `go run ./scripts/check-go-quality.go`: PASS — gofmt, `go vet ./...`,
  `nibboundary ./nib/...`, `golangci-lint` (0 issues; `funlen <= 80`, `gocognit <= 30`),
  and `go test ./... -count=1 -p 1` all green.

## Scope / isolation

- No `tests/chaos/**` change (parallel Stage A s194-s195 ownership respected).
- No scheduler, Actor state-machine, protocol, or `gen/` change.
- No `//nolint` added, no test backdoor added.
- No `//go:build formal` / `//go:build chaos` code touched, so external container-daemon
  verification is not applicable to this slice.
