package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// githubPRTestPull mirrors the pull request payload the client decodes.
type githubPRTestPull struct {
	Number         int    `json:"number"`
	HTMLURL        string `json:"html_url"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	Head           struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type githubPRTestCheckOutput struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
}

type githubPRTestCheckRun struct {
	Name       string                  `json:"name"`
	HeadSHA    string                  `json:"head_sha"`
	Status     string                  `json:"status"`
	Conclusion string                  `json:"conclusion"`
	HTMLURL    string                  `json:"html_url"`
	Output     githubPRTestCheckOutput `json:"output"`
}

type githubPRTestStatus struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
	SHA         string `json:"sha"`
}

type githubPRTestUser struct {
	Login string `json:"login"`
}

type githubPRTestReview struct {
	ID    int64            `json:"id"`
	User  githubPRTestUser `json:"user"`
	State string           `json:"state"`
	Body  string           `json:"body"`
}

type githubPRTestComment struct {
	ID           int64            `json:"id"`
	Path         string           `json:"path"`
	Line         int              `json:"line"`
	OriginalLine int              `json:"original_line"`
	Body         string           `json:"body"`
	User         githubPRTestUser `json:"user"`
	HTMLURL      string           `json:"html_url"`
}

// githubPRTestServer is one mutable GitHub API fixture: sequential ticks observe the state
// the test installed between polls, exactly like a live PR evolving.
type githubPRTestServer struct {
	mu       sync.Mutex
	server   *httptest.Server
	pr       githubPRTestPull
	runs     []githubPRTestCheckRun
	statuses []githubPRTestStatus
	reviews  []githubPRTestReview
	comments []githubPRTestComment
	prStatus int
	auth     []string
}

func newGitHubPRTestServer(t *testing.T) *githubPRTestServer {
	t.Helper()
	fixture := &githubPRTestServer{pr: defaultGitHubPRTestPull()}
	fixture.server = httptest.NewServer(fixture)
	t.Cleanup(fixture.server.Close)
	return fixture
}

func defaultGitHubPRTestPull() githubPRTestPull {
	pull := githubPRTestPull{
		Number:  7,
		HTMLURL: "https://github.test/o/r/pull/7",
		State:   "open",
	}
	pull.Head.SHA = "sha-current"
	pull.Base.Ref = "main"
	return pull
}

func (s *githubPRTestServer) apiBase() string { return s.server.URL }

func (s *githubPRTestServer) setPR(pull githubPRTestPull) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pr = pull
}

func (s *githubPRTestServer) setCheckRuns(runs ...githubPRTestCheckRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs = runs
}

func (s *githubPRTestServer) setCommitStatuses(statuses ...githubPRTestStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses = statuses
}

func (s *githubPRTestServer) setReviews(reviews ...githubPRTestReview) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reviews = reviews
}

func (s *githubPRTestServer) setReviewComments(comments ...githubPRTestComment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.comments = comments
}

func (s *githubPRTestServer) setPRStatus(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prStatus = code
}

func (s *githubPRTestServer) authHeaders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auth...)
}

func (s *githubPRTestServer) requireBearerToken(t *testing.T) {
	t.Helper()
	headers := s.authHeaders()
	require.NotEmpty(t, headers)
	for _, header := range headers {
		require.Equal(t, "Bearer test-token", header)
	}
}

func (s *githubPRTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.auth = append(s.auth, r.Header.Get("Authorization"))

	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/check-runs"):
		writeGitHubPRTestJSON(w, map[string]any{
			"total_count": len(s.runs),
			"check_runs":  s.runs,
		})
	case strings.HasSuffix(path, "/status"):
		writeGitHubPRTestJSON(w, map[string]any{"state": "unknown", "statuses": s.statuses})
	case strings.HasSuffix(path, "/reviews"):
		writeGitHubPRTestJSON(w, s.reviews)
	case strings.HasSuffix(path, "/comments"):
		writeGitHubPRTestJSON(w, s.comments)
	case strings.Contains(path, "/pulls/"):
		if s.prStatus != 0 {
			w.WriteHeader(s.prStatus)
			_, _ = w.Write([]byte(`{"message":"fixture failure"}`))
			return
		}
		writeGitHubPRTestJSON(w, s.pr)
	default:
		http.NotFound(w, r)
	}
}

func writeGitHubPRTestJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func githubPRTestReviewFixture(id int64, login, state, body string) githubPRTestReview {
	return githubPRTestReview{ID: id, User: githubPRTestUser{Login: login}, State: state, Body: body}
}

func githubPRTestCommentFixture(id int64, login, path string, line, originalLine int, body string) githubPRTestComment {
	return githubPRTestComment{
		ID: id, User: githubPRTestUser{Login: login}, Path: path,
		Line: line, OriginalLine: originalLine, Body: body,
	}
}

func githubPRTestSourceValue(url string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":    cty.StringVal("source.origin"),
		"kind":       cty.StringVal("source"),
		"name":       cty.StringVal("origin"),
		"url":        cty.StringVal(url),
		"branch":     cty.StringVal("main"),
		"commit_sha": cty.UnknownVal(cty.String),
	})
}

func githubPRTestConfig(passOn []string, reworks []trapspec.ReworkConfig) trapspec.TrapConfig {
	return trapspec.TrapConfig{
		Address:  "trap.github_pr.review",
		Type:     trapspec.TypeGitHubPR,
		Name:     "review",
		Source:   githubPRTestSourceValue("https://github.test/o/r.git"),
		PRNumber: cty.NumberIntVal(7),
		PassOn:   passOn,
		Reworks:  reworks,
		EnvRefs:  map[string]string{"GITHUB_TOKEN": "GITHUB_TOKEN"},
	}
}

func testGitHubPRLookup(name string) (string, bool) {
	if name == "GITHUB_TOKEN" {
		return "test-token", true
	}
	return "", false
}

func newTestGitHubPRHandler(t *testing.T, fixture *githubPRTestServer, mutate func(*GitHubPRHandlerOptions)) *GitHubPRHandler {
	t.Helper()
	opts := GitHubPRHandlerOptions{APIBase: fixture.apiBase(), LookupEnv: testGitHubPRLookup}
	if mutate != nil {
		mutate(&opts)
	}
	handler, err := NewGitHubPRHandler(opts)
	require.NoError(t, err)
	return handler
}

func pollTestGitHubPR(t *testing.T, handler *GitHubPRHandler, cfg trapspec.TrapConfig) (PollOutcome, error) {
	t.Helper()
	return handler.Poll(context.Background(), PollRequest{
		Address:   cfg.Address,
		TrapType:  trapspec.TypeGitHubPR,
		TrapName:  cfg.Name,
		Config:    cfg,
		Caller:    cty.ObjectVal(map[string]cty.Value{"commit_sha": cty.StringVal("sha-current")}),
		LookupEnv: testGitHubPRLookup,
	})
}

func TestGitHubPRHandlerDefaultPollIntervalIsOneMinute(t *testing.T) {
	handler, err := NewGitHubPRHandler(GitHubPRHandlerOptions{})
	require.NoError(t, err)
	require.Equal(t, trapspec.TypeGitHubPR, handler.TrapType())

	cfg := trapspec.TrapConfig{}
	require.Equal(t, time.Minute, PollInterval(cfg))
	require.Equal(t, trapspec.DefaultPollInterval, PollInterval(cfg))

	explicit := 30 * time.Second
	cfg.PollInterval = &explicit
	require.Equal(t, explicit, PollInterval(cfg))

	zero := time.Duration(0)
	cfg.PollInterval = &zero
	require.Equal(t, time.Minute, PollInterval(cfg))
}

func TestGitHubPRHandlerWaitsForAllChecksBeforeAggregatedRework(t *testing.T) {
	fixture := newGitHubPRTestServer(t)
	handler := newTestGitHubPRHandler(t, fixture, nil)
	cfg := githubPRTestConfig(
		[]string{"checks_passed"},
		[]trapspec.ReworkConfig{{Name: "fix_checks", On: []string{"checks_failed"}}},
	)

	fixture.setCheckRuns(
		githubPRTestCheckRun{
			Name: "c1", HeadSHA: "sha-current", Status: "completed", Conclusion: "failure",
			HTMLURL: "https://ci/c1",
			Output:  githubPRTestCheckOutput{Title: "c1 title", Summary: "c1 failed summary"},
		},
		githubPRTestCheckRun{Name: "c2", HeadSHA: "sha-current", Status: "in_progress"},
		githubPRTestCheckRun{Name: "c3", HeadSHA: "sha-current", Status: "in_progress"},
	)

	first, err := pollTestGitHubPR(t, handler, cfg)
	require.NoError(t, err)
	require.Equal(t, PollWaiting, first.State)
	require.Contains(t, first.LastObserved, "1 failed")
	require.Contains(t, first.LastObserved, "2 pending")

	fixture.setCheckRuns(
		githubPRTestCheckRun{
			Name: "c1", HeadSHA: "sha-current", Status: "completed", Conclusion: "failure",
			HTMLURL: "https://ci/c1",
			Output:  githubPRTestCheckOutput{Title: "c1 title", Summary: "c1 failed summary"},
		},
		githubPRTestCheckRun{Name: "c2", HeadSHA: "sha-current", Status: "completed", Conclusion: "success"},
		githubPRTestCheckRun{
			Name: "c3", HeadSHA: "sha-current", Status: "completed", Conclusion: "failure",
			HTMLURL: "https://ci/c3",
			Output:  githubPRTestCheckOutput{Title: "c3 title", Summary: "c3 failed summary"},
		},
	)

	second, err := pollTestGitHubPR(t, handler, cfg)
	require.NoError(t, err)
	require.Equal(t, PollRework, second.State)
	require.Equal(t, "checks_failed", second.ReworkOn)
	require.Equal(t, "fix_checks", second.ReworkName)
	require.Contains(t, second.Summary, "c1")
	require.Contains(t, second.Summary, "c3")
	require.Contains(t, second.Summary, "https://ci/c1")
	require.Contains(t, second.Summary, "https://ci/c3")
	require.Contains(t, second.Summary, "c1 failed summary")
	require.Contains(t, second.Summary, "c3 failed summary")
	require.NotContains(t, second.Summary, "c2")

	fixture.requireBearerToken(t)
}

func TestGitHubPRHandlerChecksFailFastReturnsImmediately(t *testing.T) {
	fixture := newGitHubPRTestServer(t)
	handler := newTestGitHubPRHandler(t, fixture, nil)
	cfg := githubPRTestConfig(
		[]string{"checks_passed"},
		[]trapspec.ReworkConfig{{Name: "fix_checks", On: []string{"checks_failed"}}},
	)
	cfg.ChecksFailFast = true

	fixture.setCheckRuns(
		githubPRTestCheckRun{
			Name: "c1", HeadSHA: "sha-current", Status: "completed", Conclusion: "failure",
			HTMLURL: "https://ci/c1",
			Output:  githubPRTestCheckOutput{Title: "c1 title", Summary: "c1 failed summary"},
		},
		githubPRTestCheckRun{Name: "c2", HeadSHA: "sha-current", Status: "in_progress"},
		githubPRTestCheckRun{Name: "c3", HeadSHA: "sha-current", Status: "in_progress"},
	)

	outcome, err := pollTestGitHubPR(t, handler, cfg)
	require.NoError(t, err)
	require.Equal(t, PollRework, outcome.State)
	require.Equal(t, "checks_failed", outcome.ReworkOn)
	require.Equal(t, "fix_checks", outcome.ReworkName)
	require.Contains(t, outcome.Summary, "c1")
	require.NotContains(t, outcome.Summary, "c2")
	require.NotContains(t, outcome.Summary, "c3")
}

func TestGitHubPRHandlerChangesRequestedExtractsReviewAndInlineComments(t *testing.T) {
	fixture := newGitHubPRTestServer(t)
	handler := newTestGitHubPRHandler(t, fixture, nil)
	cfg := githubPRTestConfig(
		[]string{"merged"},
		[]trapspec.ReworkConfig{{Name: "revise", On: []string{"changes_requested"}}},
	)

	fixture.setReviews(githubPRTestReviewFixture(1, "alice", "CHANGES_REQUESTED", "Please fix the nil check."))
	fixture.setReviewComments(
		githubPRTestCommentFixture(10, "alice", "internal/a.go", 12, 12, "rename this"),
		githubPRTestCommentFixture(11, "bob", "internal/b.go", 0, 34, "add a test"),
	)

	outcome, err := pollTestGitHubPR(t, handler, cfg)
	require.NoError(t, err)
	require.Equal(t, PollRework, outcome.State)
	require.Equal(t, "changes_requested", outcome.ReworkOn)
	require.Equal(t, "revise", outcome.ReworkName)
	require.Contains(t, outcome.Summary, "Please fix the nil check.")
	require.Contains(t, outcome.Summary, "internal/a.go:12")
	require.Contains(t, outcome.Summary, "rename this")
	require.Contains(t, outcome.Summary, "internal/b.go:34")
	require.Contains(t, outcome.Summary, "add a test")

	again, err := pollTestGitHubPR(t, handler, cfg)
	require.NoError(t, err)
	require.Equal(t, outcome.Summary, again.Summary)
	fixture.requireBearerToken(t)
}

func TestGitHubPRHandlerClosedUnmergedReturnsPRClosedDecision(t *testing.T) {
	fixture := newGitHubPRTestServer(t)
	handler := newTestGitHubPRHandler(t, fixture, nil)
	cfg := githubPRTestConfig([]string{"merged"}, nil)

	pull := defaultGitHubPRTestPull()
	pull.State = "closed"
	pull.Merged = false
	fixture.setPR(pull)

	outcome, err := pollTestGitHubPR(t, handler, cfg)
	require.NoError(t, err)
	require.Equal(t, PollPRClosed, outcome.State)
	require.NotEqual(t, PollRework, outcome.State)
	require.Equal(t, cty.NilVal, outcome.Output)
	require.Equal(t, "closed", outcome.LastObserved)
	require.Equal(t, "trap_pr_closed", outcome.Details["decision_kind"])
	require.Equal(t, "7", outcome.Details["pr_number"])
	require.Equal(t, "https://github.test/o/r/pull/7", outcome.Details["url"])
	require.Contains(t, outcome.Details["reason"], "PR #7")
	require.Contains(t, outcome.Details["reason"], "closed without being merged")
	require.Equal(t, outcome.Details["reason"], outcome.Summary)
	require.Contains(t, outcome.Details["options"], "continue_rework")
	require.Contains(t, outcome.Details["options"], "abort_run")
}

func TestGitHubPRHandlerMergedPassesAndAdvancesUpstream(t *testing.T) {
	fixture := newGitHubPRTestServer(t)
	handler := newTestGitHubPRHandler(t, fixture, nil)
	cfg := githubPRTestConfig([]string{"merged"}, nil)

	pull := defaultGitHubPRTestPull()
	pull.State = "closed"
	pull.Merged = true
	pull.MergeCommitSHA = "merge123"
	fixture.setPR(pull)

	outcome, err := pollTestGitHubPR(t, handler, cfg)
	require.NoError(t, err)
	require.Equal(t, PollPass, outcome.State)
	require.Equal(t, "https://github.test/o/r.git", outcome.UpdatedURL)
	require.Equal(t, "main", outcome.UpdatedBranch)
	require.Equal(t, "merge123", outcome.UpdatedSHA)

	output := outcome.Output
	require.True(t, output.Type().IsObjectType())
	attributes := output.AsValueMap()
	require.Len(t, attributes, 7)
	names := make([]string, 0, len(attributes))
	for name := range attributes {
		names = append(names, name)
	}
	sort.Strings(names)
	require.Equal(t, []string{
		"branch", "commit_sha", "merge_commit_sha", "outcome", "pr_number", "state", "url",
	}, names)
	require.Equal(t, cty.NumberIntVal(7), output.GetAttr("pr_number"))
	require.Equal(t, "merged", output.GetAttr("outcome").AsString())
	require.Equal(t, "merged", output.GetAttr("state").AsString())
	require.Equal(t, "merge123", output.GetAttr("merge_commit_sha").AsString())
	require.Equal(t, "https://github.test/o/r.git", output.GetAttr("url").AsString())
	require.Equal(t, "main", output.GetAttr("branch").AsString())
	require.Equal(t, "merge123", output.GetAttr("commit_sha").AsString())
}

func TestGitHubPRHandlerIgnoresStaleHeadSHA(t *testing.T) {
	fixture := newGitHubPRTestServer(t)
	handler := newTestGitHubPRHandler(t, fixture, nil)
	cfg := githubPRTestConfig(
		[]string{"checks_passed"},
		[]trapspec.ReworkConfig{{Name: "fix_checks", On: []string{"checks_failed"}}},
	)

	fixture.setCheckRuns(
		githubPRTestCheckRun{
			Name: "stale", HeadSHA: "sha-old", Status: "completed", Conclusion: "failure",
			HTMLURL: "https://ci/stale",
			Output:  githubPRTestCheckOutput{Title: "stale title", Summary: "stale failure"},
		},
		githubPRTestCheckRun{Name: "current-1", HeadSHA: "sha-current", Status: "completed", Conclusion: "success"},
		githubPRTestCheckRun{Name: "current-2", HeadSHA: "sha-current", Status: "completed", Conclusion: "success"},
	)
	fixture.setCommitStatuses(githubPRTestStatus{
		Context: "stale-status", State: "failure", Description: "old", TargetURL: "https://ci/old", SHA: "sha-old",
	})

	outcome, err := pollTestGitHubPR(t, handler, cfg)
	require.NoError(t, err)
	require.Equal(t, PollPass, outcome.State)
	require.Equal(t, "checks_passed", outcome.Output.GetAttr("outcome").AsString())
	require.Empty(t, outcome.UpdatedSHA)
}

func TestGitHubPRHandlerPassesApprovedReview(t *testing.T) {
	fixture := newGitHubPRTestServer(t)
	handler := newTestGitHubPRHandler(t, fixture, nil)
	cfg := githubPRTestConfig([]string{"approved"}, nil)

	fixture.setCheckRuns(
		githubPRTestCheckRun{Name: "build", HeadSHA: "sha-current", Status: "completed", Conclusion: "success"},
	)
	fixture.setReviews(
		githubPRTestReviewFixture(1, "alice", "CHANGES_REQUESTED", "first pass"),
		githubPRTestReviewFixture(2, "alice", "APPROVED", "fixed"),
	)

	outcome, err := pollTestGitHubPR(t, handler, cfg)
	require.NoError(t, err)
	require.Equal(t, PollPass, outcome.State)
	require.Equal(t, "approved", outcome.Output.GetAttr("outcome").AsString())
	require.Equal(t, cty.NumberIntVal(7), outcome.Output.GetAttr("pr_number"))
	require.Equal(t, "sha-current", outcome.Output.GetAttr("commit_sha").AsString())
}

func TestGitHubPRHandlerRequiresTokenAndSource(t *testing.T) {
	fixture := newGitHubPRTestServer(t)
	handler := newTestGitHubPRHandler(t, fixture, nil)

	t.Run("missing token names the fix without leaking a value", func(t *testing.T) {
		cfg := githubPRTestConfig([]string{"merged"}, nil)
		cfg.EnvRefs = nil
		outcome, err := pollTestGitHubPR(t, handler, cfg)
		require.Error(t, err)
		require.Contains(t, err.Error(), "GITHUB_TOKEN")
		require.Contains(t, err.Error(), "token_ref")
		require.Contains(t, err.Error(), "SSH key")
		require.NotContains(t, err.Error(), "test-token")
		require.Empty(t, outcome.State)
	})

	t.Run("ssh key alone cannot authenticate the REST API", func(t *testing.T) {
		sshHandler := newTestGitHubPRHandler(t, fixture, func(opts *GitHubPRHandlerOptions) {
			sshKey := "SOFA_SSH_KEY"
			opts.ResolveSourceCred = func(string) (*string, *string, bool) {
				return nil, &sshKey, true
			}
		})
		cfg := githubPRTestConfig([]string{"merged"}, nil)
		cfg.EnvRefs = nil
		_, err := pollTestGitHubPR(t, sshHandler, cfg)
		require.Error(t, err)
		require.Contains(t, err.Error(), "SSH key")
	})

	t.Run("non-source block is rejected", func(t *testing.T) {
		cfg := githubPRTestConfig([]string{"merged"}, nil)
		cfg.Source = cty.ObjectVal(map[string]cty.Value{
			"address": cty.StringVal("sandbox.work"),
			"kind":    cty.StringVal("sandbox"),
			"url":     cty.StringVal("https://github.test/o/r.git"),
		})
		_, err := pollTestGitHubPR(t, handler, cfg)
		require.Error(t, err)
		require.Contains(t, err.Error(), "source")
	})

	t.Run("unknown pr_number is rejected", func(t *testing.T) {
		cfg := githubPRTestConfig([]string{"merged"}, nil)
		cfg.PRNumber = cty.UnknownVal(cty.Number)
		_, err := pollTestGitHubPR(t, handler, cfg)
		require.Error(t, err)
		require.Contains(t, err.Error(), "pr_number")

		cfg.PRNumber = cty.NilVal
		_, err = pollTestGitHubPR(t, handler, cfg)
		require.Error(t, err)
		require.Contains(t, err.Error(), "pr_number")
	})
}

func TestGitHubPRHandlerSurfacesAPIErrors(t *testing.T) {
	fixture := newGitHubPRTestServer(t)
	handler := newTestGitHubPRHandler(t, fixture, nil)
	cfg := githubPRTestConfig([]string{"merged"}, nil)
	fixture.setPRStatus(http.StatusInternalServerError)

	outcome, err := pollTestGitHubPR(t, handler, cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "trap trap.github_pr.review github_pr:")
	require.Contains(t, err.Error(), "HTTP 500")
	require.NotEqual(t, PollWaiting, outcome.State)
}

// Compile-time proof the production client satisfies the consumer-boundary interface.
var _ GitHubPRClient = (*actionruntime.GitHubClient)(nil)
