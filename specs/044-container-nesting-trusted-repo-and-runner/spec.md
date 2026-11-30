# Feature Specification: `container_nesting` Trusted-Repo Dual-Directory Isolation, Work Image-Store Lifecycle & End-to-End Wiring (`044-container-nesting-trusted-repo-and-runner`)

**Feature Branch**: `044-container-nesting-trusted-repo-and-runner`
**Stage**: Stage 5 (`sandbox { container_nesting { ... } }`) — FINAL slice
**Depends on**: `042` (schema/defaults/validation/prompt — merged), `043` (sidecar engine + `VolumeManager` + `NestingStorageVolume` — merged)
**Blueprint**: `docs/stage5/044-container-nesting-trusted-repo-and-runner.md`

## 1. Purpose

When a node's Work or QC `sandbox` enables `container_nesting`, the Agent (and any privileged inner container it
launches through the Sidecar) can mutate the host-mounted `/workspace`, including its `.git` directory. The host
therefore MUST NOT trust `<workspace>/.git` for security verdicts, commits or publication. This slice introduces a
conditional **dual-directory isolation** inside `WorkerRunner`:

- a private host-only **`<execRoot>/trusted-repo`** that is seeded from the initial host checkout and is **never
  mounted into any container**;
- a full-history `--no-local --no-hardlinks` clone **`<execRoot>/work-workspace`** that is the only directory mounted
  as `/workspace` for Work (and shared with the Sidecar by `043`);
- a fresh per-round `--no-local --no-hardlinks` clone **`<execRoot>/qc-workspace-r<n>`** for each Gatekeeper/QC round;
- a node-level named image-store volume **`sofa-work-store-<shortID>`** reused by every Work rework round and removed
  exactly once when the node execution exits, while Gatekeeper/QC always run on a clean sidecar with no store volume.

When nesting is **inactive**, the existing single-directory `workspaceDir` path is preserved byte-for-byte: no extra
clone, no file sync, no volume, no behavior or ordering change.

Out of scope (owned by other slices, untouched): Sidecar engine internals / `BuildRunArgs` / socket+tmp volumes /
registry mirror / readiness probe (`043`), HCL schema/validation/plan persistence (`042`), prompt injection (`042`).

## 2. User / Operator Stories

### US1 — Deterministic tamper immunity for nesting-enabled nodes

As a security-conscious operator, when my node enables `container_nesting`, a privileged inner container may delete or
rewrite `work-workspace/.git`, but the checkpoint commit, the published `work_branch` SHA, and every
`writable_paths` verdict must be computed from a host-private `trusted-repo` that no container ever mounted. A
corrupted `work-workspace/.git` must be detected, discarded and rebuilt automatically; it must never corrupt,
silently reset, or bypass the trusted ledger.

### US2 — Full branch history inside nested containers

As a worker agent running `git -C /workspace log`, `git diff <base>..HEAD` or `go build -buildvcs=auto` inside a
nested container, I must see the real `BaseSHA..HEAD` commit chain in `/workspace`. A `--depth=1` snapshot is
unacceptable because it breaks history-aware builds and diffs. The clone must also be physically independent from the
trusted repo (`--no-local --no-hardlinks`) so tampering with the clone's pack files cannot reach the trusted objects.

### US3 — Unauthorized writes are rejected and rolled back on both directories

As a QC/security operator, a Work round that writes outside `writable_paths` (including through the sidecar) must be
rejected deterministically by `FindUnauthorizedPaths` running on `trusted-repo` after the worktree mirror, and both
`trusted-repo` and `work-workspace` must be rolled back to the last trusted commit before the node fails.

### US4 — QC / Gatekeeper never observe or contaminate the publishable state

As a QC operator, each Gatekeeper and read-only QC session must run against its own disposable
`qc-workspace-r<n>` clone that includes the uncommitted Work deltas, must never mount or write `trusted-repo`, and
must be deleted when the round ends. A QC write must not change the finally published commit SHA.

