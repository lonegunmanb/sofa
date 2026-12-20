package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const branchDeleteTestSHA = "0123456789abcdef0123456789abcdef01234567"

func branchDeleteTestNames(count int) []string {
	names := make([]string, 0, count)
	for i := 0; i < count; i++ {
		names = append(names, fmt.Sprintf("sofa/work/run/x/b-%03d", i))
	}
	return names
}

func lsRemoteOutputForSHA(branches ...string) string {
	var b strings.Builder
	for _, branch := range branches {
		_, _ = fmt.Fprintf(&b, "%s\trefs/heads/%s\n", branchDeleteTestSHA, branch)
	}
	return b.String()
}

func TestCLIAdapterDeleteRemoteBranchesChunkSizes(t *testing.T) {
	t.Parallel()

	for _, count := range []int{49, 50, 51} {
		count := count
		t.Run(fmt.Sprintf("count-%d", count), func(t *testing.T) {
			t.Parallel()

			branches := branchDeleteTestNames(count)
			var calls [][]string
			adapter := NewCLIAdapter(CLIAdapterOptions{
				RemoteRetry: RemoteRetryOptions{MaxAttempts: 1},
			})
			adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
				calls = append(calls, slices.Clone(args))
				switch args[0] {
				case "ls-remote":
					return lsRemoteOutputForSHA(branches...), "", 0, nil
				case "push":
					return "", "", 0, nil
				default:
					return "", "", 1, fmt.Errorf("unexpected git command %v", args)
				}
			}

			deleted, err := adapter.DeleteRemoteBranches(
				context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
			require.NoError(t, err)
			assert.Equal(t, branches, deleted)

			wantPushes := (count + 49) / 50
			require.Len(t, calls, 1+wantPushes)
			assert.Equal(t, []string{"ls-remote", "--heads", "https://example.com/repo.git"}, calls[0])
			for pushIdx := 0; pushIdx < wantPushes; pushIdx++ {
				push := calls[1+pushIdx]
				require.GreaterOrEqual(t, len(push), 3)
				assert.Equal(t, "push", push[0])
				assert.Equal(t, "--porcelain", push[1])
				assert.Equal(t, "https://example.com/repo.git", push[2])
				assert.LessOrEqual(t, len(push)-3, 50)
			}
			assert.Len(t, calls[1], 3+min(count, 50))
			assert.Equal(t, ":"+fullBranchRef(branches[0]), calls[1][3])
			if wantPushes == 2 {
				assert.Len(t, calls[2], 4)
				assert.Equal(t, ":"+fullBranchRef(branches[50]), calls[2][3])
			}
		})
	}
}

func TestCLIAdapterDeleteRemoteBranchesSkipsAlreadyDeletedRefs(t *testing.T) {
	t.Parallel()

	branches := []string{"sofa/work/run/x/live", "sofa/work/run/x/gone-a", "sofa/work/run/x/gone-b"}
	var pushArgs []string
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "ls-remote":
			return lsRemoteOutputForSHA("sofa/work/run/x/live"), "", 0, nil
		case "push":
			pushArgs = slices.Clone(args)
			return "", "", 0, nil
		default:
			return "", "", 1, fmt.Errorf("unexpected git command %v", args)
		}
	}

	deleted, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
	require.NoError(t, err)
	assert.ElementsMatch(t, branches, deleted, "already-absent refs are confirmed deleted for ledger pruning")
	require.Equal(t, []string{
		"push",
		"--porcelain",
		"https://example.com/repo.git",
		":refs/heads/sofa/work/run/x/live",
	}, pushArgs, "absent refs must not be sent to git push")
}

func TestCLIAdapterDeleteRemoteBranchesNoPushWhenAllRefsAbsent(t *testing.T) {
	t.Parallel()

	branches := branchDeleteTestNames(3)
	var pushCalls int
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "ls-remote":
			return "", "", 0, nil
		case "push":
			pushCalls++
			return "", "", 0, nil
		default:
			return "", "", 1, fmt.Errorf("unexpected git command %v", args)
		}
	}

	deleted, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, branches, deleted)
	assert.Zero(t, pushCalls)
}

func TestCLIAdapterDeleteRemoteBranchesPartialFailureReturnsProgress(t *testing.T) {
	t.Parallel()

	branches := branchDeleteTestNames(52)
	var pushCalls int
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "ls-remote":
			return lsRemoteOutputForSHA(branches...), "", 0, nil
		case "push":
			pushCalls++
			if pushCalls == 2 {
				return "", "permission denied", 128, errors.New("git push: exit status 128 (permission denied)")
			}
			return "", "", 0, nil
		default:
			return "", "", 1, fmt.Errorf("unexpected git command %v", args)
		}
	}

	deleted, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
	require.Error(t, err)
	assert.Equal(t, branches[:50], deleted, "the first successful chunk must be reported for pruning")
	assert.Equal(t, 2, pushCalls)
}

