# Implementation Plan: GoReleaser release pipeline and built-in version surface

## Approach

1. Add a tiny `internal/version` package with `-ldflags -X` targets.
2. Wire Cobra's built-in version flag and a `version [--json]` subcommand.
3. Add `handleVersion` and extend `handleHealthz`; mount `/api/v1/version` on the public router.
4. Raise the two installer constants and pin them with a Tier 1 test.
5. Add `scripts/package-release-plugins.go` with pure helpers (`parsePlugins`, target validation,
   bundle ZIP writer) around the existing bundler commands so unit tests never need network access.
6. Check in GoReleaser v2 and release workflow YAML, then validate their structure with YAML tests.
7. Run focused tests first, then `go run ./scripts/check-go-quality.go`.

## Constitution Check

- **Spec-first**: artifacts exist before production code.
- **TDD**: each behavior has a failing test before implementation; test tasks precede code tasks.
- **Pure core**: version formatting and ZIP packaging helpers are deterministic and in-memory/
  filesystem-local; bundler subprocesses stay in the CLI script boundary.
- **Parity**: package, CLI, and HTTP read from the same `internal/version` source.
- **Surgical scope**: no Actor, scheduler, plugin protocol, or suspended Stage 7 code is touched.

## Risks and mitigations

- `-ldflags` injection only works for variables, not constants → use package-level variables.
- Cross-platform ZIP modes are lost when creator system is not Unix → set `zip.FileHeader.SetMode`
  for non-Windows target entries.
- Claude bundling cross-compiles only with a matching standalone interpreter → the release matrix
  runs each target on its native runner family.
