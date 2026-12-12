package config

import (
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/zclconf/go-cty/cty"
)

func refTraversal(root string, steps ...hcl.Traverser) hcl.Traversal {
	tr := hcl.Traversal{hcl.TraverseRoot{Name: root}}
	return append(tr, steps...)
}

func refAttr(name string) hcl.TraverseAttr {
	return hcl.TraverseAttr{Name: name}
}

func TestReferencedBlockAddressThreeSegments(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		traversal hcl.Traversal
		addr      string
	}{
		"bare": {
			traversal: refTraversal("action", refAttr("tool"), refAttr("list_files")),
			addr:      "action.tool.list_files",
		},
		"index_after_name": {
			traversal: refTraversal(
				"action", refAttr("tool"), refAttr("list_files"), hcl.TraverseIndex{Key: cty.StringVal("k")},
			),
			addr: "action.tool.list_files",
		},
		"output_after_name": {
			traversal: refTraversal(
				"action", refAttr("github_pr"), refAttr("upsert_pr"), refAttr("url"),
			),
			addr: "action.github_pr.upsert_pr",
		},
	}
	for name, tc := range cases {
		tc := tc
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			addr, ok := referencedBlockAddress(tc.traversal)
			assert.True(t, ok)
			assert.Equal(t, tc.addr, addr)
		})
	}
}

func TestReferencedBlockAddressReservesTrap(t *testing.T) {
	t.Parallel()

	addr, ok := referencedBlockAddress(refTraversal("trap", refAttr("tool"), refAttr("x")))
	assert.True(t, ok)
	assert.Equal(t, "trap.tool.x", addr)
}

func TestReferencedBlockAddressTwoSegmentUnchanged(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		traversal hcl.Traversal
		addr      string
	}{
		"sandbox":        {refTraversal("sandbox", refAttr("dev")), "sandbox.dev"},
		"worker":         {refTraversal("worker", refAttr("build")), "worker.build"},
		"source_output":  {refTraversal("source", refAttr("repo"), refAttr("url")), "source.repo"},
		"two_seg_action": {refTraversal("action", refAttr("tool")), ""},
	}
	for name, tc := range cases {
		tc := tc
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			addr, ok := referencedBlockAddress(tc.traversal)
			if tc.addr == "" {
				assert.False(t, ok)
				return
			}
			assert.True(t, ok)
			assert.Equal(t, tc.addr, addr)
		})
	}
}
