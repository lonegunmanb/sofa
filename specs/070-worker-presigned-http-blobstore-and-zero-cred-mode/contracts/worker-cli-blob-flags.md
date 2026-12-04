# Contract: `sofa worker` blob flag resolution

`internal/cli/worker_cmd.go` decides whether a single global blob store is built.

```go
func resolveWorkerBlobFlags(bf blobStoreFlags, stateDir string) (explicit bool, defaultDir string)
```

| `--blob-dir` | `--s3-bucket` | `--state-dir` | `explicit` | `defaultDir` | Resulting global store |
|---|---|---|---|---|---|
| – | – | – | `false` | `""` | `nil` (zero-credential mode) |
| – | – | `X` | `false` | `""` | `nil`, and `X/blobs` is **not** created |
| `D` | – | `X` | `true` | `D` | local store at `D` |
| – | `B` | `X` | `true` | `""` | S3 store for bucket `B` |

Rules:

- `explicit` is true only when the user passed a blob-specific flag (`--blob-dir` or
  `--s3-bucket`). `--state-dir` alone never implies blobs.
- In zero-credential mode exactly one info line is logged
  (`sofa worker: zero-credential mode — per-task presigned blob stores; no global store`).
- `sofa server --dev` keeps its `state/blobs` default; `openBlobStore`'s validation is not
  weakened for any caller.
- The per-task factory is wired from `node.NewRemoteNodeControlPlaneForNode(...)` +
  `MintScopedBlobURL`; on a run/node/epoch-less task the factory returns `nil` and uploads
  fail closed.
