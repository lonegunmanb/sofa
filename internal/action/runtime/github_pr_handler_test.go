package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

var (
	githubPRTestSHA     = strings.Repeat("b", 40)
	githubPRTestAddress = ActionAddress{Type: actionspec.TypeGitHubPR, Name: "open"}
	githubPRTestRepoURL = "https://github.com/acme/widgets.git"
)

func githubPRTestFromValue(sha, workBranch string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":     cty.StringVal("worker.implement"),
		"kind":        cty.StringVal("worker"),
		"name":        cty.StringVal("implement"),
		"work_branch": cty.StringVal(workBranch),
		"commit_sha":  cty.StringVal(sha),
	})
}

func githubPRTestIntoValue(repoURL, branch string) cty.Value {
	return cty.ObjectVal(map[string]cty.Value{
		"address":    cty.StringVal("source.repo"),
		"kind":       cty.StringVal("source"),
		"name":       cty.StringVal("repo"),
		"url":        cty.StringVal(repoURL),
		"branch":     cty.StringVal(branch),
		"commit_sha": cty.UnknownVal(cty.String),
	})
}

func githubPRTestConfig(attrs map[string]cty.Value) cty.Value {
	return cty.ObjectVal(attrs)
}

func githubPRTestBaseConfig() map[string]cty.Value {
	return map[string]cty.Value{
		"from":  githubPRTestFromValue(githubPRTestSHA, "feat/implement"),
		"into":  githubPRTestIntoValue(githubPRTestRepoURL, "main"),
		"title": cty.StringVal("Implement feature"),
	}
}

func githubPRTestDefaultConfig() cty.Value {
	return githubPRTestConfig(githubPRTestBaseConfig())
}

func githubPRTestWith(attrs map[string]cty.Value, extra map[string]cty.Value) map[string]cty.Value {
	out := make(map[string]cty.Value, len(attrs)+len(extra))
	for name, value := range attrs {
		out[name] = value
	}
	for name, value := range extra {
		out[name] = value
	}
	return out
}

// ---------------------------------------------------------------------------
// Fake Git adapter
// ---------------------------------------------------------------------------

type githubPRTestPush struct {
	repoURL   string
	branch    string
	commitSHA string
	leaseSHA  string
	workspace string
}

type githubPRTestGit struct {
	mu sync.Mutex

	operations []string
	pushes     []githubPRTestPush
	prepares   []githubPRTestPush

	resolveSHA string
	resolveErr error
	prepareErr error
	pushErr    error
	hook       func(operation string)
}

func (g *githubPRTestGit) record(operation string) {
	g.mu.Lock()
	g.operations = append(g.operations, operation)
	hook := g.hook
	g.mu.Unlock()
	if hook != nil {
		hook(operation)
	}
}

func (g *githubPRTestGit) ops() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string{}, g.operations...)
}

func (g *githubPRTestGit) pushCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.pushes)
}

func (g *githubPRTestGit) ResolveBranchSHA(_ context.Context, repoURL, branch string, _ git.AuthConfig) (string, error) {
	g.record("resolve")
	return g.resolveSHA, g.resolveErr
}

func (g *githubPRTestGit) PrepareWorkspace(_ context.Context, repoURL, fetchBranch, pinSHA, destDir string, _ git.AuthConfig) error {
	g.record("prepare")
	g.mu.Lock()
	g.prepares = append(g.prepares, githubPRTestPush{
		repoURL: repoURL, branch: fetchBranch, commitSHA: pinSHA, workspace: destDir,
	})
	g.mu.Unlock()
	return g.prepareErr
}

func (g *githubPRTestGit) HeadSHA(context.Context, string) (string, error) { return "", nil }

func (g *githubPRTestGit) StatusPaths(context.Context, string) ([]git.ChangedPath, error) {
	return nil, nil
}

func (g *githubPRTestGit) RevertPaths(context.Context, string, []string) error { return nil }

func (g *githubPRTestGit) CommitAllAndPush(context.Context, string, string, string, string, git.AuthConfig) (string, bool, error) {
	return "", false, nil
}

func (g *githubPRTestGit) PushCommit(_ context.Context, workspaceDir, repoURL, remoteBranch, commitSHA, expectedOldRemoteSHA string, _ git.AuthConfig) error {
	g.record("push")
	g.mu.Lock()
	g.pushes = append(g.pushes, githubPRTestPush{
		repoURL: repoURL, branch: remoteBranch, commitSHA: commitSHA,
		leaseSHA: expectedOldRemoteSHA, workspace: workspaceDir,
	})
	g.mu.Unlock()
	return g.pushErr
}

func (g *githubPRTestGit) BranchContainsSHA(context.Context, string, string, string, git.AuthConfig) (string, bool, error) {
	return "", false, nil
}

func (g *githubPRTestGit) SquashCommitsSinceBase(context.Context, string, string, string, string) (string, bool, error) {
	return "", false, nil
}

func (g *githubPRTestGit) DeleteRemoteBranch(context.Context, string, string, git.AuthConfig) error {
	return nil
}

func (g *githubPRTestGit) RebaseCandidate(context.Context, string, string, string, string, git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}

func (g *githubPRTestGit) IntegrateCandidate(_ context.Context, _, _, _, _ string, _ git.MergeStrategy, _ string, _ git.AuthConfig) (git.RebaseOutcome, error) {
	return git.RebaseOutcome{}, nil
}

