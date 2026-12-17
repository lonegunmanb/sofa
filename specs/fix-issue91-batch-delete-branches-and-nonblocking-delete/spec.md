# Feature Specification: Batch Remote Branch Deletion and Non-Blocking Run Delete

**Feature Branch**: `fix-issue91-batch-delete-branches-and-nonblocking-delete`  
**Issue**: GitHub Issue #91  
**Status**: Implemented  
**Input**: `fix(run): batch remote branch deletion and avoid holding RunActor turn lock during DeleteRun`

## User Scenarios & Testing

### User Story 1 - Fast, bounded remote branch cleanup (Priority: P1)

An operator deletes a run whose ledger contains many managed intermediate branches in one or more repositories. The cleanup groups branches by repository, discovers existing remote heads once per repository, and deletes up to 50 refs in one push per chunk instead of one SSH push per branch. Every remote call is bounded by a per-batch timeout so a hung SSH process cannot wedge deletion forever.

**Why this priority**: Large runs can accumulate dozens of branches. Serial single-ref pushes turn deletion into minutes of SSH round trips and can permanently hold the delete-in-flight fence.

**Independent Test**: Unit-test the Git adapter's command shape and timeout behavior with a fake Git runner; verify one `ls-remote --heads` and chunked multi-refspec `push` invocations for 49, 50, and 51 refs.

**Acceptance Scenarios**:

1. **Given** 49 existing branches in one repository, **When** batch deletion runs, **Then** one `git ls-remote --heads` and one `git push` containing 49 deletion refspecs are issued.
2. **Given** 51 existing branches in one repository, **When** batch deletion runs, **Then** the branches are deleted in two pushes of at most 50 refspecs.
3. **Given** branches that no longer exist on the remote, **When** batch deletion runs, **Then** those refs are treated as already deleted, are not included in push refspecs, and are reported as completed so callers can prune them.
4. **Given** a remote call that hangs and a Git transport child that inherits stdout/stderr pipes outlives its parent, **When** the configured per-batch timeout elapses, **Then** the process tree is terminated or its inherited pipes are drained, the call returns a timeout error within the bounded window, and the RunActor's delete-in-flight fence is released.

### User Story 2 - RunActor returns immediately on default delete (Priority: P1)

An operator calls `DELETE /api/v1/runs/{id}` or `sofa delete <run_id>`. By default the server uses the non-blocking `NoWait=true` path: the RunActor durably marks the run `DELETING`, arms the delete reminder, and returns without holding the actor turn across slow Git or S3 cleanup. The CLI requests the async path and, unless `--no-wait` is supplied, polls the run until it reaches `DELETED` (or the command is cancelled/fails).

**Why this priority**: Sync deletion holds the Dapr actor turn lock during external cleanup, making the RunActor unresponsive and causing client timeouts during large branch cleanup.

**Independent Test**: REST tests assert an omitted `no_wait` query forwards `true` and explicit `no_wait=false` still selects sync; CLI tests assert default sends `no_wait=true` and polls, while `--no-wait` returns after the `DELETING` acknowledgement.

**Acceptance Scenarios**:

1. **Given** a request `DELETE /api/v1/runs/{id}` with no query, **When** handled, **Then** the backend receives `noWait=true` and returns the `DELETING` acknowledgement immediately.
2. **Given** `DELETE /api/v1/runs/{id}?no_wait=false`, **When** handled, **Then** the backend receives `noWait=false` for explicit synchronous compatibility.
3. **Given** `sofa delete <run_id> --no-wait`, **When** run, **Then** it sends `no_wait=true` and exits after printing the `DELETING` acknowledgement without polling.
4. **Given** `sofa delete <run_id>` without `--no-wait`, **When** the server acknowledges `DELETING`, **Then** the CLI polls the run state and reports the terminal `DELETED` result.

### User Story 3 - Partial cleanup failure resumes incrementally (Priority: P2)

During multi-repository or multi-chunk deletion, some branches are deleted before a later batch fails. The RunActor prunes the successfully deleted branch entries from the persisted `st.Ledger` before returning the conflict response, so the durable delete reminder retries only the remaining entries. Progress persistence is independent of caller cancellation: confirmed deletions are loaded, pruned and saved under a fresh bounded context derived from `context.WithoutCancel`, so a canceled synchronous `DeleteRun` still keeps completed refs and a restart retries only unfinished ones.

**Why this priority**: Without pruning, retries re-probe and re-push every already completed branch, amplifying remote load and increasing the chance of repeated failures.

**Independent Test**: Inject a batch or single-branch failure after an earlier success, assert the persisted ledger no longer contains successful entries, and assert a retry only targets the remaining branch.

**Acceptance Scenarios**:

