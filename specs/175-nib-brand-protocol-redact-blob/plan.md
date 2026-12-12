# Implementation Plan — Slice 175: `nib/brand` + L0 leaf packages

**Branch**: `175-nib-brand-protocol-redact-blob` | **Spec**: [spec.md](./spec.md)
**Authority**: `docs/stage12/nib-substrate-extraction-design.md` (§4.1 frozen `brand.Config`,
§5 alias-based extraction), `docs/stage12/175-nib-brand-protocol-redact-blob.md`.

## Summary

Structural-only extraction. Three dependency-free L0 packages move into the new top-level `nib/`
module tree, a new `nib/brand` package freezes sofa's product prefixes, and each vacated
`internal/` package becomes a real-type-alias facade. No behavior changes.

## Technical Context

- **Language/Version**: Go (module `github.com/lonegunmanb/sofa`).
- **Primary dependencies**: `encoding/json`, `time` (protocol); stdlib only (redact);
  `net/http` + `crypto/sha256` (blob/presigned); `aws-sdk-go-v2` (blob/s3).
- **Storage**: filesystem (`LocalStore`) and S3-compatible object store (`s3.Store`).
- **Testing**: Tier-1 `go test ./... -count=1 -p 1`; existing `//go:build integration` tests for S3.
- **Constraints**: no `sofa/internal|cmd|tools` import inside `nib/`; no `web/**`; no business-logic
  edits; real type aliases only.

## Constitution Check

- **Spec-First**: `spec.md`, `plan.md`, `tasks.md` present before code (this slice's artifacts).
- **Tests are mandatory**: every moved test file moves with its implementation; `nib/brand` ships a
  table-driven test pinning all seven literals plus `WithDefaults` semantics.
- **Structural before behavioral**: zero behavioral diff — every changed line is a package move, an
  import-path rewrite, or an alias/forward declaration.
- **Runtime safety invariants**: SHA-256 verification and the zero-credential fail-closed presign
  contract are moved verbatim, never re-implemented.
- **Per-slice atomic commit**: handled by the sofa host after the gate is green.

## Blast Radius

| Package | Importers (approx.) | Risk | Mitigation |
| --- | --- | --- | --- |
| `internal/protocol` | actorrt, relay, registry, run, node, merge, server | High | true alias facade, full repo build+vet+test |
| `internal/redact` | worker/runner, worker/daemon, server logs, session | High | true alias facade (`Redactor`, `New`, `Placeholder`) |
| `internal/blob` | worker/runner, worker/daemon, cli, actor node/run/merge tests | High | true alias facade for `Store`, `ObjectMeta`, `LocalStore`, sentinels, helpers |
| `internal/blob/presigned` | worker/daemon, cli | Medium | alias facade for `URLMinter`, `HeadURLMinter`, `Options`, `Store`, `New` |
| `internal/blob/s3` | cli, worker/daemon | Medium | alias facade for `Config`, `Store`, `NewStore` |

## Design Decisions

### D1 — Facade style: real aliases plus forwards

Every facade declares `type X = nibpkg.X` (identity), re-declares constants with
`const A = nibpkg.A` (constant identity is transferable through a true alias), re-exports sentinel
errors with `var ErrX = nibpkg.ErrX`, and forwards functions one-to-one. `[NIB001]` stays green
because facades live under `internal/`, never under `nib/`.

### D2 — Unexported helpers travel with the implementation

`internal/blob`'s `openBlobFile`/`renameFile`/`restrictBlobFile` and `internal/blob/s3`'s
`newStoreWithClient`/`newStoreWithPresignClient` are unexported and only used by in-package tests.
The tests move with the implementation, so those symbols are dropped from the facades and coverage
is preserved inside `nib/`.

### D3 — Package names are preserved

`nib/protocol`, `nib/redact`, `nib/blob`, `nib/blob/presigned`, and `nib/blob/s3` keep the package
name of their `internal` origin, so moved test files only need an import-path rewrite.

### D4 — `nib/brand` shape

Frozen per design §4.1: `AppName`, `PubSubName`, `EventTopicPrefix`, `EnvVarPrefix`,
`PlanExtension`, `ToolPrefix`, `ContainerRootDir`, plus `DefaultSofa()` and `WithDefaults()`.
No nib package consumes it yet; wiring happens in later Stage 12 slices, so `brand` remains a pure
value package with no dependency at all.

### D5 — `nibboundary` first run

`scripts/check-go-quality.go` only invokes `nibboundary` when `nib/` contains Go files. This slice
makes that condition true, so the analyzer now guards every future `nib/` change.

## Implementation Steps

1. **Red**: add `nib/brand/config_test.go` asserting the seven literals, value independence,
   zero-fill, whitespace-only fill, and override preservation.
2. **Green**: add `nib/brand/config.go`.
3. Copy `internal/protocol` → `nib/protocol` (implementation + `handoff_test.go`).
4. Copy `internal/redact` → `nib/redact`; rewrite the test's import to `nib/redact`.
5. Copy `internal/blob` → `nib/blob`; rewrite `store_test.go` import to `nib/blob`.
6. Copy `internal/blob/presigned` → `nib/blob/presigned`; rewrite imports to `nib/blob`.
7. Copy `internal/blob/s3` → `nib/blob/s3`; rewrite imports to `nib/blob` and (integration test)
   `nib/blob/s3`.
8. Delete the moved implementations/tests from `internal/` and add alias facades
   (`protocol_alias.go`, `redact_alias.go`, `blob_alias.go`, `presigned_alias.go`, `s3_alias.go`)
   with `// Deprecated:` notes pointing at slice 191.
9. Verify: `gofmt -l .`, `go build ./...`, `go vet ./...`,
   `go run ./cmd/nibboundary ./nib/...`, targeted tests, then `go run ./scripts/check-go-quality.go`.

## Verification

```text
gofmt -l .                                   # empty
go build ./...                               # exit 0
go vet ./...                                 # exit 0
go run ./cmd/nibboundary ./nib/...           # exit 0, no [NIB001]
go test ./nib/... ./internal/blob/... \
        ./internal/protocol/... ./internal/redact/... -count=1   # ok
go run ./scripts/check-go-quality.go         # exit 0
```