var _ git.Adapter = (*githubPRTestGit)(nil)

// ---------------------------------------------------------------------------
// Fake artifact reader
// ---------------------------------------------------------------------------

type githubPRTestReader struct {
	mu        sync.Mutex
	body      []byte
	err       error
	artifacts []cty.Value
}

func (r *githubPRTestReader) ReadBody(_ context.Context, artifact cty.Value) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.artifacts = append(r.artifacts, artifact)
	if r.err != nil {
		return nil, r.err
	}
	return append([]byte{}, r.body...), nil
}

func (r *githubPRTestReader) readCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.artifacts)
}

// ---------------------------------------------------------------------------
// HTTP recording helpers
// ---------------------------------------------------------------------------

type githubPRTestRecordedRequest struct {
	method        string
	path          string
	rawQuery      string
	authorization string
	accept        string
	apiVersion    string
	userAgent     string
	body          []byte
}

type githubPRTestRecorder struct {
	mu       sync.Mutex
	requests []githubPRTestRecordedRequest
}

func (r *githubPRTestRecorder) add(req githubPRTestRecordedRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, req)
}

func (r *githubPRTestRecorder) all() []githubPRTestRecordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]githubPRTestRecordedRequest{}, r.requests...)
}

func (r *githubPRTestRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

func githubPRTestStartServer(
	t *testing.T,
	respond func(w http.ResponseWriter, r *http.Request, body []byte),
) (*httptest.Server, *githubPRTestRecorder) {
	t.Helper()
	recorder := &githubPRTestRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		recorder.add(githubPRTestRecordedRequest{
			method:        r.Method,
			path:          r.URL.Path,
			rawQuery:      r.URL.RawQuery,
			authorization: r.Header.Get("Authorization"),
			accept:        r.Header.Get("Accept"),
			apiVersion:    r.Header.Get("X-GitHub-Api-Version"),
			userAgent:     r.Header.Get("User-Agent"),
			body:          body,
		})
		respond(w, r, body)
	}))
	t.Cleanup(srv.Close)
	return srv, recorder
}

func githubPRTestWriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// githubPRTestRespondPullCollection answers the pull collection consistently: GET lists,
// POST/PATCH return a single pull request.
func githubPRTestRespondPullCollection(w http.ResponseWriter, r *http.Request) {
	pull := map[string]any{
		"number":   1,
		"html_url": "https://github.com/acme/widgets/pull/1",
		"title":    "Implement feature",
		"body":     "",
		"state":    "open",
	}
	if r.Method == http.MethodGet {
		githubPRTestWriteJSON(w, http.StatusOK, []map[string]any{})
		return
	}
	githubPRTestWriteJSON(w, http.StatusOK, pull)
}

// githubPRTestPullServer simulates the GitHub pull-request collection with state.
type githubPRTestPullServer struct {
	mu         sync.Mutex
	pulls      []map[string]any
	nextNumber int
	requests   []githubPRTestRecordedRequest
}

func githubPRTestNewPullServer(t *testing.T) (*httptest.Server, *githubPRTestPullServer) {
	t.Helper()
	state := &githubPRTestPullServer{nextNumber: 1}
	srv := httptest.NewServer(http.HandlerFunc(state.serve))
	t.Cleanup(srv.Close)
	return srv, state
}

func (s *githubPRTestPullServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, githubPRTestRecordedRequest{
		method:        r.Method,
		path:          r.URL.Path,
		rawQuery:      r.URL.RawQuery,
		authorization: r.Header.Get("Authorization"),
		accept:        r.Header.Get("Accept"),
		apiVersion:    r.Header.Get("X-GitHub-Api-Version"),
		userAgent:     r.Header.Get("User-Agent"),
		body:          body,
	})

	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
		githubPRTestWriteJSON(w, http.StatusOK, s.pulls)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
		var payload struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Head  string `json:"head"`
			Base  string `json:"base"`
			Draft bool   `json:"draft"`
		}
		_ = json.Unmarshal(body, &payload)
		number := s.nextNumber
		s.nextNumber++
		pull := map[string]any{
			"number":   number,
			"html_url": fmt.Sprintf("https://github.com/acme/widgets/pull/%d", number),
			"title":    payload.Title,
			"body":     payload.Body,
			"draft":    payload.Draft,
			"state":    "open",
			"head":     map[string]any{"sha": githubPRTestSHA},
			"base":     map[string]any{"ref": payload.Base},
		}
		s.pulls = append(s.pulls, pull)
		githubPRTestWriteJSON(w, http.StatusCreated, pull)
	case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/pulls/"):
		var payload struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		}
		_ = json.Unmarshal(body, &payload)
		number, _ := strconv.Atoi(path.Base(r.URL.Path))
		for _, pull := range s.pulls {
			if pull["number"].(int) == number {
				pull["title"] = payload.Title
				pull["body"] = payload.Body
				githubPRTestWriteJSON(w, http.StatusOK, pull)
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *githubPRTestPullServer) snapshot() []githubPRTestRecordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]githubPRTestRecordedRequest{}, s.requests...)
}

func (s *githubPRTestPullServer) methodCount(method string) int {
	count := 0
	for _, req := range s.snapshot() {
		if req.method == method {
			count++
		}
	}
	return count
}

