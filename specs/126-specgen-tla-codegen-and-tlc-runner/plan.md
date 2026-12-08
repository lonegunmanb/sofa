# Plan: Slice 126 — TLA+ backend + containerised TLC gate

**Feature**: `specs/126-specgen-tla-codegen-and-tlc-runner/`
**Blueprint**: `docs/stage9/126-specgen-tla-codegen-and-tlc-runner.md`

## 1. Execution order (strict Red → Green → Refactor)

| Step | Work | Verification |
| :--- | :--- | :--- |
| 1 | Extend the IR with the metadata the model needs (`StructIR`, `RPCBindingIR.Reminder`) | `go build ./internal/specgen/` |
| 2 | Author the rich fixture `testdata/tlaactor` and the minimal `testdata/tlamin` (+ two negative controls) | `go run ./cmd/sofa-spec-gen --spec <fixture> --check` |
| 3 | **Red**: write `gen_tla_test.go` (6 tests, `package specgen_test`) | `undefined: specgen.GenerateTLA` |
| 4 | **Green**: implement `gen_tla.go` | `go test ./internal/specgen -run TestGenTLA` |
| 5 | Validate the generated module against **real** `tlc2.TLC` and fix every modelling error (see `research.md`) | `java -cp tla2tools.jar tlc2.TLC -config X.cfg -deadlock X.tla` |
| 6 | **Red**: write `smart_test.go` (5 tests) | `undefined: tlcrunner.*` |
| 7 | **Green**: implement `runner.go` + `smart.go` | `go test ./internal/tlcrunner` |
| 8 | **Red**: write `formal_negative_control_test.go` behind `//go:build formal` | `go vet -tags formal` |
| 9 | **Green**: the fixtures already exist; wire them through the real runner | `go test -tags formal ./internal/specgen -run TestFormal` |
| 10 | **Red**: CLI tests for `--tla-out`, `--verify`, ledger flags, the sign-extended drift gate | `undefined: checkGeneratedFileDrift` |
| 11 | **Green**: `tla.go` + `main.go` wiring | `go test ./cmd/sofa-spec-gen` |
| 12 | Scripts + `.gitignore` for the pinned jar | `bash -n`, `bash scripts/verify-tla.sh` |
| 13 | Full quality gate | `go run ./scripts/check-go-quality.go` |

## 2. File-level design

### 2.1 `internal/specgen/gen_tla.go`

Rendering is a sequence of independent string builders, one per construct, assembled by
`renderModule`:

```
GenerateTLA(ir)
 ├── resolveModuleName(ir)                  // ir.Name, else ir.ActorType
 ├── newTLAScope(ir)                        // model sets, bounds, clamps, record sets
 ├── renderPrelude(scope)                   // MODULE, EXTENDS, sets, Max*, Clamp*
 ├── renderRecordSets(scope)                // LeaseSet / MessageSet / ReminderSet / ProbeSet
 ├── renderVariables(scope)                 // VARIABLES … then vars == <<…>>
 ├── renderStateSet + renderTypeOK + renderInit
 ├── renderCanonicalize(scope)              // zero-ABA operator (FR-010)
 ├── renderRecursiveEmitters(scope)         // EmittedFor_<Method>(_, _) (FR-008)
 ├── for each action: renderAction(scope, action)
 │    ├── plain action        → body conjunction from guard + stage effects
 │    ├── single-flight       → Stage0_<M> + <M>_Resume (single WAIT_1 cut point)
 │    └── reminder-driven     → \E rem \in {r \in reminders : r.name = "<name>"} :
 ├── renderChannelActions(scope)            // PublishHeadOutbox / SettleNetworkMsg / RetryHeadOutbox
 ├── renderNext(scope)                      // \/ … \/ \E m \in network : SettleNetworkMsg(m)
 ├── renderSpec(scope)                      // Spec == Init /\ [][Next]_vars /\ WF_vars(…)
 └── renderInvariants + renderProperties    // + the matching .cfg
```

Key helpers (all pure):

- `tlaSnake(name)` — acronym-aware snake case (`ticketID` → `ticket_id`); the naive
  rune-per-uppercase version produced `ticket_i_d` and broke every slot reference.
- `tlaSortedKeys` — the only map iteration order used while rendering, so output is deterministic.
- `containerOpArgs(stage StageIR)` — strips the receiver from a `map_set`/`seq_*` call, because
  `StageIR.Values[0]` holds the whole call including `&ctrl.<Field>`.
- `ctrlFieldOf(expr)` — receiver-agnostic unwrap of `&ctrl.<Field>`; an earlier version compared the
  selector receiver against `CtrlType` (a *type* name) and therefore never matched.
- `binderFor(method)` — joins reminder binders with `" :\n     "` so nested `\E` quantifiers stay
  parseable.

