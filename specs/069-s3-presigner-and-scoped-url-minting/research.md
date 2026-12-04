# Research: Control-Plane S3 Presigner and Scoped Blob URL Minting

## R1. `s3.NewPresignClient` needs the concrete `*s3.Client`

**Finding**: `s3.NewPresignClient(c *Client, optFns ...func(*PresignOptions)) *PresignClient`
(audited at `service/s3@v1.114.5/api_client.go:1148`) takes the concrete `*s3.Client`.
`newStoreWithClient(cfg Config, client s3API)` is parameterized on the project's `s3API`
interface (which exists so unit tests can inject `fakeS3Client`).

**Decision**: Add a `presign *s3.PresignClient` field to `Store`.

- `NewStore` holds the concrete `*s3.Client` it constructs, so it can build
  `s3.NewPresignClient(client)` directly.
- `newStoreWithClient` type-asserts `client.(*s3.Client)` and builds the presign client when it
  succeeds; otherwise `presign` stays `nil` and presign calls return
  `blob.ErrPresignerUnavailable`.
- `newStoreWithPresignClient(cfg, client, presign)` is a test-only constructor so presign tests
  can inject a presign client built over an offline client (dummy static credentials,
  `BaseEndpoint`, `UsePathStyle`) and never touch the network.

**Rejected**: changing `newStoreWithClient` to accept `*s3.Client` would break every existing
fake-client store test; adding a presign client parameter to it would churn all call sites.

## R2. `KeyPrefix` and `x-amz-meta-sofa-sha256` compatibility

**Finding**: `s3.Store.Get` and `s3.Store.Stat` call `extractStoredSHA256(out.Metadata)` and
return `blob.ErrDigestMismatch` when `x-amz-meta-sofa-sha256` is missing or not 64-char
lowercase hex. `Put` always sends `Metadata: {sofa-sha256: <digest>}` and keys are always
addressed through `s.s3Key(key)` (`keyPrefix + "/" + key`).

**Consequence**: A presigned `PUT` is only useful if the worker sends the metadata header and
the URL targets the prefix-qualified key. Therefore:

- Sign `Bucket: s.bucket`, `Key: s.s3Key(key)`,
  `Metadata: map[string]string{metadataSHA256Key: sha256Hex}`,
  `ContentLength: aws.Int64(sizeBytes)`.
- Return `Headers: {"X-Amz-Meta-Sofa-Sha256": sha256Hex, "Content-Length": strconv.FormatInt(sizeBytes, 10)}`
  so a client that copies the returned headers reproduces the signed request exactly.
- Validate `blob.ValidateKey` and `blob.IsValidSHA256Hex` **before** signing, so presigning can
  never mint a URL that the native store will reject at read time.

## R3. Why the allow-list lives host-side

The blueprint (§3.2) requires that a zombie worker cannot overwrite logs or forge artifacts.
An LLM prompt, a worker-supplied allow-list, or a worker-computed key cannot guarantee this
(Constitution IV). The actor derives the permitted keys from its *own authoritative persisted
state* (`RunID`, `NodeAddr`, `CurrentEpoch`, `Dispatch.PlanBlobKey`, `Dispatch.Imports`) and
compares them to the requested key. The comparison rejects path traversal first
(`blob.ValidateKey`) and then requires exact/prefix matches.

Key builders reused rather than re-derived:

- Logs: `daemon.NodeLogBlobKey(runID, nodeAddr, epoch)` →
  `runs/<run>/logs/<node_key>/e<epoch>.jsonl`.
- Checkpoints: `runs/<sanitized_run>/checkpoints/<node_key>/seq-%06d-e%d-artifacts.zip`, with
  `sanitizeBlobRunSegment`/`sanitizeBlobNodeSegment` rules (identical to
  `daemon.sanitizeSegment`/`daemon.sanitizeNodeKey`).
- Artifacts: `runs/<sanitized_run>/artifacts/<art_id>.zip`.

Because the checkpoint and daemon segment sanitizers are unexported and out of this slice's
write scope, `actor/node` carries a small local helper that is byte-identical to the daemon
rule; the artifact id is restricted to one `[A-Za-z0-9._-]` segment.

## R4. Epoch fence and `PRESIGN_UNAVAILABLE`

`MintScopedBlobURLReq` carries the caller's `Epoch`; the operator fails closed when
`Epoch == 0`, when it differs from `state.CurrentEpoch`, when `isTerminalStatus(state.Status)`,
or when `state.ManualPaused`. Those map to `StaleEpoch: true` + `STALE_EPOCH`, which
`RemoteNodeControlPlane` translates to `checkpoint.ErrStaleEpoch`. A non-`Presigner` store maps
to `PRESIGN_UNAVAILABLE`, kept separate from `BLOB_INVALID_KEY` so callers can distinguish
"configuration does not support minting" from "you asked for a forbidden key".

## R5. Merge dispatch

`MergeActor` only needs the plan blob for its daemon task in this slice; the merge worker
already receives `PlanBlobKey`. Filling `PresignedGetURLs[PlanBlobKey]` is additive. Errors are
swallowed on purpose: a missing presigner or a transient signing failure must never fail a
merge ticket, so the map simply omits the entry.
