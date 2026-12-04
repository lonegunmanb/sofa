# Data Model — 078b WebUI Run Workspace & Active Beacons

All state is client-local; no schema or API shape changes.

## WebSocket connection descriptor
| Field | Type | Notes |
| --- | --- | --- |
| `runId` | `string \| undefined` | scopes the subscription when present |
| `topics` | `string[] \| undefined` | comma-joined into `?topics=`; absent ⇒ server default (all topics) |
| `autoReconnect` | `boolean` (default `true`) | explicit `close()` overrides |
| `attempt` | number (internal) | index into `[500, 1000, 2000, 5000]`, reset on `open` |
| `closedByUser` | boolean (internal) | suppresses reconnect and clears timers |

## Pending decision count
| Field | Type | Notes |
| --- | --- | --- |
| `count` | `number` | from `{count}` fast path |
| `decisions[]` | fallback | length used when the server ignored `count_only` |
| `lastScheduledAt` | number (internal) | leading-edge 300 ms coalescing window for WS-driven badges |

## Run workspace state (`RunDetailView.vue`)
| Field | Type | Notes |
| --- | --- | --- |
| `run` | `shallowRef<RunDetailResponse \| null>` | **never** deep `ref()` |
| `focusedNodeAddr` | `ref<string>` | camera target and causal spotlight anchor |
| `selectedNodeAddr` | `ref<string>` | legacy drawer selection (card click) |
| `expandedNodeAddrs` | `shallowRef<Set<string>>` | replaced (never mutated in place) so `DagCanvas` sees changes |
| `unfoldSucceededGroups` | `ref<boolean>` | forwarded to the canvas |
| `pathSpotlight` | `ref<boolean>` | causal tracing toggle |
| `searchQuery` | `ref<string>` | forwarded to the canvas |
| `rawLogsByNode` | `Map<string, LogEvent[]>` | non-reactive buckets, mutated in place |
| `liveLogSeqByNode` | `shallowRef<Record<string, number>>` | per-node revision bumped only for expanded nodes |
| `pendingLogKeys` | `Set<string>` | keys changed in the current microtask |
| `deepLinkInput` | `ref<string>` | `/runs/{id}?node=` input value |
| `outputsCollapsed` | `ref<boolean>` | `Run Outputs` sidebar |
| `revealSensitive` | `ref<boolean>` | preserved reveal/mask behavior |
| `isMobile` | `ref<boolean>` | `matchMedia('(max-width: 767px)')` |
| `mobileSheetAddr` | `ref<string>` | node hosted by the bottom sheet |
| `mobileSheetExpanded` | `ref<boolean>` | `78dvh` ↔ `94dvh` |

## Bucket invariants
- Alias keys: both `address` and `canonical_address` of the owning node receive the frame.
- Collapsed bucket max length: 2000 (newest kept); expanded buckets unbounded (panel bounds rendering).
- Revision bump: only keys in `expandedNodeAddrs` at flush time.
- Flush cadence: one `queueMicrotask` per synchronous burst.

## Routing
| Field | Type | Notes |
| --- | --- | --- |
| `currentRoute.nodeAddr` | `string \| undefined` | decoded by `router.ts`; consumed read-only |
| `?node=` sync | side effect | `replaceRunNodeQuery(runId, addr)` on focus/beacon/share |
| share URL | `string` | `buildRunNodeShareUrl(runId, addr)` copied by the top bar |
