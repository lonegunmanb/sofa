# Data Model: `045-upstream-replaces-based-source`

## 1. New types (`internal/spec/upstream_ref.go`)

```go
// ResolvedUpstream is the normalized projection of an upstream reference.
type ResolvedUpstream struct {
	URL        string // repository URL ("" when only AST/registry fallback can resolve it)
	Ref        string // branch or tag name (source.branch / worker.work_branch / fallback .ref)
	CommitSHA  string // non-empty only when the upstream exposes a pinned SHA
	SourceAddr string // "source.<name>" when the upstream (or its fallback source) is a source block
}

// UpstreamSpec carries the raw upstream value and its HCL text.
type UpstreamSpec struct {
	Value      cty.Value // raw object as written (Form A or Form B); never a bare string
	Expression string    // HCL text for Apply-time re-evaluation ("" when the value was wholly known)
	URL        string    // plan-time best-effort repository URL
}
```

## 2. Form acceptance matrix

| Producing kind | Required attributes | Optional | `ResolvedUpstream` projection |
|---|---|---|---|
| `source` | `address`, `kind="source"`, known non-empty `url`, known `branch` | `commit_sha` | `URL=url`, `Ref=branch`, `CommitSHA` when known non-empty, `SourceAddr=address` |
| `worker` (kind present or absent) | `work_branch`, `commit_sha` attributes (values may be unknown at plan) | `url`, `address` | `Ref=work_branch` when known, `CommitSHA` when known, `URL=url` when known |
| `merge` | `kind="merge"`, `work_branch`, `commit_sha` (values may be unknown) | `url`, `address` | same as worker |
| single `dynamic_worker.x.workers["k"]` element | `work_branch`, `commit_sha` | `url` | same as worker |
| fallback object | exactly `source` and `ref` | — | `URL`/`SourceAddr` from `source`; `Ref=ref`; `CommitSHA=""` |
| whole `dynamic_worker` block | — | — | rejected with instance hint |
| `sandbox`/`harness`/`model_provider`/`preserve`/`tool` | — | — | rejected: not a code-producing block |

## 3. Field rename matrix

### `internal/worker/spec.Config`

| Before | After |
|---|---|
| `BasedSource cty.Value` | `Upstream cty.Value` |
| — | `UpstreamExpr string` |
| — | `UpstreamURL string` |
| — | `UpstreamRef string` |
| — | `UpstreamSHA string` |
| `SourceURL string` | `SourceURL string` (unchanged, final resolved repository URL) |

`Clone()` keeps a shallow copy of the new scalar/cty fields (cty values are immutable).

### `internal/merge/spec.Config`

| Before | After |
|---|---|
| `BasedSource cty.Value` | `Upstream cty.Value` |
| `BasedSourceExpr string` | `UpstreamExpr string` |
| — | `UpstreamURL string` |
| — | `UpstreamRef string` |
| — | `UpstreamSHA string` |
| `SourceURL string` | unchanged |

### `internal/applyeval.MaterializedMerge`

| Before | After |
|---|---|
| `BasedSource string` | `Upstream corespec.ResolvedUpstream` |

The outbound `merge.EnqueueCandidateReq.BasedSource string` and `node.StartOrResumeReq.BasedSource string` keep their
names/JSON tags and carry `Upstream.Ref`.

### Plan (`.sofaplan`) keys

| Before | After |
|---|---|
| `based_source` (cty value) | `upstream` (cty value) |
| `based_source_expr` (string) | `upstream_expr` (string) |
| — | `upstream_url` (string) |
| — | `upstream_ref` (string) |
| — | `upstream_commit_sha` (string) |
| `source_url` | unchanged |

## 4. State invariants

1. `workerspec.Config.Upstream` is never a bare string; plan and Apply never read `based_source`.
2. When `UpstreamSHA != ""`, `RunActor` sets `BaseSHA = UpstreamSHA` with no branch lookup.
3. `MaterializedMerge.Upstream.Ref` and `workerspec.Config.UpstreamRef` are the only values sent as RPC
   `BasedSource`.
4. `SourceURL` remains the single repository provenance used by the credential scan and the display layer.
