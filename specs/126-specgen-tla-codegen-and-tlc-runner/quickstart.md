# Quickstart: Slice 126

## 1. Prerequisites

```bash
# Java is only needed for the container image's payload; nothing local needs it.
./scripts/fetch-tla2tools.sh          # pins tools/tla/tla2tools.jar (v1.7.1, sha256 verified)
podman --version || docker --version  # one container runtime
```

`tools/tla/tla2tools.jar` is ignored by `tools/tla/.gitignore`; `proofs.lock.json` is **not** ignored
and must be committed.

## 2. Generate a model

```bash
go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/tlamin --tla-out /tmp/tla
# wrote /tmp/tla/SlotActor.tla
# wrote /tmp/tla/SlotActor.cfg
```

## 3. Run TLC over it

```bash
go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/tlamin --tla-out /tmp/tla --verify
# SlotActor: NEEDS_VERIFY (proofs.lock.json is missing)
# verify: 1 model(s) verified, 0 skipped
```

The first run has no ledger, so the model is always verified. Add `--update-lock` to stamp the result:

```bash
go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/tlamin --tla-out /tmp/tla --verify --update-lock
# updated /tmp/tla/proofs.lock.json
```

## 4. Incremental behaviour

```bash
# Nothing changed: zero containers, byte-identical ledger.
go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/tlamin --tla-out /tmp/tla --verify
# SlotActor: SKIP (proofs.lock.json fingerprint matched)
# verify: 0 model(s) verified, 1 skipped

# CI mode: refuse to continue when someone hand-edited a generated file.
printf '\\* tamper *\\\n' >> /tmp/tla/SlotActor.tla
go run ./cmd/sofa-spec-gen --spec internal/specgen/testdata/tlamin --tla-out /tmp/tla --verify --check-lock
# sofa-spec-gen: tlcrunner: <lock> mismatch detected:
#   model SlotActor: the on-disk artifacts are hand-edited (<disk> != regenerated <want>); …
# exit 1
```

## 5. One-shot gate

```bash
bash scripts/verify-tla.sh                  # CI mode: --check-lock per contracts/actors/*_spec.go
UPDATE_LOCK=1 bash scripts/verify-tla.sh    # local mode: stamp the ledger
FORCE=1 bash scripts/verify-tla.sh          # full re-verification
BASE_REF=origin/main bash scripts/verify-tla.sh
```

`bash scripts/verify-tla.sh` is the documented entry point: it works in every checkout regardless of
whether the file mode was preserved (see `summary.md` §5). The script fetches the jar when missing,
refuses to run without a container runtime, and finishes with the `//go:build formal` negative
controls.

## 6. Test commands

```bash
gofmt -l ./internal/specgen ./internal/tlcrunner ./cmd/sofa-spec-gen
go vet ./internal/specgen/... ./internal/tlcrunner/... ./cmd/sofa-spec-gen/...
go test -v ./internal/specgen/... ./internal/tlcrunner/... ./cmd/sofa-spec-gen/... -count=1
go test ./... -count=1                                  # stays container-free
go test -v -tags formal ./internal/specgen/... -count=1  # real TLC, needs jar + runtime
go run ./scripts/check-go-quality.go
```

## 7. Manual TLC without a container runtime

Useful when debugging a generated module on a host that has a JVM but no `podman`:

```bash
java -cp tools/tla/tla2tools.jar tlc2.TLC -config /tmp/tla/SlotActor.cfg -deadlock /tmp/tla/SlotActor.tla
```

Expected on the positive fixture: `2109 distinct states found`, `Model checking completed. No error
has been found.` and `Temporal properties were satisfied.`

## 8. Reading a failure

| TLC output | Meaning | Next step |
| :--- | :--- | :--- |
| `Invariant TypeOK is violated.` | a value escaped its bounded domain | check the `//tla:bound` / `//tla:model_set` declarations |
| `Invariant Inv_<Name> is violated.` | a spec invariant is unreachable under some trace | read the trace; the violating state names the action |
| `Temporal properties were violated.` | a liveness property is starved | look for a missing `s.WakeSelf` or a stage-0 precondition that cannot re-arm |
| `Unknown operator: …` | the module never declared the symbol | `VARIABLES` missing or a mis-snaked identifier |
| `cannot infer the domain of "x"` | a range loop variable was not registered as a loop domain | extend the range-domain collection in `gen_tla.go` |
