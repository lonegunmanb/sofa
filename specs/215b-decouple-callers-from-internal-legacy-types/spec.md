# Spec: Slice 215b — Decouple Callers from `internal/legacy` Types

## 1. Goal

Before deleting `internal/legacy/{node,worker}` in Slice 215c, remove every reference to
`github.com/lonegunmanb/sofa/internal/legacy/...` from packages outside `internal/legacy/...`
(excluding the transitional `*/alias_nib.go` files that are deleted in 215c).

This is a purely structural migration: relocate the shared DTO / struct definitions still
used by outer packages from `internal/legacy/node/types.go` and
`internal/legacy/worker/{daemon,executor}` into their proper owner packages
(`internal/actor/run`, `internal/server`, `internal/worker/runner`, or `nib/model`), then
mechanically switch imports and references in every outer caller.

## 2. Non-Goals / Forbidden Areas

- MUST NOT change scheduling, state-machine, protocol, or business logic.
- MUST NOT delete `internal/legacy/node` or `internal/legacy/worker` in this slice; that is
  deferred to Slice 215c.
- MUST NOT introduce `NIB001`/`NIB002` boundary violations or import cycles.
- MUST NOT relax `.golangci.yml` gates or add production test backdoors.
- MUST NOT drop CLI flags, REST/JSON fields, or WebSocket fields during the move.

## 3. Scope of Changes

- Relocate shared legacy DTOs into `internal/actor/run`, `internal/server`,
  `internal/worker/runner`, and `nib/model` as appropriate.
- Update production imports and references across `internal/server`, `internal/mcpserver`,
  `internal/cli`, `internal/uidemo`, `internal/examples/minimal_domain`,
  `internal/worker/runner`, `internal/trap/spec`, `internal/actor/{run,merge,mergeapi}`,
  and the generated/merge actor callers.
- Update outer-package tests so no non-legacy package references `internal/legacy/...`.
- Preserve `internal/legacy/...` itself untouched until 215c.

## 4. Core Contracts & Acceptance Criteria

1. `rg 'internal/legacy/'` finds zero hits outside `internal/legacy/**` and
   `*/alias_nib.go`.
2. JSON/API/CLI compatibility is preserved: every moved DTO keeps identical `json` tags and
   field names; existing CLI flags and response fields are unchanged.
3. Negative/adversarial tests cover: invalid/unknown status & decision-kind decoding,
   JSON round-trip stability (including unknown fields), and zero-reference boundary
   enforcement for non-legacy packages.
4. `go build ./...`, targeted package tests, and `go run scripts/check-go-quality.go` pass.
