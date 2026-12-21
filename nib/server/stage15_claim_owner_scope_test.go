package server

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

func TestClaimVerdictMatchesOwnerFullIdentity(t *testing.T) {
	req := &registry.ClaimSlotReq{
		OwnerNamespace: "team-a", OwnerKind: "sofa.node", RunID: "run-1", NodeAddr: "node.a",
	}
	cases := []struct {
		name string
		resp *registry.ClaimSlotResp
		want bool
	}{
		{
			name: "matching_full_identity",
			resp: &registry.ClaimSlotResp{
				OwnerNamespace: "team-a", OwnerKind: "sofa.node", RunID: "run-1", NodeAddr: "node.a",
			},
			want: true,
		},
		{
			name: "different_namespace",
			resp: &registry.ClaimSlotResp{
				OwnerNamespace: "team-b", OwnerKind: "sofa.node", RunID: "run-1", NodeAddr: "node.a",
			},
			want: false,
		},
		{
			name: "different_kind",
			resp: &registry.ClaimSlotResp{
				OwnerNamespace: "team-a", OwnerKind: "custom.node", RunID: "run-1", NodeAddr: "node.a",
			},
			want: false,
		},
		{
			name: "different_run",
			resp: &registry.ClaimSlotResp{
				OwnerNamespace: "team-a", OwnerKind: "sofa.node", RunID: "run-2", NodeAddr: "node.a",
			},
			want: false,
		},
		{
			name: "different_node",
			resp: &registry.ClaimSlotResp{
				OwnerNamespace: "team-a", OwnerKind: "sofa.node", RunID: "run-1", NodeAddr: "node.b",
			},
			want: false,
		},
		{
			name: "whitespace_trimmed_namespace_must_not_match",
			resp: &registry.ClaimSlotResp{
				OwnerNamespace: " team-a ", OwnerKind: "sofa.node", RunID: "run-1", NodeAddr: "node.a",
			},
			want: false,
		},
		{
			name: "whitespace_trimmed_run_must_not_match",
			resp: &registry.ClaimSlotResp{
				OwnerNamespace: "team-a", OwnerKind: "sofa.node", RunID: "run-1 ", NodeAddr: "node.a",
			},
			want: false,
		},
		{name: "nil_response", resp: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, claimVerdictMatchesOwner(req, tc.resp))
		})
	}
	assert.False(t, claimVerdictMatchesOwner(nil, &registry.ClaimSlotResp{}))
}

func TestClaimVerdictMatchesOwnerExactOptionalSubID(t *testing.T) {
	req := &registry.ClaimSlotReq{
		OwnerNamespace: "nib", OwnerKind: "demo", RunID: "obj-1", NodeAddr: "",
	}
	assert.True(t, claimVerdictMatchesOwner(req, &registry.ClaimSlotResp{
		OwnerNamespace: "nib", OwnerKind: "demo", RunID: "obj-1", NodeAddr: "",
	}), "a typed owner with optional empty SubID must match its echoed verdict")
	assert.False(t, claimVerdictMatchesOwner(req, &registry.ClaimSlotResp{
		OwnerNamespace: "nib", OwnerKind: "demo", RunID: "obj-1", NodeAddr: "node.a",
	}))
}

func TestPendingClaimRejectedErrorPreservesLegacyDiagnosticText(t *testing.T) {
	err := pendingClaimRejectedError{reason: "ClearPendingClaim rejected"}
	assert.Equal(t, "nib server: dispatcher ClearPendingClaim ClearPendingClaim rejected", err.Error())
	assert.ErrorIs(t, err, errPendingClaimRejected)

	custom := pendingClaimRejectedError{reason: "claim superseded"}
	assert.Equal(t, "nib server: dispatcher ClearPendingClaim claim superseded", custom.Error())
	assert.ErrorIs(t, custom, errPendingClaimRejected)
}