func (s *githubPRTestPullServer) firstBody(method string) map[string]any {
	for _, req := range s.snapshot() {
		if req.method != method {
			continue
		}
		var decoded map[string]any
		_ = json.Unmarshal(req.body, &decoded)
		return decoded
	}
	return nil
}

func (s *githubPRTestPullServer) addExistingPull(number int, title, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if number >= s.nextNumber {
		s.nextNumber = number + 1
	}
	s.pulls = append(s.pulls, map[string]any{
		"number":   number,
		"html_url": fmt.Sprintf("https://github.com/acme/widgets/pull/%d", number),
		"title":    title,
		"body":     body,
		"draft":    false,
		"state":    "open",
		"head":     map[string]any{"sha": githubPRTestSHA},
		"base":     map[string]any{"ref": "main"},
	})
}

func githubPRTestHandlerWith(t *testing.T, opts GitHubPRHandlerOptions) *githubPRHandler {
	t.Helper()
	handler, ok := NewGitHubPRHandler(opts).(*githubPRHandler)
	require.True(t, ok)
	return handler
}

// ---------------------------------------------------------------------------
// T001 — URL parsing
// ---------------------------------------------------------------------------

func TestGitHubPRParseRepoURL(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    GitHubRepo
		wantErr string
	}{
		{
			name: "github https",
			raw:  "https://github.com/acme/widgets",
			want: GitHubRepo{Owner: "acme", Name: "widgets", Host: "github.com",
				WebBase: "https://github.com", APIBase: "https://api.github.com"},
		},
		{
			name: "github https dot git with whitespace",
			raw:  "  https://github.com/acme/widgets.git  ",
			want: GitHubRepo{Owner: "acme", Name: "widgets", Host: "github.com",
				WebBase: "https://github.com", APIBase: "https://api.github.com"},
		},
		{
			name: "github https trailing slash",
			raw:  "https://github.com/acme/widgets/",
			want: GitHubRepo{Owner: "acme", Name: "widgets", Host: "github.com",
				WebBase: "https://github.com", APIBase: "https://api.github.com"},
		},
		{
			name: "scp github",
			raw:  "git@github.com:acme/widgets.git",
			want: GitHubRepo{Owner: "acme", Name: "widgets", Host: "github.com",
				WebBase: "https://github.com", APIBase: "https://api.github.com"},
		},
		{
			name: "ssh github",
			raw:  "ssh://git@github.com/acme/widgets",
			want: GitHubRepo{Owner: "acme", Name: "widgets", Host: "github.com",
				WebBase: "https://github.com", APIBase: "https://api.github.com"},
		},
		{
			name: "ssh github with port",
			raw:  "ssh://git@github.com:22/acme/widgets.git",
			want: GitHubRepo{Owner: "acme", Name: "widgets", Host: "github.com:22",
				WebBase: "https://github.com:22", APIBase: "https://github.com:22/api/v3"},
		},
		{
			name: "ghes https",
			raw:  "https://github.example.com/acme/widgets",
			want: GitHubRepo{Owner: "acme", Name: "widgets", Host: "github.example.com",
				WebBase: "https://github.example.com", APIBase: "https://github.example.com/api/v3"},
		},
		{
			name: "ghes scp",
			raw:  "git@ghe.corp.example:team/service.git",
			want: GitHubRepo{Owner: "team", Name: "service", Host: "ghe.corp.example",
				WebBase: "https://ghe.corp.example", APIBase: "https://ghe.corp.example/api/v3"},
		},
		{name: "empty", raw: "   ", wantErr: "URL must not be empty"},
		{name: "missing repo", raw: "https://github.com/acme", wantErr: "owner/repo"},
		{name: "extra segment", raw: "https://github.com/acme/widgets/extra", wantErr: "owner/repo"},
		{name: "credentials", raw: "https://user:pass@github.com/acme/widgets", wantErr: "credentials"},
		{name: "file scheme", raw: "file:///tmp/repo", wantErr: "unsupported URL scheme"},
		{name: "query", raw: "https://github.com/acme/widgets?ref=main", wantErr: "query"},
		{name: "fragment", raw: "https://github.com/acme/widgets#readme", wantErr: "fragment"},
		{name: "relative", raw: "acme/widgets", wantErr: "parse GitHub remote URL"},
		{name: "scp wrong user", raw: "bob@github.com:acme/widgets.git", wantErr: "user"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseGitHubRepoURL(tc.raw)
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// ---------------------------------------------------------------------------
// T002 — client headers and API base override
// ---------------------------------------------------------------------------

func TestGitHubPRClientHeadersAndAPIBaseOverride(t *testing.T) {
	srv, recorder := githubPRTestStartServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		githubPRTestWriteJSON(w, http.StatusOK, []map[string]any{})
	})

	repo, err := ParseGitHubRepoURL("https://github.com/acme/widgets")
	require.NoError(t, err)
	client := NewGitHubClient(repo, GitHubClientOptions{Token: "s3cret", APIBase: srv.URL})
	pr, err := client.FindOpenPullRequest(context.Background(), "feat/x", "main")
	require.NoError(t, err)
	require.Nil(t, pr)

	requests := recorder.all()
	require.Len(t, requests, 1)
	request := requests[0]
	require.Equal(t, http.MethodGet, request.method)
	require.Equal(t, "/repos/acme/widgets/pulls", request.path)
	require.Equal(t, "s3cret", strings.TrimPrefix(request.authorization, "Bearer "))
	require.Equal(t, "application/vnd.github+json", request.accept)
	require.Equal(t, "2022-11-28", request.apiVersion)
	require.Equal(t, "sofa", request.userAgent)

	query := request.rawQuery
	require.Contains(t, query, "state=open")
	require.Contains(t, query, "head=acme%3Afeat%2Fx")
	require.Contains(t, query, "base=main")

	require.Equal(t, "https://github.com/acme/widgets/pull/7", client.WebPullRequestURL(7))
}

