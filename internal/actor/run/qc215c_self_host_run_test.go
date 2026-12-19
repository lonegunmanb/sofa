package run_test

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
	"time"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	gitpkg "github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

const qc215cRemoteURL = "https://github.example.com/acme/widgets.git"

type qc215cPRAdapter struct {
	gitpkg.Adapter
	local string
}

func (a *qc215cPRAdapter) target(repoURL string) string {
	if repoURL == qc215cRemoteURL {
		return a.local
	}
	return repoURL
}

func (a *qc215cPRAdapter) ResolveBranchSHA(ctx context.Context, repoURL, branch string, auth gitpkg.AuthConfig) (string, error) {
	return a.Adapter.ResolveBranchSHA(ctx, a.target(repoURL), branch, auth)
}

func (a *qc215cPRAdapter) PrepareWorkspace(ctx context.Context, repoURL, fetchBranch, pinSHA, destDir string, auth gitpkg.AuthConfig) error {
	return a.Adapter.PrepareWorkspace(ctx, a.target(repoURL), fetchBranch, pinSHA, destDir, auth)
}

func (a *qc215cPRAdapter) PushCommit(ctx context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string, auth gitpkg.AuthConfig) error {
	return a.Adapter.PushCommit(ctx, workspaceDir, a.target(repoURL), remoteBranch, commitSHA, expectedOldRemoteSHA, auth)
}

type qc215cPull struct {
	Number  int               `json:"number"`
	HTMLURL string            `json:"html_url"`
	Title   string            `json:"title"`
	Body    string            `json:"body"`
	State   string            `json:"state"`
	Head    map[string]string `json:"head"`
	Base    map[string]string `json:"base"`
}

type qc215cPRDouble struct {
	mu         sync.Mutex
	nextNumber int
	pulls      []qc215cPull
	posts      int
	patches    int
}

func newQC215cPRDouble(t *testing.T) (*httptest.Server, *qc215cPRDouble) {
	t.Helper()
	state := &qc215cPRDouble{nextNumber: 1}
	srv := httptest.NewServer(http.HandlerFunc(state.serve))
	t.Cleanup(srv.Close)
	return srv, state
}

