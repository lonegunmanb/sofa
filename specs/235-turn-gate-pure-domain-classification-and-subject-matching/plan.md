# Slice 235 Plan — Pure TurnGate Domain

## Steps

1. Add pure value types (`types.go`): categories/enums, observation channels,
   `ReadOnlyExecMode`, `HostToolBarrierPolicy`, manifest/spec values, slot
   fingerprints, observations, decisions, and correlation/reclaim result values.
   All slices are cloned at boundaries; no pointers to mutable state.
2. Add manifest policy (`manifest.go`): `MergeCategory`, manifest tool lookup
   (builtins, generic host tools, MCP read-only whitelist), generic barrier policy
   from `HostToolSpec.RequiresNonHostDrain`, graded read-only decision with
   dual-channel quota rollback, subagent parent-bucket rule, pause gate, and
   bounded META draft exemption.
3. Add subject extraction (`subject.go`): canonical tool families, string and
   `[]string` shell command parsing with shell-wrapper stripping, patch header and
   `changes[].path`/`path_arg_keys` extraction, lexical `workDir`-relative path
   normalization, `web_search` query and MCP/generic canonical JSON SHA-256.
4. Add correlation (`correlate.go`): Tier-1 ID short-circuit before argument
   parsing, Tier-2 dual-fingerprint binding, empty-subject unique same-family
   `STREAM_START` fallback (`count == 1`), no-steal behavior, isolated orphan
   completion ignore, and slot update helpers.
5. Add policy (`policy.go`): four-condition orphan reclaim after flush ACK,
   quota rollback helper, bounded META exemption, advisory append/consume/preserve
   helpers, handoff guidance text with injected checkpoint-tool name, and
   post-tool-context capability policy.
6. Add `correlate_test.go` and `policy_test.go` covering realistic Codex/Copilot/
   Claude/AGY fixtures plus negative, idempotency, and backward-compatibility
   adversarial cases.
7. Run focused tests, race tests, hookspurity, nibboundary, and golangci-lint.

## Old-Path Parity Table

| Legacy behavior (`nib/session`) | New pure domain primitive | Parity requirement |
| --- | --- | --- |
| `isReadOnlyBuiltInTool` case-insensitive allowlist | `LookupTool` builtin specs + `EvaluateReadOnlyPolicy` | Registered READ/META allowed; unknown/MCP non-whitelist denied |
| Read-only hard deny for WRITE | `MergeCategory` + `ReadOnlyDecision` | WRITE always denied in every `ReadOnlyExecMode` |
| Read-only EXEC handling | `ReadOnlyExecAllow` / `ReadOnlyExecDeny` / `ReadOnlyExecPureReadOnly` | Allow permits EXEC; Deny and PureReadOnly deny EXEC |
| `gateToolFamily` shell/apply_patch/web_search aliases | `CanonicalToolFamily` | Codex `Bash`/`shell`, apply_patch, web_search normalize identically |
| Shell wrapper parsing (`sh/bash/powershell/pwsh -c/-lc/-Command`) | `ExtractSubject` + shell tokenizer | String and `[]string` commands produce same subject |
| Path canonicalization relative working dir | `NormalizeSubjectPath` | `/workspace/a.go`, `./a.go`, `a.go` match |
| `apply_patch` file headers and `changes[].path` | `ExtractSubject` path collection | All patch/changes paths contribute deterministic subject |
| Unique reservation fallback / no cross-argument stealing | `CorrelateObservation` Tier-1/2/3 | ID match short-circuits; non-empty mismatch never steals |
| Four orphan conditions after FlushAck | `ReclaimOrphansAfterFlushAck` | Only exact four-condition slots become `ABANDONED_PRE_EXEC` |
| Advisory queue dedupe/single consume/removal | `AppendAdvisoryContext`, `ConsumeAdvisoryContext`, `DeliverAdvisory` | Duplicate not appended; consumed once; preserved when !SupportsPostToolContext |
| Handoff deny messages | `HandoffDenialReason` | Uses injected checkpoint tool name, ready message says stop calling tools |
| Hardcoded host-tool drain checks | `HostToolBarrierPolicyFor` | Driven by `RequiresNonHostDrain`, zero `"sofa_*"` literals |

## Risks

- Over-eager fallback could steal concurrent slots: mitigated by requiring empty
  subject on `STREAM_START` and exactly one un-started same-family/category slot.
- Over-eager orphan reclaim could kill live tools: mitigated by all four strict
  conditions and `!Completed`.
- Path/command canonicalization differences across plugins: mitigated by shared
  tokenizer/normalizer and realistic cross-plugin fixtures.
- Hookspurity/cognitive limits: split every operation into small helpers.
