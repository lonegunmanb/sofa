package worker

import "testing"

func TestIssue113SidecarOwnerMatch_ExactOwnership(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		subID   string
		node    string
		matches bool
	}{
		{name: "exact node", subID: "worker.a", node: "worker.a", matches: true},
		{name: "diverge candidate is isolated", subID: "worker.a:diverge:candidate-1", node: "worker.a", matches: false},
		{name: "arbitrary suffix is isolated", subID: "worker.a:other", node: "worker.a", matches: false},
		{name: "empty sub id", subID: "", node: "worker.a", matches: false},
		{name: "empty node", subID: "worker.a", node: "", matches: false},
		{name: "different node", subID: "worker.b", node: "worker.a", matches: false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := sidecarOwnerMatchesNode(tc.subID, tc.node); got != tc.matches {
				t.Fatalf("sidecarOwnerMatchesNode(%q, %q) = %v, want %v", tc.subID, tc.node, got, tc.matches)
			}
		})
	}
}
