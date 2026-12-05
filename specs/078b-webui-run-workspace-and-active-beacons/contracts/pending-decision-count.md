# Contract — pending decision count API

`getPendingDecisionCount(): Promise<number>`

## Primary request
```
GET /api/v1/decisions?status=PENDING&count_only=true
Authorization: Bearer <session token when set>
```
Response `200`: `{ "count": <number> }` (076b `handleListDecisions`).

## Compatibility fallback
Triggered when:
- the primary request fails with a non-auth status (401/403 are surfaced to the caller), or
- the body has no numeric `count` **and** no `decisions` array.

```
GET /api/v1/decisions?status=PENDING&exclude_widgets=true
```
Response `200`: `{ "decisions": [...] }`; the count is `decisions.length`.

An older server that ignores `count_only` and returns `{decisions:[...]}` is served by the primary
request alone (array length), so a healthy modern deployment never issues two calls.

## Hard rules
- Never request a payload whose cards carry `widget_html` for the badge.
- Never call this from `NodeInlinePanel`/`NodeInspectorDrawer`; those use the self-contained node
  detail endpoint from 076b.

## Refresh policy (`App.vue`)
| Trigger | Behavior |
| --- | --- |
| mount | immediate |
| token save/remove | immediate, and in-flight results are invalidated by generation counter |
| `sofa.run.events` frame | leading-edge coalescer: first frame runs immediately, frames inside the next 300 ms are dropped |
| unmount | generation invalidated, WS closed |

The latest-started response wins; a stale success or failure must never overwrite a newer count.
