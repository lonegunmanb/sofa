# Quickstart: Slice 113 — Node Worker Config Projection & Inline Config Panel

**Blueprint**: `docs/stage7/113-node-worker-config-projection-and-webui-panel.md`
**Spec**: `specs/113-node-worker-config-projection-and-webui-panel/spec.md`

## 1. Targeted backend tests

```bash
go test ./internal/actor/node/ -run 'TestGetState_WorkerConfig' -count=1
go test ./internal/server/ -run 'TestGetNode_(ReturnsWorkerConfigFromDispatch|PendingNodeFallsBackToPlanStaticConfig|BoardProjectionSkipsPlanArchiveForPendingNode|MissingPlanArchiveDegradesGracefully)' -count=1
```

The four `internal/server` cases cover the whole contract: dispatch pass-through, the static plan
fallback for an undispatched `PENDING` worker (real `.sofaplan` in an in-memory `BlobStore` with a
`sensitive = true` variable interpolation), the `?projection=board` zero-blob-read guarantee, and
graceful `200 OK` degradation when the archive is missing or unreadable.

## 2. Targeted frontend tests

```bash
npm --prefix web test -- --run src/components/NodeConfigTab.spec.ts src/components/NodeInlinePanel.spec.ts
```

`NodeConfigTab.spec.ts` asserts the dispatch/plan badges, worker and QC session cards (including the
`input · output · reasoning · cache read` token line), sandbox/harness/provider disclosures, tools,
prompts masking/deferral, gatekeepers, fallbacks, the `merge`-node empty state, and the lazy HCL
contract (no call on mount, exactly one call after a manual expand, monotonic `hclGen` reset on
`(runId, nodeAddr)` change, friendly 422 notice).

`NodeInlinePanel.spec.ts` asserts the compact chip row (`model`/`harness`/`sandbox`), chip click →
`Config` tab, all four tab bodies still mounted via `v-show`, the default `Logs` tab, and no extra
`listDecisions`/`getNodeHCL` requests.

## 3. Full gates (run in this order)

```bash
gofmt -l .                                   # must print nothing
go vet ./...                                 # exit 0
go test ./... -count=1                       # full Tier 1
npm --prefix web run typecheck               # tsc --noEmit
npm --prefix web test -- --run               # full Vitest suite
go run ./scripts/build-webui.go              # regenerates internal/webui/dist
```

## 4. Verification evidence (this slice)

```text
$ gofmt -l .
(no output)

$ go vet ./...
(no output; exit 0)

$ go test ./... -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/node
ok  	github.com/lonegunmanb/sofa/internal/server
ok  	github.com/lonegunmanb/sofa/internal/webui
... (all packages ok)

$ npm --prefix web run typecheck
> tsc --noEmit
(no output; exit 0)

$ npm --prefix web test -- --run
Test Files  28 passed (28)
     Tests  504 passed (504)

$ go run ./scripts/build-webui.go
✓ built in 2.88s
Synced /workspace/web/dist -> /workspace/internal/webui/dist
```

## 5. Zero-secret spot checks

```bash
# No credential field is ever projected; only refs / existence booleans / header names.
grep -n "APIKey\|BearerToken\|Headers" internal/actor/node/config_summary.go

# The board projection must never touch the plan archive.
grep -n "boardOnly" internal/server/handlers.go
```

Expected: `config_summary.go` only references `APIKey`, `BearerToken` and `Headers` to decide
`HasInlineAPIKey` / `HasInlineBearerToken` / `HeaderKeys` (never to serialize a value), and
`handleGetNode` guards `resolveStaticWorkerConfig` behind `!boardOnly`.

## 6. Manual UI smoke (optional)

1. Start the server and open a run with a dispatched worker → inline panel shows the chip row;
   click a chip → `Config` tab with the `Effective dispatch` badge and no secret plaintext.
2. Open a `PENDING` dynamic-worker shard → `Static plan · not dispatched yet` badge, full static
   parameters, backfilled worker/QC sessions.
3. Expand `Effective HCL` → exactly one `/hcl` request; collapse/expand again → no extra request.
   A `merge` node shows `No worker configuration for this node kind.` but still serves `Effective HCL`.
