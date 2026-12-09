# Feature Specification: Windows Blob Overwrite Sharing Violation (`fix-issue36-blob-windows-rename`)

**Feature Branch**: `fix-issue36-blob-windows-rename`

**Created**: 2026-12-09

**Status**: Implemented

**Input**: GitHub Issue #36 — `bug(blob,windows): LocalStore.Put os.Rename fails with Access is denied when concurrent reader opens existing blob`.

## Problem

`LocalStore.Put` commits an object by `os.Rename`-ing a staging file over `objects/<key>`
and then over `meta/<key>.json`. On Windows `os.Open` requests only
`FILE_SHARE_READ | FILE_SHARE_WRITE`, so while a concurrent `Get` still has the previous
object open, `MoveFileEx(MOVEFILE_REPLACE_EXISTING)` fails with
`ERROR_ACCESS_DENIED` ("Access is denied"). `Put` therefore fails whenever a reader
overlaps the overwrite of the same key. Linux is unaffected because POSIX rename only
replaces the directory entry and open readers keep the old inode.

## Required Behavior

1. `LocalStore.Put` MUST be able to atomically replace an existing object and its
   metadata sidecar while another caller is concurrently reading the previous version
   through `LocalStore.Get`.
2. A reader that opened the previous version MUST keep streaming those exact bytes; a
   reader that opens after the commit MUST observe the new version with metadata whose
   SHA-256 matches the payload. No reader may observe a mixed object/metadata pair.
3. `Get`/`Stat`/`Delete`/`DeletePrefix` MUST continue to coordinate with `Put` through the
   existing store `RWMutex`; no new public API or behavior change is permitted.
4. No file handle may leak. Metadata reads must be closed before returning, and the
   verified reader must keep closing its object handle exactly once.
5. Windows-only transient sharing violations raised by external handles MUST be retried
   with a short bounded backoff; the retry must never change success/failure semantics on
   non-Windows platforms.

## Acceptance Criteria

- `TestLocalStoreOverwriteWhileReaderOpen` deterministically holds an old version open
  and proves `Put` succeeds and both old and new readers see their expected bytes.
- `TestLocalStoreConcurrentPutGetSameKeyStress` repeatedly overwrites one key while four
  readers open/verify/read/close it and finishes with zero errors and at least one
  completed read.
- `go test -race ./internal/blob/` passes.
- `GOOS=windows go build ./internal/blob/` and `GOOS=windows go vet ./internal/blob/` pass.
- `go run ./scripts/check-go-quality.go` passes.