1. **Given** branches A and B are deleted and branch C fails, **When** cleanup returns a partial failure, **Then** A and B are absent from persisted `st.Ledger.Entries` while C remains.
2. **Given** a delete reminder retries after a partial failure, **When** cleanup runs again, **Then** only C is sent for deletion and the run reaches `DELETED`.
3. **Given** all branches were already absent remotely, **When** cleanup runs, **Then** it succeeds without issuing a push and the run reaches `DELETED`.
4. **Given** one multi-ref `git push` deletes branch A and rejects branch B, **When** the push exits non-zero, **Then** a targeted `ls-remote --heads` for the chunk's exact refs is authoritative and only refs it confirms absent are pruned; if the check is unavailable, only strictly parsed `git push --porcelain` deletion records count, and hook diagnostics or rejection records are ignored.
5. **Given** a NodeActor still reports a previously deleted branch on a reminder retry, **When** cleanup is replanned, **Then** the completed deletion is preserved and that branch is not submitted again.
6. **Given** a delete reminder fires while remote cleanup is blocked, **When** the reminder starts the retry, **Then** the reminder callback returns without holding the actor turn across Git/S3 I/O while the in-flight fence prevents concurrent cleanups.
7. **Given** a caller cancels a synchronous `DeleteRun` after Git confirmed one branch deleted, **When** cleanup returns, **Then** the confirmed deletion is still pruned from persisted `st.Ledger` and tombstoned, and a restarted retry submits only unfinished branches.

### Edge Cases

- Duplicate branch targets in the same repository are de-duplicated before chunking.
- Multiple repositories receive independent auth resolution and independent batch timeouts.
- A Git adapter that does not implement the optional batch interface falls back to per-branch deletion while still pruning each completed branch and bounding each call by the batch timeout.
- Explicit `no_wait=false` on REST and an already-`DELETED` run remain idempotent.
- CLI polling ends safely on command cancellation or an HTTP error and surfaces the failure.

## Requirements

### Functional Requirements

- **FR-001**: The Git CLI adapter MUST expose a batch remote-branch deletion capability that validates repo/branch inputs, verifies ledger deletability when a ledger is configured, performs one `ls-remote --heads` prefilter per repository, and deletes existing refs in chunks of at most 50 per push.
- **FR-002**: Batch deletion MUST treat absent remote refs as idempotent success and return the set of branches confirmed deleted (including already-absent refs).
- **FR-003**: Every remote prefilter and push MUST execute under a bounded timeout; a timeout MUST terminate the Git child process tree or drain inherited pipes so a surviving transport child cannot extend the batch beyond its deadline.
- **FR-004**: On a partial batch failure, the adapter MUST return branches confirmed deleted before the failure together with the error. When a multi-ref push fails, the adapter MUST use a successful targeted `ls-remote --heads` check for the chunk's exact refs as authoritative (keeping any ref it still lists out of the confirmed set) and fall back only to strictly parsed Git deletion status records (`git push --porcelain` stdout records or exact `- [deleted] <ref>` default-status lines) when the probe is unavailable; hook diagnostics and rejection records MUST be ignored.
- **FR-005**: `RunActor.deleteCleanupBranches` MUST group cleanup targets by `RepoURL`, resolve auth once per repository, use the batch capability when available, and retain a bounded per-branch fallback for adapters without it.
- **FR-006**: After each repository/batch success and before returning any partial failure, `RunActor` MUST prune confirmed-deleted branches from persisted `st.Ledger` atomically under the actor mutex. The load/prune/save transaction MUST use a fresh bounded context derived from `context.WithoutCancel(ctx)` so caller cancellation cannot discard confirmed progress.
- **FR-007**: `DELETE /api/v1/runs/{run_id}` MUST default to `no_wait=true`; an explicit boolean query value MUST override the default.
- **FR-008**: `sofa delete <run_id>` MUST request `no_wait=true`; unless `--no-wait` is passed it MUST poll the run until `DELETED` and print the terminal result. `--no-wait` MUST return immediately after the acknowledgement.
- **FR-009**: Partial failures MUST surface as conflicts while preserving already-pruned ledger progress for durable reminder retries.
- **FR-010**: Confirmed deletions MUST be persisted as tombstones so reminder retries ignore stale NodeActor branch snapshots that still advertise already-deleted refs.
- **FR-011**: Delete reminder retries MUST launch cleanup without holding the reminder actor turn across external Git/S3 I/O, retaining the durable retry registration and `deleteInFlight` fence.

## Success Criteria

- Batch Git deletion unit tests prove chunking, idempotent already-deleted refs, per-ref partial push progress, child-process timeout enforcement, authoritative exact-ref probing, and strict porcelain fallback that ignores misleading hook diagnostics and rejections.
- RunActor unit tests prove ledger pruning on partial failure, cancellation-resistant progress persistence, stale-node-snapshot suppression, non-blocking reminder retry, and successful retry of only remaining branches.
- REST and CLI tests prove the default non-blocking delete behavior and explicit overrides.
- `go run ./scripts/check-go-quality.go` passes with all hard lint gates (`funlen <= 80`, `gocognit <= 30`, `errorlint`, `nilerr`, `noctx`, `bodyclose`, `durationcheck`, `nolintlint`).
