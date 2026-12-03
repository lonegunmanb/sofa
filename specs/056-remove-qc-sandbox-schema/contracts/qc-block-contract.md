# Contract: `qc` Block

## Invariant

QC and Gatekeeper always execute with the owning worker's `sandbox` config. There is no
QC-specific sandbox, and no workflow input can select a different one.

## Allowed attributes

`qc` accepts exactly:

`criteria`, `harness`, `model_provider`, `model`, `profile`, `reasoning_effort`,
`permission`, `max_qc_rounds`, `max_qc_negotiation_rounds`, `max_gatekeeper_reworks`,
`tool_ids`, `tool_call_quota`, `allowed_tools`, `disallowed_tools`, `skill_directories`,
`skills`, `disabled_skills`.

`qc` accepts exactly the nested blocks `retry` and `gatekeeper` (plus `golden` meta blocks
handled by `golden.MetaNestedBlockNames`).

`sandbox` is **not** an allowed attribute.

## Rejection

Declaring `sandbox` inside `qc` fails at plan/apply decode with exactly:

```
unsupported argument "sandbox" in qc block
```

This applies to:

- `worker { qc { sandbox = <ref> } }`
- `worker { qc { sandbox = null } }`
- `dynamic_worker { workers = [{ qc = { sandbox = <ref> } }] }`
- `serialized_worker { workers = [{ qc = { sandbox = <ref> } }] }`

List elements are re-rendered as a synthesized `qc` block by
`internal/worker/spec/object_source.go` (`writeQCBlock`), so `validateNestedBlockSchema`
produces the identical message. No separate key allowlist exists.

## `.sofaplan` QC object

The exported `qc` object has no `sandbox` attribute and contains:

`criteria`, `harness`, `model_provider`, `model_provider_set`, `model`, `profile`,
`reasoning_effort`, `permission`, `max_qc_rounds`, `max_qc_negotiation_rounds`,
`max_gatekeeper_reworks`, `max_gatekeeper_reworks_set`, `gatekeepers`, `tool_ids`,
`tool_call_quota`, `allowed_tools`, `disallowed_tools`, `skill_directories`, `skills`,
`disabled_skills`, `retry`.

Apply-side decoding MUST NOT read a legacy `sandbox` key.

## Runtime binding

- `WorkerRunner.Run` sets `qcSandbox := workSandbox` and `qcIsHost := workIsHost`.
- Gatekeepers run with `sandboxruntime.GatekeeperRunSpec{Sandbox: qcSandbox}`.
- The QC session mounts and launches with `qcSandbox`.
- When the worker sandbox runtime is `host`, the existing host shallow-clone isolation is
  used for QC and Gatekeepers.
- `NodeSessionSummary.QCSession.Sandbox` equals `BlockAddress(worker.Sandbox)`.
