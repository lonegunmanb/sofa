# UI Contract: DAG inline compact terminal

**Feature**: `specs/issue-17b-webui-dag-inline-card-and-autoscroll/`

This contract is frozen for the slice. Tests in `LogTable.spec.ts`, `NodeInlinePanel.spec.ts` and
`DagCanvas.spec.ts` are the executable form.

## 1. DOM / test-id contract

`web/src/components/LogTable.vue`, in BOTH `compact=false` and `compact=true`:

| Selector | Requirements |
| --- | --- |
| `[data-testid="node-log-viewer"]` | root; keeps `.log-viewer` and `.custom-scroll`; carries `.is-compact` iff `compact` |
| `table.log-table` | always a real `<table>` with `<colgroup>`, `<thead>`, `<tbody>` |
| `tbody` | contains `tr.log-row` rows (plus at most one `tr.log-banner-row`) |
| `tr.log-row` | exactly one per visible line |
| `td.log-prefix[data-testid="log-prefix"]` | one per visible line |
| `td.log-tool[data-testid="log-tool"]` | one per visible line; empty text when no tool |
| `td.log-message[data-testid="log-message"]` | one per visible line |
| `[data-testid="log-load-older"]` | present when `hiddenCount > 0` |
| `[data-testid="log-col-resizer-prefix"]`, `[data-testid="log-col-resizer-tool"]` | non-compact mode keeps them in the sticky `<thead>` |
| `[data-testid="log-jump-latest"]` | rendered iff `!follow && displayLines.length > 0`; click resumes follow |

`web/src/components/NodeInlinePanel.vue`:

| Selector | Requirements |
| --- | --- |
| `[data-testid="node-inline-panel"]` | root, flex column, `overflow: hidden`, `--log-viewer-max-height: none` |
| `[data-testid="inline-panel-logs"]`, `[data-testid="inline-panel-diary"]`, `[data-testid="inline-panel-actions"]` | all three mounted, toggled with `v-show` |
| `[data-testid="log-load-all"]` | `v-if="logsTruncated"` inside `.inline-tab-tools` |
| `[data-testid="log-fullscreen"]` | always mounted, hidden with `v-show="activeTab === 'logs'"` (never `v-if`) |
| `[data-testid="inline-refresh"]` | kept in the tab tool group |
| `.logs-toolbar` | MUST NOT exist |
| inline `LogTable` | `:compact="true"`, `:active="activeTab === 'logs' && active !== false && !fullscreen"` |
| fullscreen `LogTable` | `:active="fullscreen"`, `:compact` defaults to `false` |

`web/src/components/DagCanvas.vue`:

| Selector | Requirements |
| --- | --- |
| `.mod-badge` | rendered only when `item.modulePrefix` is non-empty |
| `v-memo` of a node card | includes `expandedRevisionOf(item.id)` after `dimClassOf(item)` |

## 2. CSS contract

1. No unconditional `.log-table { display: ... }` and no `:deep(.log-table)` display override in
   `NodeInlinePanel.vue`. The only legal display overrides are selectors containing
   `.log-viewer.is-compact` or rules nested inside an `@media` query.
2. Compact block (`.log-viewer.is-compact`):
   - hide `.col-resizer` and `.log-table thead`;
   - `.log-table`, `colgroup`, `col`, `tbody` -> `display: block; width: 100% !important`;
   - `.log-row` -> `display: flex; flex-wrap: wrap; align-items: center`;
   - `.log-prefix` -> `0.68rem`, muted, `max-width: 72%`;
   - `.log-tool` -> `0.66rem`, cyan chip, `:empty { display: none }`;
   - `.log-message` -> `flex: 0 0 100%; width: 100%`, `0.76rem`, monospace, `:empty { display: none }`.
3. Non-compact keeps `table-layout: fixed`, `<colgroup>`, sticky `<thead>`, draggable resizers, and
   an explicit monospace stack on `.log-message`.
4. `.log-jump-latest` is a sticky bottom-centre pill (`position: sticky; bottom: 0.4rem`), z-index 2.
5. `.logs-toolbar` styles are removed with the markup.

## 3. Behavior contract

### Follow-to-bottom (`LogTable`)

1. On mount, if `active && follow`, `scrollTop` becomes `scrollHeight`.
2. On every tail signature change (line count, tail key, tail text length) while `active && follow`,
   one rAF-scheduled scroll to the bottom runs; watchers use `flush: 'post'`.
3. Passive `scroll`:
   - `distance <= 32` -> `follow = true`;
   - `distance > 32` but the bottom grew (`scrollHeight > lastScrollHeight`) and
     `scrollTop >= lastScrollTop` -> keep following and schedule a frame (burst-race fix);
   - otherwise -> `follow = false` and cancel the queued frame.
4. Manual scroll up shows `log-jump-latest`; further tail changes never move `scrollTop`.
5. Returning within 32 px or clicking `log-jump-latest` restores following and hides the pill.
6. `active = false` cancels/ignores everything; `active = true` reschedules.

### Live ingestion (`NodeInlinePanel`)

1. `ingestLive` locates the previous `lastLiveItem` by identity from the tail of `props.liveLogs`.
2. Frames after it are sliced and processed; `lastLiveItem` becomes the new tail.
3. A capped/spliced parent bucket (length constant at 2000) therefore keeps delivering frames
   2001..N.
4. `loadLogs` and a `[runId, nodeAddr]` change reset the baseline to `null` and re-drain the bucket
   through the archive dedup map.

### Revision passthrough (`DagCanvas` / `RunDetailView`)

1. `expandedRevisions` defaults to `{}`; absent means revision `0`.
2. Only expanded cards get a non-zero revision; collapsed cards stay `0`.
3. A revision change re-renders exactly that card's `<slot name="expanded">`.
4. Camera-only updates never re-render the graph (QC-006).
