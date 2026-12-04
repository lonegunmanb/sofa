# Contract: Dispatch `PresignedGetURLs`

## Request fields

```go
// internal/worker/daemon
type StartNodeRequest struct {
    // ...existing fields...
    PresignedGetURLs map[string]string `json:"presigned_get_urls,omitempty"`
}

type RunMergeCandidateRequest struct {
    // ...existing fields...
    PresignedGetURLs map[string]string `json:"presigned_get_urls,omitempty"`
}
```

Map key = exact blob object key; value = short-lived SigV4 GET URL. `nil`/empty is valid and
means "mint on demand via `MintScopedBlobURL` or read locally".

## Producer rules

`NodeActor.dispatchCurrentEpoch` precomputes the map with
`presignedGetURLs(ctx, &state, spec)`:

- `nil` when `a.blobStore` is nil or does not implement `blob.Presigner`.
- Otherwise `PresignGet(..., blob.DefaultPresignTTL)` for:
  - `spec.PlanBlobKey` (when non-empty),
  - every `spec.Imports[i].Sources[j].Artifact.BlobKey` (when non-empty),
  - every **historical checkpoint staging snapshot** of this node persisted in
    `state.Checkpoints[i].ArtifactsSnapshot.Key`, filtered to the canonical
    `runs/<sanitized_run>/checkpoints/<sanitized_node>/seq-NNNNNN-e<E>-artifacts.zip` shape
    (blueprint §1.3 requires re-dispatched nodes to download their own prior snapshots).
- Duplicate keys are signed once; entries whose signing fails are omitted (dispatch never
  fails because of presigning).
- The resulting map is passed as a parameter to `buildDaemonStartNodeRequest`, keeping the
  builder pure.

`MergeActor` precomputes the same way for `CandidateTicket.PlanBlobKey` only and passes it to
`buildRunMergeCandidateRequest`.

## Non-goals

- No worker consumption in this slice (`070`).
- No REST/WebSocket exposure.
- No action-dispatcher presigning.
