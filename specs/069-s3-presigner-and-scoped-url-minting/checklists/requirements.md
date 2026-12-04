# Requirements Checklist: 069 S3 Presigner and Scoped Blob URL Minting

- [x] Scope is a single, independently verifiable slice (presigning capability + scoped minting + dispatch URL population).
- [x] Every frozen contract in `docs/stage6/069-*.md` is reflected in `spec.md`, `data-model.md` and `contracts/`.
- [x] `LocalStore` is explicitly forbidden from implementing `blob.Presigner`.
- [x] SigV4 `x-amz-meta-sofa-sha256` / `content-length` / `KeyPrefix` binding is an invariant and is tested.
- [x] No credential exposure is an invariant.
- [x] `STALE_EPOCH` / `BLOB_INVALID_KEY` determinism is an invariant and is tested.
- [x] Action-dispatcher presigning is an explicit non-goal.
- [x] Worker-side consumption (`070`) is an explicit non-goal.
- [x] No HCL/`golden`, `internal/action/**`, `internal/server/**`, `web/**`, `go.mod`/`go.sum` change.
- [x] Tests are offline and deterministic (no network, no daemons).
- [x] Every story in `tasks.md` lists RED tests before implementation tasks.
- [x] Verification gates (`gofmt`, `go vet`, targeted tests, full `go test ./...`) are listed.