### US5 — Cross-round Work image-store reuse without leaking

As an operator, rework rounds 2..n of the same node execution must reuse one `sofa-work-store-<shortID>` image store
so base images are not re-pulled/re-built, while Gatekeeper and QC sidecars always start with an empty store. After
the node exits (success, failure, timeout, or interrupt) the named volume must be removed exactly once; no named
volume may leak.

### US6 — No regression for non-nesting nodes

As an operator with no `container_nesting`, I must observe exactly the pre-044 behavior: one `workspaceDir`, no
`CreateVolume`/`RemoveVolume`, no `trusted-repo`/`work-workspace`, no `CloneLocalIsolated`, and an empty
`NestingStorageVolume` on every launched request.

## 3. Deterministic Invariants (runtime-enforced, never prompt-based)

1. **Activation predicate.** Nesting-mode is active iff `workSandbox.ContainerNesting != nil ||
   qcSandbox.ContainerNesting != nil`. When false, no new code path runs.
2. **Trusted repo is un-mountable.** `trustedRepoDir` is only passed to `git.Adapter`/`checkpoint.Manager` methods as
   a host path. It is never assigned to `SessionMountLayout.HostWorkspaceDir`, `GatekeeperRunSpec.HostWorkspaceDir`,
   or any other container-facing launch structure.
3. **Security verdicts read trusted-repo only.** `StatusPaths`, `FindUnauthorizedPaths`(+`WithForbidden`),
   `CommitAllAndPush`, `PushCommit`, and checkpoint SHA reads are executed against `trustedRepoDir`. No verdict may
   consult `workWorkspaceDir/.git`.
4. **Full history + physical independence.** `CloneLocalIsolated` runs
   `git clone --no-local --no-hardlinks <file://url> <dst>` and NEVER `--depth=1`; `dst/.git/shallow` must not
   exist, and `dst/.git/objects` must be physically independent of the source.
5. **Worktree mirror contract.** `SyncWorktreeFiles(src, dst)` copies new/modified regular files with their
   permission (executable) bits, deletes files/directories present in `dst` but absent from `src`, skips the
   top-level `.git` and `.sofa` directories, and rejects any symlink whose resolved target escapes the source
   worktree.
6. **Unauthorized rollback.** On any unauthorized path detected on `trusted-repo`, both `trusted-repo` and
   `work-workspace` are restored to the last trusted commit. If `work-workspace/.git` is damaged, it is deleted and
   re-cloned from `trusted-repo`.
7. **Authorized fast-forward.** After a checkpoint commit on `trusted-repo`, `work-workspace` is advanced with
   `git fetch --no-tags <file://trustedRepo> HEAD` + `git reset --hard FETCH_HEAD` + `git clean -fd`. If any step
   fails, `work-workspace` is deleted and rebuilt with `CloneLocalIsolated`.
8. **QC isolation.** `qc-workspace-r<n>` is `CloneLocalIsolated(trustedRepoDir, ...)` plus
   `SyncWorktreeFiles(workWorkspaceDir, qcWorkspaceDir)`, is used for both `RunGatekeepers` and the read-only QC
   session, and is removed when the round ends.
9. **Volume boundary.** `CreateVolume` is called at most once per node execution and only when
   `workSandbox.ContainerNesting != nil`. Every Work attempt's `SessionLaunchRequest.NestingStorageVolume` equals
   that name. Every `GatekeeperRunSpec.NestingStorageVolume` and QC `SessionLaunchRequest.NestingStorageVolume` is
   `""`.
10. **Exactly-once removal.** A top-level `defer` calls `RemoveVolume` exactly once with the exact created name under
    `context.WithTimeout(context.Background(), 10*time.Second)`, on every exit path.
11. **No widened engine interface.** `sandboxruntime.Engine` is unchanged; the volume lifecycle uses a narrow
    optional `sandboxruntime.VolumeManager` type assertion and fails with a clear error when unsupported.
