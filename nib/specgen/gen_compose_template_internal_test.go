package specgen

import (
	"strings"
	"testing"
)

// TestMergeTemplateBindsPatternData prevents the merge skeleton from regressing
// to hard-coded actor lanes or unused replacement keys.
func TestMergeTemplateBindsPatternData(t *testing.T) {
	t.Parallel()

	for _, placeholder := range []string{
		"%OWNER_OUTBOX%", "%REGISTRY_OUTBOX%", "%RESULT_OP%", "%NOTICE_OP%",
	} {
		if !strings.Contains(composeModuleTemplate, placeholder) {
			t.Fatalf("merge template does not bind %s from pattern data", placeholder)
		}
	}
	for _, hardcoded := range []string{
		"merge_outbox", "registry_outbox", "MergeResult", "OnWorkerDead",
	} {
		if strings.Contains(composeModuleTemplate, hardcoded) {
			t.Fatalf("merge template still hard-codes %s", hardcoded)
		}
	}
}
