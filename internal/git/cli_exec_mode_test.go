package git

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"

type recordedGitCall struct {
	workDir string
	args    []string
}

func recordingAdapter(t *testing.T, respond func(args []string) (string, int)) (*CLIAdapter, *[]recordedGitCall) {
	t.Helper()
	calls := &[]recordedGitCall{}
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = func(_ context.Context, workDir string, _, _ []string, args ...string) (string, string, int, error) {
		*calls = append(*calls, recordedGitCall{workDir: workDir, args: append([]string(nil), args...)})
		if respond != nil {
			stdout, code := respond(args)
			return stdout, "", code, nil
		}
		return "", "", 0, nil
	}
	return adapter, calls
}

func TestSetExecutableModeStagesThenRecordsIndexMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("executable defaults to +x", func(t *testing.T) {
		t.Parallel()
		adapter, calls := recordingAdapter(t, nil)
		require.NoError(t, adapter.SetExecutableMode(ctx, "/ws", []string{"scripts/run.sh", "cmd/tool", "scripts/run.sh"}, true))

		require.Len(t, *calls, 2)
		assert.Equal(t, []string{"add", "--", "scripts/run.sh", "cmd/tool"}, (*calls)[0].args)
		assert.Equal(t, []string{"update-index", "--chmod=+x", "--", "scripts/run.sh", "cmd/tool"}, (*calls)[1].args)
		assert.Equal(t, "/ws", (*calls)[0].workDir)
	})

	t.Run("non-executable records -x", func(t *testing.T) {
		t.Parallel()
		adapter, calls := recordingAdapter(t, nil)
		require.NoError(t, adapter.SetExecutableMode(ctx, "/ws", []string{"scripts/run.sh"}, false))

		require.Len(t, *calls, 2)
		assert.Equal(t, []string{"update-index", "--chmod=-x", "--", "scripts/run.sh"}, (*calls)[1].args)
	})
}

func TestSetExecutableModeRejectsFencedPathsBeforeGit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := map[string][]string{
		"parent traversal":  {"../escape.sh"},
		"absolute":          {"/etc/passwd"},
		"drive prefix":      {"C:/Windows/system32/calc.exe"},
		"git metadata":      {".git/config"},
		"nested git":        {"pkg/.git/config"},
		"backslash":         {`scripts\run.sh`},
		"dot segment":       {"./scripts/run.sh"},
		"dotdot segment":    {"scripts/../run.sh"},
		"double separator":  {"scripts//run.sh"},
		"empty path":        {""},
		"workspace is tain": {"a/../../b"},
	}
	for name, paths := range cases {
		paths := paths
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			adapter, calls := recordingAdapter(t, nil)
			require.Error(t, adapter.SetExecutableMode(ctx, "/ws", paths, true))
			assert.Empty(t, *calls, "invalid paths must never reach git")
		})
	}

	t.Run("no paths", func(t *testing.T) {
		t.Parallel()
		adapter, calls := recordingAdapter(t, nil)
		require.Error(t, adapter.SetExecutableMode(ctx, "/ws", nil, true))
		assert.Empty(t, *calls)
	})
}

