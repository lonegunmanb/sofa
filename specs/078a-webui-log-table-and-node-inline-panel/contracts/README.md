# Contracts: `078a`

Four frozen contracts:

- [`log-table-contract.md`](./log-table-contract.md) — `LogTable.vue` props, DOM/test ids, windowing
  math, resizer behaviour, mobile layout.
- [`log-stream-accumulator.md`](./log-stream-accumulator.md) — `createLogStreamAccumulator`
  semantics and complexity.
- [`node-inline-panel-contract.md`](./node-inline-panel-contract.md) — `NodeInlinePanel.vue` props,
  required/forbidden requests, tabs, Teleport modality.
- [`artifact-preview-streaming.md`](./artifact-preview-streaming.md) — 200 KiB cutoff, cancel, and
  conditional JSON parsing.

All four are normative for this slice. Changing a contract requires amending this directory first.
