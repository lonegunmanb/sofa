package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const slice215cRemoteURL = "https://github.example.com/acme/widgets.git"

type slice215cPRAdapter struct {
	git.Adapter
	local string
}

func (a *slice215cPRAdapter) target(repoURL string) string {
	if repoURL == slice215cRemoteURL {
		return a.local
	}
	return repoURL
}

func (a *slice215cPRAdapter) ResolveBranchSHA(ctx context.Context, repoURL, branch string, auth git.AuthConfig) (string, error) {
	return a.Adapter.ResolveBranchSHA(ctx, a.target(repoURL), branch, auth)
}

func (a *slice215cPRAdapter) PrepareWorkspace(ctx context.Context, repoURL, fetchBranch, pinSHA, destDir string, auth git.AuthConfig) error {
	return a.Adapter.PrepareWorkspace(ctx, a.target(repoURL), fetchBranch, pinSHA, destDir, auth)
}

func (a *slice215cPRAdapter) PushCommit(ctx context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string, auth git.AuthConfig) error {
	return a.Adapter.PushCommit(ctx, workspaceDir, a.target(repoURL), remoteBranch, commitSHA, expectedOldRemoteSHA, auth)
}

type slice215cPull struct {
	Number  int               `json:"number"`
	HTMLURL string            `json:"html_url"`
	Title   string            `json:"title"`
	Body    string            `json:"body"`
	State   string            `json:"state"`
	Head    map[string]string `json:"head"`
	Base    map[string]string `json:"base"`
}

type slice215cPRServer struct {
	mu         sync.Mutex
	nextNumber int
	pulls      []slice215cPull
	posts      int
	patches    int
}

func newSlice215cPRServer(t *testing.T) (*httptest.Server, *slice215cPRServer) {
	t.Helper()
	state := &slice215cPRServer{nextNumber: 1}
	srv := httptest.NewServer(http.HandlerFunc(state.serve))
	t.Cleanup(srv.Close)
	return srv, state
}

