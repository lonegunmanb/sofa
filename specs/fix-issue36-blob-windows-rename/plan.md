# Implementation Plan: Windows Blob Overwrite Sharing Violation (`fix-issue36-blob-windows-rename`)

## Architecture

Keep the `LocalStore` commit sequence (stage in `.tmp`, verify SHA-256, rename object,
rename metadata) and the existing `sync.RWMutex` open/commit ordering. Add a thin,
platform-specific file-operation seam so Windows readers request delete sharing and
Windows renames tolerate transient sharing violations.

```
internal/blob/fileops_unix.go   openBlobFile = os.Open        renameFile = os.Rename
internal/blob/fileops_windows.go
  openBlobFile  ── CreateFile(GENERIC_READ,
                    FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE)
  renameFile    ── os.Rename with bounded retry on ERROR_ACCESS_DENIED /
                   ERROR_SHARING_VIOLATION (20 attempts, 2ms→25ms backoff)
internal/blob/local.go
  Put   ── renameFile(tmp, obj/meta)
  Get   ── openBlobFile(objPath) under RLock
  readMetaFile ── openBlobFile + io.ReadAll + Close (no os.ReadFile)
```

Why this works: with `FILE_SHARE_DELETE` on the reader handle, Windows allows
`MoveFileEx(MOVEFILE_REPLACE_EXISTING)` to unlink the old file; the reader continues
reading the old data through its handle. The store `RWMutex` already prevents a `Get`
from pairing new object bytes with stale metadata (the writer holds the write lock across
both renames and `Get` holds the read lock across metadata read + object open).

## Changes

### `internal/blob/fileops_windows.go` (new)
- `openBlobFile`: `windows.CreateFile` with `GENERIC_READ` and all three share modes.
- `renameFile`: retry only on `ERROR_ACCESS_DENIED` / `ERROR_SHARING_VIOLATION`, bounded
  attempts and exponential backoff capped at 50ms.
- `isTransientSharingError`: `errors.As` to `syscall.Errno`.

### `internal/blob/fileops_unix.go` (new)
- `openBlobFile` = `os.Open`, `renameFile` = `os.Rename`.

### `internal/blob/local.go`
- Put commits via `renameFile`.
- Get opens the object via `openBlobFile`.
- `readMetaFile` opens via `openBlobFile`, reads with `io.ReadAll`, and joins read/close
  errors so no handle leaks and read failures surface unchanged.

### `internal/blob/store_test.go`
- `TestLocalStoreOverwriteWhileReaderOpen`: deterministic regression: hold old reader
  open, Put new payload, assert Put succeeds, old reader reads old bytes, new reader
  reads new bytes.
- `TestLocalStoreConcurrentPutGetSameKeyStress`: 4 writers × 60 overwrites of one key
  against 4 readers that loop until writers finish, verifying `sha256(bytes) ==
  meta.SHA256` and zero Get/read/close/Put errors.

## Verification

- `go test ./internal/blob/ -run 'TestLocalStore(OverwriteWhileReaderOpen|ConcurrentPutGetSameKeyStress)' -count=20`
- `go test -race ./internal/blob/ -count=3`
- `GOOS=windows GOARCH=amd64 go build ./internal/blob/ && GOOS=windows GOARCH=amd64 go vet ./internal/blob/`
- `go run ./scripts/check-go-quality.go`