### 2.2 `internal/tlcrunner/runner.go`

- `FindRepoRoot` / `FindRepoRootFrom` — walk up to `go.mod`, `filepath.Abs`.
- `DetectRuntime(look func(string)(string,error))` — `podman`, then `docker`.
- `Runner{RepoRoot, Image, Runtime, Cmd}` + `CommandRunner` seam (`OSRunner` in production, a fake in
  tests) so the container command line is asserted without a container.
- `Verify(ctx, model)` returns `Result{ExitCode, DistinctStates, Stdout, Stderr, Duration}`;
  `parseDistinctStates` reads TLC's `N distinct states found` line.
- `FileSHA256` — streams the 2.2 MB jar.

### 2.3 `internal/tlcrunner/smart.go`

- `ModelArtifact` + `Fingerprint()`; `ComputeModelArtifactSHA256` (FR-016).
- `Lock` / `LockModel` / `ParseLock` / `Marshal` / `LoadLock` / `SaveLock` (FR-017, FR-021).
- `SelectAffectedModels` / `Decision` / `affectedModelNames` — the contagion algorithm (FR-018) with
  the documented reason precedence (FR-019).
- `CheckDrift` (regenerated vs ledger), `CheckDiskDrift` (workspace vs regenerated, FR-020).
- `SmartRunner.Execute` — prints one line per model, runs only `NEEDS_VERIFY` ones, fails on a
  non-zero exit code, `Verifier` seam for the fake TLC.

### 2.4 CLI

`main.go` owns flag parsing only; `tla.go` owns the backend:

```
run()
 ├── parse flags, reject --tla-out= and ledger flags without --verify
 ├── specgen.Check
 ├── writeGoBackend(..., checkLock)   // + checkGeneratedFileDrift when --check-lock
 └── writeTLABackend(ir, spec, opts, check, stdout)
      ├── generate bytes
      ├── if --check-lock: CheckDiskDrift BEFORE writing   ← anti-forgery ordering
      ├── write <Module>.tla / <Module>.cfg
      └── if --verify: verifyModels()
            ├── LoadLock, optional CheckDrift, optional --base-ref diff/baseline
            ├── SmartRunner.Execute
            └── if --update-lock: merge freshly verified records, SaveLock
```

The drift gate **must** precede the write: regenerating first destroys the evidence, which is exactly
the defect the first implementation had (`--check-lock` reported a match against a tampered file).

## 3. Decisions

| Decision | Rationale |
| :--- | :--- |
| One cut point (`WAIT_1`) per single-flight action | Multi-cut-point chains multiply the state space and make `WF_vars` conjuncts vacuous; the single cut point still models the `turnMu` release/reload semantics faithfully. |
| Stage 0 consumes the retry reminder / wake bit | A stale reminder otherwise keeps stage 0 permanently enabled and masks the liveness violation the negative control must catch. |
| Model sets and bounds come from `//tla:model_set` / `//tla:bound` | TLC needs finite domains; the tags already exist for slice 124/125 and keep bounds out of production Go (FR-012 of slice 125). |
| A string-keyed map without a model set is a hard generation error | Guessing a domain would silently weaken the proof; the slice-125 `valid` fixture therefore legitimately cannot be modelled and the CLI tests use the TLA-capable fixture. |
| `--base-ref` passes `ChangedPaths` + `BaselineLock` into `SelectOptions` | Keeps git out of `internal/tlcrunner`; only the CLI shells out to `git diff` / `git show`. |
| `verification/tla/generated` ships empty in this slice | Design §2 line 50 assigns the committed `Merge*.tla` / `ProcessRegistry*.tla` / `MergeRegistryCluster*.tla` and the populated `proofs.lock.json` to slices 127–129, which add `contracts/actors`. |
| `tools/tla/.gitignore` instead of editing the root `.gitignore` | The root `.gitignore` is outside the writable path allowlist; a directory-scoped ignore has the same effect and is more local. |

## 4. Risks and mitigations

| Risk | Mitigation |
| :--- | :--- |
| TLA+ syntax errors only surface at TLC time | Every modelling rule was validated against real `tlc2.TLC` 2.16 during development, and regression coverage lives in the `//go:build formal` tests. |
| The formal gate silently skipping in CI | `runFormal` skips only when the jar or a runtime is missing, and `scripts/verify-tla.sh` fetches the jar and fails loudly when no runtime exists. |
| Container absence in `go test ./...` | All container work is behind `//go:build formal`; the default suite only ever exercises the fake `CommandRunner`. |
| Ledger churn | Fingerprints are LF-normalised, models are name-sorted, no timestamps are recorded, and `--update-lock` merges skipped records, so an unchanged tree produces a byte-identical file (verified: `cmp` clean). |