func TestCLIAdapterDeleteRemoteBranchesBoundsEachBatchWithTimeout(t *testing.T) {
	t.Parallel()

	branches := branchDeleteTestNames(1)
	adapter := NewCLIAdapter(CLIAdapterOptions{
		RemoteBranchDeleteTimeout: 30 * time.Millisecond,
		RemoteRetry:               RemoteRetryOptions{MaxAttempts: 1},
	})
	var remoteDeadlines []bool
	adapter.runGitHook = func(ctx context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		_, hasDeadline := ctx.Deadline()
		remoteDeadlines = append(remoteDeadlines, hasDeadline)
		switch args[0] {
		case "ls-remote":
			return lsRemoteOutputForSHA(branches...), "", 0, nil
		case "push":
			<-ctx.Done()
			return "", "", -1, ctx.Err()
		default:
			return "", "", 1, fmt.Errorf("unexpected git command %v", args)
		}
	}

	start := time.Now()
	_, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 2*time.Second)
	require.Len(t, remoteDeadlines, 2)
	assert.True(t, remoteDeadlines[0], "ls-remote must carry a bounded deadline")
	assert.True(t, remoteDeadlines[1], "each push batch must carry a bounded deadline")
}

func TestCLIAdapterDeleteRemoteBranchesTimeoutReleasesInheritedChildPipes(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell wrapper")
	}

	const branch = "sofa/work/run/child-tree/live"
	wrapper := filepath.Join(t.TempDir(), "git-wrapper.sh")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"init\" ]; then\n" +
		"  exit 0\n" +
		"fi\n" +
		"if [ \"$1\" = \"ls-remote\" ]; then\n" +
		"  printf '%s\\trefs/heads/%s\\n' '" + branchDeleteTestSHA + "' '" + branch + "'\n" +
		"  exit 0\n" +
		"fi\n" +
		"sleep 1.5 &\n" +
		"wait\n"
	require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o755))

	adapter := NewCLIAdapter(CLIAdapterOptions{
		GitBin:                    wrapper,
		RemoteBranchDeleteTimeout: 100 * time.Millisecond,
		RemoteRetry:               RemoteRetryOptions{MaxAttempts: 1},
	})
	start := time.Now()
	_, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", []string{branch}, AuthConfig{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 900*time.Millisecond,
		"a Git child that outlives its parent must not extend the batch timeout")
}

func TestCLIAdapterDeleteRemoteBranchesFailedChunkConfirmsMixedProgress(t *testing.T) {
	t.Parallel()

	branches := []string{"sofa/work/run/mixed/deleted", "sofa/work/run/mixed/rejected"}
	lsRemoteCalls := 0
	var probeArgs []string
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "ls-remote":
			lsRemoteCalls++
			if lsRemoteCalls == 1 {
				return lsRemoteOutputForSHA(branches...), "", 0, nil
			}
			probeArgs = slices.Clone(args)
			return lsRemoteOutputForSHA(branches[1]), "", 0, nil
		case "push":
			stdout := "To https://example.com/repo.git\n" +
				"-\t:refs/heads/" + branches[0] + "\t[deleted]\n" +
				"!\t:refs/heads/" + branches[1] + "\t[remote rejected] (hook declined)\n" +
				"Done\n"
			return stdout, "", 1, errors.New("git push: exit status 1 (failed to push some refs)")
		default:
			return "", "", 1, fmt.Errorf("unexpected git command %v", args)
		}
	}

	deleted, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
	require.Error(t, err)
	assert.Equal(t, []string{branches[0]}, deleted,
		"the ref deleted by a partially successful push must be confirmed for ledger pruning")
	require.NotEmpty(t, probeArgs, "a failed multi-ref push must verify targeted remote refs")
	assert.Contains(t, probeArgs, "refs/heads/"+branches[0])
	assert.Contains(t, probeArgs, "refs/heads/"+branches[1])
}

func TestCLIAdapterDeleteRemoteBranchesFailedChunkFallsBackToPushStatus(t *testing.T) {
	t.Parallel()

	branches := []string{"sofa/work/run/mixed/deleted", "sofa/work/run/mixed/rejected"}
	lsRemoteCalls := 0
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "ls-remote":
			lsRemoteCalls++
			if lsRemoteCalls == 1 {
				return lsRemoteOutputForSHA(branches...), "", 0, nil
			}
			return "", "permission denied", 128, errors.New("git ls-remote: exit status 128 (permission denied)")
		case "push":
			stdout := "To https://example.com/repo.git\n" +
				"-\t:refs/heads/" + branches[0] + "\t[deleted]\n" +
				"!\t:refs/heads/" + branches[1] + "\t[remote rejected] (hook declined)\n" +
				"Done\n"
			return stdout, "", 1, errors.New("git push: exit status 1 (failed to push some refs)")
		default:
			return "", "", 1, fmt.Errorf("unexpected git command %v", args)
		}
	}

	deleted, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
	require.Error(t, err)
	assert.Equal(t, []string{branches[0]}, deleted,
		"push status must preserve confirmed progress when the follow-up ref check fails")
}

