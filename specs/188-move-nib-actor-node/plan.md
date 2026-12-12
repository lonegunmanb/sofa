# Implementation Plan — Slice 188

## Approach

1. Copy `actor.go`, `types.go`, `node_domain.go`, `control_plane_client.go`,
   `config_summary.go` and the package-internal device-passthrough test into
   `nib/actor/node`, then rewrite every `internal/...` import to its existing
   `nib/...` counterpart. Slice 187 already proved all referenced symbols exist in
   the nib packages.
2. Replace the one residual sofa dependency — `session.ClearQCLedgerArbitrationState`
   in `applyReworkBaselineLocked` — with `NodeDomain.ResetLedgerState`. Implement the
   sofa adapter in `internal/actor/node/sofahooks` and the substrate no-op in
   `NoopNodeDomain`.
3. Export `NoopNodeHooks`/`NoopNodeDomain` as the zero-value defaults; keep nil Options
   falling back to them.
4. Replace the implementation files in `internal/actor/node` with a generated
   `alias_nib.go` facade: real type aliases, const/var re-exports and function-value
   forwards for all 154 exported declarations.
5. Add `nib/actor/node/noop_hooks_lifecycle_test.go`, a public-package test with a
   minimal Dapr `StateManager` plus slot/dispatcher/reminder fakes that exercises the
   full lifecycle without `SofaNodeHooks`.
6. Verify boundary, facade, focused suites and the repo-wide quality gate; record the
   evidence in `/.sofa/artifacts/summary.md`.

## Design Decisions

- **Type aliases, not copies**: preserves method sets, error identity and JSON shape for
  every existing caller while slice 191 still owns alias removal.
- **Domain seam for QC-ledger rewinding**: keeps duo-review-specific ledger semantics in
  `sofa`, not in the substrate. The default returns raw bytes, so an `r42` host with no
  ledger is a strict no-op.
- **Test location**: the lifecycle test lives in `nib/actor/node` (package `node_test`)
  and imports only nib packages, so it doubles as an import-boundary regression guard.
- **Device passthrough test**: moved into the nib package because it exercises the
  unexported `buildDaemonStartNodeRequest` allocation contract; it is rewritten to nib
  imports only.

## Verification

- `go test ./nib/actor/node ./internal/actor/node/... -count=1`
- `go list -deps ./nib/actor/node | rg 'sofa/(internal|cmd|tools)'` (empty)
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./scripts/check-go-quality.go`
