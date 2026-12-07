# Data model: Slice 126

## 1. IR additions (`internal/specgen/ir.go`)

The TLA+ backend needs record domains for message/lease/reminder sets, which the Go backend did not
require.

```go
// StructFieldIR is one field of a spec-declared payload/record struct.
type StructFieldIR struct {
	Name string // Go field name, for example TicketID
	Type string // rendered TLA+ leaf type, for example STRING
}

// StructIR is a spec-declared struct that the TLA+ backend renders as a record set.
type StructIR struct {
	Name   string
	Fields []StructFieldIR
}

type ActorSpecIR struct {
	// …
	Structs []StructIR
}

func (ir *ActorSpecIR) Struct(name string) (StructIR, bool)
```

`RPCBindingIR.Reminder` and `ActionIR.Reminder` carry the `//sofa:rpc … reminder=<name>` metadata so a
reminder-driven action can render its `\E rem \in {r \in reminders : r.name = "<name>"}` binder.

## 2. Generated TLA+ model (in memory → files)

| Artifact | Shape |
| :--- | :--- |
| `<Module>.tla` | `---- MODULE <Module> ----` … `====`, deterministic (sorted keys, no timestamps) |
| `<Module>.cfg` | `SPECIFICATION Spec`, `INVARIANTS` block, `PROPERTIES` block |

Module-level symbols:

| Symbol | Meaning |
| :--- | :--- |
| `<Set> == {"a", "b"}` | `//tla:model_set` domain |
| `MaxXxx == n` | `//tla:bound` constant; default `MaxInFlightProbes = 1`, `MaxNonce = MaxInFlightProbes + 2` |
| `ClampMaxXxx(v) == IF v <= MaxXxx THEN v ELSE MaxXxx` | keeps a monotonic counter inside the finite domain |
| `LeaseSet`, `MessageSet`, `ReminderSet`, `ProbeSet` | record sets derived from `StructIR` / `s.Emit` / `s.ScheduleReminder` |
| `VARIABLES state, outbox, network, reminders, probes, sf_<act>_{pc,wake,arg}` | the whole model state |
| `vars == <<…>>` | the stuttering frame |
| `StateSet == [field : domain, …]` | `TypeOK`'s record domain |
| `CanonicalizeState(raw, nextProbes, nextReminders)` | zero-ABA reduction operator |
| `EmittedFor_<Method>(_, _)` | `RECURSIVE` operator folding a batched `s.Emit` loop |
| `Stage0_<Method>` / `<Method>_Resume` | single-flight cut point |
| `PublishHeadOutbox` / `SettleNetworkMsg(m)` / `RetryHeadOutbox` | head-ordered channel protocol |
| `Next`, `Spec` | transitions and the temporal formula |
| `Inv_<Name>`, `Live_<Name>` | spec invariants/properties (rendered into the `.cfg`) |

## 3. `tlcrunner.ModelArtifact`

```go
type ModelArtifact struct {
	Name        string   // module name, for example Merge
	Kind        string   // "single" | "compose"
	Actors      []string // production actor types the model covers
	SourceSpecs []string // repo-relative spec paths (absolute when outside the root)
	TLAFile     string   // repo-relative generated path (absolute when outside the root)
	CFGFile     string   // repo-relative generated path (absolute when outside the root)
	Dir         string   // absolute directory holding this model
	GoFiles     []string // repo-relative generated *.gen.go artifacts this model owns
	TLA, CFG    []byte   // exact bytes that were/would be written
}

func (m ModelArtifact) Fingerprint() string // ComputeModelArtifactSHA256(m.TLA, m.CFG)
```

`GoFiles` widens *selection* only: `AffectedModelNames` treats a changed `*.gen.go` as a change to its
model, while `Fingerprint` keeps hashing the TLA+ text alone so the ledger never depends on files the
model does not consist of.

## 4. `proofs.lock.json`

```json
{
  "schema_version": 1,
  "tla2tools_sha256": "d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5",
  "models": {
    "Merge": {
      "kind": "single",
      "actors": ["MergeActor"],
      "source_specs": ["contracts/actors/merge_spec.go"],
      "tla_file": "verification/tla/generated/Merge.tla",
      "cfg_file": "verification/tla/generated/Merge.cfg",
      "artifact_sha256": "<sha256(normalizeLF(tla) + \"\\n---CFG---\\n\" + normalizeLF(cfg))>",
      "distinct_states": 14820
    }
  }
}
```

Invariants enforced by `Marshal`/`ParseLock`:

1. `models` keys are sorted; every string slice inside a record is sorted, so re-marshalling a parsed
   ledger is byte-identical.
2. No `verified_at`, no durations, no host paths — the ledger contains only spec-derived data.
3. `artifact_sha256` is computed over LF-normalised text, so CRLF checkouts hash identically.
4. `distinct_states` is informational: it is recorded so a reviewer can see the exploration actually
   grew or shrank, and `--update-lock` refreshes it on every real run.

## 5. `tlcrunner.Lock` Go shape

```go
type Lock struct {
	SchemaVersion   int                   `json:"schema_version"`
	TLA2ToolsSHA256 string                `json:"tla2tools_sha256"`
	Models          map[string]LockModel  `json:"models"`
}

type LockModel struct {
	Kind           string   `json:"kind"`
	Actors         []string `json:"actors"`
	SourceSpecs    []string `json:"source_specs"`
	TLAFile        string   `json:"tla_file"`
	CFGFile        string   `json:"cfg_file"`
	ArtifactSHA256 string   `json:"artifact_sha256"`
	DistinctStates int64    `json:"distinct_states"`
}
```

`Lock.Marshal()` normalises every slice with `sortedCopy`; `ParseLock` rejects a missing
`schema_version` so a hand-written file cannot masquerade as a ledger.

## 6. `tlcrunner.Decision` / `Report`

```go
type Decision struct {
	Name   string
	Kind   string
	Verify bool     // false ⇒ SKIP
	Reason string   // human-readable, deterministic
}

type Report struct {
	Decisions []Decision
	Results   []Result // only the models that actually ran TLC
	Verified  int
	Skipped   int
}
```

`Reason` values are fixed strings so tests and CI logs can assert on them, in precedence order:
`forced by --force`, `proofs.lock.json is missing`, `pinned tla2tools.jar fingerprint changed`,
`model is not recorded in proofs.lock.json`, `regenerated artifact fingerprint drifted`,
`touched actor in the interaction graph`, and finally
`SKIP (proofs.lock.json fingerprint matched)` (exported as `SkipMessage`).