func TestGitHubPRClientErrorClassification(t *testing.T) {
	token := "s3cret-token"
	status := http.StatusInternalServerError
	srv, _ := githubPRTestStartServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(strings.Repeat("x", 700) + " " + token))
	})
	repo, err := ParseGitHubRepoURL("https://github.com/acme/widgets")
	require.NoError(t, err)
	client := NewGitHubClient(repo, GitHubClientOptions{Token: token, APIBase: srv.URL})

	_, err = client.CreatePullRequest(context.Background(), GitHubPullRequestInput{
		Title: "t", Head: "feat/x", Base: "main",
	})
	require.ErrorContains(t, err, "github_pr create pull request: HTTP 500:")
	require.False(t, IsPermanent(err))

	status = http.StatusUnprocessableEntity
	_, err = client.CreatePullRequest(context.Background(), GitHubPullRequestInput{
		Title: "t", Head: "feat/x", Base: "main",
	})
	require.ErrorContains(t, err, "github_pr create pull request: HTTP 422:")
	require.True(t, IsPermanent(err))
}

func TestGitHubPRClientRedactsTokenFromErrors(t *testing.T) {
	token := "super-secret-token-value"
	srv, _ := githubPRTestStartServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("invalid token " + token))
	})
	repo, err := ParseGitHubRepoURL("https://github.com/acme/widgets")
	require.NoError(t, err)
	client := NewGitHubClient(repo, GitHubClientOptions{Token: token, APIBase: srv.URL})

	_, err = client.FindOpenPullRequest(context.Background(), "feat/x", "main")
	require.Error(t, err)
	require.NotContains(t, err.Error(), token)
	require.Contains(t, err.Error(), "github_pr find pull request: HTTP 401:")
}

// ---------------------------------------------------------------------------
// T003 — config validation
// ---------------------------------------------------------------------------

