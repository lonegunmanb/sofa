package runtime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Tier 1: the sidecar PKI staging root is caller-supplied so the CLI can place every generated
// private key under the run's temp directory instead of the process TMPDIR.
func TestNewPodmanEngineRecordsTLSTempRoot(t *testing.T) {
	root := t.TempDir()
	engine := NewPodmanEngine(PodmanEngineOptions{TLSTempRoot: "  " + root + "  "})
	require.Equal(t, root, engine.tlsRoot())

	inherited := NewPodmanEngine(PodmanEngineOptions{})
	require.Empty(t, inherited.tlsRoot(), "an unset root leaves the decision to PrepareSidecarTLSBundle")
}
