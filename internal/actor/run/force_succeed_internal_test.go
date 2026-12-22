package run

import "testing"

func TestForceSucceedFailedAfterStepGuard(t *testing.T) {
	stepFailure := &nodeStateRecord{AfterSteps: []AfterStepRecord{{Address: "action.tool.publish", Status: StatusFailed}}}
	if got := forceSucceedFailedAfterStep(stepFailure); got != "action.tool.publish" {
		t.Fatalf("expected failed after step address, got %q", got)
	}
	errorPrefix := &nodeStateRecord{ErrorMessage: "after step action.tool.publish failed: exit 1"}
	if got := forceSucceedFailedAfterStep(errorPrefix); got == "" {
		t.Fatalf("expected error-prefixed after step failure to be detected")
	}
	if got := forceSucceedFailedAfterStep(&nodeStateRecord{ErrorMessage: "worker failed"}); got != "" {
		t.Fatalf("ordinary worker failure must not look like an after-chain failure: %q", got)
	}
}