func TestGitHubPRConfigValidation(t *testing.T) {
	artifactBody := []byte("# Summary\n")
	newReader := func() *githubPRTestReader {
		return &githubPRTestReader{body: artifactBody}
	}

	tests := []struct {
		name    string
		config  cty.Value
		reader  *githubPRTestReader
		wantErr string
		check   func(t *testing.T, cfg githubPRConfig)
	}{
		{
			name:    "nil config",
			config:  cty.NilVal,
			wantErr: "github_pr config is required",
		},
		{
			name:    "non object config",
			config:  cty.StringVal("nope"),
			wantErr: "github_pr config is required",
		},
		{
			name: "unknown argument",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"enabled": cty.BoolVal(true),
			})),
			wantErr: `github_pr config: unsupported argument "enabled"`,
		},
		{
			name: "missing from",
			config: githubPRTestConfig(map[string]cty.Value{
				"into":  githubPRTestIntoValue(githubPRTestRepoURL, "main"),
				"title": cty.StringVal("t"),
			}),
			wantErr: "github_pr config requires from",
		},
		{
			name: "from not object",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"from": cty.StringVal("worker.implement"),
			})),
			wantErr: "github_pr from must be an object",
		},
		{
			name: "invalid commit sha",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"from": githubPRTestFromValue("deadbeef", "feat/implement"),
			})),
			wantErr: `github_pr from.commit_sha "deadbeef" is not a valid commit SHA`,
		},
		{
			name: "missing into",
			config: githubPRTestConfig(map[string]cty.Value{
				"from":  githubPRTestFromValue(githubPRTestSHA, "feat/implement"),
				"title": cty.StringVal("t"),
			}),
			wantErr: "github_pr config requires into",
		},
		{
			name: "into not object",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"into": cty.StringVal("source.repo"),
			})),
			wantErr: "github_pr into must be an object",
		},
		{
			name: "empty into url",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"into": githubPRTestIntoValue("  ", "main"),
			})),
			wantErr: "github_pr into.url must not be empty",
		},
		{
			name: "invalid into url",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"into": githubPRTestIntoValue("/tmp/bare.git", "main"),
			})),
			wantErr: "parse GitHub remote URL",
		},
		{
			name: "missing head and work branch",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"from": githubPRTestFromValue(githubPRTestSHA, ""),
			})),
			wantErr: "github_pr config requires head_branch or from.work_branch",
		},
		{
			name: "invalid head branch",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"head_branch": cty.StringVal("bad..ref"),
			})),
			wantErr: `github_pr config: head_branch "bad..ref" is not a valid branch name:`,
		},
		{
			name: "invalid base branch",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"base_branch": cty.StringVal("bad..ref"),
			})),
			wantErr: `github_pr config: base_branch "bad..ref" is not a valid branch name:`,
		},
		{
			name: "equal branches",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"head_branch": cty.StringVal("main"),
			})),
			wantErr: `github_pr config: head_branch "main" must differ from base_branch "main"`,
		},
		{
			name: "missing title",
			config: githubPRTestConfig(map[string]cty.Value{
				"from": githubPRTestFromValue(githubPRTestSHA, "feat/implement"),
				"into": githubPRTestIntoValue(githubPRTestRepoURL, "main"),
			}),
			wantErr: "github_pr config requires title",
		},
		{
			name: "blank title",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"title": cty.StringVal("   "),
			})),
			wantErr: "github_pr config: title must not be empty",
		},
		{
			name: "invalid draft",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"draft": cty.StringVal("yes"),
			})),
			wantErr: "github_pr config: draft must be a bool",
		},
		{
			name: "invalid body type",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"body": cty.NumberIntVal(1),
			})),
			wantErr: "github_pr config: body must be a string or an artifact object",
		},
		{
			name: "unknown title",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"title": cty.UnknownVal(cty.String),
			})),
			wantErr: "github_pr config: title must be known at runtime",
		},
		{
			name: "artifact body",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"body": cty.ObjectVal(map[string]cty.Value{
					"kind":     cty.StringVal("artifact"),
					"id":       cty.StringVal("art_1"),
					"name":     cty.StringVal("summary"),
					"rel_path": cty.StringVal("summary.md"),
				}),
			})),
			reader: newReader(),
			check: func(t *testing.T, cfg githubPRConfig) {
				require.Equal(t, string(artifactBody), cfg.body)
			},
		},
		{
			name: "invalid utf8 artifact body",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"body": cty.ObjectVal(map[string]cty.Value{
					"kind":     cty.StringVal("artifact"),
					"id":       cty.StringVal("art_1"),
					"name":     cty.StringVal("summary"),
					"rel_path": cty.StringVal("summary.md"),
				}),
			})),
			reader:  &githubPRTestReader{body: []byte{0xff, 0xfe}},
			wantErr: `github_pr config: body artifact "summary" is not valid UTF-8`,
		},
		{
			name:   "defaults resolve",
			config: githubPRTestDefaultConfig(),
			check: func(t *testing.T, cfg githubPRConfig) {
				require.Equal(t, "feat/implement", cfg.headBranch)
				require.Equal(t, "main", cfg.baseBranch)
				require.Equal(t, githubPRTestSHA, cfg.fromCommitSHA)
				require.Equal(t, "acme", cfg.repo.Owner)
				require.False(t, cfg.draft)
				require.Empty(t, cfg.body)
			},
		},
		{
			name: "explicit head and base with body and draft",
			config: githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
				"head_branch": cty.StringVal("feat/explicit"),
				"base_branch": cty.StringVal("release"),
				"body":        cty.StringVal("literal body"),
				"draft":       cty.True,
			})),
			check: func(t *testing.T, cfg githubPRConfig) {
				require.Equal(t, "feat/explicit", cfg.headBranch)
				require.Equal(t, "release", cfg.baseBranch)
				require.Equal(t, "literal body", cfg.body)
				require.True(t, cfg.draft)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reader := tc.reader
			if reader == nil {
				reader = newReader()
			}
			handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{Artifacts: reader})
			cfg, err := handler.decodeConfig(context.Background(), Request{Config: tc.config})
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.check != nil {
				tc.check(t, cfg)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// T005 — truncation
// ---------------------------------------------------------------------------

const githubPRTestNotice = "\n\n---\n\n_Truncated: artifact body exceeded the 60000-byte PR body limit._"

func TestGitHubPRTruncateBody(t *testing.T) {
	t.Run("ascii under limit", func(t *testing.T) {
		out, err := githubPRTruncateBody([]byte(strings.Repeat("a", 100)))
		require.NoError(t, err)
		require.Equal(t, strings.Repeat("a", 100), out)
	})

	t.Run("ascii over limit", func(t *testing.T) {
		out, err := githubPRTruncateBody([]byte(strings.Repeat("a", 70000)))
		require.NoError(t, err)
		require.True(t, utf8.ValidString(out))
		require.True(t, strings.HasSuffix(out, githubPRTestNotice))
		require.Equal(t, 60000, len(out)-len(githubPRTestNotice))
		require.Equal(t, strings.Repeat("a", 60000), strings.TrimSuffix(out, githubPRTestNotice))
	})

	t.Run("multi byte rune straddling limit", func(t *testing.T) {
		prefix := strings.Repeat("a", 59999)
		out, err := githubPRTruncateBody([]byte(prefix + "世界"))
		require.NoError(t, err)
		require.True(t, utf8.ValidString(out))
		require.True(t, strings.HasSuffix(out, githubPRTestNotice))
		require.Equal(t, prefix, strings.TrimSuffix(out, githubPRTestNotice))
	})

	t.Run("exact limit keeps body", func(t *testing.T) {
		body := strings.Repeat("a", 60000)
		out, err := githubPRTruncateBody([]byte(body))
		require.NoError(t, err)
		require.Equal(t, body, out)
	})

	t.Run("invalid utf8", func(t *testing.T) {
		_, err := githubPRTruncateBody([]byte{0xff, 0xfe, 'a'})
		require.ErrorContains(t, err, "not valid UTF-8")
	})
}

// ---------------------------------------------------------------------------
// T007 — token precedence
// ---------------------------------------------------------------------------

func githubPRTestRunRequest(config cty.Value, envVars map[string]string, lookup func(string) (string, bool)) Request {
	return Request{
		Address:   githubPRTestAddress,
		Type:      actionspec.TypeGitHubPR,
		Config:    config,
		EnvVars:   envVars,
		LookupEnv: lookup,
		WorkDir:   "",
	}
}

func TestGitHubPRTokenPrecedence(t *testing.T) {
	t.Run("env var wins over resolver", func(t *testing.T) {
		srv, server := githubPRTestNewPullServer(t)
		sourceTokenRef := "SOURCE_TOKEN"
		handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
			Git:       &githubPRTestGit{resolveSHA: githubPRTestSHA},
			APIBase:   srv.URL,
			Artifacts: &githubPRTestReader{},
			ResolveSourceCred: func(address string) (*string, *string, bool) {
				require.Equal(t, "source.repo", address)
				return &sourceTokenRef, nil, true
			},
		})

		_, err := handler.Execute(context.Background(), githubPRTestRunRequest(
			githubPRTestDefaultConfig(),
			map[string]string{"GITHUB_TOKEN": "env-token"},
			func(name string) (string, bool) {
				if name == "SOURCE_TOKEN" {
					return "resolver-token", true
				}
				return "", false
			},
		))
		require.NoError(t, err)
		requests := server.snapshot()
		require.NotEmpty(t, requests)
		require.Equal(t, "Bearer env-token", requests[0].authorization)
	})

	t.Run("resolver token used when env empty", func(t *testing.T) {
		srv, server := githubPRTestNewPullServer(t)
		sourceTokenRef := "SOURCE_TOKEN"
		handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
			Git:       &githubPRTestGit{resolveSHA: githubPRTestSHA},
			APIBase:   srv.URL,
			Artifacts: &githubPRTestReader{},
			ResolveSourceCred: func(string) (*string, *string, bool) {
				return &sourceTokenRef, nil, true
			},
		})

		_, err := handler.Execute(context.Background(), githubPRTestRunRequest(
			githubPRTestDefaultConfig(),
			nil,
			func(name string) (string, bool) {
				if name == "SOURCE_TOKEN" {
					return "resolver-token", true
				}
				return "", false
			},
		))
		require.NoError(t, err)
		require.Equal(t, "Bearer resolver-token", server.snapshot()[0].authorization)
	})

	t.Run("unresolved token ref is permanent", func(t *testing.T) {
		sourceTokenRef := "SOURCE_TOKEN"
		handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
			Git:       &githubPRTestGit{},
			Artifacts: &githubPRTestReader{},
			ResolveSourceCred: func(string) (*string, *string, bool) {
				return &sourceTokenRef, nil, true
			},
		})

		_, err := handler.Execute(context.Background(), githubPRTestRunRequest(
			githubPRTestDefaultConfig(), nil, func(string) (string, bool) { return "", false },
		))
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.EqualError(t, err,
			`github_pr token_ref "SOURCE_TOKEN" on source "source.repo" is not set or empty`)
	})

	t.Run("ssh only is permanent and actionable", func(t *testing.T) {
		sshKeyRef := "SOURCE_SSH_KEY"
		handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
			Git:       &githubPRTestGit{},
			Artifacts: &githubPRTestReader{},
			ResolveSourceCred: func(string) (*string, *string, bool) {
				return nil, &sshKeyRef, true
			},
		})

		_, err := handler.Execute(context.Background(), githubPRTestRunRequest(
			githubPRTestDefaultConfig(), nil, func(string) (string, bool) { return "", false },
		))
		require.Error(t, err)
		require.True(t, IsPermanent(err))
		require.EqualError(t, err,
			`github_pr requires a GitHub API token for github.com: set env_refs["GITHUB_TOKEN"] on the action, or token_ref on source "source.repo"; an SSH key alone cannot authenticate the REST API`)
	})
}

