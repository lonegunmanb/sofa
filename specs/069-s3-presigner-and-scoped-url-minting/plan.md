# Implementation Plan: Control-Plane S3 Presigner and Scoped Blob URL Minting

**Feature Directory**: `specs/069-s3-presigner-and-scoped-url-minting/`

**Input**: `specs/069-s3-presigner-and-scoped-url-minting/spec.md`, `docs/stage6/069-s3-presigner-and-scoped-url-minting.md`

## Constitution Check

| Principle | Assessment |
| --- | --- |
| **I. Spec-First Delivery** | Spec, plan, research, data model, contracts, quickstart, checklist and TDD-ordered tasks exist before production code. PASS |
| **II. Strict TDD** | `internal/blob/s3/presign_test.go`, `internal/actor/node/node_test.go` and `internal/actor/merge/merge_test.go` are written and observed failing before implementation. PASS |
| **III. Pure Core & Real-Dependency Boundaries** | Presigning sits behind the narrow `blob.Presigner` interface defined at the `blob` consumer boundary; `LocalStore` stays a plain `blob.Store`. Actor allow-list checks are pure and unit-tested with an in-memory `Presigner`. PASS |
| **IV. Runtime Enforcement Over Prompt Trust** | The epoch fence and object-key allow-list are enforced inside `NodeActor`, never by prompts or worker self-report. PASS |
| **V. Single-Node & Distributed Parity** | Local mode returns empty `PresignedGetURLs` and `PRESIGN_UNAVAILABLE` without failing dispatch; distributed/S3 mode mints URLs. PASS |
| **VI. Research-First & Surgical Sizing** | Research records the concrete `*s3.Client` requirement and `KeyPrefix`/metadata compatibility; the slice touches only presign, node/merge actor wiring, daemon request fields and CLI actor registration. PASS |

## Technical Context

- **Language**: Go (`module github.com/lonegunmanb/sofa`), standard library + existing
  `aws-sdk-go-v2` (`v1.47.4`) and `service/s3` (`v1.114.5`).
- **New capability**: `internal/blob.Presigner` + `PresignedURL`, implemented by
  `internal/blob/s3.(*Store)`.
- **Actor RPC**: `NodeActor.MintScopedBlobURL` mirrored in `ClientStub` (func field) and
  `RemoteNodeControlPlane`.
- **Dispatch enrichment**: `daemon.StartNodeRequest.PresignedGetURLs` and
  `daemon.RunMergeCandidateRequest.PresignedGetURLs`.
- **Testing**: fully offline Tier 1 unit tests using dummy static credentials, `BaseEndpoint`
  and `UsePathStyle`; no network calls are made during presigning.

## Design Outline

1. `blob/presign.go` — types, `Presigner` interface, `DefaultPresignTTL`, `ErrPresignerUnavailable`.
2. `blob/s3/presign.go` — `*Store` implements `Presigner`; validate then sign with
   `PresignGetObject` / `PresignHeadObject` / `PresignPutObject`; metadata + content-length +
   `KeyPrefix` binding.
3. `blob/s3/store.go` — add `presign *s3.PresignClient`; construct for the concrete client,
   add a presign-injecting test constructor.
4. `actor/node` — `Options.BlobStore`, `MintScopedBlobURL`, precomputed dispatch URL map,
   `ClientStub` field, `RemoteNodeControlPlane` mapping.
5. `actor/merge` — `Options.BlobStore`, precomputed `PresignedGetURLs` for `PlanBlobKey`.
6. `worker/daemon` — request-struct fields only (no consumption).
7. `cli/server_cmd.go` — inject `blobStore` into node and merge actor options.

## Complexity Tracking

| Addition | Why it is justified | Alternative rejected |
| --- | --- | --- |
| Optional `blob.Presigner` interface | Keeps `blob.Store` stable and avoids forcing `LocalStore` to fake presigning | Adding presign methods to `blob.Store` would break local mode and every fake store |
| Local sanitize helpers in `actor/node` | The checkpoint/log key builders are unexported in `checkpoint` / `daemon`; replicating the exact segment rules lets the actor compute allow-list keys without touching frozen packages | Exporting builders from `checkpoint`/`daemon` would widen this slice's write scope |
| Host-side allow-list | Zero-trust enforcement must be deterministic (Constitution IV) | Prompt-instructing workers to only use allowed keys is unenforceable |
| Precomputed URL map parameter | Keeps `buildDaemonStartNodeRequest` / `buildRunMergeCandidateRequest` pure and testable | Calling presign inside the builders would couple them to I/O and make tests network-dependent |

## Verification

- `gofmt -l .` prints nothing.
- `go vet ./...`.
- `go test ./internal/blob/... ./internal/actor/node/... ./internal/actor/merge/... -count=1`.
- `go test ./... -count=1`.
