package runner

// FormatSquashCommitMessageForTest exposes the deterministic publication message helper to the
// external test package. Test-only: this file is not part of the production API.
func FormatSquashCommitMessageForTest(runID, nodeAddr string, epoch uint64, baseSHA, sourceHeadSHA string) string {
	return formatSquashCommitMessage(runID, nodeAddr, epoch, baseSHA, sourceHeadSHA)
}