// ---------------------------------------------------------------------------
// T008 — artifact body
// ---------------------------------------------------------------------------

func TestGitHubPRArtifactBody(t *testing.T) {
	srv, server := githubPRTestNewPullServer(t)
	reader := &githubPRTestReader{body: []byte("# Generated summary\n\nDetails.")}
	handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
		Git:       &githubPRTestGit{resolveSHA: githubPRTestSHA},
		APIBase:   srv.URL,
		Artifacts: reader,
	})
	config := githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
		"body": cty.ObjectVal(map[string]cty.Value{
			"kind":     cty.StringVal("artifact"),
			"id":       cty.StringVal("art_1"),
			"name":     cty.StringVal("summary"),
			"rel_path": cty.StringVal("summary.md"),
		}),
	}))

	_, err := handler.Execute(context.Background(), githubPRTestRunRequest(
		config, map[string]string{"GITHUB_TOKEN": "env-token"}, nil,
	))
	require.NoError(t, err)
	require.Equal(t, 1, reader.readCount())
	payload := server.firstBody(http.MethodPost)
	require.NotNil(t, payload)
	require.Equal(t, "# Generated summary\n\nDetails.", payload["body"])
}

// ---------------------------------------------------------------------------
// T010 — create then update
// ---------------------------------------------------------------------------

