# Quickstart: 070 Presigned HTTP BlobStore and Zero-Credential Worker

## Use the compute-plane store directly

```go
store, err := presigned.New(presigned.Options{
    Minter:     nodeMinter, // implements MintGetURL/MintPutURL (and MintHeadURL)
    HTTPClient: &http.Client{Timeout: 5 * time.Minute},
    InitialGet: map[string]blob.PresignedURL{
        planKey: {URL: planURL, Method: http.MethodGet},
    },
})
if err != nil { return err }

sha, _ := store.Put(ctx, artifactKey, body, "")   // digest returned locally
rc, meta, err := store.Get(ctx, artifactKey, "")  // digest verified at EOF
defer rc.Close()
_, _, err = store.Stat(ctx, artifactKey)
err = store.Delete(ctx, artifactKey)              // wraps blob.ErrUnsupportedOperation
```

## Run a worker with zero credentials

```bash
# Before 070 this silently required (and created) `$STATE/blobs`.
sofa worker --state-dir /var/lib/sofa
# => "zero-credential mode" info line, no /var/lib/sofa/blobs directory,
#    no AWS_* / ~/.aws access. Every task store is presigned per task.

# Explicit global store still supported (backward compatible):
sofa worker --state-dir /var/lib/sofa --blob-dir /mnt/blobs
sofa worker --s3-bucket sofa-runs --s3-region us-east-1
```

## Test commands

```bash
gofmt -l .
go vet ./...
go test ./internal/blob/... ./internal/worker/daemon/... ./internal/cli/... -count=1 -race
go test ./... -count=1
```

All Tier 1: no network beyond `httptest`, no containers, no Dapr runtime (closed loopback
port is used deliberately to prove the failure is about Dapr, not blobs).