func TestCommitAllAndPushPreservesExecutableIndexModes(t *testing.T) {
	t.Parallel()
	adapter, calls := recordingAdapter(t, func(args []string) (string, int) {
		switch {
		case len(args) >= 2 && args[0] == "-c" && containsArg(args, "ls-files") && containsArg(args, "--stage"):
			return "100755 " + testSHA + " 0\tscripts/run.sh\x00100644 " + testSHA + " 0\tREADME.md\x00", 0
		case len(args) >= 2 && args[0] == "-c" && containsArg(args, "ls-files") && containsArg(args, "--cached"):
			return "scripts/run.sh\x00README.md\x00", 0
		case len(args) == 3 && args[0] == "diff" && args[1] == "--cached":
			return "", 1
		case len(args) == 2 && args[0] == "rev-parse" && args[1] == "HEAD":
			return testSHA + "\n", 0
		default:
			return "", 0
		}
	})

	_, _, err := adapter.CommitAllAndPush(context.Background(), "/ws",
		"https://github.com/example/sofa.git", "sofa/run-1", "checkpoint", AuthConfig{})
	require.NoError(t, err)

	var addIdx, chmodIdx = -1, -1
	for idx, call := range *calls {
		switch {
		case len(call.args) == 2 && call.args[0] == "add" && call.args[1] == "-A":
			addIdx = idx
		case len(call.args) >= 2 && call.args[0] == "update-index" && call.args[1] == "--chmod=+x":
			chmodIdx = idx
			assert.Equal(t, []string{"update-index", "--chmod=+x", "--", "scripts/run.sh"}, call.args)
		}
	}
	require.NotEqual(t, -1, addIdx, "add -A must run")
	require.NotEqual(t, -1, chmodIdx, "recorded executable modes must be re-applied")
	assert.Greater(t, chmodIdx, addIdx, "chmod must be re-applied after add -A")
}

func TestCommitQCBoundaryPreservesExecutableIndexModes(t *testing.T) {
	t.Parallel()
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	headCalls := 0
	adapter, calls := recordingAdapter(t, func(args []string) (string, int) {
		switch {
		case len(args) == 2 && args[0] == "rev-parse" && args[1] == "HEAD":
			headCalls++
			if headCalls == 1 {
				return sha1 + "\n", 0
			}
			return sha2 + "\n", 0
		case containsArg(args, "status"):
			return "?? scripts/run.sh\x00", 0
		case len(args) >= 2 && args[0] == "-c" && containsArg(args, "ls-files") && containsArg(args, "--stage"):
			return "100755 " + testSHA + " 0\tscripts/run.sh\x00", 0
		case len(args) >= 2 && args[0] == "-c" && containsArg(args, "ls-files") && containsArg(args, "--cached"):
			return "scripts/run.sh\x00", 0
		default:
			return "", 0
		}
	})

	boundary, err := adapter.CommitQCBoundary(context.Background(), "/ws", 3)
	require.NoError(t, err)
	assert.Equal(t, sha2, boundary.Anchor)
	assert.True(t, boundary.Synthetic)

	var addIdx, chmodIdx = -1, -1
	for idx, call := range *calls {
		if len(call.args) == 2 && call.args[0] == "add" && call.args[1] == "-A" {
			addIdx = idx
		}
		if len(call.args) > 0 && call.args[0] == "update-index" {
			chmodIdx = idx
		}
	}
	require.NotEqual(t, -1, addIdx)
	require.NotEqual(t, -1, chmodIdx)
	assert.Greater(t, chmodIdx, addIdx)
}

func TestStageAllPreservingExecutableModesDropsDeletedPaths(t *testing.T) {
	t.Parallel()
	adapter, calls := recordingAdapter(t, func(args []string) (string, int) {
		switch {
		case len(args) >= 2 && args[0] == "-c" && containsArg(args, "ls-files") && containsArg(args, "--stage"):
			return "100755 " + testSHA + " 0\tdeleted.sh\x00100755 " + testSHA + " 0\tkept.sh\x00", 0
		case len(args) >= 2 && args[0] == "-c" && containsArg(args, "ls-files") && containsArg(args, "--cached"):
			return "kept.sh\x00", 0
		default:
			return "", 0
		}
	})

	require.NoError(t, adapter.stageAllPreservingExecutableModes(context.Background(), "/ws", nil, nil))

	var chmodArgs []string
	for _, call := range *calls {
		if len(call.args) > 0 && call.args[0] == "update-index" {
			chmodArgs = call.args
		}
	}
	assert.Equal(t, []string{"update-index", "--chmod=+x", "--", "kept.sh"}, chmodArgs)
}

func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}