func TestGitHubPRActionCreatesThenUpdatesPR(t *testing.T) {
	srv, server := githubPRTestNewPullServer(t)
	fakeGit := &githubPRTestGit{resolveErr: fmt.Errorf("branch %q not found on repository", "feat/implement")}
	handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
		Git:       fakeGit,
		APIBase:   srv.URL,
		Artifacts: &githubPRTestReader{},
	})
	config := githubPRTestConfig(githubPRTestWith(githubPRTestBaseConfig(), map[string]cty.Value{
		"draft": cty.True,
	}))
	req := githubPRTestRunRequest(config, map[string]string{"GITHUB_TOKEN": "env-token"}, nil)
	req.WorkDir = t.TempDir()

	first, err := handler.Execute(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, 1, fakeGit.pushCount())
	require.Equal(t, 1, server.methodCount(http.MethodPost))
	require.Equal(t, 0, server.methodCount(http.MethodPatch))
	require.True(t, first.Output.GetAttr("pr_number").Equals(cty.NumberIntVal(1)).True())
	createPayload := server.firstBody(http.MethodPost)
	require.Equal(t, "feat/implement", createPayload["head"])
	require.Equal(t, "main", createPayload["base"])
	require.Equal(t, true, createPayload["draft"])
	require.Equal(t, "Implement feature", createPayload["title"])

	// Rework: the remote head now equals the new commit, so no additional push.
	fakeGit.resolveSHA = githubPRTestSHA
	fakeGit.resolveErr = nil
	second, err := handler.Execute(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, 1, fakeGit.pushCount())
	require.Equal(t, 1, server.methodCount(http.MethodPost))
	require.Equal(t, 1, server.methodCount(http.MethodPatch))

	var patchPath string
	for _, recorded := range server.snapshot() {
		if recorded.method == http.MethodPatch {
			patchPath = recorded.path
		}
	}
	require.Equal(t, "/repos/acme/widgets/pulls/1", patchPath)
	require.True(t, first.Output.Equals(second.Output).True())
	require.True(t, second.Output.GetAttr("pr_number").Equals(cty.NumberIntVal(1)).True())
}

// ---------------------------------------------------------------------------
// T011 — no-op push path
// ---------------------------------------------------------------------------

func TestGitHubPRSkipsPushWhenRemoteHeadMatches(t *testing.T) {
	srv, _ := githubPRTestNewPullServer(t)
	fakeGit := &githubPRTestGit{resolveSHA: githubPRTestSHA}
	handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
		Git:       fakeGit,
		APIBase:   srv.URL,
		Artifacts: &githubPRTestReader{},
	})

	_, err := handler.Execute(context.Background(), githubPRTestRunRequest(
		githubPRTestDefaultConfig(), map[string]string{"GITHUB_TOKEN": "env-token"}, nil,
	))
	require.NoError(t, err)
	require.Equal(t, 0, fakeGit.pushCount())
	require.NotContains(t, fakeGit.ops(), "prepare")
	require.Contains(t, fakeGit.ops(), "resolve")
}

// ---------------------------------------------------------------------------
// T012 — protected branch registration ordering
// ---------------------------------------------------------------------------

func TestGitHubPRRegistersProtectedBranchFirst(t *testing.T) {
	var (
		mu     sync.Mutex
		events []string
	)
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}

	t.Run("registered before rest", func(t *testing.T) {
		srv, _ := githubPRTestStartServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
			record("http")
			githubPRTestRespondPullCollection(w, r)
		})
		fakeGit := &githubPRTestGit{resolveErr: fmt.Errorf("branch %q not found on repository", "feat/implement")}
		var registeredURL, registeredBranch string
		handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
			Git:       fakeGit,
			APIBase:   srv.URL,
			Artifacts: &githubPRTestReader{},
			RegisterProtected: func(_ context.Context, remoteURL, branch string) error {
				record("register")
				registeredURL = remoteURL
				registeredBranch = branch
				return nil
			},
		})
		req := githubPRTestRunRequest(githubPRTestDefaultConfig(),
			map[string]string{"GITHUB_TOKEN": "env-token"}, nil)
		req.WorkDir = t.TempDir()

		_, err := handler.Execute(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, 1, fakeGit.pushCount())
		require.Equal(t, githubPRTestRepoURL, registeredURL)
		require.Equal(t, "feat/implement", registeredBranch)
		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"register", "http"}, events[:2])
	})

	t.Run("callback error fails before rest", func(t *testing.T) {
		var calls int
		srv, _ := githubPRTestStartServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			calls++
			githubPRTestWriteJSON(w, http.StatusOK, []map[string]any{})
		})
		handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
			Git:       &githubPRTestGit{resolveErr: fmt.Errorf("branch %q not found on repository", "feat/implement")},
			APIBase:   srv.URL,
			Artifacts: &githubPRTestReader{},
			RegisterProtected: func(context.Context, string, string) error {
				return fmt.Errorf("ledger unavailable")
			},
		})
		req := githubPRTestRunRequest(githubPRTestDefaultConfig(),
			map[string]string{"GITHUB_TOKEN": "env-token"}, nil)
		req.WorkDir = t.TempDir()
		_, err := handler.Execute(context.Background(), req)
		require.ErrorContains(t, err, `github_pr register protected branch "feat/implement": ledger unavailable`)
		require.Zero(t, calls)
	})

	t.Run("nil callback is safe", func(t *testing.T) {
		srv, _ := githubPRTestStartServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
			githubPRTestRespondPullCollection(w, r)
		})
		handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
			Git:       &githubPRTestGit{resolveErr: fmt.Errorf("branch %q not found on repository", "feat/implement")},
			APIBase:   srv.URL,
			Artifacts: &githubPRTestReader{},
		})
		req := githubPRTestRunRequest(githubPRTestDefaultConfig(),
			map[string]string{"GITHUB_TOKEN": "env-token"}, nil)
		req.WorkDir = t.TempDir()
		_, err := handler.Execute(context.Background(), req)
		require.NoError(t, err)
	})
}

