# Contract — QC Severity, Ledger, and Negotiation Budget

## QC Tool Schema

`sofa_qc_open_issues.issues[*].severity` accepts:

```json
{
  "type": "string",
  "enum": ["blocker", "suggestion"]
}
```

`blocker` is reserved for real engineering defects, security/isolation invariant failures,
missing tests, gate failures, and out-of-scope modifications. Documentation, wording, and
style observations use `suggestion` and do not block `pass`.

`sofa_qc_submit_verdict` semantics:

- `pass`: accepted when zero unresolved blockers exist; open suggestions are allowed.
- `revise`: accepted only when at least one unresolved blocker exists.

## HCL

```hcl
qc {
  max_qc_negotiation_rounds = 10
}
```

Rules:

- omitted or `null` -> `10`
- `0` -> valid, future negotiation disabled
- negative -> error
- fractional or string -> error
- unknown attribute remains rejected by the existing QC schema

The same attribute is accepted by object-form `dynamic_worker.qc`.

## `.sofaplan`

The worker QC object contains:

```json
{
  "max_qc_negotiation_rounds": 10
}
```

When absent from a legacy archive, apply evaluation supplies `10`. Planner export always
emits the effective value, including `0`.

## Recovery Prompt

After checkpoint recovery, if and only if at least one open blocker exists, the first Work
turn equals the original Work prompt followed by:

- all unresolved issue details, including severity and evidence;
- deterministic review history with all rounds and negotiation entries.

With no open blocker, the first Work turn equals the original prompt.

## Explicit Exclusion

This contract does not expose or implement negotiation-phase tools, state transitions, or
tool locking.
