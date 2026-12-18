package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunWorkspaceGitDiffSanitizesInvalidUTF8AndKeepsTruncationSentinel(t *testing.T) {
	dir := initGitRepoForDiffTest(t)
	filePath := filepath.Join(dir, "payload.txt")

	require.NoError(t, os.WriteFile(filePath, []byte("base\n"), 0o600))
	runGitForTest(t, dir, "add", "payload.txt")
	runGitForTest(t, dir, "commit", "-m", "base")
	baseSHA := runGitForTest(t, dir, "rev-parse", "HEAD")

	const limit = 512
	dirty := "\xff" + strings.Repeat("a", limit+256)
	require.NoError(t, os.WriteFile(filePath, []byte(dirty), 0o600))
	runGitForTest(t, dir, "add", "payload.txt")
	runGitForTest(t, dir, "commit", "-m", "dirty")
	headSHA := runGitForTest(t, dir, "rev-parse", "HEAD")

	diff, truncated, err := runWorkspaceGitDiff(context.Background(), dir, baseSHA, headSHA, limit)

	require.NoError(t, err)
	assert.True(t, truncated)
	assert.True(t, utf8.ValidString(diff), "returned diff must be valid UTF-8")
	assert.GreaterOrEqual(t, len(diff), limit+1, "sanitization must keep the limit+1 truncation sentinel")
	assert.Contains(t, diff, "\uFFFD")

	notice := session.FormatFreshQCArbitrationNotice(session.FreshQCArbitrationInput{
		Diff:         diff,
		MaxDiffBytes: limit,
	})
	assert.Contains(t, notice, "The diff was truncated at 512 bytes")
}

func TestRunWorkspaceGitDiffCollapsedInvalidRunKeepsTruncationSentinel(t *testing.T) {
	dir := initGitRepoForDiffTest(t)
	filePath := filepath.Join(dir, "payload.txt")

	require.NoError(t, os.WriteFile(filePath, []byte("base\n"), 0o600))
	runGitForTest(t, dir, "add", "payload.txt")
	runGitForTest(t, dir, "commit", "-m", "base")
	baseSHA := runGitForTest(t, dir, "rev-parse", "HEAD")

	require.NoError(t, os.WriteFile(filePath, []byte("MARKER\n"), 0o600))
	runGitForTest(t, dir, "add", "payload.txt")
	runGitForTest(t, dir, "commit", "-m", "marker")
	markerSHA := runGitForTest(t, dir, "rev-parse", "HEAD")
	markerDiff := runGitForTest(t, dir, "-c", "core.quotepath=false", "diff", "--no-color", "--no-ext-diff", baseSHA, markerSHA, "--")
	contentStart := strings.Index(markerDiff, "MARKER")
	require.GreaterOrEqual(t, contentStart, 0, "marker must appear in the diff")

	const limit = 512
	asciiCount := 505 - contentStart
	require.Greater(t, asciiCount, 0, "diff header must fit before the crafted invalid run")
	dirty := strings.Repeat("a", asciiCount) + strings.Repeat("\xff", 8) + strings.Repeat("b", 64) + "\n"
	require.NoError(t, os.WriteFile(filePath, []byte(dirty), 0o600))
	runGitForTest(t, dir, "add", "payload.txt")
	runGitForTest(t, dir, "commit", "-m", "dirty")
	headSHA := runGitForTest(t, dir, "rev-parse", "HEAD")

	rawDiff := runGitForTest(t, dir, "-c", "core.quotepath=false", "diff", "--no-color", "--no-ext-diff", baseSHA, headSHA, "--")
	require.Greater(t, len(rawDiff), limit)
	require.Equal(t, strings.Repeat("\xff", 8), rawDiff[505:513], "raw prefix must reproduce the collapsing invalid run")

	diff, truncated, err := runWorkspaceGitDiff(context.Background(), dir, baseSHA, headSHA, limit)

	require.NoError(t, err)
	assert.True(t, truncated)
	assert.True(t, utf8.ValidString(diff), "returned diff must be valid UTF-8")
	assert.Greater(t, len(diff), limit, "collapsed invalid bytes must not erase the truncation sentinel")

	notice := session.FormatFreshQCArbitrationNotice(session.FreshQCArbitrationInput{
		Diff:         diff,
		MaxDiffBytes: limit,
	})
	assert.Contains(t, notice, "The diff was truncated at 512 bytes")
}