// ---------------------------------------------------------------------------
// T013 — retry through the public executor
// ---------------------------------------------------------------------------

func TestActionExecutorGitHubPRRetry(t *testing.T) {
	pull := map[string]any{
		"number":   1,
		"html_url": "https://github.com/acme/widgets/pull/1",
		"title":    "Implement feature",
		"body":     "",
		"draft":    false,
		"state":    "open",
		"head":     map[string]any{"sha": githubPRTestSHA},
		"base":     map[string]any{"ref": "main"},
	}

	t.Run("500 then 200 retries", func(t *testing.T) {
		var calls int
		srv, _ := githubPRTestStartServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
			calls++
			if calls == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("boom"))
				return
			}
			if r.Method == http.MethodGet {
				githubPRTestWriteJSON(w, http.StatusOK, []map[string]any{pull})
				return
			}
			githubPRTestWriteJSON(w, http.StatusOK, pull)
		})
		handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
			Git:       &githubPRTestGit{resolveSHA: githubPRTestSHA},
			APIBase:   srv.URL,
			Artifacts: &githubPRTestReader{},
		})
		retries := 2
		exec := NewExecutor(ExecutorOptions{
			Handlers:  []Handler{handler},
			LookupEnv: func(name string) (string, bool) { return "env-token", name == "GITHUB_TOKEN" },
			Sleep:     func(context.Context, time.Duration) error { return nil },
			TempDir:   func() (string, error) { return os.MkdirTemp(t.TempDir(), "attempt-") },
		})
		result, err := exec.Run(context.Background(), Request{
			Address:  githubPRTestAddress,
			Type:     actionspec.TypeGitHubPR,
			Config:   githubPRTestDefaultConfig(),
			EnvRefs:  map[string]string{"GITHUB_TOKEN": "GITHUB_TOKEN"},
			Retry:    provider.RetryOverride{LifecycleRetries: &retries},
			HasRetry: true,
		})
		require.NoError(t, err)
		require.Equal(t, 2, result.Attempts)
	})

	t.Run("422 is permanent", func(t *testing.T) {
		srv, _ := githubPRTestStartServer(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte("validation failed"))
		})
		handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
			Git:       &githubPRTestGit{resolveSHA: githubPRTestSHA},
			APIBase:   srv.URL,
			Artifacts: &githubPRTestReader{},
		})
		retries := 3
		exec := NewExecutor(ExecutorOptions{
			Handlers:  []Handler{handler},
			LookupEnv: func(name string) (string, bool) { return "env-token", name == "GITHUB_TOKEN" },
			Sleep:     func(context.Context, time.Duration) error { return nil },
			TempDir:   func() (string, error) { return os.MkdirTemp(t.TempDir(), "attempt-") },
		})
		result, err := exec.Run(context.Background(), Request{
			Address:  githubPRTestAddress,
			Type:     actionspec.TypeGitHubPR,
			Config:   githubPRTestDefaultConfig(),
			EnvRefs:  map[string]string{"GITHUB_TOKEN": "GITHUB_TOKEN"},
			Retry:    provider.RetryOverride{LifecycleRetries: &retries},
			HasRetry: true,
		})
		require.Error(t, err)
		require.Equal(t, 1, result.Attempts)
	})
}

// ---------------------------------------------------------------------------
// T014 — output type identity
// ---------------------------------------------------------------------------

func TestGitHubPROutputTypeIdentity(t *testing.T) {
	srv, _ := githubPRTestNewPullServer(t)
	handler := githubPRTestHandlerWith(t, GitHubPRHandlerOptions{
		Git:       &githubPRTestGit{resolveSHA: githubPRTestSHA},
		APIBase:   srv.URL,
		Artifacts: &githubPRTestReader{},
	})
	result, err := handler.Execute(context.Background(), githubPRTestRunRequest(
		githubPRTestDefaultConfig(), map[string]string{"GITHUB_TOKEN": "env-token"}, nil,
	))
	require.NoError(t, err)

	expectedType := cty.Object(map[string]cty.Type{
		"pr_number":   cty.Number,
		"pr_url":      cty.String,
		"head_branch": cty.String,
		"base_branch": cty.String,
		"head_sha":    cty.String,
	})
	require.True(t, result.Output.Type().Equals(expectedType))
	require.True(t, result.Output.Equals(cty.ObjectVal(map[string]cty.Value{
		"pr_number":   cty.NumberIntVal(1),
		"pr_url":      cty.StringVal("https://github.com/acme/widgets/pull/1"),
		"head_branch": cty.StringVal("feat/implement"),
		"base_branch": cty.StringVal("main"),
		"head_sha":    cty.StringVal(githubPRTestSHA),
	})).True())
	require.False(t, result.Output.Type().HasAttribute("updated_upstream"))
	require.Zero(t, result.Attempts)
	require.Zero(t, result.Duration)
}