12. **No golden re-implementation.** No custom HCL decoding, DAG traversal, `for_each`/`depends_on`/`precondition`/
    `dynamic` handling is added.

## 4. Failure / Recovery Cases

| ID | Case | Required behavior |
| --- | --- | --- |
| F1 | Nested container deletes `work-workspace/.git` | Sync still mirrors the worktree; trusted-repo verdicts/commit succeed; fast-forward fails; `work-workspace` is deleted and re-cloned; node continues or fails only for the real reason. |
| F2 | Nested container rewrites `work-workspace/.git HEAD` to a fake commit | Identical to F1: trusted-repo is authoritative; the fake HEAD is never read for a verdict or publication. |
| F3 | Work writes outside `writable_paths` | `FindUnauthorizedPaths` on trusted-repo reports it; both dirs roll back; node fails with an unauthorized-paths error. |
| F4 | QC round writes into `qc-workspace-r<n>` | Trusted-repo unchanged; published SHA unchanged; the round clone is removed at round end. |
| F5 | Volume creation fails | Node fails with a clear engine/volume error; no removal is attempted for a volume that was never created. |
| F6 | Engine does not implement `VolumeManager` | Node fails with an explicit "does not support named volumes" error instead of silently ignoring the store. |
| F7 | Node fails / is timed out / interrupted after volume creation | The deferred removal still runs exactly once with a 10s timeout. |
| F8 | `CloneLocalIsolated` dest exists non-empty | Clear error; caller deletes and retries. |
| F9 | Symlink inside work-workspace points outside | `SyncWorktreeFiles` rejects with a clear escape error; trusted-repo is not polluted. |
| F10 | Nesting inactive | Legacy single-directory path, zero extra git/volume calls. |

## 5. Measurable Acceptance Criteria

- AC-1: `go test ./internal/worker/runner/ -count=1` passes, including every `Nesting`/`TrustedRepo`/`QCRound`/
  `FastForward`/`SessionLaunchRequest` test named in `tasks.md`.
- AC-2: In a nesting run, captured Work requests all carry the same non-empty `NestingStorageVolume`; captured QC
  requests and every `GatekeeperRunSpec.NestingStorageVolume` are `""`.
- AC-3: A failing nesting run still removes the created volume exactly once (asserted with a recording engine).
- AC-4: Deleting `work-workspace/.git` inside a Work turn leaves the trusted repo HEAD and file contents unchanged,
  and the rebuilt `work-workspace` has a working `.git` with clean status.
- AC-5: `CloneLocalIsolated` output has no `.git/shallow`, preserves `BaseSHA..HEAD`, and mutating a pack in the clone
  leaves the source repository byte-identical.
- AC-6: `SyncWorktreeFiles` mirrors additions/modifications/deletions and rejects an escaping symlink.
- AC-7: Nesting-disabled runs call neither `CreateVolume` nor `CloneLocalIsolated` and launch with an empty volume.
- AC-8: `gofmt -l .`, `go vet ./...`, `go vet -tags integration ./...`, `go test ./... -count=1` all pass.
- AC-9: The Tier 2 end-to-end nesting test compiles and vets; it runs when `podman` is present and otherwise SKIPs with
  an explicit reason.

## 6. Key Entities / Data Model

- `trustedRepoDir` — host-private git working tree; the only commit/verdict authority.
- `workWorkspaceDir` — full-history clone mounted at `/workspace` for Work (and into the Sidecar).
- `qcWorkspaceDir` — per-round disposable clone mounted read-only for Gatekeeper/QC.
- `NestingStorageVolume` — node-level named volume (`sofa-work-store-<shortID>`) owned by `WorkerRunner.Run`.
- `nestingWorkspace` — internal helper owning sync/verify/rollback/refresh/QC-clone operations for one node
  execution, plus the `git.Adapter` wrapper that routes verdicts to `trustedRepoDir`.