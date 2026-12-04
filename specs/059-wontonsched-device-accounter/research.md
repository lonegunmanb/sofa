# Research: `internal/third_party/wontonsched` Device Models + `DeviceAccounter`

**Feature Directory**: `specs/059-wontonsched-device-accounter/`

## R1. Port/trim OpenWonton's device accounter instead of re-inventing it

- **Decision**: port the device model (`NodeDeviceGroup`, `DeviceInstance`, `RequestedDevice`)
  and the `DeviceAccounter` allocation loop from OpenWonton, trimmed to the pure-compute
  surface this repository needs.
- **Rationale**: OpenWonton already implements the exact semantics the blueprint freezes —
  hierarchical device-name matching, device-level constraint/affinity evaluation, healthy
  instance filtering and a global allocated-ID set. Re-implementing from scratch would
  diverge from the upstream behaviour the blueprint requires and would re-open already
  settled edge cases (MIG UUIDs, mixed-model groups, partial leases).
- **Alternatives rejected**: a clean-room rewrite (loses upstream parity); pulling the whole
  OpenWonton scheduler (brings I/O, plugins and a licence surface far beyond this slice).

## R2. Reuse `058`'s `Constraint` / `Affinity` verbatim

- **Decision**: `RequestedDevice` embeds `[]Constraint` and `[]Affinity` from
  `constraints.go`; `Satisfies` calls `Constraint.Evaluate(attrs)` and ranking calls
  `Affinity.Score(attrs)`.
- **Rationale**: slice `058` already froze the operator set, the presence rule, the
  unit-aware numeric comparison and the `[-1, 1]` affinity score. Duplicating any of that
  would violate AGENTS.md §5 ("NEVER Re-Implement `golden` capabilities" — the same
  anti-duplication principle applies to the ported scheduler primitives) and would create
  two sources of truth for constraint semantics.
- **Consequence**: malformed constraints evaluate `false` for free (058 guarantees
  `Evaluate` is total), and invalid affinities contribute `0` for free (058 guarantees
  `Score` returns `0` when `Validate` fails).

## R3. MPL-2.0 isolation

- **Decision**: keep the ported files inside `internal/third_party/wontonsched/`, each with
  the four-line SPDX/copyright header, and leave the directory `LICENSE` untouched.
- **Rationale**: openwonton is MPL-2.0 and the root repository is MIT. MPL-2.0 is
  file-scoped, so a directory-local `LICENSE` plus a per-file SPDX tag keeps the rest of the
  tree MIT. The `058` slice already established this layout; this slice adds no new licence
  text and changes no existing file.
- **Verification**: `grep -L 'SPDX-License-Identifier: MPL-2.0' <new files>` prints
  nothing, and `git diff --stat internal/third_party/wontonsched/LICENSE` is empty.

## R4. Deterministic tie-break: lexicographic instance ID

- **Decision**: rank eligible instances by group affinity score **descending**, then group
  index **ascending**, then instance `ID` **lexicographic ascending**; sort the returned
  `DeviceIDs` ascending.
- **Rationale**: affinity is a `float64` sum of `±Weight/100` terms, so exact ties are
  common (e.g. two groups with no matching affinity). Group index preserves the caller's
  declaration order, and the ID tie-break makes the choice stable regardless of map
  iteration or input ordering. Sorting the returned IDs makes the assignment trivially
  assertable and independent of the internal candidate ordering.
- **Alternatives rejected**: map iteration order (non-deterministic); "first healthy" scan
  order (couples the result to instance declaration order, which the probe in `063` does not
  guarantee); random tie-break (forbidden — no randomness).

## R5. Atomicity via a candidate buffer

- **Decision**: `Assign` builds the full candidate plan for every request against a
  *local* copy of the allocated set, and only writes the local set back to the accounter
  after every request succeeds.
- **Rationale**: the blueprint requires that a request list containing an impossible element
  returns `(nil, false)` and reserves nothing. Buffering the plan (and the set) makes the
  commit a single assignment, so a later call still sees the original free capacity.
- **Alternatives rejected**: rolling back per-request reservations on failure (error-prone
  and requires tracking which IDs to release); mutating the shared set eagerly (violates
  atomicity).

## R6. Deep copy at construction

- **Decision**: `NewDeviceAccounter` copies the group slice, each group's `Instances` slice
  and each group's `Attributes` map, and materialises the allocated set from
  `allocatedDeviceIDs`.
- **Rationale**: the caller (slice `066`) may reuse or mutate its probe snapshot after
  construction; accounting must not be corrupted by aliasing. Copying only what the
  accounter reads (vendor/type/model/attributes/instance IDs/health) keeps the copy cheap
  and total.
- **Alternatives rejected**: storing the caller's slices directly (aliasing bug); a
  `sync.RWMutex` (unnecessary — the accounter is not documented as concurrent, and the
  scheduler serialises `ClaimSlot`).
