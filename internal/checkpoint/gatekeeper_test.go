package checkpoint_test

import (
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGatekeeperVerificationEncodeDecodeRoundTrip(t *testing.T) {
	t.Parallel()
	sha1Tree := strings.Repeat("a", 40)
	sha256Tree := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name string
		tree string
	}{
		{name: "sha1 tree", tree: sha1Tree},
		{name: "sha256 tree", tree: sha256Tree},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := checkpoint.EncodeGatekeeperVerification(checkpoint.GatekeeperVerification{
				Verified:      true,
				CheckpointSeq: 7,
				CheckpointSHA: strings.Repeat("c", 40),
				TreeSHA:       tc.tree,
				Epoch:         3,
			})
			require.NoError(t, err)
			decoded, ok := checkpoint.DecodeGatekeeperVerification(raw)
			require.True(t, ok)
			assert.Equal(t, 1, decoded.Version)
			assert.True(t, decoded.Verified)
			assert.Equal(t, uint64(7), decoded.CheckpointSeq)
			assert.Equal(t, tc.tree, decoded.TreeSHA)
			assert.Equal(t, uint64(3), decoded.Epoch)
		})
	}
}

func TestGatekeeperVerificationDecodeRejectsInvalidMarkers(t *testing.T) {
	t.Parallel()
	validTree := strings.Repeat("d", 40)
	cases := []struct {
		name string
		raw  string
	}{
		{name: "malformed json", raw: "{"},
		{name: "wrong version", raw: `{"version":2,"verified":true,"checkpoint_seq":1,"checkpoint_sha":"x","tree_sha":"` + validTree + `"}`},
		{name: "unverified", raw: `{"version":1,"verified":false,"checkpoint_seq":1,"checkpoint_sha":"x","tree_sha":"` + validTree + `"}`},
		{name: "zero seq", raw: `{"version":1,"verified":true,"checkpoint_seq":0,"checkpoint_sha":"x","tree_sha":"` + validTree + `"}`},
		{name: "short tree", raw: `{"version":1,"verified":true,"checkpoint_seq":1,"checkpoint_sha":"x","tree_sha":"abcd"}`},
		{name: "uppercase tree", raw: `{"version":1,"verified":true,"checkpoint_seq":1,"checkpoint_sha":"x","tree_sha":"` + strings.Repeat("D", 40) + `"}`},
		{name: "missing tree", raw: `{"version":1,"verified":true,"checkpoint_seq":1,"checkpoint_sha":"x"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := checkpoint.DecodeGatekeeperVerification([]byte(tc.raw))
			assert.False(t, ok)
		})
	}
}

func TestGatekeeperMarkerKeyAndVerificationMatches(t *testing.T) {
	t.Parallel()
	key := checkpoint.GatekeeperMarkerKey("  runs/r/checkpoints/n/seq-000001.json  ")
	assert.Equal(t, "runs/r/checkpoints/n/seq-000001.json"+checkpoint.GatekeeperMarkerSuffix, key)

	sha := strings.Repeat("e", 40)
	raw, err := checkpoint.EncodeGatekeeperVerification(checkpoint.GatekeeperVerification{
		Verified:      true,
		CheckpointSeq: 4,
		CheckpointSHA: sha,
		TreeSHA:       strings.Repeat("f", 40),
	})
	require.NoError(t, err)
	assert.True(t, checkpoint.GatekeeperVerificationMatches(raw, 4, sha))
	assert.True(t, checkpoint.GatekeeperVerificationMatches(raw, 4, strings.ToUpper(sha)))
	assert.False(t, checkpoint.GatekeeperVerificationMatches(raw, 5, sha))
	assert.False(t, checkpoint.GatekeeperVerificationMatches(raw, 4, strings.Repeat("0", 40)))
	assert.False(t, checkpoint.GatekeeperVerificationMatches([]byte("not-json"), 4, sha))
}