func (s *qc215cPRDouble) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
		head, base := r.URL.Query().Get("head"), r.URL.Query().Get("base")
		var out []qc215cPull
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
			out = []qc215cPull{}
		}
		qc215cWriteJSON(w, http.StatusOK, out)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
		s.posts++
		var payload struct {
			Title, Body, Head, Base string
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		pull := qc215cPull{
			Number: s.nextNumber, HTMLURL: fmt.Sprintf("https://github.com/acme/widgets/pull/%d", s.nextNumber),
			Title: payload.Title, Body: payload.Body, State: "open",
			Head: map[string]string{"ref": payload.Head}, Base: map[string]string{"ref": payload.Base},
		}
		s.nextNumber++
		s.pulls = append(s.pulls, pull)
		qc215cWriteJSON(w, http.StatusCreated, pull)
	case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/pulls/"):
		s.patches++
		var payload struct{ Title, Body string }
		_ = json.NewDecoder(r.Body).Decode(&payload)
		var number int
		_, _ = fmt.Sscanf(filepath.Base(r.URL.Path), "%d", &number)
		for i := range s.pulls {
			if s.pulls[i].Number == number {
				s.pulls[i].Title, s.pulls[i].Body = payload.Title, payload.Body
				qc215cWriteJSON(w, http.StatusOK, s.pulls[i])
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func qc215cWriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *qc215cPRDouble) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posts, s.patches
}

func qc215cSelfHostHCL() string {
	return fmt.Sprintf(`
source "project" {
  url    = %q
  branch = "main"
}

source "github" {
  url    = %q
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

action "github_pr" "upsert_pr" {
  env_refs = { GITHUB_TOKEN = "GITHUB_TOKEN" }
  config {
    from = {
      commit_sha  = caller.commit_sha
      work_branch = caller.work_branch
    }
    into = {
      url     = source.github.url
      address = source.github.address
      branch  = source.github.branch
    }
    title = "sofa slice ${caller.name}"
  }
}

trap "github_pr" "wait_merged" {
  source        = source.github
  pr_number     = action.github_pr.upsert_pr.pr_number
  pass_on       = ["merged"]
  poll_interval = "1s"

  rework "checks_failed" {
    on          = ["checks_failed"]
    max_reworks = 3
  }
}

serialized_worker "impl" {
  upstream = source.project
  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Slice 0"
      prompt        = "Implement slice 0"
      after         = [action.github_pr.upsert_pr, trap.github_pr.wait_merged]
    },
    {
      name          = "slice-1"
      model         = "gpt-5"
      system_prompt = "Slice 1"
      prompt        = "Implement slice 1"
      after         = [action.github_pr.upsert_pr, trap.github_pr.wait_merged]
    },
  ]
}

preserve "final_branch" {
  url    = source.project.url
  branch = serialized_worker.impl.work_branch
}

output "final_commit" {
  value = serialized_worker.impl.commit_sha
}

output "final_branch" {
  value = serialized_worker.impl.work_branch
}
`, qc215cRemoteURL, qc215cRemoteURL)
}

func qc215cWirePRHandler(t *testing.T, h *runHarness, srv *httptest.Server, bareDir string) {
	t.Helper()
	adapter := &qc215cPRAdapter{
		Adapter: gitpkg.NewCLIAdapter(gitpkg.CLIAdapterOptions{
			LookupEnv: func(name string) (string, bool) {
				if name == "GITHUB_TOKEN" {
					return "integration-token", true
				}
				return "", false
			},
		}),
		local: bareDir,
	}
	handler := actionruntime.NewGitHubPRHandler(actionruntime.GitHubPRHandlerOptions{
		Git: adapter, APIBase: srv.URL, Artifacts: qc215cArtifactReader{},
	})
	h.actionDisp.mu.Lock()
	h.actionDisp.onCall = func(_ string, req runner.ExecuteActionRequest) (runner.ExecuteActionResponse, error) {
		cfgType, err := ctyjson.ImpliedType(req.Config.ValueJSON)
		if err != nil {
			return runner.ExecuteActionResponse{}, err
		}
		cfg, err := ctyjson.Unmarshal(req.Config.ValueJSON, cfgType)
		if err != nil {
			return runner.ExecuteActionResponse{}, err
		}
		res, err := handler.Execute(context.Background(), actionruntime.Request{
			Type: req.Action.Type, Config: cfg, WorkDir: t.TempDir(),
			EnvVars: map[string]string{"GITHUB_TOKEN": "integration-token"}, Git: adapter,
		})
		if err != nil {
			return runner.ExecuteActionResponse{}, err
		}
		wire, err := run.EncodeWireValue(res.Output)
		if err != nil {
			return runner.ExecuteActionResponse{}, err
		}
		return runner.ExecuteActionResponse{
			Accepted:   true,
			Output:     runner.ActionWireValue{TypeJSON: wire.TypeJSON, ValueJSON: wire.ValueJSON},
			UpdatedURL: res.Output.GetAttr("pr_url").AsString(),
		}, nil
	}
	h.actionDisp.mu.Unlock()
}

type qc215cArtifactReader struct{}

func (qc215cArtifactReader) ReadBody(context.Context, cty.Value) ([]byte, error) {
	return nil, nil
}

func qc215cCommitFile(t *testing.T, seedDir, branch, file, content, baseRef string) string {
	t.Helper()
	qc215cGit(t, seedDir, "checkout", "-B", branch, baseRef)
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(seedDir, file)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, file), []byte(content), 0o644))
	qc215cGit(t, seedDir, "add", file)
	qc215cGit(t, seedDir, "commit", "-m", "commit "+file)
	sha := qc215cGit(t, seedDir, "rev-parse", "HEAD")
	qc215cGit(t, seedDir, "push", "--force", "origin", branch+":refs/heads/"+branch)
	return sha
}

func qc215cMergeBranch(t *testing.T, bareDir, branch string) string {
	t.Helper()
	work := t.TempDir()
	qc215cGit(t, work, "clone", bareDir, ".")
	qc215cGit(t, work, "config", "user.name", "sofa")
	qc215cGit(t, work, "config", "user.email", "sofa@example.com")
	qc215cGit(t, work, "checkout", "main")
	qc215cGit(t, work, "fetch", "origin")
	qc215cGit(t, work, "merge", "--no-ff", "origin/"+branch, "-m", "merge "+branch)
	qc215cGit(t, work, "push", "origin", "main")
	return qc215cGit(t, bareDir, "rev-parse", "refs/heads/main")
}

