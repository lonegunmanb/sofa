# 050c — Data model (`AfterStepView`)

## 1. DTO

`internal/server/handlers.go`:

```go
// AfterStepView is the REST projection of one host `after` chain step.
type AfterStepView struct {
	Index         int             `json:"index"`
	Address       string          `json:"address,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	Status        node.NodeStatus `json:"status"`
	Output        any             `json:"output,omitempty"`
	OutputMasked  bool            `json:"output_masked,omitempty"`
	UpdatedURL    string          `json:"updated_url,omitempty"`
	UpdatedBranch string          `json:"updated_branch,omitempty"`
	UpdatedSHA    string          `json:"updated_sha,omitempty"`
	ErrorMessage  string          `json:"error_message,omitempty"`
}
```

`NodeDetailResponse` gains one additive field:

```go
AfterSteps []AfterStepView `json:"after_steps,omitempty"`
```

## 2. Field mapping from `run.AfterStepRecord`

| Source | Target | Transformation |
|--------|--------|----------------|
| `Index` | `index` | verbatim (always emitted; 0 is meaningful) |
| `Address` | `address` | verbatim; empty omitted |
| `Kind` | `kind` | verbatim (`action` today, `trap` from 051); empty omitted |
| `Status` | `status` | verbatim `node.NodeStatus` (`PENDING`, `QUEUED_SLOT`, `RUNNING`, `SUCCEEDED`, `FAILED`) |
| `Output *WireValue` | `output` | decode → mask/render, else omit (see §3) |
| derived | `output_masked` | `true` only when the output was replaced by `<sensitive>`; omitted when false |
| `UpdatedURL` | `updated_url` | verbatim; empty omitted |
| `UpdatedBranch` | `updated_branch` | verbatim; empty omitted |
| `UpdatedSHA` | `updated_sha` | verbatim; empty omitted |
| `ErrorMessage` | `error_message` | verbatim; empty omitted |

## 3. Output state machine

Inputs: `w := step.Output` (`*run.WireValue`), `reveal bool`.

1. `w == nil` → no `output`.
2. `val, err := w.DecodeWireValue()`; `err != nil` → no `output` (ignored, request still 200).
3. `w.Unknown` → no `output`.
4. `val == cty.NilVal || !val.IsKnown()` → no `output`.
5. `isSensitive := w.Sensitive || w.HasMarks || len(w.SensitivePaths) > 0 ||
   val.HasMarkDeep(golden.SensitiveMark)`.
6. `isSensitive && !reveal` → `output = sensitiveMaskLiteral` (`"<sensitive>"`),
   `output_masked = true`.
7. otherwise → `output, err = renderCtyValue(val, reveal)`; on render error → no `output`.

Step 7 with `reveal == true` unmarks values exactly like `GET /api/v1/runs/{run_id}`.

## 4. Ordering

`formatAfterSteps` copies the slice and applies `sort.SliceStable` by `Index` ascending. Equal
indices retain persisted order; no deduplication, no renumbering.

## 5. Nil vs empty

| `Summary.AfterSteps` | `NodeDetailResponse.AfterSteps` | JSON |
|----------------------|---------------------------------|------|
| `nil` / empty | `nil` (helper returns nil) | key absent |
| non-empty | `[]AfterStepView` | `"after_steps": [...]` |

`null` is never emitted for a chainless node.

## 6. Authoritative vs fallback

`Summary.AfterSteps` (RunActor snapshot via `GetRunState`) is the only source. The
`node.GetNodeStateResp.AfterSteps` mirror is intentionally unused: it is best-effort, may lag, and
does not exist for `merge` hosts.

## 7. Embedded summary sanitization

`NodeDetailResponse.Summary.AfterSteps[].Output` is the raw `run.WireValue` that also carries
plaintext. When a step is sensitive and `reveal` is false, `handleGetNode` substitutes a
`run.WireValue` encoding `<sensitive>`; when the wire value cannot be decoded it is set to `nil`.
This keeps the summary shape but guarantees the plaintext never appears in the response body. With
`reveal_sensitive=true` the summary is returned untouched.
