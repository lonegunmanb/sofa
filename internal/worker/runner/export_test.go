package runner

// QCRoundWorkspaceRemoval exposes the disposable per-round QC workspace removal seam to the
// external test package. The removal runs as root in CI, where permissions cannot make
// os.RemoveAll fail, so a failing cleanup has to be injected to prove the runner reports it
// instead of discarding it. Test-only: this file is not part of the production API.
var QCRoundWorkspaceRemoval = &removeQCWorkspaceDir

// FormatSquashCommitMessageForTest exposes the deterministic publication message helper to the
// external test package. Test-only: this file is not part of the production API.
func FormatSquashCommitMessageForTest(runID, nodeAddr string, epoch uint64, baseSHA, sourceHeadSHA string) string {
	return formatSquashCommitMessage(runID, nodeAddr, epoch, baseSHA, sourceHeadSHA)
}
