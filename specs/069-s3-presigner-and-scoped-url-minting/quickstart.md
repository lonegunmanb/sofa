# Quickstart: 069 S3 Presigner and Scoped Blob URL Minting

## Focused tests

```bash
go test ./internal/blob/s3/... -run Presign -count=1 -v
go test ./internal/actor/node/... -run 'MintScopedBlobURL|PresignedGetURLs' -count=1 -v
go test ./internal/actor/merge/... -run PresignedGetURLs -count=1 -v
```

All presign tests run offline: they build an `s3.Client` with dummy static credentials, a
`BaseEndpoint` of `http://127.0.0.1:9000` and `UsePathStyle = true`. Presigning is pure signing;
no HTTP request is issued.

## Behavioural smoke check

```go
store, _ := s3blob.NewStore(ctx, s3blob.Config{
    Bucket: "sofa", Region: "us-east-1", KeyPrefix: "sofa",
    AccessKeyID: "AKIA_TEST", SecretAccessKey: "test",
})
u, err := store.PresignPut(ctx, "runs/r1/artifacts/art_1.zip",
    strings.Repeat("a", 64), 1024, 0) // 0 -> 15m
// u.URL contains "/sofa/runs/r1/artifacts/art_1.zip?...X-Amz-Signature=..."
// u.Headers["X-Amz-Meta-Sofa-Sha256"] == 64 * "a"
```

## Wiring

`sofa server` passes its `blobStore` into `node.Options{BlobStore: ...}` and
`merge.Options{BlobStore: ...}`. With `LocalStore`, dispatch requests have an empty
`PresignedGetURLs` map and `MintScopedBlobURL` replies `PRESIGN_UNAVAILABLE`; nothing fails.

## Full gates

```bash
gofmt -l .
go vet ./...
go test ./... -count=1
```
