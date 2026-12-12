# Implementation Plan — Slice 177: `nib/sched` + `nib/sysinfo` + `nib/devicehealth` + core `nib/spec`

**Branch**: `177-nib-sched-sysinfo-devicehealth-and-core-spec` | **Spec**: [spec.md](./spec.md)
**Authority**: `docs/stage12/nib-substrate-extraction-design.md` (§3.1 `internal/spec` split, §5
alias-based extraction), `docs/stage12/177-nib-sched-sysinfo-devicehealth-and-core-spec.md`.

## Summary

Structural-only extraction. Three hardware/scheduling packages move into the top-level `nib/` tree,
the domain-agnostic half of `internal/spec` moves to `nib/spec`, and each vacated `internal/`
package becomes a real-type-alias facade. No behavior changes, no call-site rewrites.

## Technical Context

- **Language/Version**: Go 1.27.3 (module `github.com/lonegunmanb/sofa`).
- **Primary dependencies**: `github.com/hashicorp/go-version` (sched constraints);
  `github.com/shirou/gopsutil/v4` + `gopkg.in/yaml.v3` (sysinfo host reader / CDI);
  `github.com/lonegunmanb/golden`, `github.com/hashicorp/hcl/v2`, `github.com/zclconf/go-cty` (spec).
- **Testing**: Tier-1 `go test ./... -count=1 -p 1`. All moved suites travel with the code; no new
  test needs to be invented because the behavior contract is unchanged.
- **Constraints**: no `sofa/internal|cmd|tools` import inside `nib/`; no `web/**`; no business-logic
  edits; real type aliases only; `internal/daprhost`, `internal/actor/relay`, `internal/actorspec`,
  `internal/actorrt`, `internal/specgen` are owned by parallel sibling `s176` and untouched.

## Constitution Check

