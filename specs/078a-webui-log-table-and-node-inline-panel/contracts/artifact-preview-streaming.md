# Contract — `ArtifactTextPreview.vue` streaming cutoff

## Constants

```ts
const MAX_PREVIEW_BYTES = 200 * 1024
```

## Streaming read

When `resp.body?.getReader` is a function:

1. `const reader = resp.body.getReader()`.
2. Loop `reader.read()`; push `value` chunks while `accumulated + chunk.byteLength <= MAX_PREVIEW_BYTES`.
3. When the next chunk would exceed the cap:
   - keep only the first `MAX_PREVIEW_BYTES - accumulated` bytes of that chunk,
   - set `truncated = true`,
   - call `await reader.cancel()` **exactly once** and stop reading.
4. A chunk arriving after `cancel()` is never read.
5. Decode exactly once from the collected bytes with `TextDecoder('utf-8')`. When truncated, trim a
   partial multi-byte tail (strict decoder with byte backoff) so the preview never ends in U+FFFD.
6. `resp.text()` is the fallback when `resp.body` or `getReader` is unavailable.

## JSON formatting

```ts
if (!isJson || truncated) { render plain text }
else { JSON.parse(raw) → JSON.stringify(parsed, null, 2) }
```

- A truncated document is **never** passed to `JSON.parse`, even when the title ends with `.json`.
- A complete but malformed `.json` document falls back to plain text (existing `try/catch`).
- Only the (≤ 200 KiB) capped text is ever parsed, never the full response body.

## Preserved behaviour

- `mintPreviewUrl` generation guard (`generation` / `unmounted`) is unchanged; a response from a
  previous artifact is discarded.
- Error path renders the existing `error-text` message.
- `data-testid="artifact-truncated"` note and the `Download` / `Open in new tab` links remain.
