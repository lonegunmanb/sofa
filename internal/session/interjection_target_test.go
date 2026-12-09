package session_test

import (
	"errors"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeInterjectionTarget(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "omitted defaults to worker", raw: "", want: session.InterjectionTargetWorker},
		{name: "blank defaults to worker", raw: "   ", want: session.InterjectionTargetWorker},
		{name: "worker", raw: "worker", want: session.InterjectionTargetWorker},
		{name: "qc", raw: "qc", want: session.InterjectionTargetQC},
		{name: "both", raw: "both", want: session.InterjectionTargetBoth},
		{name: "case and space tolerant", raw: " BOTH ", want: session.InterjectionTargetBoth},
		{name: "unknown role", raw: "gatekeeper", wantErr: true},
		{name: "worker typo", raw: "workers", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := session.NormalizeInterjectionTarget(tc.raw)
			if tc.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, session.ErrInvalidInterjectionTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestInterjectionDeliveryRoles(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{session.InterjectionTargetWorker}, session.InterjectionDeliveryRoles(""))
	assert.Equal(t, []string{session.InterjectionTargetQC}, session.InterjectionDeliveryRoles("qc"))
	assert.Equal(t, []string{session.InterjectionTargetWorker, session.InterjectionTargetQC},
		session.InterjectionDeliveryRoles("both"))
	assert.Equal(t, []string{session.InterjectionTargetWorker}, session.InterjectionDeliveryRoles("nonsense"),
		"an unknown target falls back to the historical worker-only behaviour")
}

func TestInterjectionTargetIncludesRole(t *testing.T) {
	t.Parallel()

	assert.True(t, session.InterjectionTargetIncludesRole("", "worker"))
	assert.False(t, session.InterjectionTargetIncludesRole("", "qc"))
	assert.True(t, session.InterjectionTargetIncludesRole("qc", "qc"))
	assert.False(t, session.InterjectionTargetIncludesRole("qc", "worker"))
	assert.True(t, session.InterjectionTargetIncludesRole("both", "worker"))
	assert.True(t, session.InterjectionTargetIncludesRole("both", "qc"))
	// "both" is not a session: an ownerless drain role is treated as the worker.
	assert.True(t, session.InterjectionTargetIncludesRole("worker", "both"))
	assert.False(t, session.InterjectionTargetIncludesRole("qc", "both"))
}

func TestInterjectionTargetsFullyDelivered(t *testing.T) {
	t.Parallel()

	assert.False(t, session.InterjectionTargetsFullyDelivered("both", nil))
	assert.False(t, session.InterjectionTargetsFullyDelivered("both", []string{"worker"}))
	assert.True(t, session.InterjectionTargetsFullyDelivered("both", []string{"worker", "qc"}))
	assert.True(t, session.InterjectionTargetsFullyDelivered("", []string{"worker"}))
	assert.False(t, session.InterjectionTargetsFullyDelivered("qc", []string{"worker"}))
}

func TestFilterConversationForRole(t *testing.T) {
	t.Parallel()

	entries := []session.ConversationEntry{
		{ID: "1", Kind: session.ConversationKindHumanMessage, Text: "legacy worker message"},
		{ID: "2", Kind: session.ConversationKindHumanMessage, Text: "worker only", Target: "worker"},
		{ID: "3", Kind: session.ConversationKindHumanMessage, Text: "qc only", Target: "qc"},
		{ID: "4", Kind: session.ConversationKindHumanMessage, Text: "for both", Target: "both"},
		{ID: "5", Kind: session.ConversationKindAgentReply, Text: "agent reply"},
	}

	worker := session.FilterConversationForRole(entries, "worker")
	require.Len(t, worker, 4)
	assert.Equal(t, []string{"legacy worker message", "worker only", "for both", "agent reply"},
		[]string{worker[0].Text, worker[1].Text, worker[2].Text, worker[3].Text})

	review := session.FilterConversationForRole(entries, "qc")
	require.Len(t, review, 3)
	assert.Equal(t, []string{"qc only", "for both", "agent reply"},
		[]string{review[0].Text, review[1].Text, review[2].Text})

	assert.Empty(t, session.FilterConversationForRole(nil, "qc"))
}

func TestNormalizeInterjectionTargetErrorMessage(t *testing.T) {
	t.Parallel()

	_, err := session.NormalizeInterjectionTarget("Reviewer")
	require.Error(t, err)
	assert.True(t, errors.Is(err, session.ErrInvalidInterjectionTarget))
	assert.Contains(t, err.Error(), "Reviewer")
}
