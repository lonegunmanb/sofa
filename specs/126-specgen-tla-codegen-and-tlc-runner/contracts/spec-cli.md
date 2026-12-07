# Contract: `sofa-spec-gen` CLI surface (slice 126 additions)

## Flags

| Flag | Type | Meaning |
| :--- | :--- | :--- |
| `--spec <path>` | repeatable string | spec file or spec directory, one per actor; the invocation resolves the **complete** model set up front |
| `--check` | bool | validate only; never writes `.tla`, `.cfg`, `*.gen.go` or a ledger |
| `--go-out <dir>` | string | write `*.gen.go` into `<dir>`; requires a single `--spec` because one directory holds one package |
| `--tla-out <dir>` | string | write `<Module>.tla` / `<Module>.cfg` into `<dir>` (default `verification/tla/generated`); a directory outside the repository is allowed and its artifacts are recorded in `proofs.lock.json` as absolute paths |
| `--verify` | bool | run the containerised TLC gate over every generated model |
| `--update-lock` | bool | merge freshly verified records into `<tla-out>/proofs.lock.json` |
| `--check-lock` | bool | fail when a workspace artifact drifted from the ledger or was hand-edited |
| `--base-ref <ref>` | string | diff against `<ref>` (`git diff --name-only <ref>...HEAD`, baseline ledger via `git show`) |
| `--force` | bool | verify every model regardless of the ledger |
| `--compose` | bool | **reserved for slice 129**; fails closed on presence |
| `--tla-out=` | — | usage error: `--tla-out requires a non-empty directory` |
| `--go-out` with two `--spec` | — | usage error: `--go-out requires a single --spec` |

## Generated Go in the default gate

`--verify` never needs `--go-out` to police generated Go. For every `--spec` it renders the Go
backend in memory, resolves that actor's production package by the *generated file names* under
`internal/actor/*`, and compares the result before anything is written:

- zero candidate packages (the actor has no shipped `*.gen.go` yet) — the comparison is skipped, so
  an actor may adopt codegen later without breaking the gate;
- exactly one candidate — the package is gated: a missing or hand-edited `*.gen.go` is drift;
- more than one candidate, or a directory whose base name disagrees with `ir.Package` — an error, so
  the gate never guesses which package owns an actor.

`--go-out` remains the explicit single-package escape hatch and keeps the lenient "only compare files
that exist" semantics. Changing a `*.gen.go` file also selects its model through
`tlcrunner.AffectedModelNames`, so `--base-ref` CI runs re-verify the affected model only.

## Exit codes

| Code | Meaning |
| :--- | :--- |
| `0` | spec valid and every requested backend succeeded |
| `1` | spec finding (`[SPEC001]`–`[SPEC007]`), generation error, TLC failure or drift |
| `2` | usage error (missing `--spec`, empty `--tla-out`, ledger flags without `--verify`, `--compose`) |

## Combinations

| Invocation | Effect |
| :--- | :--- |
| `--spec X --check` | parse + validate only; nothing written |
| `--spec X --tla-out D` | write `D/<Module>.tla` and `D/<Module>.cfg` |
| `--spec X --verify` | write the default output dir, then run TLC for that model |
| `--spec X --verify --update-lock` | as above, then stamp `D/proofs.lock.json` |
| `--spec X --verify --check-lock` | pre-write drift gate, then verify/refresh fingerprints |
| `--spec X --verify --check-lock --base-ref origin/main` | CI mode: changed-path contagion + baseline ledger |
| `--spec X --verify --update-lock --go-out D` | also rejects a hand-edited `*.gen.go` first (via `--check-lock`) |

## Ordering guarantee

For `--check-lock`, the drift gate runs **before** any file is written:

1. parse + validate every `--spec`;
2. generate the bytes in memory for both backends (Go and TLA+);
3. compare the generated Go against the actor's production package and run
   `tlcrunner.CheckDiskDrift` over the models currently on disk;
4. only then write `<Module>.tla` / `<Module>.cfg` and run TLC.

Regenerating first would erase the evidence of a hand edit, which is precisely the bypass the gate
exists to stop.

## Ledger merge

`--update-lock` starts from the parsed ledger, overwrites only the records of models that actually ran
TLC in this invocation, and writes the result atomically (temp file + rename inside the target
directory). A model skipped by the fingerprint cache therefore keeps its committed
`artifact_sha256`/`distinct_states`, so an unchanged tree leaves `proofs.lock.json` byte-identical.

## One invocation per repository, not per actor

`proofs.lock.json` is a *shared* ledger, so every default entry point (`scripts/verify-tla.sh` /
`.ps1`) hands **all** `contracts/actors/*_spec.go` paths to a single invocation:

```
sofa-spec-gen --spec A --spec B --spec C --tla-out <dir> --verify --check-lock [--base-ref <ref>]
```

Splitting that into one process per actor would hand a one-model slice to the drift check, and the
complete-set stale sweep would then report every other actor's record as `no longer generated` —
turning a perfectly valid ledger into a hard failure. Per-model comparison (`CheckModelDrift`) and
the complete-set sweep (`CheckNoStaleRecords`) are separate operations for exactly this reason.
