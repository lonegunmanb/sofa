//go:build integration

package run_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	appcfg "github.com/lonegunmanb/sofa/internal/config"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/planner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// itSelfHostGitHubRepoURL is what the workflow carries; ParseGitHubRepoURL only accepts real
// GitHub/GHES URLs, so the git adapter decoration below maps it onto the local bare remote.
const itSelfHostGitHubRepoURL = "https://github.example.com/acme/widgets.git"

// itSelfHostGitHubAdapter rewrites the GitHub-shaped remote onto the local bare repository and
// delegates everything else to the real CLI adapter, so the action/trap handlers keep running
// against the production git code path.
type itSelfHostGitHubAdapter struct {
	git.Adapter
	local string
}

func (a *itSelfHostGitHubAdapter) target(repoURL string) string {
	if repoURL == itSelfHostGitHubRepoURL {
		return a.local
	}
	return repoURL
}

func (a *itSelfHostGitHubAdapter) ResolveBranchSHA(
	ctx context.Context, repoURL, branch string, auth git.AuthConfig,
) (string, error) {
	return a.Adapter.ResolveBranchSHA(ctx, a.target(repoURL), branch, auth)
}

func (a *itSelfHostGitHubAdapter) PrepareWorkspace(
	ctx context.Context, repoURL, fetchBranch, pinSHA, destDir string, auth git.AuthConfig,
) error {
	return a.Adapter.PrepareWorkspace(ctx, a.target(repoURL), fetchBranch, pinSHA, destDir, auth)
}

func (a *itSelfHostGitHubAdapter) PushCommit(
	ctx context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string,
	auth git.AuthConfig,
) error {
	return a.Adapter.PushCommit(
		ctx, workspaceDir, a.target(repoURL), remoteBranch, commitSHA, expectedOldRemoteSHA, auth)
}

// itSelfHostPullRequest is one in-memory pull request of the REST double.
type itSelfHostPullRequest struct {
	number   int
	title    string
	body     string
	head     string
	base     string
	state    string
	merged   bool
	mergeSHA string
}

// itSelfHostGitHubAPI is a minimal in-memory GitHub REST double. It records how many pull
// requests were opened per head branch so the test can prove the rework reuses the same PR, and
// it merges the PR itself once the check-run gate reports success, publishing a real two-parent
// merge commit in the bare repository so downstream slices can branch from the merge SHA.
type itSelfHostGitHubAPI struct {
	mu       sync.Mutex
	bareDir  string
	pulls    []*itSelfHostPullRequest
	next     int
	sawFail  bool
	failBySH map[string]bool
	creates  map[string]int
	patches  map[int]int
	polls    map[string]int
	merges   map[int]string
}

func newItSelfHostGitHubAPI(bareDir string) *itSelfHostGitHubAPI {
	return &itSelfHostGitHubAPI{
		bareDir:  bareDir,
		failBySH: make(map[string]bool),
		creates:  make(map[string]int),
		patches:  make(map[int]int),
		polls:    make(map[string]int),
		merges:   make(map[int]string),
	}
}

