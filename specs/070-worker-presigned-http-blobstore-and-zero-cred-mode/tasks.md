# Tasks: 070 Worker Presigned HTTP BlobStore & Zero-Credential Mode

**Input**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`

**Rule**: Each story lists failing tests (RED) before implementation (GREEN). RED evidence is
recorded verbatim in `research.md` §3.

## Story 1 — `PresignedHTTPBlobStore` (compute-plane store)

- [x] T1.1 (RED) `internal/blob/presigned/store_test.go`: `Put` sends `Content-Length` +
  `X-Amz-Meta-Sofa-Sha256`, streams the body exactly once, removes the `0600` temp file on
  success/error, and returns `ObjectMeta{Key, SizeBytes, SHA256}`.
- [x] T1.2 (RED) `internal/blob/presigned/store_test.go`: pre-network digest/length mismatch
  returns `blob.ErrDigestMismatch` with **zero** HTTP requests (counting `RoundTripper`);
  invalid key/`nil` reader/invalid expected digest make zero requests; a store without a
  minter fails `Put` with `blob.ErrPresignerUnavailable`.
- [x] T1.3 (RED) `internal/blob/presigned/store_test.go`: server `500` returns an error
  carrying the status and a bounded body snippet, and the temp file is removed.
- [x] T1.4 (RED) `internal/blob/presigned/store_test.go`: `Get` happy path verifies the
  streamed digest against the metadata header, writes the bytes to `w`, and returns the
  verified `ObjectMeta`; a corrupted stream returns `blob.ErrDigestMismatch`; a missing
  metadata digest is an error; `404` returns `blob.ErrNotFound`.
- [x] T1.5 (RED) `internal/blob/presigned/store_test.go`: `403` re-mints exactly once and
  retries with the **new** URL; a cached URL inside `MinterRefreshWindow` is re-minted
  before use.
- [x] T1.6 (RED) `internal/blob/presigned/store_test.go`: `Stat` returns the size and the
  metadata digest, tolerates an absent digest header (empty `SHA256`, no error), maps `404`
  to `blob.ErrNotFound`, and reports `blob.ErrPresignerUnavailable` without a HEAD signer.
- [x] T1.7 (RED) `internal/blob/presigned/store_test.go`: `Delete`/`DeletePrefix` return
  `blob.ErrUnsupportedOperation` with zero HTTP requests.
- [x] T1.8 (GREEN) `internal/blob/store.go`: add the `ErrUnsupportedOperation` sentinel
  (additive only).
- [x] T1.9 (GREEN) `internal/blob/presigned/store.go`: `URLMinter`, `HeadURLMinter`,
  `Options{Minter, HTTPClient, MinterRefreshWindow, InitialGet}`, `Store` implementing
  `blob.Store`, `SupportsPut()`, per-key URL cache, single re-mint on 401/403,
  `verifyingReadCloser`, `stripURLError`.
- [x] T1.10 (REFACTOR) Collapse duplicated error shaping into `statusError` /
  `errorSnippet` / `discardAndClose`; keep `blob.ValidateKey` untouched.

## Story 2 — Daemon zero-credential mode

- [x] T2.1 (RED) `internal/worker/daemon/daemon_test.go`: zero-credential node task
  (`BlobStore == nil`) with `PresignedGetURLs` (plan bundle + one import) extracts the
  bundle, writes the marker, serves the import through the per-task store, archives the log
  through the minted PUT (asserting `Content-Length` and digest header), and reuses the
  extracted bundle for a second node of the same run.
- [x] T2.2 (RED) `internal/worker/daemon/daemon_test.go`: zero-credential merge task with
  `PresignedGetURLs` extracts the bundle for the merge executor.
- [x] T2.3 (RED) `internal/worker/daemon/daemon_test.go`: a plan key without
  `presigned_get_urls` fails closed with an error mentioning
  `zero-credential mode requires presigned_get_urls` (no panic, no nil deref).
- [x] T2.4 (RED) `internal/worker/daemon/daemon_test.go`: a read-only task store (presigned
  GETs, no minter seam) makes the log archive failure observable — the reported outcome is
  `failed` with `blob: presigner unavailable` and the zero-credential explanation.
- [x] T2.5 (RED) `internal/worker/daemon/daemon_test.go`: `RunnerNodeExecutor` injects the
  per-task store from the task context into `runner.WorkerRunnerDeps` (RED evidence in
  `research.md` §3.3) and stays explicit when neither store exists.
- [x] T2.6 (RED) `internal/worker/daemon/daemon_test.go`: backward compatibility — with
  `Options.BlobStore != nil` and no `presigned_get_urls` the global store still extracts the
  bundle.
- [x] T2.7 (GREEN) `internal/worker/daemon/daemon.go`: `Options.TaskBlobURLMinter`,
  `Options.NewPresignedStore`, `taskBlobStore`, `blobStoreIsWritable`,
  `WithTaskBlobStore` / `TaskBlobStoreFromContext`.
- [x] T2.8 (GREEN) `internal/worker/daemon/daemon.go`: `ensureRunBundleExtracted(ctx,
  taskBlobStore, runID, planBlobKey, expectedSHA)` (singleflight + marker semantics kept)
  and both call sites updated.
- [x] T2.9 (GREEN) `internal/worker/daemon/daemon.go`: `runMergeTask` builds the per-task
  store from `RunMergeCandidateRequest.PresignedGetURLs`.
- [x] T2.10 (GREEN) `internal/worker/daemon/daemon.go`: `ExecuteActionRequest.PresignedGetURLs`
  (`presigned_get_urls,omitempty`, additive) and `ExecuteAction` passes the per-task store to
  `GitHubPRHandler` instead of the global store.
- [x] T2.11 (GREEN) `internal/worker/daemon/daemon.go`: log pipeline accepts the per-task
  store, records the first upload error (`UploadError()`), and `runNodeTask` surfaces it
  (outcome → failed, error joined into `execErr`).
- [x] T2.12 (GREEN) `internal/worker/daemon/daemon.go`: `RunnerNodeExecutor.ExecuteNode`
  prefers the per-task store from the context over `DepsProvider`/`e.BlobStore`.
- [x] T2.13 (REFACTOR) `taskBlobStore` returns `nil` when no capability is provisioned, so
  pre-070 daemons keep their previous no-archive behaviour.

- [x] T2.13 (RED) QC-001 `internal/blob/presigned/store_test.go`:
  `TestReadGrantEnvelopeFailsClosedWithoutSeed` — `ReadKeys` set (empty) plus a configured
  minter still fails `Get`/`Stat` closed with `ErrPresignerUnavailable` and zero mint/HTTP
  calls; `TestReadGrantEnvelopeAllowsSeededKeysOnly` — seeded key served from the seed with
  zero mints while an unseeded key fails closed; `TestPutMinterIsSeparateFromReadMinter` —
  `Put` uses `PutMinter` only and a write-only store reports `SupportsPut()` without read
  capability. RED evidence in `research.md` §2.4.
- [x] T2.14 (RED) QC-001 `internal/worker/daemon/daemon_test.go`:
  `TestWorkerDaemon_ZeroCredentialPlanWithoutPresignedURLsFailsClosedWithMinter` — production
  wiring (`TaskBlobURLMinter` configured) plus a plan key and **no** `presigned_get_urls`
  fails before the runner executes, with `zero-credential mode requires presigned_get_urls`,
  zero `MintGetURL` calls and zero object GETs. RED evidence in `research.md` §2.4.
- [x] T2.15 (GREEN) QC-001 `internal/blob/presigned/store.go`: additive `Options.PutMinter`
  and `Options.ReadKeys`, `checkReadGrant`, `SupportsPut` on `PutMinter`.
- [x] T2.16 (GREEN) QC-001 `internal/worker/daemon/daemon.go`: `taskBlobStore` passes
  `Minter`/`PutMinter` = task minter plus `ReadKeys` = the `presigned_get_urls` key set, so
  the seed is the only read grant and the minter can never widen it.
- [x] T2.17 (GREEN) QC-001 spec artifacts refreshed: `contracts/presigned-http-store.md`
  (Options + grant envelope + method table), `contracts/zero-cred-daemon.md` (grant semantics),
  `data-model.md` (error taxonomy), `research.md` (§2.4).

## Story 3 — `sofa worker` CLI zero-credential default

- [x] T3.1 (RED) `internal/cli/worker_cmd_test.go`: `resolveWorkerBlobFlags` table — no flags
  and `--state-dir` alone are not explicit; `--blob-dir`/`--s3-bucket` are explicit; blank
  values are not.
- [x] T3.2 (RED) `internal/cli/worker_cmd_test.go`: running `worker --state-dir <tmp>` with a
  closed loopback `--dapr-grpc-port` fails on the Dapr connection (never on blob config),
  prints the zero-credential notice, and does not create `<tmp>/blobs`.
- [x] T3.3 (GREEN) `internal/cli/worker_cmd.go`: extract `resolveWorkerBlobFlags`; build a
  global store only for explicit flags; log the zero-credential info line.
- [x] T3.4 (GREEN) `internal/cli/worker_cmd.go`: wire `TaskBlobURLMinter` to
  `node.NewRemoteNodeControlPlaneForNode` + `nodeScopedURLMinter`
  (`MintGetURL`/`MintHeadURL`/`MintPutURL` → `MintScopedBlobURL`, epoch fenced).
- [x] T3.5 (GREEN) `internal/cli/worker_cmd.go`: `NodeRunnerDepsProvider` uses
  `daemon.TaskBlobStoreFromContext` (falling back to the explicit global store) for both
  `BlobStore` and `artifact.NewService`.
- [x] T3.6 (REFACTOR) `server_cmd.go` and `openBlobStore` untouched: `sofa server --dev`
  keeps `state/blobs`.

## Story 4 — Documentation & verification

- [x] T4.1 `docs/architecture-contract.md`: Chinese §5.1.1 documenting the zero-credential
  compute plane (no credentials, per-task presigned store, GET-only seeds + minted PUT,
  digest verification, no deletes, `--state-dir` no longer implying `blobs/`,
  `server --dev` unchanged, URLs never persisted/logged).
- [x] T4.2 `gofmt -l .` → empty.
- [x] T4.3 `go vet ./...` → clean.
- [x] T4.4 `go test ./internal/blob/... ./internal/worker/daemon/... ./internal/cli/... -count=1 -race` → green.
- [x] T4.5 `go test ./... -count=1` → green repo-wide (no Tier 2 required).