func (s *slice215cPRServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
		head := r.URL.Query().Get("head")
		base := r.URL.Query().Get("base")
		var out []slice215cPull
		for _, pull := range s.pulls {
			if head != "" && head != "acme/"+pull.Head["ref"] && head != "acme:"+pull.Head["ref"] {
				continue
			}
			if base != "" && base != pull.Base["ref"] {
				continue
			}
			out = append(out, pull)
		}
		if out == nil {
			out = []slice215cPull{}
		}
		writeSlice215cJSON(w, http.StatusOK, out)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
		s.posts++
		var payload struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Head  string `json:"head"`
			Base  string `json:"base"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		pull := slice215cPull{
			Number:  s.nextNumber,
			HTMLURL: fmt.Sprintf("https://github.com/acme/widgets/pull/%d", s.nextNumber),
			Title:   payload.Title,
			Body:    payload.Body,
			State:   "open",
			Head:    map[string]string{"ref": payload.Head},
			Base:    map[string]string{"ref": payload.Base},
		}
		s.nextNumber++
		s.pulls = append(s.pulls, pull)
		writeSlice215cJSON(w, http.StatusCreated, pull)
	case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/pulls/"):
		s.patches++
		var payload struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		var number int
		_, _ = fmt.Sscanf(filepath.Base(r.URL.Path), "%d", &number)
		for i := range s.pulls {
			if s.pulls[i].Number == number {
				s.pulls[i].Title = payload.Title
				s.pulls[i].Body = payload.Body
				writeSlice215cJSON(w, http.StatusOK, s.pulls[i])
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func writeSlice215cJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *slice215cPRServer) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posts, s.patches
}

func slice215cGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "safe.bareRepository=all"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func slice215cInitRepos(t *testing.T) (bareDir, seedDir, firstSHA string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	seedDir = filepath.Join(root, "seed")
	slice215cGit(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	slice215cGit(t, seedDir, "init")
	slice215cGit(t, seedDir, "config", "user.name", "sofa")
	slice215cGit(t, seedDir, "config", "user.email", "sofa@example.com")
	slice215cGit(t, seedDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("seed\n"), 0o644))
	slice215cGit(t, seedDir, "add", "README.md")
	slice215cGit(t, seedDir, "commit", "-m", "seed")
	slice215cGit(t, seedDir, "branch", "-M", "main")
	slice215cGit(t, seedDir, "remote", "add", "origin", bareDir)
	slice215cGit(t, seedDir, "push", "origin", "main")
	slice215cGit(t, bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	return bareDir, seedDir, slice215cGit(t, seedDir, "rev-parse", "HEAD")
}

func slice215cPRConfig(fromSHA, fromBranch, headBranch, title string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"from":        githubPRTestFromValue(fromSHA, fromBranch),
		"into":        githubPRTestIntoValue(slice215cRemoteURL, "main"),
		"title":       cty.StringVal(title),
		"body":        cty.StringVal("# " + title + "\n"),
		"head_branch": cty.StringVal(headBranch),
	})
}

// TestSlice215cTwoSlicePRProgression drives two slices through the production GitHub PR action
// handler against a real bare Git remote and an in-memory REST double: slice-0 opens one PR,
// rework updates that same PR, slice-0's merged commit advances main, slice-1 branches from that
// exact merge commit and sees slice-0's published file, opens its own single PR, and a slice-1
// rework again updates rather than reopens the PR.
func TestSlice215cTwoSlicePRProgression(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary is not available")
	}

	bareDir, seedDir, firstSHA := slice215cInitRepos(t)
	srv, server := newSlice215cPRServer(t)
	adapter := &slice215cPRAdapter{
		Adapter: git.NewCLIAdapter(git.CLIAdapterOptions{
			LookupEnv: func(name string) (string, bool) {
				if name == "GITHUB_TOKEN" {
					return "integration-token", true
				}
				return "", false
			},
		}),
		local: bareDir,
	}
	handler := NewGitHubPRHandler(GitHubPRHandlerOptions{
		Git:       adapter,
		APIBase:   srv.URL,
		Artifacts: &githubPRTestReader{},
	})
	runAction := func(cfg cty.Value) Result {
		t.Helper()
		result, err := handler.Execute(context.Background(), Request{
			Address: githubPRTestAddress,
			Type:    githubPRTestAddress.Type,
			Config:  cfg,
			EnvVars: map[string]string{"GITHUB_TOKEN": "integration-token"},
			WorkDir: t.TempDir(),
		})
		require.NoError(t, err)
		return result
	}

	slice215cGit(t, seedDir, "checkout", "-b", "slice-0", firstSHA)
	require.NoError(t, os.MkdirAll(filepath.Join(seedDir, "pkg", "foo"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "pkg", "foo", "foo.go"), []byte("package foo\n\nconst Foo = 1\n"), 0o644))
	slice215cGit(t, seedDir, "add", "pkg/foo/foo.go")
	slice215cGit(t, seedDir, "commit", "-m", "slice 0")
	slice0SHA := slice215cGit(t, seedDir, "rev-parse", "HEAD")
	slice215cGit(t, seedDir, "push", "origin", "slice-0:refs/heads/slice-0")

	slice0Result := runAction(slice215cPRConfig(slice0SHA, "slice-0", "feat/slice-0", "Slice 0"))
	require.Equal(t, slice0SHA, slice215cGit(t, bareDir, "rev-parse", "refs/heads/feat/slice-0"))
	var posts, patches int
	posts, _ = server.counts()
	require.Equal(t, 1, posts)
	require.True(t, slice0Result.Output.GetAttr("pr_number").Equals(cty.NumberIntVal(1)).True())

	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "pkg", "foo", "foo.go"), []byte("package foo\n\nconst Foo = 2\n"), 0o644))
	slice215cGit(t, seedDir, "add", "pkg/foo/foo.go")
	slice215cGit(t, seedDir, "commit", "-m", "slice 0 rework")
	slice0ReworkSHA := slice215cGit(t, seedDir, "rev-parse", "HEAD")
	slice215cGit(t, seedDir, "push", "origin", "slice-0:refs/heads/slice-0")
	reworkResult := runAction(slice215cPRConfig(slice0ReworkSHA, "slice-0", "feat/slice-0", "Slice 0 rework"))
	require.Equal(t, slice0ReworkSHA, slice215cGit(t, bareDir, "rev-parse", "refs/heads/feat/slice-0"))
	posts, patches = server.counts()
	require.Equal(t, 1, posts, "rework must not open a second pull request")
	require.Equal(t, 1, patches)
	require.Equal(t, slice0Result.Output.GetAttr("pr_url").AsString(), reworkResult.Output.GetAttr("pr_url").AsString())

	mergeDir := t.TempDir()
	slice215cGit(t, mergeDir, "clone", bareDir, ".")
	slice215cGit(t, mergeDir, "config", "user.name", "sofa")
	slice215cGit(t, mergeDir, "config", "user.email", "sofa@example.com")
	slice215cGit(t, mergeDir, "checkout", "main")
	slice215cGit(t, mergeDir, "fetch", "origin")
	slice215cGit(t, mergeDir, "merge", "--no-ff", "origin/feat/slice-0", "-m", "merge slice 0")
	slice215cGit(t, mergeDir, "push", "origin", "main")
	slice0MergeSHA := slice215cGit(t, bareDir, "rev-parse", "refs/heads/main")
	require.NotEqual(t, firstSHA, slice0MergeSHA)

	slice1WorkDir := t.TempDir()
	require.NoError(t, adapter.PrepareWorkspace(context.Background(), slice215cRemoteURL,
		"main", slice0MergeSHA, slice1WorkDir, git.AuthConfig{}))
	published, err := os.ReadFile(filepath.Join(slice1WorkDir, "pkg", "foo", "foo.go"))
	require.NoError(t, err, "slice-1 must see the file published by slice-0")
	require.Contains(t, string(published), "const Foo = 2")

	slice215cGit(t, mergeDir, "checkout", "-b", "slice-1")
	require.NoError(t, os.WriteFile(filepath.Join(mergeDir, "pkg", "foo", "bar.go"), []byte("package foo\n\nconst Bar = 2\n"), 0o644))
	slice215cGit(t, mergeDir, "add", "pkg/foo/bar.go")
	slice215cGit(t, mergeDir, "commit", "-m", "slice 1")
	slice1SHA := slice215cGit(t, mergeDir, "rev-parse", "HEAD")
	slice215cGit(t, mergeDir, "push", "origin", "HEAD:refs/heads/slice-1")

	slice1Result := runAction(slice215cPRConfig(slice1SHA, "slice-1", "feat/slice-1", "Slice 1"))
	require.Equal(t, slice1SHA, slice215cGit(t, bareDir, "rev-parse", "refs/heads/feat/slice-1"))
	posts, _ = server.counts()
	require.Equal(t, 2, posts, "each slice must open exactly one pull request")
	require.True(t, slice1Result.Output.GetAttr("pr_number").Equals(cty.NumberIntVal(2)).True())

	require.NoError(t, os.WriteFile(filepath.Join(mergeDir, "pkg", "foo", "bar.go"), []byte("package foo\n\nconst Bar = 3\n"), 0o644))
	slice215cGit(t, mergeDir, "add", "pkg/foo/bar.go")
	slice215cGit(t, mergeDir, "commit", "-m", "slice 1 rework")
	slice1ReworkSHA := slice215cGit(t, mergeDir, "rev-parse", "HEAD")
	slice215cGit(t, mergeDir, "push", "origin", "HEAD:refs/heads/slice-1")
	slice1ReworkResult := runAction(slice215cPRConfig(slice1ReworkSHA, "slice-1", "feat/slice-1", "Slice 1 rework"))
	posts, patches = server.counts()
	require.Equal(t, 2, posts, "slice-1 rework must not open a third pull request")
	require.GreaterOrEqual(t, patches, 2)
	require.Equal(t, slice1Result.Output.GetAttr("pr_url").AsString(), slice1ReworkResult.Output.GetAttr("pr_url").AsString())

	slice215cGit(t, mergeDir, "checkout", "main")
	slice215cGit(t, mergeDir, "fetch", "origin")
	slice215cGit(t, mergeDir, "merge", "--no-ff", "origin/feat/slice-1", "-m", "merge slice 1")
	slice215cGit(t, mergeDir, "push", "origin", "main")
	slice1MergeSHA := slice215cGit(t, bareDir, "rev-parse", "refs/heads/main")
	require.NotEqual(t, slice0MergeSHA, slice1MergeSHA)
	tree := slice215cGit(t, bareDir, "ls-tree", "-r", "--name-only", slice1MergeSHA)
	require.Contains(t, tree, "pkg/foo/foo.go")
	require.Contains(t, tree, "pkg/foo/bar.go")
}
