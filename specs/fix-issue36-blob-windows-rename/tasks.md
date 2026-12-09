# Tasks: `fix-issue36-blob-windows-rename`

**Input**: `spec.md`, `plan.md`

## Phase 1 — RED (reproduce the Windows failure shape)

- [x] T001 Confirm `LocalStore.Get` opens `objPath` with `os.Open`, which on Windows
      requests only `FILE_SHARE_READ|FILE_SHARE_WRITE` (no `FILE_SHARE_DELETE`).
- [x] T002 Confirm `LocalStore.Put` commits with `os.Rename`, so an open reader makes
      `MoveFileEx(MOVEFILE_REPLACE_EXISTING)` fail with `ERROR_ACCESS_DENIED`.
- [x] T003 Add `TestLocalStoreOverwriteWhileReaderOpen` holding the old version open
      across an overwrite, which fails on Windows before the fix.

## Phase 2 — GREEN (platform seam + bounded retry)

- [x] T004 Add `internal/blob/fileops_windows.go`: `openBlobFile` via `CreateFile` with
      `FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE`, plus `renameFile` bounded
      retry on `ERROR_ACCESS_DENIED`/`ERROR_SHARING_VIOLATION` (2ms→25ms, 20 attempts).
- [x] T005 Add `internal/blob/fileops_unix.go`: `openBlobFile`/`renameFile` map to
      `os.Open`/`os.Rename` unchanged.
- [x] T006 `local.go`: commit object and metadata with `renameFile`; open the object and
      metadata with `openBlobFile`; `readMetaFile` closes its handle via
      `errors.Join(readErr, closeErr)`.
- [x] T007 Add `TestLocalStoreConcurrentPutGetSameKeyStress` (4 writers × 60 overwrites,
      4 concurrent readers verifying `sha256(bytes) == meta.SHA256`, zero errors).

## Phase 3 — VERIFY

- [x] T008 `gofmt -l internal/blob` clean; `go vet ./internal/blob/` clean.
- [x] T009 `go test ./internal/blob/ -count=3 -race` green, including both new tests.
- [x] T010 `GOOS=windows GOARCH=amd64 go build ./internal/blob/` and
      `GOOS=windows GOARCH=amd64 go vet ./internal/blob/` green.
- [x] T011 `go run ./scripts/check-go-quality.go` green.
- [x] T012 Write `/.sofa/artifacts/summary.md` with change summary and verification
      evidence.
