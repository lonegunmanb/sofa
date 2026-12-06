package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/session"
)

// ---------------------------------------------------------------------------
// QC-010: decode-once URI parsing and exact request-URI echo
// ---------------------------------------------------------------------------

// TestMCPResources_RequestURIEchoAndEscapedNodeAddress proves C4's two halves end to end: every
// resource labels its result with the URI the client actually requested, and a node address that
// needs escaping (embedded `/`, `%` and a space) resolves instead of being split or double-decoded.
func TestMCPResources_RequestURIEchoAndEscapedNodeAddress(t *testing.T) {
	const exoticNode = "worker/deep%node alpha"

	f := newMCPFixture(t, nil)
	seedControlPlane(t, f)
	// The projection is real server code, so an exotic address has to exist in both the run summary
	// and the node state for the read to resolve at all.
	f.backend.runState.Nodes = append(f.backend.runState.Nodes, run.NodeRunSummary{
		Address:          exoticNode,
		CanonicalAddress: exoticNode,
		Kind:             "worker",
		Status:           node.StatusRunning,
		CurrentEpoch:     1,
	})
	f.backend.nodeState[exoticNode] = &node.GetNodeStateResp{
		RunID:        mcpTestRunID,
		NodeAddr:     exoticNode,
		CurrentEpoch: 1,
		Status:       node.StatusRunning,
		Conversation: []session.ConversationEntry{{
			ID:          "msg-exotic",
			TimelineSeq: 5,
			Epoch:       1,
			Kind:        session.ConversationKindHumanMessage,
			Text:        "exotic address reached",
			CreatedAt:   time.Date(2026, 12, 9, 10, 6, 0, 0, time.UTC),
		}},
	}
	cs := connectMCP(t, f, mcpTestToken)
	ctx := context.Background()

	read := func(t *testing.T, uri string) *mcp.ReadResourceResult {
		t.Helper()
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		assert.Equal(t, uri, res.Contents[0].URI,
			"the result must echo the requested URI, not a reconstruction of it")
		return res
	}

	t.Run("topology echoes its request uri", func(t *testing.T) {
		uri := "sofa://runs/" + mcpTestRunID + "/topology"
		res := read(t, uri)
		assert.Contains(t, res.Contents[0].Text, mcpTestNode)
	})

	t.Run("capacity echoes its request uri", func(t *testing.T) {
		read(t, "sofa://workers/capacity")
	})

	t.Run("plain timeline echoes its request uri", func(t *testing.T) {
		uri := "sofa://runs/" + mcpTestRunID + "/nodes/" + mcpTestNode + "/timeline"
		res := read(t, uri)
		assert.Contains(t, res.Contents[0].Text, mcpTestNode)
	})

	t.Run("escaped node address round-trips", func(t *testing.T) {
		// %2F is the encoded separator, %25 the encoded literal percent, %20 a space: decoding the
		// whole path first would split the address into three segments and then fail to unescape it.
		uri := "sofa://runs/" + mcpTestRunID + "/nodes/worker%2Fdeep%25node%20alpha/timeline"
		res := read(t, uri)
		assert.Contains(t, res.Contents[0].Text, exoticNode,
			"the decoded address must reach the backend intact")
		assert.Contains(t, res.Contents[0].Text, "exotic address reached")
	})

	t.Run("artifact echoes its request uri", func(t *testing.T) {
		uri := "sofa://runs/" + mcpTestRunID + "/artifacts/" + artTextID
		read(t, uri)
	})

	t.Run("an unknown node is a resource-not-found error", func(t *testing.T) {
		// The URI carried by the wire error itself is asserted by the white-box
		// TestResourceNotFoundCarriesTheRequestURI, because the SDK client keeps only the message.
		_, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/nodes/missing.node/timeline",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
}

// ---------------------------------------------------------------------------
// QC-004: the declared-HTML gate runs before any size resolution
// ---------------------------------------------------------------------------

// TestMCPResources_HTMLGatePrecedesSizeResolution proves C5's ordering rule: a declared-HTML
// artifact is refused before the size gate, so an HTML artifact without a published size performs
// neither a Stat nor a Get.
func TestMCPResources_HTMLGatePrecedesSizeResolution(t *testing.T) {
	f := newMCPFixture(t, nil)
	seedControlPlane(t, f)
	cs := connectMCP(t, f, mcpTestToken)
	ctx := context.Background()

	cases := []struct {
		name string
		id   string
	}{
		{name: "declared html mime without a size", id: artHTMLMimeNoSizeID},
		{name: "html display name without a size", id: artHTMNameNoSizeID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statBefore, getBefore := f.store.totalStat(), f.store.totalGet()
			res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
				URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + tc.id,
			})
			require.NoError(t, err)
			require.Len(t, res.Contents, 1)
			text := res.Contents[0].Text
			assert.NotContains(t, text, "<script")
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(text), &payload))
			assert.Equal(t, true, payload["content_omitted"])
			assert.Equal(t, "html_preview_only", payload["reason"])
			assert.Contains(t, fmt.Sprint(payload["deeplink"]), "/runs/"+mcpTestRunID)
			assert.Equal(t, statBefore, f.store.totalStat(),
				"a declared HTML artifact must not be Stat-ed, even to learn its size")
			assert.Equal(t, getBefore, f.store.totalGet(),
				"a declared HTML artifact must never be downloaded")
		})
	}
}