- **Spec-First**: `spec.md`, `plan.md`, `tasks.md` present before code (this slice's artifacts).
- **Tests are mandatory**: every moved test file moves with its implementation
  (`nib/sched` 6 suites, `nib/sysinfo` 6 suites incl. `//go:build unix`, `nib/devicehealth` 1 suite,
  `nib/spec` 4 suites), so coverage and pinning assertions are preserved rather than re-created.
- **Structural before behavioral**: zero behavioral diff — every changed line is a package move, an
  import-path rewrite, a package-clause rename, or an alias/forward declaration.
- **Runtime safety invariants**: taint/toleration grammar, CDI startup gate, GPU/MIG probing and the
  scheduler's feasibility predicates are moved verbatim, never re-implemented.
- **Per-slice atomic commit**: handled by the sofa host after the gate is green.

## Blast Radius

| Package | Importers (approx.) | Risk | Mitigation |
| --- | --- | --- | --- |
| `internal/third_party/wontonsched` | actor/registry, actor/gen/registry(+domain), cli, server, sandbox/spec, worker/daemon, uidemo | High | true alias facade for 12 types + 5 consts + 1 var + 10 forwards |
| `internal/sysinfo` | cli, uidemo | Medium | alias facade for 13 types + 4 consts + 1 var + 12 forwards |
| `internal/devicehealth` | actor/registry, actor/gen/registry/domain, worker/daemon | Medium | alias facade for 2 forwards (no exported types) |
| `internal/spec` | 20+ packages (plan, planner, applyeval, tool/*, trap/*, provider, source, module/spec, artifact, mcpserver, actor/run, …) | High | alias facade for 3 types (incl. generic `ToolResponse`) + 1 const + 1 var + 7 forwards; Git half untouched |

## Design Decisions

### D1 — Facade style: real aliases plus forwards

Every facade declares `type X = nibpkg.X` (identity), re-declares constants with
`const A = nibpkg.A`, re-exports variables with `var V = nibpkg.V`, and forwards functions
one-to-one with identical signatures. `[NIB001]` stays green because facades live under `internal/`,
never under `nib/`. Generic `ToolResponse[T]` uses a generic real alias
(`type ToolResponse[T any] = nibspec.ToolResponse[T]`), which Go 1.24+ supports natively.

The three exported package variables (`SupportedOperators`, `DefaultCDISearchDirs`,
`TaintTokenPattern`) are read-only across the repo (verified with a repo-wide assignment grep), so
value forwarding preserves every observed behavior.

### D2 — `nib/sched` aligns the package clause with its path

The blueprint names the destination `nib/sched`, and Go convention makes the package identifier match
the last path element, so the moved files declare `package sched`. The import in
`nib/devicehealth` / `nib/sysinfo` is therefore plain `"github.com/lonegunmanb/sofa/nib/sched"`.
`internal/third_party/wontonsched` keeps `package wontonsched` as the facade, so its ~370 existing
`wontonsched.X` references keep compiling without edits. Only the package clause byte was rewritten
in the moved files; algorithm bodies, comments, SPDX headers and tests are untouched.

### D3 — Unexported helpers travel with the implementation

`nib/sched`'s scoring internals, `nib/sysinfo`'s `parseMIGLine` / `parseRDCTL…` / `cdiDocument…`
helpers and `nib/devicehealth`'s `matchSameVendorInstance` / `groupKeyOf` are unexported and only
used by in-package tests. The tests move with the implementation, so those symbols are dropped from
the facades and coverage is preserved inside `nib/`.

### D4 — `internal/spec` keeps the software-engineering half

`branch_ref.go`, `upstream_ref.go` and their tests stay byte-identical: `ValidateBranchName`,
`BranchRef`, `UpstreamSpec`, `ResolvedUpstream`, `ParseUpstreamValue`, `ParseUpstreamExpr`,
`ValidateBlockReference` all encode Git branch / `upstream` semantics that must not leak into the
substrate. The new `spec_alias.go` only forwards the four generic files that moved to `nib/spec`
(`condition.go`, `cty.go`, `response.go`, `taints.go`). `internal/spec`'s package doc lives in that
facade file.

### D5 — Test packages keep their original internal/external split

`condition_test.go` and `response_test.go` are external (`package spec_test`) and only needed their
import path rewritten to `nib/spec`; `cty_test.go` and `taints_test.go` are internal
(`package spec`) and compile in `nib/spec` unchanged. `devicehealth_test.go` switched its
implementation import to `nib/devicehealth`. Everything else only needed the `wontonsched` →
`nib/sched` qualifier rewrite.

## Implementation Steps

1. Copy `internal/third_party/wontonsched` (`.go` + `LICENSE`) into `nib/sched`, rewrite the package
   clause to `sched`, and verify `go build ./nib/sched && go test ./nib/sched`.
2. Copy `internal/devicehealth` and `internal/sysinfo` into `nib/`, rewriting the
   `wontonsched` qualifier and its import path to `sched` / `nib/sched`; rewrite
   `devicehealth_test.go`'s implementation import to `nib/devicehealth`.
3. Copy `internal/spec`'s `condition.go`, `cty.go`, `response.go`, `taints.go` and their four test
   files into `nib/spec`, rewriting the two external tests' import path to `nib/spec`.
4. Delete the moved implementations/tests from `internal/` and add the four alias facades
   (`wontonsched_alias.go`, `devicehealth_alias.go`, `sysinfo_alias.go`, `spec_alias.go`) with
   `// Deprecated:` notes pointing at slice 191.
5. Verify: `gofmt -l .`, `go build ./...`, `go vet ./...`, `go run ./cmd/nibboundary ./nib/...`,
   targeted tests, then `go run ./scripts/check-go-quality.go`.

## Verification

```text
gofmt -l .                                   # empty
go build ./...                               # exit 0
go vet ./...                                 # exit 0
go run ./cmd/nibboundary ./nib/...           # exit 0, no [NIB001]
go test ./nib/... ./internal/spec/... ./internal/sysinfo/... \
        ./internal/devicehealth/... ./internal/third_party/... -count=1   # ok
go run ./scripts/check-go-quality.go         # exit 0
```
