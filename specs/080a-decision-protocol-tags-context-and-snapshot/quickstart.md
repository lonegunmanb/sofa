# Quickstart: 080a verification

```bash
# Targeted packages (fast inner loop)
go test ./internal/session/... ./internal/worker/... ./internal/actor/node/... -count=1

# Single new suites
go test ./internal/session/ -run 'TestRequestDecision' -count=1 -v
go test ./internal/worker/daemon/ -run 'TestScrubDecisionRequest' -count=1 -v
go test ./internal/actor/node/ -run 'TestReportNodeOutcomeOffloadsWidget|TestReportNodeOutcomeSkipsWidgetUploadForRejectedReports|TestDecisionContextSnapshot|TestRaiseTrapDecisionSetsReleaseGateCategory|TestSubmitDecisionValidatesMultiQuestionAnswers|TestSubmitDecisionRejectsOversizedAnswerText' -count=1 -v

# Full gates
gofmt -l .
go vet ./...
go test ./... -count=1
```