func qc215cKickTrapPoll(t *testing.T, h *runHarness, canon string) {
	t.Helper()
	var name string
	require.Eventually(t, func() bool {
		node := afterChainNode(t, h, canon)
		for _, step := range node.AfterSteps {
			if step.PollReminderName != "" {
				name = step.PollReminderName
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond)
	h.clock.Advance(2 * time.Second)
	h.runActor.ReminderCall(name, nil, "", "")
}

func qc215cDecodeOutput(t *testing.T, h *runHarness, name string) string {
	t.Helper()
	out, ok := afterChainState(t, h).Outputs[name]
	require.True(t, ok, "missing run output %q", name)
	val, err := out.DecodeValue()
	require.NoError(t, err)
	return val.AsString()
}

func TestQC215cCanonicalSelfHostTwoSliceRunProgression(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not available")
	}
	bareDir, seedDir, mainSHA := qc215cInitBareRepo(t)
	srv, prDouble := newQC215cPRDouble(t)
	h := newRunHarness(t, "run-qc215c-selfhost")
	h.cfgMgr.values["GITHUB_TOKEN"] = "integration-token"
	qc215cWirePRHandler(t, h, srv, bareDir)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": qc215cSelfHostHCL(),
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)

	slice0Branch := gitpkg.WorkBranchName(h.runID, serializedAddr("slice-0"))
	slice1Branch := gitpkg.WorkBranchName(h.runID, serializedAddr("slice-1"))
	slice0Attempt1 := qc215cCommitFile(t, seedDir, slice0Branch, "pkg/foo/foo.go", "package foo\nconst Foo = 1\n", mainSHA)
	qc215cGit(t, seedDir, "checkout", "-B", slice1Branch, mainSHA)

	// Trap poll REWORK drives slice-0 rework while keeping a single open PR.
	h.actionDisp.queuePolls(runner.PollTrapResponse{
		State: "REWORK", ReworkName: "checks_failed", ReworkOn: "checks_failed", Summary: "fix checks",
	})
	h.completeNode(t, serializedAddr("slice-0"), slice0Branch, slice0Attempt1, nil)
	require.Eventually(t, func() bool {
		posts, _ := prDouble.counts()
		return posts == 1
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0")).epoch >= 2
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0")).status == run.StatusRunning
	}, 5*time.Second, 10*time.Millisecond)

	slice0Rework := qc215cCommitFile(t, seedDir, slice0Branch, "pkg/foo/foo.go", "package foo\nconst Foo = 2\n", mainSHA)
	qc215cGit(t, seedDir, "checkout", "-B", slice1Branch, mainSHA)
	h.completeNode(t, serializedAddr("slice-0"), slice0Branch, slice0Rework, nil)
	require.Eventually(t, func() bool {
		posts, patches := prDouble.counts()
		return posts == 1 && patches == 1
	}, 5*time.Second, 10*time.Millisecond)

	slice0Merge := qc215cMergeBranch(t, bareDir, slice0Branch)
	h.actionDisp.queuePolls(runner.PollTrapResponse{
		State: "PASS", Summary: "merged", UpdatedURL: qc215cRemoteURL, UpdatedBranch: "main", UpdatedSHA: slice0Merge,
	})
	qc215cKickTrapPoll(t, h, serializedAddr("slice-0"))
	awaitAfterNode(t, h, serializedAddr("slice-0"), run.StatusSucceeded)
	awaitAfterNode(t, h, serializedAddr("slice-1"), run.StatusRunning)
	slice1Rec := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1"))
	assert.Equal(t, slice0Merge, slice1Rec.lastReq.BaseSHA, "slice-1 must branch from slice-0 merged commit")
	tree := qc215cGit(t, bareDir, "ls-tree", "-r", "--name-only", slice0Merge)
	assert.Contains(t, tree, "pkg/foo/foo.go", "slice-1 must see slice-0 merged tree")

	qc215cGit(t, seedDir, "fetch", "origin")
	slice1Attempt1 := qc215cCommitFile(t, seedDir, slice1Branch, "pkg/foo/bar.go", "package foo\nconst Bar = 1\n", slice0Merge)
	h.actionDisp.queuePolls(runner.PollTrapResponse{
		State: "REWORK", ReworkName: "checks_failed", ReworkOn: "checks_failed", Summary: "fix slice1 checks",
	})
	h.completeNode(t, serializedAddr("slice-1"), slice1Branch, slice1Attempt1, nil)
	require.Eventually(t, func() bool {
		posts, _ := prDouble.counts()
		return posts == 2
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).epoch >= 2
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).status == run.StatusRunning
	}, 5*time.Second, 10*time.Millisecond)

	slice1Rework := qc215cCommitFile(t, seedDir, slice1Branch, "pkg/foo/bar.go", "package foo\nconst Bar = 2\n", slice0Merge)
	h.completeNode(t, serializedAddr("slice-1"), slice1Branch, slice1Rework, nil)
	require.Eventually(t, func() bool {
		posts, patches := prDouble.counts()
		return posts == 2 && patches >= 2
	}, 5*time.Second, 10*time.Millisecond)
	posts, _ := prDouble.counts()
	assert.Equal(t, 2, posts, "each slice must open exactly one pull request")

	slice1Merge := qc215cMergeBranch(t, bareDir, slice1Branch)
	h.actionDisp.queuePolls(runner.PollTrapResponse{
		State: "PASS", Summary: "merged", UpdatedURL: qc215cRemoteURL, UpdatedBranch: "main", UpdatedSHA: slice1Merge,
	})
	qc215cKickTrapPoll(t, h, serializedAddr("slice-1"))
	awaitAfterNode(t, h, serializedAddr("slice-1"), run.StatusSucceeded)
	awaitRunStatus(t, h, run.RunStatusSucceeded)

	st := afterChainState(t, h)
	assert.Equal(t, slice1Merge, qc215cDecodeOutput(t, h, "final_commit"))
	assert.Equal(t, "main", qc215cDecodeOutput(t, h, "final_branch"))
	require.NotEmpty(t, st.Preserves)
	assert.Equal(t, "main", st.Preserves[0].Branch)
	finalTree := qc215cGit(t, bareDir, "ls-tree", "-r", "--name-only", slice1Merge)
	assert.Contains(t, finalTree, "pkg/foo/foo.go")
	assert.Contains(t, finalTree, "pkg/foo/bar.go")
}
