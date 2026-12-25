package runner

// applyResumeQCBudget resets the carried-over QC round counters when resuming a node from a
// checkpoint so the resumed attempt gets a fresh negotiated round budget.
func applyResumeQCBudget(st *runState, req NodeExecutionRequest) {
	if st == nil || !req.ResumeInheritedCheckpoint || !req.ResetQCRounds {
		return
	}
	st.resumeRound = 0
	st.qcRound = 0
	if st.qcLedger != nil {
		st.qcLedger.ResetRoundForNewEpoch()
	}
}
