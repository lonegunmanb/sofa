package cli

import (
	"bytes"
	"testing"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/stretchr/testify/assert"
)

func TestPrintDecisionHintRendersTrapHumanCard(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	printDecisionHint(&buf, node.DecisionCard{
		CardID:   "dec-1",
		NodeAddr: "worker.build",
		Kind:     node.DecisionKindTrapHuman,
		Status:   node.DecisionStatusPending,
		Question: "Ship this change?",
		Context:  "agent finished the implement node",
		TrapType: "human",
		TrapName: "approval",
		TrapOptions: []node.TrapOption{
			{ID: "approve", Label: "Approve"},
			{ID: "rework", Label: "Rework", RequireFeedback: true},
		},
		CommitSHA:   "0123456789abcdef0123456789abcdef01234567",
		ArtifactIDs: []string{"art-1", "art-2"},
	})

	out := buf.String()
	for _, want := range []string{
		"dec-1",
		"Ship this change?",
		"agent finished the implement node",
		"human.approval",
		"0123456789abcdef0123456789abcdef01234567",
		"art-1",
		"art-2",
		"- approve: Approve",
		"- rework: Rework [feedback required]",
		"sofa decisions respond dec-1 --choice <option-id>",
	} {
		assert.Contains(t, out, want)
	}
}

func TestPrintDecisionHintRendersTrapPRClosedCard(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	printDecisionHint(&buf, node.DecisionCard{
		CardID:   "dec-pr-1",
		NodeAddr: "worker.build",
		Kind:     node.DecisionKindTrapPRClosed,
		Status:   node.DecisionStatusPending,
		Context:  "PR #42 closed without merge",
		TrapType: "github_pr",
		TrapName: "ship",
	})

	out := buf.String()
	assert.Contains(t, out, "PR #42 closed without merge")
	assert.Contains(t, out, "continue_rework")
	assert.Contains(t, out, "abort_run")
	assert.Contains(t, out, "sofa decisions respond dec-pr-1 --choice <continue_rework|abort_run>")
}
