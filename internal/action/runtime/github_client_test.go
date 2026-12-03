package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitHubClientGetPullRequestDecodesMergedFields(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path+"|"+r.Header.Get("Authorization"))
		mu.Unlock()
		require.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"number": 7,
			"html_url": "https://github.test/o/r/pull/7",
			"state": "closed",
			"merged": true,
			"merge_commit_sha": "merge123",
			"head": {"sha": "head1"},
			"base": {"ref": "main"}
		}`))
	}))
	defer server.Close()

	client := NewGitHubClient(GitHubRepo{Owner: "o", Name: "r"}, GitHubClientOptions{
		Token:      "secret",
		APIBase:    server.URL,
		HTTPClient: server.Client(),
	})

	pull, err := client.GetPullRequest(context.Background(), 7)
	require.NoError(t, err)
	require.NotNil(t, pull)
	require.Equal(t, 7, pull.Number)
	require.True(t, pull.Merged)
	require.Equal(t, "merge123", pull.MergeCommitSHA)
	require.Equal(t, "closed", pull.State)
	require.Equal(t, "head1", pull.HeadSHA)
	require.Equal(t, "main", pull.BaseRef)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"/repos/o/r/pulls/7|Bearer secret"}, seen)
}

func TestGitHubClientListEndpointsDecodeAndBoundPagination(t *testing.T) {
	type seenRequest struct {
		Path    string
		PerPage string
	}
	var (
		mu   sync.Mutex
		seen []seenRequest
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, seenRequest{Path: r.URL.Path, PerPage: r.URL.Query().Get("per_page")})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/commits/abc/check-runs":
			_, _ = w.Write([]byte(`{
				"total_count": 1,
				"check_runs": [{
					"name": "build",
					"head_sha": "abc",
					"status": "completed",
					"conclusion": "failure",
					"html_url": "https://ci/build",
					"output": {"title": "Build failed", "summary": "compile error"}
				}]
			}`))
		case "/repos/o/r/commits/abc/status":
			_, _ = w.Write([]byte(`{
				"state": "failure",
				"statuses": [{
					"context": "ci/test",
					"state": "failure",
					"description": "unit tests failed",
					"target_url": "https://ci/test",
					"sha": "abc"
				}]
			}`))
		case "/repos/o/r/pulls/7/reviews":
			_, _ = w.Write([]byte(`[{"id": 1, "user": {"login": "alice"}, "state": "CHANGES_REQUESTED", "body": "fix it"}]`))
		case "/repos/o/r/pulls/7/comments":
			_, _ = w.Write([]byte(`[{
				"id": 2,
				"path": "internal/a.go",
				"line": 12,
				"original_line": 10,
				"body": "rename",
				"user": {"login": "bob"},
				"html_url": "https://github.test/o/r/pull/7#discussion_r2"
			}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewGitHubClient(GitHubRepo{Owner: "o", Name: "r"}, GitHubClientOptions{
		Token:      "secret",
		APIBase:    server.URL,
		HTTPClient: server.Client(),
	})
	ctx := context.Background()

	runs, err := client.ListCheckRuns(ctx, "abc")
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, GitHubCheckRun{
		Name: "build", HeadSHA: "abc", Status: "completed", Conclusion: "failure",
		HTMLURL: "https://ci/build", OutputTitle: "Build failed", OutputSummary: "compile error",
	}, runs[0])

	statuses, err := client.ListCommitStatuses(ctx, "abc")
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Equal(t, GitHubCommitStatus{
		Context: "ci/test", State: "failure", Description: "unit tests failed",
		TargetURL: "https://ci/test", SHA: "abc",
	}, statuses[0])

	reviews, err := client.ListReviews(ctx, 7)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	require.Equal(t, GitHubReview{ID: 1, User: "alice", State: "CHANGES_REQUESTED", Body: "fix it"}, reviews[0])

	comments, err := client.ListReviewComments(ctx, 7)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, GitHubReviewComment{
		ID: 2, Path: "internal/a.go", Line: 12, OriginalLine: 10, Body: "rename",
		User: "bob", HTMLURL: "https://github.test/o/r/pull/7#discussion_r2",
	}, comments[0])

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []seenRequest{
		{Path: "/repos/o/r/commits/abc/check-runs", PerPage: "100"},
		{Path: "/repos/o/r/commits/abc/status"},
		{Path: "/repos/o/r/pulls/7/reviews", PerPage: "100"},
		{Path: "/repos/o/r/pulls/7/comments", PerPage: "100"},
	}, seen)
}

func TestGitHubClientNewEndpointsReuseErrorClassification(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		wantPermanent bool
	}{
		{name: "not found", status: http.StatusNotFound, wantPermanent: true},
		{name: "unprocessable", status: http.StatusUnprocessableEntity, wantPermanent: true},
		{name: "unauthorized", status: http.StatusUnauthorized, wantPermanent: true},
		{name: "server error", status: http.StatusInternalServerError, wantPermanent: false},
		{name: "bad gateway", status: http.StatusBadGateway, wantPermanent: false},
		{name: "rate limited", status: http.StatusTooManyRequests, wantPermanent: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "fixture failure"})
			}))
			defer server.Close()

			client := NewGitHubClient(GitHubRepo{Owner: "o", Name: "r"}, GitHubClientOptions{
				Token:      "secret",
				APIBase:    server.URL,
				HTTPClient: server.Client(),
			})

			_, err := client.GetPullRequest(context.Background(), 7)
			require.Error(t, err)
			require.Equal(t, tc.wantPermanent, IsPermanent(err))
			require.NotContains(t, err.Error(), "secret")
		})
	}
}
