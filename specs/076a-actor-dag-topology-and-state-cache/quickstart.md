# Quickstart: 076a response shapes

## `GetRunState` — topology fields

```json
{
  "run_id": "run-1",
  "nodes": [
    {
      "addr": "worker.a",
      "kind": "worker",
      "status": "SUCCEEDED",
      "depends_on": ["source.project"]
    },
    {
      "addr": "dynamic_worker.fanout",
      "kind": "dynamic_worker",
      "status": "RUNNING",
      "depends_on": ["worker.a"]
    },
    {
      "addr": "dynamic_worker.fanout[key-1]",
      "kind": "dynamic_worker",
      "status": "SUCCEEDED",
      "depends_on": ["dynamic_worker.fanout"],
      "parent_dynamic_addr": "dynamic_worker.fanout"
    },
    {
      "addr": "serialized_worker.chain[key-0]",
      "kind": "serialized_worker",
      "status": "SUCCEEDED",
      "depends_on": ["dynamic_worker.fanout"],
      "parent_dynamic_addr": "serialized_worker.chain"
    },
    {
      "addr": "serialized_worker.chain[key-1]",
      "kind": "serialized_worker",
      "status": "RUNNING",
      "depends_on": ["dynamic_worker.fanout[key-0]"],
      "parent_dynamic_addr": "serialized_worker.chain"
    },
    {
      "addr": "module.sub",
      "kind": "module",
      "status": "SUCCEEDED"
    },
    {
      "addr": "module.sub.worker.root",
      "kind": "worker",
      "status": "SUCCEEDED",
      "depends_on": ["module.sub"]
    },
    {
      "addr": "merge.main",
      "kind": "merge",
      "status": "WAITING_HUMAN",
      "depends_on": ["dynamic_worker.fanout"]
    }
  ],
  "trap_decisions": [
    {
      "id": "card-1",
      "node_addr": "merge.main",
      "status": "PENDING",
      "title": "Merge requires human review",
      "trap_addr": "trap.human.review"
    }
  ]
}
```

Notes:

- `depends_on` contains only DAG nodes. `source.*`, `sandbox.*`, `harness.*`,
  `model_provider.*`, `go_tool.*`, `external_tool.*`, `mcp_server.*`, `action.*`, and `trap.*`
  never appear.
- `parent_dynamic_addr` is present only on expanded dynamic/serialized instances.

## `ListDecisions` request

```json
{ "status": "PENDING" }
```

Response (only open human gates; `SUCCEEDED`/`PENDING`/`FAILED` workers are not queried):

```json
{
  "decisions": [
    {
      "id": "card-1",
      "node_addr": "merge.main",
      "status": "PENDING",
      "title": "Merge requires human review"
    },
    {
      "id": "card-7",
      "node_addr": "worker.review",
      "status": "PENDING",
      "title": "Approve plan"
    }
  ]
}
```

## Cold activation accounting

| Call sequence | `GetActorState` RPCs |
|---|---|
| `Contains("run")` then `Get("run")` | 1 |
| `Get("missing")` then `Contains("missing")` | 1 |
| `Set` → `Save` → `Get` | 0 |
