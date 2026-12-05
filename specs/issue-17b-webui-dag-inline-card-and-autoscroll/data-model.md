# Data Model: DAG inline compact terminal

**Feature**: `specs/issue-17b-webui-dag-inline-card-and-autoscroll/`

No persisted state is introduced. The model below is the in-memory contract between the run view,
the canvas and the two log components.

## `LogTable` props

| Name | Type | Default | Meaning |
| --- | --- | --- | --- |
| `lines` | `FormattedLogLine[]` | — | Already-aggregated rows published by the panel |
| `active` | `boolean` | `true` | While `false`, follow measurement, frame scheduling and mount-at-bottom are disabled |
| `windowSize` | `number` | `300` | Tail window size; the DOM never mounts more than the window until "show older" |
| `compact` | `boolean` | `false` | Applies `.log-viewer.is-compact`; DOM structure is identical in both modes |

## Expanded card layout constants (`dagLayout.ts`)

| Constant | Value | Note |
| --- | --- | --- |
| `CARD_EXPANDED_W` | `640` | CHANGED |
| `CARD_EXPANDED_H` | `460` | CHANGED |
| `CARD_COLLAPSED_W` | `258` | unchanged |
| `CARD_COLLAPSED_H` | `88` | unchanged |
| `PORT_OFFSET_Y` | `44` | unchanged |
| `RANK_GAP_X` | `96` | unchanged |
| `NODE_GAP_Y` | `22` | unchanged |
| `PADDING_LEFT` | `80` | unchanged |
| `PADDING_TOP` | `76` | unchanged |
| `COMPOUND_THRESHOLD` | `6` | unchanged |

## Address segmentation

```ts
splitAddressSegments(id): string[]   // depth-0 dots only; tracks [] depth and "..." with \\ escapes
labelOf(id): string                  // last segment, or the whole id when empty
prefixOf(id): string                 // leading consecutive `module`, `<name>` pairs joined by `.`
```

| Input | `label` | `modulePrefix` |
| --- | --- | --- |
| `worker.a` | `a` | `''` |
| `dynamic_worker.implement_slices[108-node-actor]` | `implement_slices[108-node-actor]` | `''` |
| `serialized_worker.chain[0]` | `chain[0]` | `''` |
| `trap.human.gate` | `gate` | `''` |
| `action.github_pr.publish` | `publish` | `''` |
| `merge.target` | `target` | `''` |
| `source.origin` | `origin` | `''` |
| `dynamic_worker.files["cmd/sofa/main.go"]` | `files["cmd/sofa/main.go"]` | `''` |
| `module.webui.worker.dag_canvas_view` | `dag_canvas_view` | `module.webui` |
| `module.a["x.y"].module.b.worker.c` | `c` | `module.a["x.y"].module.b` |

## `NodeInlinePanel` live ingestion

| Name | Type | Reset in | Meaning |
| --- | --- | --- | --- |
| `lastLiveItem` | `LogEvent \| FormattedLogLine \| null` | `loadLogs`, selection watcher, empty bucket | Identity of the last consumed item in `props.liveLogs` |
| `extraLines` / `extraKeys` | `FormattedLogLine[]` / `Set<string>` | `resetPublished` | Already-formatted rows and their dedup keys |
| `pendingArchive` | `Map<string, number>` | `rememberArchive` | Occurrences the fetched page already contains |

`LastAckedTrapCardID` is NOT part of this slice (it belongs to the decision/trap backend contract).

## `expandedRevisionOf` (`DagCanvas`)

```ts
expandedRevisionOf(id: string): number {
  if (!isExpanded(id)) return 0
  return props.expandedRevisions?.[id] ?? 0
}
```

## `expandedRevisions` (`RunDetailView` -> `DagCanvas`)

```ts
type ExpandedRevisions = Record<string, number>
// only currently expanded addresses
out[addr] = (liveLogSeqByNode.value[addr] ?? 0) + (nodeRefreshSeqByAddr.value[addr] ?? 0)
```

Complexity is `O(|expanded|)` per recomputation; collapsed nodes never appear in the map.

## Follow state (`LogTable`)

| Name | Type | Initial | Meaning |
| --- | --- | --- | --- |
| `follow` | `ref<boolean>` | `true` | `true` = pinned to the newest line |
| `lastScrollTop` | `let number` | `0` | Last observed `scrollTop` |
| `lastScrollHeight` | `let number` | `0` | Last observed `scrollHeight` |
| `frameId` | `let number \| null` | `null` | Pending rAF/timeout id |
| `FOLLOW_THRESHOLD` | `const number` | `32` | Distance that still counts as "at the bottom" |
