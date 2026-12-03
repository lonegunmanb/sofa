# Requirements Checklist: 056-remove-qc-sandbox-schema

## Spec quality

- [x] Goal and non-goals are explicit (no shared epoch container, no `merge.target_branch`, no web/UI).
- [x] The rejection error string is frozen verbatim.
- [x] The binding invariant is frozen.
- [x] Acceptance scenarios cover block form and list-element object form.
- [x] Acceptance scenarios cover `dynamic_worker` and `serialized_worker`.
- [x] Requirements are testable and unambiguous.
- [x] Scope avoids re-implementing `golden` capabilities.
- [x] No second QC key allowlist is introduced.

## Plan quality

- [x] Constitution Check covers Principles I-VI with evidence.
- [x] Complexity Tracking is empty (no exceptions requested).
- [x] File scope table lists every modified production file.
- [x] Verified-unchanged files are recorded instead of invented changes.

## Task quality

- [x] Every story lists RED test tasks before GREEN implementation tasks.
- [x] Dependency order is explicit.
- [x] Verification gates mirror the slice blueprint §6.
- [x] All boxes ticked before completion.
