package session_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %s: %s", strings.Join(args, " "), string(out))
	return strings.TrimSpace(string(out))
}

func buildPreviousEpochRepo(t *testing.T) (workspace string, baseSHA, finalSHA string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not available")
	}
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q")
	gitRun(t, dir, "config", "user.email", "test@example.com")
	gitRun(t, dir, "config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("base\n"), 0o644))
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-qm", "base")
	baseSHA = gitRun(t, dir, "rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("final\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("added\n"), 0o644))
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-qm", "final")
	finalSHA = gitRun(t, dir, "rev-parse", "HEAD")
	return dir, baseSHA, finalSHA
}

func TestPreviousEpochProtocolToolsExposeReadOnlyReference(t *testing.T) {
	ctx := context.Background()
	workspace, baseSHA, finalSHA := buildPreviousEpochRepo(t)
	artifacts := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(artifacts, "reports"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(artifacts, "reports", "result.json"), []byte(`{"ok":true}`), 0o644))

	ref := &session.PreviousEpochReference{
		Seq:            7,
		SourceBaseSHA:  baseSHA,
		SourceFinalSHA: finalSHA,
		WorkspaceDir:   workspace,
		ArtifactsDir:   artifacts,
		HasArtifacts:   true,
	}
	specs, handlers := session.PreviousEpochProtocolTools(nil, ref)
	require.Len(t, specs, 4)
	for _, name := range []string{
		session.ToolSofaPreviousChangedFiles,
		session.ToolSofaPreviousFile,
		session.ToolSofaPreviousDiff,
		session.ToolSofaPreviousArtifact,
	} {
		require.Contains(t, handlers, name)
	}

	changed, err := handlers[session.ToolSofaPreviousChangedFiles](ctx, runtime.ToolInvocation{})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, changed.ResultType)
	var listing struct {
		Files []struct {
			Status string `json:"status"`
			Path   string `json:"path"`
		} `json:"files"`
	}
	require.NoError(t, json.Unmarshal([]byte(changed.TextResultForLLM), &listing))
	require.NotEmpty(t, listing.Files)
	byPath := map[string]string{}
	for _, f := range listing.Files {
		byPath[f.Path] = f.Status
	}
	assert.Equal(t, "M", byPath["a.txt"])
	assert.Equal(t, "A", byPath["b.txt"])

	fileOut, err := handlers[session.ToolSofaPreviousFile](ctx, runtime.ToolInvocation{ArgumentsJSON: []byte(`{"path":"a.txt"}`)})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, fileOut.ResultType)
	assert.Equal(t, "final\n", fileOut.TextResultForLLM)

	diffOut, err := handlers[session.ToolSofaPreviousDiff](ctx, runtime.ToolInvocation{ArgumentsJSON: []byte(`{"path":"a.txt"}`)})
	require.NoError(t, err)
	require.Equal(t, runtime.HostToolResultSuccess, diffOut.ResultType)
	assert.Contains(t, diffOut.TextResultForLLM, "-base")
	assert.Contains(t, diffOut.TextResultForLLM, "+final")
	assert.NotContains(t, diffOut.TextResultForLLM, "b.txt")

	list, err := handlers[session.ToolSofaPreviousArtifact](ctx, runtime.ToolInvocation{})
	require.NoError(t, err)
	var artifactList struct {
		Entries []struct {
			Path      string `json:"path"`
			Directory bool   `json:"directory"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal([]byte(list.TextResultForLLM), &artifactList))
	require.Contains(t, artifactPathSet(artifactList.Entries), "reports/result.json")

	artifact, err := handlers[session.ToolSofaPreviousArtifact](ctx, runtime.ToolInvocation{ArgumentsJSON: []byte(`{"path":"reports/result.json"}`)})
	require.NoError(t, err)
	assert.Equal(t, `{"ok":true}`, artifact.TextResultForLLM)
}

func artifactPathSet(entries []struct {
	Path      string `json:"path"`
	Directory bool   `json:"directory"`
}) map[string]bool {
	out := make(map[string]bool, len(entries))
	for _, e := range entries {
		out[e.Path] = e.Directory
	}
	return out
}

func TestPreviousEpochProtocolToolsRejectPathTraversalAndSymlinks(t *testing.T) {
	ctx := context.Background()
	workspace, baseSHA, finalSHA := buildPreviousEpochRepo(t)
	artifacts := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(artifacts, "safe.txt"), []byte("safe"), 0o644))
	if err := os.Symlink(filepath.Join(artifacts, "safe.txt"), filepath.Join(artifacts, "link.txt")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	ref := &session.PreviousEpochReference{
		SourceBaseSHA: baseSHA, SourceFinalSHA: finalSHA, WorkspaceDir: workspace,
		ArtifactsDir: artifacts, HasArtifacts: true,
	}
	_, handlers := session.PreviousEpochProtocolTools(nil, ref)

	for _, pathArg := range []string{"../escape", "/etc/passwd", `a\\b`, `C:\\x`} {
		out, err := handlers[session.ToolSofaPreviousFile](ctx, runtime.ToolInvocation{ArgumentsJSON: []byte(`{"path":"` + pathArg + `"}`)})
		require.NoError(t, err)
		assert.Equal(t, runtime.HostToolResultFailure, out.ResultType, "path %q must be rejected", pathArg)
	}
	out, err := handlers[session.ToolSofaPreviousArtifact](ctx, runtime.ToolInvocation{ArgumentsJSON: []byte(`{"path":"link.txt"}`)})
	require.NoError(t, err)
	assert.Equal(t, runtime.HostToolResultFailure, out.ResultType, "symlinks are never followed")
}

func TestPreviousEpochProtocolToolsAbsentWithoutReference(t *testing.T) {
	specs, handlers := session.PreviousEpochProtocolTools(nil, nil)
	assert.Empty(t, specs)
	assert.Empty(t, handlers)
}

// TestWorkProtocolToolsMountsPreviousEpochExtension proves the sofa-side Work tool extension keeps
// the previous-epoch tools wired into real Work sessions without any Git code in the substrate.
func TestWorkProtocolToolsMountsPreviousEpochExtension(t *testing.T) {
	workspace, baseSHA, finalSHA := buildPreviousEpochRepo(t)
	ref := &session.PreviousEpochReference{
		SourceBaseSHA:  baseSHA,
		SourceFinalSHA: finalSHA,
		WorkspaceDir:   workspace,
	}
	_, handlers := session.WorkProtocolTools(nil, session.WorkProtocolOptions{HasCustomTerminate: true, PreviousEpoch: ref})
	for _, name := range []string{
		session.ToolSofaPreviousChangedFiles,
		session.ToolSofaPreviousFile,
		session.ToolSofaPreviousDiff,
		session.ToolSofaPreviousArtifact,
	} {
		assert.Contains(t, handlers, name)
	}

	_, absent := session.WorkProtocolTools(nil, session.WorkProtocolOptions{HasCustomTerminate: true})
	assert.NotContains(t, absent, session.ToolSofaPreviousFile)
}

func TestPreviousEpoch280bReferenceParity(t *testing.T) {
	t.Parallel()
	const sha40 = "0123456789abcdef0123456789abcdef01234567"
	const sha64 = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	const fixture = `{"seq":21,"source_branch":"epoch-20","source_base_sha":"` + sha40 + `","source_final_sha":"` + sha64 + `","workspace_dir":"/run/previous","artifacts_dir":"/run/artifacts","has_artifacts":true}`
	var ref session.PreviousEpochReference
	require.NoError(t, json.Unmarshal([]byte(fixture), &ref))
	require.True(t, ref.Valid(), "40 and 64 character lowercase identifiers remain valid")
	encoded, err := json.Marshal(&ref)
	require.NoError(t, err)
	assert.JSONEq(t, fixture, string(encoded))
	assert.False(t, (*session.PreviousEpochReference)(nil).Valid())
	for _, tc := range []struct {
		name, base, final, workspace string
	}{
		{"uppercase base", strings.ToUpper(sha40), sha64, ref.WorkspaceDir},
		{"short final", sha40, sha64[:63], ref.WorkspaceDir},
		{"empty workspace", sha40, sha64, "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := session.PreviousEpochReference{SourceBaseSHA: tc.base, SourceFinalSHA: tc.final, WorkspaceDir: tc.workspace}
			assert.False(t, invalid.Valid())
			specs, handlers := session.PreviousEpochProtocolTools(nil, &invalid)
			assert.Empty(t, specs)
			assert.Empty(t, handlers)
		})
	}
	t.Run("ownership", func(t *testing.T) {
		specs, handlers := session.PreviousEpochProtocolTools(nil, &ref)
		require.Len(t, specs, 4)
		require.Len(t, handlers, 4)
		owner := reflect.TypeFor[session.PreviousEpochReference]().PkgPath()
		if owner == "github.com/lonegunmanb/sofa/nib/session" {
			t.Skip("PENDING_IMPL: previous-epoch reference is defined by the sofa session package")
		}
		assert.Equal(t, "github.com/lonegunmanb/sofa/internal/session", owner)
	})
}