// ---------------------------------------------------------------------------
// QC-004/QC-009: the directory listing budget
// ---------------------------------------------------------------------------

// TestMCPResources_ArtifactDirectoryBound pins FR-008: at most the first 200 entries are listed, in
// ascending path order, with the real total and per-entry byte sizes reported.
func TestMCPResources_ArtifactDirectoryBound(t *testing.T) {
	f := newMCPFixture(t, nil)
	seedControlPlane(t, f)
	cs := connectMCP(t, f, mcpTestToken)
	ctx := context.Background()

	read := func(t *testing.T, id string) map[string]any {
		t.Helper()
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + id,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload))
		return payload
	}

	t.Run("large directory keeps the first 200 entries", func(t *testing.T) {
		payload := read(t, artDirBigID)
		assert.Equal(t, float64(artDirBigEntries), payload["entry_count"])
		assert.Equal(t, true, payload["truncated"])
		entries, ok := payload["entries"].([]any)
		require.True(t, ok)
		require.Len(t, entries, 200, "the listing is capped at the first 200 entries")
		for i, raw := range entries {
			entry, ok := raw.(map[string]any)
			require.True(t, ok)
			// Paths are listed relative to the artifact root.
			wantPath := fmt.Sprintf("file-%03d.txt", i)
			assert.Equal(t, wantPath, entry["path"],
				"entries must be the lexicographically first 200 in ascending order")
			assert.Equal(t, float64(((i*37)%artDirBigEntries)+1), entry["bytes"],
				"the per-entry byte size must match the fixture, not the entry index")
		}
	})

	t.Run("small directory is not truncated", func(t *testing.T) {
		payload := read(t, artDirID)
		entries, ok := payload["entries"].([]any)
		require.True(t, ok)
		assert.Len(t, entries, 3)
		assert.Equal(t, float64(3), payload["entry_count"])
		assert.NotEqual(t, true, payload["truncated"])
	})
}

// ---------------------------------------------------------------------------
// QC-012: UTF-8 classification and the post-redaction byte cap
// ---------------------------------------------------------------------------

