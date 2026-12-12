# Implementation Plan — Slice 176

## Technical Context

- **Language**: Go 1.27.3, module `github.com/lonegunmanb/sofa`.
- **Packages moved**: `internal/daprhost`, `internal/actor/relay`, `internal/actorspec`,
  `internal/actorrt`, `internal/specgen`.
- **Dependency shape after move**: `nib/actorrt → nib/actor/relay → nib/protocol`;
  `nib/specgen → stdlib + x/tools` only (generated-code import names remain strings).
- **Testing**: Tier-1 `go test ./... -count=1 -p 1`; existing `-tags with_tla`, `-tags formal`, and
  `//go:build integration` suites remain usable.
- **Constraints**: no `nib/` → `sofa/internal|cmd|tools` imports; no `web/**`; no behavior changes;
  true aliases only.

## Constitution Check

- Spec-First artifacts exist before code.
- Tests move with implementation for daprhost/relay/actorspec/actorrt; specgen retains its
  `internal/specgen` test suite as the facade-level safety net because those tests import
  `internal/tlcrunner` and `internal/actor/registry`, and adds a nib-local test for the new
  `nib/actorspec` path.
- Structural-only diff; the only logic addition is the dual marker-path predicate explicitly
  required by the blueprint.

## Blast Radius

| Package | Importers | Risk | Mitigation |
| --- | --- | --- | --- |
| `internal/daprhost` | `internal/cli`, server/worker tests | High | alias facade + moved tests |
| `internal/actor/relay` | `internal/actorrt`, generated actors, tests | High | alias facade; protocol import moved to nib |
| `internal/actorspec` | `contracts/actors/**`, specgen fixtures | High | alias facade for all markers/generics |
| `internal/actorrt` | all generated actors, gen tests | High | generic alias + forwarding functions |
| `internal/specgen` | `cmd/sofa-spec-gen`, gen formal tests | High | alias all IR/consts + forward all functions |

## Design Decisions

### D1 — Facades use genuine aliases

Every exported type becomes `type X = nibpkg.X` (generic aliases included). Constants and sentinel
errors are re-exported; plain functions are one-line forwards; generic functions are declared with
their type parameters and forward to nib. This preserves method sets, interface satisfaction,
composite literals, type switches and `go/types` identity used by specgen.

### D2 — specgen tests stay internal, implementation moves

`internal/specgen` tests exercise the facade end-to-end; keeping them in `internal/` preserves their
legitimate access to `internal/tlcrunner` and `internal/actor/registry` fixtures without creating a
`[NIB001]` violation under `nib/`. A new nib-local `testdata/nibvalid` fixture proves the
`nib/actorspec` marker path.

### D3 — Generated import strings are frozen

`gen_go.go` deliberately keeps emitting `internal/actorrt` and `internal/protocol` import strings.
Those packages remain alias facades, so committed generated actors are unchanged and slice 129c
golden tests keep passing.

### D4 — Generic forwarding

`actorrt` and `actorspec` expose many generic helpers. The facade declares matching generic
functions that call the nib function; it never converts them to type-specific copies.

### D5 — Alias-aware Ctx role detection

`type Ctx = nib/actorspec.Ctx` means `go/types` hands specgen a `*types.Alias` for parameters
declared as `*actorspec.Ctx`. Role classification therefore applies `types.Unalias` before looking
for the named Ctx type; without it, existing `internal/actorspec` specs lose `SingleFlight` detection
and gain false `[SPEC004]` findings. This is the only compiler-logic adjustment, and it is required
by the alias-facade migration itself.

### D6 — Test-only daprhost helpers stay test-only

`permissions_test_{unix,windows}.go` only expose `assertRestrictedKeyPermissions`. They move into
`nib/daprhost` as `permissions_assert_{unix,windows}_test.go` so the public `nib/daprhost` production
package does not import `testing`/`testify`/Windows test helpers.

## Implementation Steps

1. Add Spec-First artifacts.
2. Copy daprhost implementation/tests to `nib/daprhost`; rewrite the integration test import.
3. Copy relay implementation/tests to `nib/actor/relay`; rewrite `internal/protocol` →
   `nib/protocol`.
4. Copy actorspec implementation/tests to `nib/actorspec`; rewrite the test import.
5. Copy actorrt implementation/tests to `nib/actorrt`; rewrite relay/protocol imports.
6. Copy specgen implementation to `nib/specgen`; add dual-path marker recognition; add a nib-local
   fixture/test.
7. Delete moved files from `internal/` and write alias/forward facades.
8. Run `gofmt`, targeted tests, `nibboundary`, `go vet ./...`, then the full
   `go run ./scripts/check-go-quality.go`.
9. Write `/.sofa/artifacts/summary.md`.

## Verification

```text
gofmt -l .                                        # empty
go build ./...                                    # exit 0
go test ./nib/... ./internal/daprhost/... ./internal/actor/relay/... \
        ./internal/actorspec/... ./internal/actorrt/... ./internal/specgen/... -count=1
go test -tags with_tla ./nib/actorrt/... -count=1
go run ./cmd/nibboundary ./nib/...                # no [NIB001]
go run ./scripts/check-go-quality.go              # exit 0
```
