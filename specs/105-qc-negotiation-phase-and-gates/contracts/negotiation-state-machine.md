# Contract: WorkerRunner Negotiation State Machine

1. On `verdict.Decision == "revise"` and `qcRound < MaxQCRounds`, persist the ledger.
2. If `MaxQCNegotiationRounds == 0`, retain direct rework behavior.
3. Otherwise initialize accepted IDs and set pending disputes to all open blockers.
4. For negotiation round `1..`:
   - Resume the Worker session in negotiation-only mode.
   - Require valid `sofa_qc_respond_review`.
   - If no disputes remain, unlock Work and rework remaining open blockers.
   - If the current dispute exceeds the budget, persist and return `StatusFailed`.
   - Resume QC in read-only mode and require `sofa_qc_resolve_disputes`.
   - Persist the updated ledger.
   - If no rulings are upheld and no blocker remains, break directly to publish.
   - If no rulings are upheld and blockers remain, unlock Work and rework them.
   - Otherwise use upheld IDs as the next pending dispute set.
