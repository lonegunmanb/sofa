# Feature: Enable `gocritic` Linter (including `deferInLoop`)

## Goal

Enable the `gocritic` linter in the repository root `.golangci.yml`, including the
`deferInLoop` check on top of the default check set, and resolve every issue reported
by `golangci-lint run ./...` so the repository lints clean with zero findings.

## Requirements

1. `.golangci.yml` enables `gocritic` and configures
   `linters.settings.gocritic.enabled-checks: [deferInLoop]` in addition to default checks.
2. An exclusion rule in `.golangci.yml` excludes only `gocritic` `assignOp` under
   `contracts/actors/` (the TLA+ spec generator parses explicit `x = x + 1` assignments).
3. Fix all `gocritic` findings cleanly (no blanket `//nolint` suppression), including real
   defects: `deferInLoop`, `exitAfterDefer`, `appendAssign`, `dupBranchBody`, `offBy1`,
   `mapKey`, `ifElseChain`, `deprecatedComment`, `unlambda`.
4. Fix the remaining repository lint findings so `golangci-lint run ./...` exits 0 with
   zero issues.
5. Remove rule #6 ("Never `defer` cleanup inside a loop") from
   `.agents/skills/golang-safety/SKILL.md` since `gocritic` now enforces it statically;
   renumber rule #7 to #6 and update headings/descriptions.
6. Preserve `sofa-spec-gen` / `contracts/actors` behavior; keep generated TLA+/Go artifacts
   unchanged by avoiding semantic edits to restricted spec ASTs.

## Success Criteria

- `golangci-lint run ./...` reports `0 issues`.
- `go test ./... -count=1` passes.
- `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --check` and
  `--spec contracts/actors/publication_spec.go --check` pass.
- `go test ./internal/specgen/... ./contracts/...` passes.
