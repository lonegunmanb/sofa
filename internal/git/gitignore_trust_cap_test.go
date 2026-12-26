package git

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostGitignoreTrustBoundedEviction(t *testing.T) {
	lockHostGitignoreTrust(t)
	hostGitignoreTrust.mu.Lock()
	origDigests := hostGitignoreTrust.digests
	origOrder := hostGitignoreTrust.order
	origWorkspaces := hostGitignoreTrust.workspaces
	origWorkspaceOrder := hostGitignoreTrust.workspaceOrder
	hostGitignoreTrust.digests = make(map[string]struct{})
	hostGitignoreTrust.order = nil
	hostGitignoreTrust.workspaces = make(map[string]string)
	hostGitignoreTrust.workspaceOrder = nil
	hostGitignoreTrust.mu.Unlock()
	t.Cleanup(func() {
		hostGitignoreTrust.mu.Lock()
		hostGitignoreTrust.digests = origDigests
		hostGitignoreTrust.order = origOrder
		hostGitignoreTrust.workspaces = origWorkspaces
		hostGitignoreTrust.workspaceOrder = origWorkspaceOrder
		hostGitignoreTrust.mu.Unlock()
	})

	total := maxHostGitignoreDigests + 5
	for i := 0; i < total; i++ {
		recordHostGitignoreDigest(fmt.Sprintf("digest-%d", i))
	}

	hostGitignoreTrust.mu.Lock()
	gotLen := len(hostGitignoreTrust.digests)
	hostGitignoreTrust.mu.Unlock()
	require.Equal(t, maxHostGitignoreDigests, gotLen)
	require.False(t, hostWroteGitignoreDigest("digest-0"), "oldest digest must be evicted once capacity is exceeded")
	require.True(t, hostWroteGitignoreDigest(fmt.Sprintf("digest-%d", total-1)), "newest digest must remain cached")
}

func TestActiveWorkspaceGitignoreTrustSurvivesPeerChurn(t *testing.T) {
	lockHostGitignoreTrust(t)
	resetHostGitignoreTrustForTests()
	t.Cleanup(resetHostGitignoreTrustForTests)

	dir := t.TempDir()
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	_, err := adapter.UpdateGitignore(t.Context(), dir, GitignoreActionAdd, []string{"/build/"})
	require.NoError(t, err)
	require.True(t, GitignoreTrusted(dir))

	// Exceed the global digest ring cap with unrelated peer writes.
	for i := range maxHostGitignoreDigests + 16 {
		recordHostGitignoreDigest(fmt.Sprintf("%064x", i))
	}

	// Unchanged host-managed .gitignore in the active workspace must remain trusted.
	require.Empty(t, FilterTrustedGitignore([]string{GitignoreFileName}, dir))
	require.True(t, GitignoreTrusted(dir))

	// A direct agent edit to .gitignore must immediately fail writable-path trust.
	require.NoError(t, os.WriteFile(filepath.Join(dir, GitignoreFileName), []byte("/build/\n/tampered/\n"), 0o600))
	require.False(t, GitignoreTrusted(dir))
	require.Equal(t, []string{GitignoreFileName}, FilterTrustedGitignore([]string{GitignoreFileName}, dir))
}
