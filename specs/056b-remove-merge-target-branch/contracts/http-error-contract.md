# Contract: HTTP error mapping

## `ErrRunConflict` → HTTP 409

`decodeRunBackendError` maps `run.ErrRunConflict` to `http.StatusConflict` (409) with body:

```json
{ "error": "run: state conflict: node <addr> was merged externally into <branch> @ <sha> and is irreversible" }
```

## Removed mapping

The dedicated `case errors.Is(err, run.ErrAlreadyMergedSharedBranch)` branch is deleted.
`ErrAlreadyMergedSharedBranch` no longer exists. The response body never contains
`ALREADY_MERGED_SHARED_BRANCH`.
