# Implementation Plan: [NIB002] HCL/DAG-Agnostic Boundary Gate (Slice 201)

## Technical Approach

The change is confined to the static boundary analyzer and its tests, plus the architecture snapshot
assertion and one test-only import cleanup required to make `nib/` genuinely `[NIB002]` clean.

### Analyzer design

- Keep `msgNIB001`, `forbiddenRoots` and `isForbiddenImport` untouched.
- Add `msgNIB002` verbatim from design doc Section 2.3.
- Add `hclDAGRoots = {github.com/lonegunmanb/golden, github.com/hashicorp/hcl,
  github.com/zclconf/go-cty}` and an `isHCLDAGImport` predicate that matches the root itself or a
  `root + "/"` suffix only (no substring matching).
- Refactor the per-import loop into a small `reportImport` helper so `run` stays well below the
  `funlen <= 80` / `gocognit <= 30` gates and naturally reports both rules independently when a
  file imports both forbidden families.
- Test files are already covered because the analyzer inspects `pass.Files` and
  `isTargetNibPkg` normalizes external `_test` package paths.

### Test design (Red -> Green)

- Table-driven negative cases cover: direct `golden`, direct `hcl/v2`, `go-cty/cty`,
  `go-cty/cty/json`, root `nib_test` package and a combined `[NIB001]` + `[NIB002]` import file.
- Positive cases cover: stdlib (`encoding/json`), sibling `nib/...`, `nib/internal/...`,
  third-party non-HCL (`github.com/dapr/go-sdk/actor`), and the prefix-boundary guard
  (`github.com/hashicorp/hclog`).
- Add `tools/linters/nibboundary/testdata/src/.../*.go.txt` fixtures read by the test to prove
  gate behavior on realistic file contents without letting fixture imports enter the build.

### Architecture snapshot

- Extend `trackedTargets` with `{label: "git", prefix: "github.com/go-git/go-git"}` and split the
  external targets into `externalCouplingTargets`.
- Add a direct-import assertion for `[NIB002]` targets and keep the transitive `Targets` emptiness
  assertion for `[NIB001]` + `[NIB002]` + Git.
- Regenerate `tests/arch/testdata/nib_dependency_snapshot.json` with the `-update` flag.

### Test-only import cleanup

- `nib/harness/runtime/bridge_test.go` currently uses `ctyjson.Marshal(cty.ObjectVal(...))` only to
  produce an options JSON object. Replace it with `json.Marshal(map[string]int{"max_steps": 12})`
  and drop the two `go-cty` imports. No production behavior changes.

## Constitution Check

- Principle I (Spec-First): this spec/plan/tasks triad exists before code changes.
- Principle II (TDD): `[NIB002]` tests are written and observed failing before the analyzer rule is
  added.
- Principle III (Pure core): analyzer logic is deterministic and unit-tested without external
  dependencies.
- Principle IV (Runtime enforcement): the boundary is enforced by a static analysis gate, not by
  prose or conventions.
- Principle VI (Surgical scope): one static gate, its tests, and the minimum cleanup to make `nib/`
  pass it.

## Verification Plan

1. `go test ./tools/linters/nibboundary/...`
2. `go run ./cmd/nibboundary ./nib/...`
3. `go test ./tests/arch -run 'TestNib' -count=1`
4. `go run ./scripts/check-go-quality.go`

## Complexity Tracking

No violations. The analyzer helper functions remain small and linear; no `//nolint` is added.

## QC Rework (round 1)

QC-001 exposed that `[NIB002]` only reasons over Go imports while `nib/session/previous_epoch_tools.go`
spawned the `git` executable (`runPreviousGit` at line 318) for changed files, file contents and
diffs. The frozen tree therefore failed Slice 201's zero-Git criterion even though the analyzer was
green.

- Keep `[NIB002]` scoped to `golden`, `hashicorp/hcl` and `zclconf/go-cty`; do not widen the analyzer.
- Reduce `nib/session/previous_epoch.go` to the pure `PreviousEpochReference` DTO and tool-name
  constants (no `os/exec`, no filesystem or Git access).
- Move the concrete handlers into `internal/session/previous_epoch_tools.go` and contribute them via
  the existing `nibsession.WorkProtocolExtension` point (`sofaPreviousEpochWorkProtocolExtension`).
  `PreviousEpochProtocolTools` stays exported from `internal/session`, so the existing behavioral
  tests run unchanged.
- Add `nib/session/git_free_guard_test.go`, a nib-side guard that parses every production file in
  the package and fails on an `os/exec` import or a literal `"git"` command.
- Add an extension wiring test so a Work session with a valid reference still mounts all four tools.
- QC-002: split the arch targets into `nib002Targets` (three analyzer roots) and a separate
  `gitCouplingTarget`, reporting Git findings as Stage C architecture violations.