func TestCLIAdapterDeleteRemoteBranchesFailedChunkRejectedRefStillPresent(t *testing.T) {
	t.Parallel()

	branches := []string{"sofa/work/run/mixed/ok", "sofa/work/run/mixed/denied"}
	lsRemoteCalls := 0
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "ls-remote":
			lsRemoteCalls++
			if lsRemoteCalls == 1 {
				return lsRemoteOutputForSHA(branches...), "", 0, nil
			}
			return lsRemoteOutputForSHA(branches[1]), "", 0, nil
		case "push":
			stdout := "To https://example.com/repo.git\n" +
				"-\t:refs/heads/" + branches[0] + "\t[deleted]\n" +
				"!\t:refs/heads/" + branches[1] + "\t[remote rejected] (hook declined)\n" +
				"Done\n"
			stderr := "remote: policy denied [deleted] refs/heads/" + branches[1] + "\n"
			return stdout, stderr, 1, errors.New("git push: exit status 1 (failed to push some refs)")
		default:
			return "", "", 1, fmt.Errorf("unexpected git command %v", args)
		}
	}

	deleted, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
	require.Error(t, err)
	assert.Equal(t, []string{branches[0]}, deleted,
		"the successful probe must keep a still-present rejected ref out of the confirmed set")
}

func TestCLIAdapterDeleteRemoteBranchesFailedChunkFallbackIgnoresDiagnostics(t *testing.T) {
	t.Parallel()

	branches := []string{"sofa/work/run/mixed/ok", "sofa/work/run/mixed/denied"}
	lsRemoteCalls := 0
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "ls-remote":
			lsRemoteCalls++
			if lsRemoteCalls == 1 {
				return lsRemoteOutputForSHA(branches...), "", 0, nil
			}
			return "", "permission denied", 128, errors.New("git ls-remote: exit status 128 (permission denied)")
		case "push":
			stdout := "To https://example.com/repo.git\n" +
				"-\t:refs/heads/" + branches[0] + "\t[deleted]\n" +
				"!\t:refs/heads/" + branches[1] + "\t[remote rejected] (hook declined)\n" +
				"Done\n"
			stderr := "remote: policy denied [deleted] refs/heads/" + branches[1] + "\n" +
				"remote:  - [deleted]         " + branches[1] + "\n"
			return stdout, stderr, 1, errors.New("git push: exit status 1 (failed to push some refs)")
		default:
			return "", "", 1, fmt.Errorf("unexpected git command %v", args)
		}
	}

	deleted, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
	require.Error(t, err)
	assert.Equal(t, []string{branches[0]}, deleted,
		"fallback parsing must accept only structured deletion records, never diagnostics or rejections")
}

func TestCLIAdapterDeleteRemoteBranchesFailedChunkFallbackParsesStrictDefaultStatus(t *testing.T) {
	t.Parallel()

	branches := []string{"sofa/work/run/mixed/ok", "sofa/work/run/mixed/denied"}
	lsRemoteCalls := 0
	adapter := NewCLIAdapter(CLIAdapterOptions{RemoteRetry: RemoteRetryOptions{MaxAttempts: 1}})
	adapter.runGitHook = func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		switch args[0] {
		case "ls-remote":
			lsRemoteCalls++
			if lsRemoteCalls == 1 {
				return lsRemoteOutputForSHA(branches...), "", 0, nil
			}
			return "", "permission denied", 128, errors.New("git ls-remote: exit status 128 (permission denied)")
		case "push":
			stderr := "remote: policy denied [deleted] refs/heads/" + branches[1] + "\n" +
				" - [deleted]         " + branches[0] + "\n" +
				" ! [remote rejected] " + branches[1] + " (hook declined)\n"
			return "", stderr, 1, errors.New("git push: exit status 1 (failed to push some refs)")
		default:
			return "", "", 1, fmt.Errorf("unexpected git command %v", args)
		}
	}

	deleted, err := adapter.DeleteRemoteBranches(
		context.Background(), "https://example.com/repo.git", branches, AuthConfig{})
	require.Error(t, err)
	assert.Equal(t, []string{branches[0]}, deleted,
		"strict default-status fallback must ignore hook diagnostics and rejection records")
}