// TestMCPResources_TextEgressBoundaries pins both halves of C5's text contract: a bounded read
// sample that ends inside a multi-byte rune is still text, and the 65,536-byte ceiling is enforced
// on the post-redaction bytes.
func TestMCPResources_TextEgressBoundaries(t *testing.T) {
	f := newMCPFixture(t, nil)
	seedControlPlane(t, f)
	// `abcd` is shorter than the `[redacted]` placeholder, so redacting it grows the payload past the
	// ceiling; without it the growth case would be unreachable.
	shortSecret, err := json.Marshal(mcpShortSecret)
	require.NoError(t, err)
	f.backend.resolved = &config.ResolveVarsForPlanResp{
		Values:         map[string]json.RawMessage{"short": shortSecret},
		SensitiveNames: []string{"short"},
	}
	cs := connectMCP(t, f, mcpTestToken)
	ctx := context.Background()

	read := func(t *testing.T, id string) *mcp.ResourceContents {
		t.Helper()
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{
			URI: "sofa://runs/" + mcpTestRunID + "/artifacts/" + id,
		})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		return res.Contents[0]
	}

	t.Run("sample cut inside a rune is still text", func(t *testing.T) {
		// 21,846 three-byte runes are 65,538 bytes, so the 65,537-byte sample severs the last rune.
		// Runes 0..21834 are 65,505 bytes, then the marker: the cut is rune-aligned and inside the
		// ceiling, which is only reachable when the payload is classified as text at all.
		contents := read(t, artUTF8CutID)
		assert.Contains(t, contents.MIMEType, "text/plain")
		assert.Equal(t, strings.Repeat("\u20ac", 21835)+"\n...[TRUNCATED at 65536 bytes]", contents.Text,
			"a severed trailing rune is a read boundary, not malformed encoding")
		assert.LessOrEqual(t, len(contents.Text), maxArtifactTextForTest)
		assert.True(t, utf8.ValidString(contents.Text))
	})

	t.Run("malformed bytes are still binary", func(t *testing.T) {
		contents := read(t, artInvalidUTF8ID)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(contents.Text), &payload))
		assert.Equal(t, "binary", payload["reason"])
		assert.Equal(t, true, payload["content_omitted"])
	})

	t.Run("redaction growth is capped after scrubbing", func(t *testing.T) {
		contents := read(t, artSecretGrowthID)
		text := contents.Text
		assert.LessOrEqual(t, len(text), maxArtifactTextForTest,
			"the ceiling applies to the emitted bytes, after redaction")
		assert.Equal(t, maxArtifactTextForTest, len(text))
		assert.True(t, strings.HasSuffix(text, "[TRUNCATED at 65536 bytes]"))
		assert.NotContains(t, text, mcpShortSecret, "the short secret must be redacted")
		assert.True(t, utf8.ValidString(text), "the cut has to land on a rune boundary")
	})

	t.Run("payload exactly at the ceiling is served verbatim", func(t *testing.T) {
		contents := read(t, artExactID)
		assert.Len(t, contents.Text, maxArtifactTextForTest)
		assert.NotContains(t, contents.Text, "TRUNCATED",
			"a payload at the ceiling is not truncated")
	})
}

// ---------------------------------------------------------------------------
// QC-005: the topology envelope budget covers the free-form metadata
// ---------------------------------------------------------------------------

// TestMCPResources_TopologyMetadataEnvelopeBound proves the topology ceiling holds even when every
// node can be shed: the run metadata is carried verbatim, so it has to be clipped too.
func TestMCPResources_TopologyMetadataEnvelopeBound(t *testing.T) {
	f := newMCPFixture(t, nil)
	seedControlPlane(t, f)
	cs := connectMCP(t, f, mcpTestToken)
	ctx := context.Background()
	uri := "sofa://runs/" + mcpTestRunID + "/topology"

	read := func(t *testing.T) map[string]any {
		t.Helper()
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		require.NoError(t, err)
		require.Len(t, res.Contents, 1)
		assert.LessOrEqual(t, len(res.Contents[0].Text), maxStructuredResourceForTest,
			"the serialized envelope must fit the 256 KiB ceiling, got %d bytes",
			len(res.Contents[0].Text))
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &payload),
			"a clipped topology must stay parseable JSON")
		return payload
	}

	t.Run("an oversized namespace alone is clipped", func(t *testing.T) {
		f.backend.runState.Namespace = "ns-" + strings.Repeat("n", artTopologyNamespacePad)
		payload := read(t)
		assert.Equal(t, true, payload["truncated"], "the clip has to be reported to the client")
		nodesOut, ok := payload["nodes"].([]any)
		require.True(t, ok, "the nodes array stays present, even when it ends up empty")
		assert.Empty(t, nodesOut, "an envelope that is over budget on its own sheds every node")
		namespace, ok := payload["namespace"].(string)
		require.True(t, ok)
		assert.Less(t, len(namespace), artTopologyNamespacePad+3,
			"the namespace is what made the document too large, so it is what gets clipped")
		assert.True(t, utf8.ValidString(namespace), "the clip lands on a rune boundary")
	})

	t.Run("a namespace under the budget is returned intact", func(t *testing.T) {
		namespace := "ns-" + strings.Repeat("n", 200<<10)
		f.backend.runState.Namespace = namespace
		payload := read(t)
		assert.Equal(t, namespace, payload["namespace"])
		assert.NotEqual(t, true, payload["truncated"])
		nodesOut, ok := payload["nodes"].([]any)
		require.True(t, ok)
		assert.NotEmpty(t, nodesOut)
	})
}