func (a *itSelfHostGitHubAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	path := strings.TrimPrefix(r.URL.Path, "/repos/acme/widgets")
	switch {
	case path == "/pulls" && r.Method == http.MethodGet:
		a.listPulls(w, r)
	case path == "/pulls" && r.Method == http.MethodPost:
		a.createPull(w, r)
	case strings.HasPrefix(path, "/pulls/"):
		a.pullSub(w, r, strings.TrimPrefix(path, "/pulls/"))
	case strings.HasPrefix(path, "/commits/"):
		a.commitSub(w, r, strings.TrimPrefix(path, "/commits/"))
	default:
		http.Error(w, "unexpected github api call "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func (a *itSelfHostGitHubAPI) listPulls(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	wantHead := strings.TrimPrefix(query.Get("head"), "acme:")
	wantBase := query.Get("base")
	open := query.Get("state") != "closed"

	out := make([]map[string]any, 0, len(a.pulls))
	for _, pull := range a.pulls {
		if open && (pull.merged || pull.state != "open") {
			continue
		}
		if wantHead != "" && pull.head != wantHead {
			continue
		}
		if wantBase != "" && pull.base != wantBase {
			continue
		}
		out = append(out, a.pullPayload(*pull))
	}
	writeITJSON(w, http.StatusOK, out)
}

func (a *itSelfHostGitHubAPI) createPull(w http.ResponseWriter, r *http.Request) {
	body := decodeITBody(w, r)
	if body == nil {
		return
	}
	head, _ := body["head"].(string)
	base, _ := body["base"].(string)
	title, _ := body["title"].(string)
	pullBody, _ := body["body"].(string)
	a.next++
	a.creates[head]++
	pull := &itSelfHostPullRequest{
		number: a.next,
		title:  title,
		body:   pullBody,
		head:   head,
		base:   base,
		state:  "open",
	}
	a.pulls = append(a.pulls, pull)
	writeITJSON(w, http.StatusCreated, a.pullPayload(*pull))
}

func (a *itSelfHostGitHubAPI) pullSub(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(rest, "/")
	number, err := strconv.Atoi(parts[0])
	if err != nil {
		http.Error(w, "invalid pull number", http.StatusBadRequest)
		return
	}
	pull := a.findPull(number)
	if pull == nil {
		http.Error(w, "pull request not found", http.StatusNotFound)
		return
	}
	switch {
	case len(parts) == 1 && r.Method == http.MethodPatch:
		body := decodeITBody(w, r)
		if body == nil {
			return
		}
		if title, ok := body["title"].(string); ok {
			pull.title = title
		}
		if pullBody, ok := body["body"].(string); ok {
			pull.body = pullBody
		}
		if state, ok := body["state"].(string); ok {
			pull.state = state
		}
		a.patches[number]++
		writeITJSON(w, http.StatusOK, a.pullPayload(*pull))
	case len(parts) == 1 && r.Method == http.MethodGet:
		writeITJSON(w, http.StatusOK, a.pullPayload(*pull))
	case len(parts) == 2 && parts[1] == "reviews":
		writeITJSON(w, http.StatusOK, []map[string]any{})
	case len(parts) == 2 && parts[1] == "comments":
		writeITJSON(w, http.StatusOK, []map[string]any{})
	default:
		http.Error(w, "unexpected pull call "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func (a *itSelfHostGitHubAPI) commitSub(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(rest, "/")
	sha := parts[0]
	switch {
	case len(parts) == 2 && parts[1] == "check-runs":
		a.checkRuns(w, sha)
	case len(parts) == 2 && parts[1] == "status":
		writeITJSON(w, http.StatusOK, map[string]any{"state": "success", "statuses": []map[string]any{}})
	default:
		http.Error(w, "unexpected commit call "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

// checkRuns makes exactly one commit SHA per run fail its quality gate and every later SHA pass,
// which is what forces the trap to rework the slice once. A passing SHA also merges the pull
// request that carries it, so the following poll observes "merged" with a real merge commit.
func (a *itSelfHostGitHubAPI) checkRuns(w http.ResponseWriter, sha string) {
	a.polls[sha]++
	failed, seen := a.failBySH[sha]
	if !seen {
		failed = !a.sawFail
		if failed {
			a.sawFail = true
		}
		a.failBySH[sha] = failed
	}
	if !failed {
		if mergeErr := a.mergePullForHead(sha); mergeErr != nil {
			http.Error(w, "merge pull request: "+mergeErr.Error(), http.StatusInternalServerError)
			return
		}
	}
	conclusion := "success"
	if failed {
		conclusion = "failure"
	}
	writeITJSON(w, http.StatusOK, map[string]any{
		"total_count": 1,
		"check_runs": []map[string]any{{
			"name":       "go-quality",
			"head_sha":   sha,
			"status":     "completed",
			"conclusion": conclusion,
			"html_url":   "https://github.example.com/acme/widgets/runs/1",
			"output": map[string]any{
				"title":   "go-quality",
				"summary": conclusion,
			},
		}},
	})
}

func (a *itSelfHostGitHubAPI) mergePullForHead(sha string) error {
	for _, pull := range a.pulls {
		if pull.merged || pull.state != "open" {
			continue
		}
		headSHA, err := itSelfHostGit(a.bareDir, "-c", "safe.bareRepository=all",
			"rev-parse", "--verify", "refs/heads/"+pull.head)
		if err != nil || headSHA != sha {
			continue
		}
		mergeSHA, err := itSelfHostMergePull(
			a.bareDir, pull.base, pull.head, fmt.Sprintf("Merge pull request #%d", pull.number))
		if err != nil {
			return err
		}
		pull.merged = true
		pull.state = "closed"
		pull.mergeSHA = mergeSHA
		a.merges[pull.number] = mergeSHA
		return nil
	}
	return nil
}

func (a *itSelfHostGitHubAPI) findPull(number int) *itSelfHostPullRequest {
	for _, pull := range a.pulls {
		if pull.number == number {
			return pull
		}
	}
	return nil
}

func (a *itSelfHostGitHubAPI) pullPayload(pull itSelfHostPullRequest) map[string]any {
	headSHA, _ := itSelfHostGit(a.bareDir, "-c", "safe.bareRepository=all",
		"rev-parse", "--verify", "refs/heads/"+pull.head)
	baseSHA, _ := itSelfHostGit(a.bareDir, "-c", "safe.bareRepository=all",
		"rev-parse", "--verify", "refs/heads/"+pull.base)
	payload := map[string]any{
		"number":           pull.number,
		"html_url":         fmt.Sprintf("https://github.example.com/acme/widgets/pull/%d", pull.number),
		"node_id":          fmt.Sprintf("PR_node%d", pull.number),
		"title":            pull.title,
		"body":             pull.body,
		"draft":            false,
		"state":            pull.state,
		"merged":           pull.merged,
		"merge_commit_sha": pull.mergeSHA,
		"head":             map[string]any{"sha": headSHA, "ref": pull.head},
		"base":             map[string]any{"sha": baseSHA, "ref": pull.base},
	}
	return payload
}

func (a *itSelfHostGitHubAPI) snapshot() (creates map[string]int, patches map[int]int, polls map[string]int, total int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	creates = make(map[string]int, len(a.creates))
	for key, value := range a.creates {
		creates[key] = value
	}
	patches = make(map[int]int, len(a.patches))
	for key, value := range a.patches {
		patches[key] = value
	}
	polls = make(map[string]int, len(a.polls))
	for key, value := range a.polls {
		polls[key] = value
	}
	return creates, patches, polls, a.next
}

// mergedSHAs returns the merge commit each pull request actually published, keyed by PR number.
// This is the independent record the progression test compares the actor-reported SHAs against.
func (a *itSelfHostGitHubAPI) mergedSHAs() map[int]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[int]string, len(a.merges))
	for number, sha := range a.merges {
		out[number] = sha
	}
	return out
}

func decodeITBody(w http.ResponseWriter, r *http.Request) map[string]any {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusInternalServerError)
		return nil
	}
	body := make(map[string]any)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			http.Error(w, "decode body: "+err.Error(), http.StatusBadRequest)
			return nil
		}
	}
	return body
}

func writeITJSON(w http.ResponseWriter, status int, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "marshal response: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// itSelfHostGit runs one git plumbing command and returns the trimmed output.
func itSelfHostGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=sofa it",
		"GIT_AUTHOR_EMAIL=it@sofa.local",
		"GIT_COMMITTER_NAME=sofa it",
		"GIT_COMMITTER_EMAIL=it@sofa.local",
	)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// itSelfHostMergePull creates a real two-parent merge commit inside the bare repository and
// advances the base branch to it, mirroring what GitHub does right after a merge.
func itSelfHostMergePull(bareDir, baseRef, headRef, subject string) (string, error) {
	tree, err := itSelfHostGit(bareDir, "-c", "safe.bareRepository=all",
		"merge-tree", "--write-tree", "--no-messages", "refs/heads/"+baseRef, "refs/heads/"+headRef)
	if err != nil {
		return "", fmt.Errorf("merge-tree: %w: %s", err, tree)
	}
	baseSHA, err := itSelfHostGit(bareDir, "-c", "safe.bareRepository=all",
		"rev-parse", "--verify", "refs/heads/"+baseRef)
	if err != nil {
		return "", fmt.Errorf("resolve base: %w", err)
	}
	headSHA, err := itSelfHostGit(bareDir, "-c", "safe.bareRepository=all",
		"rev-parse", "--verify", "refs/heads/"+headRef)
	if err != nil {
		return "", fmt.Errorf("resolve head: %w", err)
	}
	mergeSHA, err := itSelfHostGit(bareDir, "-c", "safe.bareRepository=all",
		"commit-tree", tree, "-p", baseSHA, "-p", headSHA, "-m", subject)
	if err != nil {
		return "", fmt.Errorf("commit-tree: %w: %s", err, mergeSHA)
	}
	if _, err := itSelfHostGit(bareDir, "-c", "safe.bareRepository=all",
		"update-ref", "refs/heads/"+baseRef, mergeSHA); err != nil {
		return "", fmt.Errorf("update-ref: %w", err)
	}
	return mergeSHA, nil
}

// itSelfHostHCL is the frozen 055 self-host pipeline driven end to end: an ordered
// `Slices []SlicePlan` plan, a `serialized_worker` implementation chain, and the configurable
// `after` chain (human review -> GitHub PR upsert -> human PR review -> wait for merge).
const itSelfHostHCL = `
source "project" {
  url    = %[1]q
  branch = "main"
}

source "github" {
  url       = %[2]q
  branch    = "main"
  token_ref = "GITHUB_TOKEN"
}

sandbox "host_dev" {
  runtime = "host"
}

harness "copilot" {}

go_tool "submit_slice_plan" {
  description = "Submit the ordered list of scoped implementation slices."

  # The program is the one shipped by examples/copilot-agy-self-host so this fixture can
  # never drift from the real tool.
  source = <<-GO
%[3]s
  GO
}

trap "human" "review_code" {
  prompt  = "Review the slice implementation before opening its pull request."
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }
}

action "github_pr" "upsert_pr" {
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
    body  = "Automated slice delivery for ${caller.name}."
  }
}

trap "human" "review_pr" {
  prompt  = "Review the opened pull request before waiting for merge."
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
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

worker "plan_slices" {
  upstream          = source.project
  sandbox           = sandbox.host_dev
  harness           = harness.copilot
  model             = "fake-model"
  terminate_tool_id = go_tool.submit_slice_plan.id
  writable_paths    = ["plan/**", "allowed/**"]
  system_prompt     = "Submit the ordered slice plan."
}

serialized_worker "implement_slices" {
  upstream = worker.plan_slices

  workers = [
    for slice in jsondecodewithtype(
      worker.plan_slices.result,
      object({ slices = list(object({ name = string, prompt = string })) })
    ).slices : {
      name           = slice.name
      sandbox        = sandbox.host_dev
      harness        = harness.copilot
      model          = "fake-model"
      writable_paths = ["pkg/**"]
      system_prompt  = "Implement exactly one slice."
      prompt         = "Slice Key: ${slice.name}\n\n${slice.prompt}"
      after          = [trap.human.review_code, action.github_pr.upsert_pr, trap.human.review_pr, trap.github_pr.wait_merged]
    }
  ]
}

preserve "integration_branch" {
  upstream = serialized_worker.implement_slices
}

output "final_commit_sha" {
  description = "Final Git commit SHA produced by the last implemented slice."
  value       = serialized_worker.implement_slices.commit_sha
}

output "final_branch" {
  description = "Managed Git branch containing the final implemented slice."
  value       = serialized_worker.implement_slices.work_branch
}
`

// itSelfHostShippedSliceToolSource returns the exact `go_tool "submit_slice_plan"` program that
// examples/copilot-agy-self-host ships, so the fixture below drives the production tool instead
// of a hand-maintained copy that could silently drift from it.
func itSelfHostShippedSliceToolSource(t *testing.T) string {
	t.Helper()

	path := filepath.Join("..", "..", "..", "examples", "copilot-agy-self-host", "main.sofa.hcl")
	src, err := os.ReadFile(path)
	require.NoError(t, err)

	file, diags := hclsyntax.ParseConfig(src, path, hcl.InitialPos)
	require.False(t, diags.HasErrors(), diags.Error())
	body, ok := file.Body.(*hclsyntax.Body)
	require.True(t, ok)

	for _, block := range body.Blocks {
		if block.Type != "go_tool" || len(block.Labels) != 1 || block.Labels[0] != "submit_slice_plan" {
			continue
		}
		attr, ok := block.Body.Attributes["source"]
		require.True(t, ok, `go_tool "submit_slice_plan" has no source attribute`)
		value, valueDiags := attr.Expr.Value(nil)
		require.False(t, valueDiags.HasErrors(), valueDiags.Error())
		return strings.TrimSuffix(value.AsString(), "\n")
	}

	t.Fatalf("%s does not ship go_tool \"submit_slice_plan\"", path)
	return ""
}

// itSelfHostFixtureHCL renders the frozen self-host fixture with the shipped slice-plan tool
// program injected.
func itSelfHostFixtureHCL(t *testing.T, bareDir string) string {
	t.Helper()
	return fmt.Sprintf(itSelfHostHCL, bareDir, itSelfHostGitHubRepoURL, itSelfHostShippedSliceToolSource(t))
}

// TestIntegration_SelfHostPipelineFixturePlans proves the frozen fixture is a well-formed
// workflow independently of the sidecar. It plans without daprd so a malformed block (for
// example an unlabeled rework rule) fails on every machine instead of only on one that happens
// to have the Dapr runtime installed.
func TestIntegration_SelfHostPipelineFixturePlans(t *testing.T) {
	ctx := context.Background()
	bareDir, _ := initBareRepoForRunIT(t)

	configDir := filepath.Join(t.TempDir(), "hcl-cfg")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(configDir, "main.sofa.hcl"),
		[]byte(strings.TrimLeft(itSelfHostFixtureHCL(t, bareDir), "\n")),
		0o600,
	))

	loadedCtx, diags, err := appcfg.LoadDirectoryContext(ctx, configDir)
	require.NoError(t, err)
	require.False(t, diags.HasErrors(), diags.Error())

	cfg := planner.NewSofaConfig(planner.ConfigArgs{
		Context:    ctx,
		Directory:  configDir,
		BundlePath: "config",
	})
	require.NoError(t, cfg.Init(loadedCtx.Blocks))
	require.NoError(t, cfg.RunPlan())
	planned, err := cfg.ExportPlan(planner.ExportOptions{})
	require.NoError(t, err)

	var waitMerged plan.NodeSpec
	found := false
	for _, plannedNode := range planned.Nodes() {
		if plannedNode.Address == "trap.github_pr.wait_merged" {
			waitMerged, found = plannedNode, true
		}
	}
	require.True(t, found, "fixture lost trap.github_pr.wait_merged")

	reworks := waitMerged.Config.GetAttr("reworks")
	require.Equal(t, 1, reworks.LengthInt(), "fixture must declare exactly one checks_failed rework")
	rework := reworks.Index(cty.NumberIntVal(0))
	assert.Equal(t, "checks_failed", rework.GetAttr("name").AsString())
	assert.Equal(t, 1, rework.GetAttr("on").LengthInt())
	assert.Equal(t, "checks_failed", rework.GetAttr("on").Index(cty.NumberIntVal(0)).AsString())
	assert.Equal(t, "caller", rework.GetAttr("target").AsString())
	assert.True(t, cty.NumberIntVal(3).RawEquals(rework.GetAttr("max_reworks")))
	assert.True(t, rework.GetAttr("max_reworks_set").True())

	// The PR action must carry the authentication binding the daemon resolves credentials
	// through: evaluating the config body (not only planning it) proves the fixture asks for
	// the same source-keyed token the shipped example asks for.
	var githubSource plan.NodeSpec
	for _, plannedNode := range planned.Nodes() {
		if plannedNode.Address == "source.github" {
			githubSource = plannedNode
		}
	}
	require.NotEmpty(t, githubSource.Address, "fixture lost source.github")
	require.True(t, githubSource.Config.Type().HasAttribute("token_ref"))
	require.False(t, githubSource.Config.GetAttr("token_ref").IsNull(),
		"the fixture delivers pull requests, so its source must declare a token_ref")

	evalCtx, err := applyeval.BuildEvalContext(planned, applyeval.RuntimeState{
		Sources: map[string]applyeval.SourceRuntimeState{
			"source.github": {
				URL:       itSelfHostGitHubRepoURL,
				Branch:    "main",
				CommitSHA: strings.Repeat("c", 40),
			},
		},
	}, applyeval.WithBaseDir(t.TempDir()))
	require.NoError(t, err)

	actionConfig, err := applyeval.EvalAfterStepConfig(
		evalCtx,
		planned,
		applyeval.AfterStepSpec{Index: 1, Kind: applyeval.AfterKindAction, Address: "action.github_pr.upsert_pr"},
		applyeval.CallerState{
			Kind:       "serialized_worker",
			Name:       "slice-0",
			WorkBranch: "sofa/work/run-it-055-self-host-pr/slice-0",
			CommitSHA:  strings.Repeat("c", 40),
		},
		nil,
	)
	require.NoError(t, err, "the fixture's PR action config must evaluate for a slice caller")
	into := actionConfig.GetAttr("into")
	require.True(t, into.Type().HasAttribute("address"),
		"the fixture's PR action must name the source whose token_ref authenticates the REST API")
	assert.Equal(t, "source.github", into.GetAttr("address").AsString())
	assert.Equal(t, itSelfHostGitHubRepoURL, into.GetAttr("url").AsString())
}
