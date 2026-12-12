package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSOFAURIPathDecodesEachSegmentExactlyOnce pins C4's decode-once rule: the escaped path is split
// before decoding, so an encoded separator stays inside its segment and an encoded literal `%` is
// not decoded twice.
func TestSOFAURIPathDecodesEachSegmentExactlyOnce(t *testing.T) {
	cases := []struct {
		name string
		uri  string
		want []string
	}{
		{
			name: "static resource",
			uri:  "sofa://workers/capacity",
			want: []string{"workers", "capacity"},
		},
		{
			name: "plain node address",
			uri:  "sofa://runs/run_116/nodes/worker.alpha/timeline",
			want: []string{"runs", "run_116", "nodes", "worker.alpha", "timeline"},
		},
		{
			// The one case that matters: an address carrying an encoded separator, an encoded
			// literal `%` and an encoded space must round-trip unchanged.
			name: "encoded separator percent and space",
			uri:  "sofa://runs/run_116/nodes/worker%2Fdeep%25node%20alpha/timeline",
			want: []string{"runs", "run_116", "nodes", "worker/deep%node alpha", "timeline"},
		},
		{
			name: "literal percent survives a single decode",
			uri:  "sofa://runs/run_116/artifacts/art%2525",
			want: []string{"runs", "run_116", "artifacts", "art%25"},
		},
		{
			name: "multi-byte runes",
			uri:  "sofa://runs/run_116/nodes/worker.%E4%BD%9C%E4%B8%9A/timeline",
			want: []string{"runs", "run_116", "nodes", "worker.\u4f5c\u4e1a", "timeline"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sofaURIPath(tc.uri)
			require.NoError(t, err, "a well-formed, correctly escaped URI must never fail to decode")
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("non-sofa scheme is rejected", func(t *testing.T) {
		_, err := sofaURIPath("https://example.test/runs/r1/topology")
		require.Error(t, err)
	})
}

// TestResourceNotFoundCarriesTheRequestURI pins the second half of C4: the not-found error embeds
// the URI the client requested instead of one this package reconstructed.
func TestResourceNotFoundCarriesTheRequestURI(t *testing.T) {
	h := &Handler{}
	cases := []struct {
		name string
		uri  string
		read func() error
	}{
		{
			name: "topology shape mismatch",
			uri:  "sofa://runs//topology",
			read: func() error {
				_, err := h.readRunResource(context.Background(),
					&mcp.ReadResourceRequest{Params: &mcp.ReadResourceParams{URI: "sofa://runs//topology"}},
					"topology", h.readTopology)
				return err
			},
		},
		{
			name: "timeline leaf mismatch",
			uri:  "sofa://runs/r1/nodes/worker.alpha/logs",
			read: func() error {
				_, err := h.readNodeResource(context.Background(),
					&mcp.ReadResourceRequest{Params: &mcp.ReadResourceParams{URI: "sofa://runs/r1/nodes/worker.alpha/logs"}},
					"timeline", h.readTimeline)
				return err
			},
		},
		{
			name: "artifact uri with an empty id",
			uri:  "sofa://runs/r1/artifacts/",
			read: func() error {
				_, err := h.readArtifactResource(context.Background(),
					&mcp.ReadResourceRequest{Params: &mcp.ReadResourceParams{URI: "sofa://runs/r1/artifacts/"}})
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.read()
			require.Error(t, err)
			var wireErr *jsonrpc.Error
			require.ErrorAs(t, err, &wireErr, "a missing resource must surface as a JSON-RPC error")
			assert.True(t, strings.Contains(string(wireErr.Data), tc.uri),
				"the error data %s must name the requested URI %s", wireErr.Data, tc.uri)
		})
	}
}
