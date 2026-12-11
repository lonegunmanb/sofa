# Implementation Plan: Deterministic R1 Migration Start and Checkpoint Recovery

## Approach

- Add a narrow `git.MigrationStarter` boundary implemented by `CLIAdapter`. It fetches the source
  branch into the already prepared target workspace, computes the source-side changed paths, filters
  unauthorized paths, applies the filtered binary-safe patch to a temporary index with 3-way mode,
  rejects any unmerged entry, and creates `R1` with `git commit-tree` plus the existing
  `deterministicCommitEnv` derived from `SourceFinalSHA`.
- Add an epoch-scoped migration-start binding RPC/store method. `NodeActor` persists the bound SHA,
  the checkpoint-branch ledger entry, and the durable pending branch-registration row in one
  `saveStateLocked` call. Remote and standalone control planes expose the same operation.
- Add a runner migration helper after clean-`M1` preparation and previous-reference extraction. It
  reads an existing binding first, otherwise builds and binds a candidate. It resets the workspace
  to the bound SHA only after binding, and converts conflicts into clean-`M1` prompt context.
- Split checkpoint recovery into candidate verification plus same/cross-epoch branch fencing. Same
  epoch skips re-registration and requires the exact remote tip; cross epoch probes the new branch
  before registering it at `C1`.

## Files

- `internal/git/migration.go`, `internal/git/migration_test.go` — deterministic isolated merge and
  real local-bare-repo coverage.
- `internal/worker/runner/migration_start.go`, tests — runner binding/fallback prompt orchestration.
- `internal/worker/runner/types.go`, `worker_runner.go`, `arbitration.go` — optional control-plane
  interfaces and migration-aware recovery/approve_e2 base handling.
- `internal/checkpoint/manager.go`, tests — same/cross-epoch branch registration and exact tip fences.
- `internal/actor/node/actor.go`, `types.go`, `control_plane_client.go`, tests — atomic CAS binding
  and state projection.
- `internal/worker/runner/types.go` — standalone control-plane binding parity.

## TDD Order

1. Red: deterministic/conflict/empty-diff/unauthorized Git tests against a local bare repository.
2. Red: same-epoch exact-tip and cross-epoch new-branch probe tests in `internal/checkpoint`.
3. Red: atomic actor binding and first-writer-wins tests.
4. Red: runner priority, conflict-prompt, and unfetchable-bound-start tests.
5. Green: implement the Git migration boundary and runner orchestration.
6. Green: implement atomic binding across local/remote control planes.
7. Green: implement checkpoint recovery fences and migration-aware approval base handling.
8. Refactor, run targeted packages, then `go run ./scripts/check-go-quality.go`.

## Constitution Check

- Spec-first artifacts exist before production edits.
- Every acceptance scenario has a failing test authored before its implementation.
- No suspended Stage 7 Track A IM types, `wontonsched`, or unrelated slices are changed.
- Git and persistence semantics stay deterministic and epoch-fenced.
