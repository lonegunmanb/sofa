# Research: Tiered `Input Variables` store

## R1. Why a separate state key instead of extending `persistedStore`?

`config_store_v1` models Env/Secret entries whose values are opaque strings injected as container
environment variables. Input variables are typed HCL values whose JSON representation must round-trip
(arrays, objects, numbers, booleans), carry an independent sensitivity meaning, and merge with a
different precedence contract (`Global -> Namespace -> Run` for plan compilation instead of
`RunOverrides > Run > Namespace > Global` for worker env).

Folding both into one struct would force either:

- a union "kind" field and cross-kind uniqueness errors — violating the blueprint's requirement that
  same-named keys in the two stores are independent (`repo_url` may legitimately exist as both an
  Env and a variable), or
- a silent overwrite of one kind by the other — a data-loss vector.

A distinct key `vars_store_v1` makes isolation structural: two `Contains`/`Get`/`Set` cycles, zero
shared maps, zero cross-kind validation. It also lets `DeleteRunScope` detect "store never written"
without creating empty state keys.

## R2. `json.RawMessage` round-trip and normalization

`json.RawMessage` is `[]byte`, so `encoding/json` will emit it verbatim when marshalling and will
capture the raw bytes when unmarshalling. Consequences handled in code:

1. **Validity**: `json.Valid` after `bytes.TrimSpace` rejects blank values and malformed documents
   (`{`, `not-json`) before they reach state.
2. **Determinism**: `json.Compact` removes insignificant whitespace so `{ "a": 1 }` and `{"a":1}`
   compare equal across saves; `ListVars` then returns exactly the compact form for non-sensitive
   entries.
3. **Aliasing**: the caller's `[]byte` may be reused after the call, so every stored value is a fresh
   deep copy (`append([]byte(nil), ...)`); `clone()` likewise deep-copies every `json.RawMessage`
   slice so a returned document never aliases live state.
4. **Type preservation**: no unmarshal-into-`any` round-trip is used, so numbers keep their original
   literal form instead of degrading to `float64`.

## R3. Why blocking sensitivity downgrade matters

A sensitive variable's plaintext was accepted under a "write-only" promise. Overwriting it with a
non-sensitive value in the same tier would make the next `ListVars` return the new plaintext,
turning a previously-protected slot into an exfiltration channel and silently changing the security
classification of an existing key. Requiring an explicit `DeleteVar` first makes the downgrade a
deliberate, auditable two-step action. Upgrades (`false -> true`) are safe and allowed because they
only reduce exposure.

## R4. Sticky sensitivity across tiers (068 alignment)

`ResolveForNode` already treats a key as a secret if it is flagged in any tier
(`isSecretInAnyScope`). `ResolveVarsForPlan` mirrors that: the winning tier decides the *value*, but
sensitivity is a union over all considered tiers. Without stickiness, a non-sensitive Run override
of a globally-sensitive variable would let the plan compiler inject a credential into artifacts or
logs as if it were ordinary text.

## R5. `DeleteRunScope` two-store cleanup

The current implementation returns early when `store.Runs[runID]` is absent. Because variables live
in a different key, that early return would silently strand `vars_store_v1.Runs[runID]` forever —
a cross-run credential leak. The restructured flow loads both stores, deletes whichever exists,
sums `DeletedCount`, and saves only the stores it actually modified. This preserves the existing
`{DeletedCount: 0}` response for a completely unknown run while removing the early-return bug.

## R6. Reuse instead of re-implementation

- `ValidateKeyName` (HCL-identifier-compatible) is reused for names, exactly as the blueprint states.
- `normalizeAndValidateScope` is reused for scope/qualifier validation in the three CRUD RPCs.
  `ResolveVarsForPlan` deliberately does **not** use it, because it treats namespace and run as
  independent optional axes rather than a nested run-within-namespace lookup.
- `NormalizeNamespace` is reused for namespace normalization.
- `maps.Clone` semantics are mirrored by hand for the nested vars maps because values are slices
  requiring byte-level deep copies.
