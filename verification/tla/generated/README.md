# Generated TLA+ models and proof ledger

Everything in this directory except this README and `proofs.lock.json` is **generated** by
`cmd/sofa-spec-gen` from the actor specs under `contracts/actors/`. Never hand-edit a `.tla` or `.cfg`
file here:

- the artifacts are regenerated on every `scripts/verify-tla.*` run, so an edit would be lost;
- an edit that survived would invalidate the formal proof, which is why `--check-lock` rejects a
  workspace artifact whose fingerprint no longer matches the regenerated model or the committed
  ledger (`the on-disk artifacts are hand-edited`).

## Populating this directory

```bash
bash scripts/fetch-tla2tools.sh             # pin tools/tla/tla2tools.jar (v1.7.1, sha256 verified)
UPDATE_LOCK=1 bash scripts/verify-tla.sh    # generate, verify with TLC, stamp proofs.lock.json
```

`bash scripts/verify-tla.sh` is the supported entry point; do not rely on the executable bit of the
checked-out files (see `summary.md` §5).

Models and the ledger are added by the slices that introduce `contracts/actors`: `127` (`Merge`),
`128` (`ProcessRegistry`) and `129` (`MergeRegistryCluster` compose protocol). Until then this
directory intentionally holds only this README and the empty placeholder, and `scripts/verify-tla.sh`
skips generation with `No actor specs under contracts/actors yet`.

## `proofs.lock.json`

`schema_version`, the pinned `tla2tools_sha256`, and one record per model (`kind`, `actors`,
`source_specs`, `tla_file`, `cfg_file`, `artifact_sha256`, `distinct_states`). Records are sorted by
model name and contain **no timestamps**, so an unchanged tree produces a byte-identical file and a
clean `git status`.

`artifact_sha256` is `sha256(normalizeLF(<Module>.tla) + "\n---CFG---\n" + normalizeLF(<Module>.cfg))`,
which makes a Windows `core.autocrlf` checkout and a Linux CI run agree.

**This file must be committed.** It is the only thing that lets CI skip a container run honestly: the
gate skips a model only when the regenerated fingerprint matches the committed record.
