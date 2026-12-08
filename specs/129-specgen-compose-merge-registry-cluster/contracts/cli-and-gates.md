# Contract — `sofa-spec-gen --compose` CLI

## 1. Flags

| Flag | Repeatable | Meaning |
| :--- | :---: | :--- |
| `--spec <file>` | yes | an actor spec (file or directory). Rejected for a `//sofa:compose` file. |
| `--compose <file>` | yes | a cluster declaration. One generated model per declaration. |
| `--check` | — | parse + `[SPEC001]`–`[SPEC007]` only; writes nothing. |
| `--go-out <dir>` | — | write `*.gen.go`. **Rejected together with `--compose`** (a cluster has no Go backend). |
| `--tla-out <dir>` | — | write `<Module>.tla`/`.cfg`. Accepts actor specs and clusters in the same invocation (one shared ledger). |
| `--verify` | — | run the containerised TLC gate over the generated models. |
| `--check-lock` | — | fail when on-disk artefacts drifted from `proofs.lock.json`. |
| `--update-lock` | — | refresh `proofs.lock.json` after a passing run. |
| `--base-ref <ref>` | — | baseline ledger for the incremental diff (`origin/main`). |
| `--force` | — | re-verify every model. |

## 2. Discovery

- With neither `--spec` nor `--compose`: if `--verify` is set, the CLI discovers
  `contracts/actors/*_spec.go` and `contracts/actors/*_compose.go` in sorted order, so
  `go run ./cmd/sofa-spec-gen --verify --check-lock` (blueprint §4 gate 5) works verbatim.
- Without `--verify` a bare invocation still fails with `--spec is required`, because generation always
  needs an explicit target directory.

## 3. Output rules

- The summary prints one line per file: `<Model>: <path> OK (<n> action(s), <n> ctrl field(s),
  <n> Domain method(s), <n> Effects method(s))` for actor specs and
  `<Cluster>: <path> OK (<n> wire(s), <n> outbox route(s), <n> reply domain(s), <n> participant(s))` for
  clusters.
- A `//sofa:compose_only` spec is skipped by the Go backend and by the per-actor TLA+ backend; it exists
  purely to be composed.
- A cluster model is handed to the verifier with `Kind: "compose"`, `Actors` = the participant
  `//sofa:actor type=` values, `SourceSpecs` = the declaration plus every participant spec, and
  `GoFiles` = the participants' generated `*.gen.go` paths (so a Go-only change to a participant still
  selects the cluster).
- Exit codes: `0` success, `1` findings or verification failure, `2` flag misuse.

## 4. Ledger rules

- `proofs.lock.json` is a **single** shared ledger keyed by model name; every default entry point passes
  all models in one invocation so unrelated records are never reported as stale.
- A record carries `kind`, `actors`, `source_specs`, `tla_file`, `cfg_file`, `artifact_sha256`,
  `distinct_states` and no timestamp, so repeated runs are byte-identical.
- `distinct_states <= 0` means "not yet proven": the fingerprint gate still applies, and TLC re-verifies
  the model on every run until a real run stamps a positive count.
- `--check-lock` fails on a hand-edited `.tla`/`.cfg` before any container starts.

## 5. Script and CI entry points

```bash
bash scripts/verify-tla.sh                              # check-lock, incremental
bash scripts/verify-tla.sh --ci --base-ref origin/main   # what CI runs
bash scripts/verify-tla.sh --update-lock                 # stamp after a real TLC run
bash scripts/verify-tla.sh --force                       # re-verify everything
```

Both scripts pass `--spec contracts/actors/*_spec.go` and `--compose contracts/actors/*_compose.go`,
fetch the pinned jar when missing, fail loudly when no container runtime exists, and finish with
`go test -tags formal ./internal/specgen/... -run TestFormal`.

`.github/workflows/formal-actor-specs.yml` runs, on a `fetch-depth: 0` checkout and for every path that
can alter a verified artefact:

1. `go run ./cmd/hookspurity ./internal/actor/...`
2. `bash scripts/fetch-tla2tools.sh`
3. `go run ./cmd/sofa-spec-gen --spec … --compose … --verify --tla-out verification/tla/generated
   --check-lock --base-ref origin/<base>`
4. `go test -tags formal ./internal/specgen/... -run TestFormal -count=1 -v`
