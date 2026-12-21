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
		{name: "nil_response", resp: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, claimVerdictMatchesOwner(req, tc.resp))
		})
	}
	assert.False(t, claimVerdictMatchesOwner(nil, &registry.ClaimSlotResp{}))
}
