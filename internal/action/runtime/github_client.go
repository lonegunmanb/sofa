package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// githubPRAPIVersion pins the GitHub REST API version every request negotiates.
const githubPRAPIVersion = "2022-11-28"

// githubPRErrorBodyLimit caps how many response bytes may leak into an error string.
const githubPRErrorBodyLimit = 512

// GitHubRepo is the parsed identity of a GitHub or GitHub Enterprise remote.
type GitHubRepo struct {
	Owner   string
	Name    string
	Host    string
	WebBase string
	APIBase string
}

// ParseGitHubRepoURL parses a GitHub remote URL in HTTPS, SCP or ssh:// form. GitHub.com
// hosts resolve to the public API, every other host is treated as GitHub Enterprise.
func ParseGitHubRepoURL(raw string) (GitHubRepo, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return GitHubRepo{}, githubPRURLf(trimmed, "URL must not be empty")
	}

	var host, path string
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return GitHubRepo{}, githubPRURLf(trimmed, "invalid URL")
		}
		scheme := strings.ToLower(parsed.Scheme)
		if scheme != "https" && scheme != "http" && scheme != "ssh" {
			return GitHubRepo{}, githubPRURLf(trimmed, "unsupported URL scheme %q", parsed.Scheme)
		}
		if parsed.RawQuery != "" {
			return GitHubRepo{}, githubPRURLf(trimmed, "query strings are not supported")
		}
		if parsed.Fragment != "" {
			return GitHubRepo{}, githubPRURLf(trimmed, "URL fragments are not supported")
		}
		if scheme == "ssh" {
			if parsed.User == nil {
				return GitHubRepo{}, githubPRURLf(trimmed, "ssh remotes must use the git user")
			}
			if _, hasPassword := parsed.User.Password(); hasPassword {
				return GitHubRepo{}, githubPRURLf(trimmed, "embedded credentials are not supported")
			}
			if user := parsed.User.Username(); user != "git" {
				return GitHubRepo{}, githubPRURLf(trimmed, "ssh remote user %q is not supported; use git", user)
			}
		} else if parsed.User != nil {
			return GitHubRepo{}, githubPRURLf(trimmed, "embedded credentials are not supported")
		}
		if parsed.Host == "" {
			return GitHubRepo{}, githubPRURLf(trimmed, "URL host must not be empty")
		}
		host = parsed.Host
		path = parsed.Path
	} else {
		at := strings.Index(trimmed, "@")
		colon := strings.Index(trimmed, ":")
		if at <= 0 || colon <= at {
			return GitHubRepo{}, githubPRURLf(trimmed,
				"URL must be absolute: https://<host>/<owner>/<repo>, ssh://git@<host>/<owner>/<repo> or git@<host>:<owner>/<repo>")
		}
		user := trimmed[:at]
		if user != "git" {
			return GitHubRepo{}, githubPRURLf(trimmed, "scp remote user %q is not supported; use git", user)
		}
		host = trimmed[at+1 : colon]
		path = trimmed[colon+1:]
		if strings.Contains(path, "?") {
			return GitHubRepo{}, githubPRURLf(trimmed, "query strings are not supported")
		}
		if strings.Contains(path, "#") {
			return GitHubRepo{}, githubPRURLf(trimmed, "URL fragments are not supported")
		}
		if host == "" {
			return GitHubRepo{}, githubPRURLf(trimmed, "URL host must not be empty")
		}
	}

	path = strings.TrimPrefix(strings.TrimSuffix(path, "/"), "/")
	segments := strings.Split(path, "/")
	if len(segments) != 2 || segments[0] == "" || segments[1] == "" {
		return GitHubRepo{}, githubPRURLf(trimmed, "URL must contain exactly owner/repo")
	}
	name := strings.TrimSuffix(segments[1], ".git")
	if name == "" {
		return GitHubRepo{}, githubPRURLf(trimmed, "URL must contain exactly owner/repo")
	}

	repo := GitHubRepo{
		Owner:   segments[0],
		Name:    name,
		Host:    host,
		WebBase: "https://" + host,
	}
	if host == "github.com" {
		repo.APIBase = "https://api.github.com"
	} else {
		repo.APIBase = "https://" + host + "/api/v3"
	}
	return repo, nil
}

func githubPRURLf(raw, format string, args ...any) error {
	return fmt.Errorf("parse GitHub remote URL %q: %s", raw, fmt.Sprintf(format, args...))
}

// GitHubClientOptions configures a GitHubClient. Every zero value falls back to a
// production default so tests only override the API endpoint and HTTP client.
type GitHubClientOptions struct {
	Token      string
	APIBase    string
	HTTPClient *http.Client
	UserAgent  string
}

// GitHubPullRequest is the subset of the GitHub pull request payload sofa consumes.
type GitHubPullRequest struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	NodeID  string `json:"node_id"`
	HeadSHA string `json:"-"`
	BaseRef string `json:"-"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Draft   bool   `json:"draft"`
	State   string `json:"state"`
}

// GitHubPullRequestInput is the create payload sent to GitHub.
type GitHubPullRequestInput struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Head  string `json:"head"`
	Base  string `json:"base"`
	Draft bool   `json:"draft"`
}

// GitHubClient is a minimal standard-library GitHub REST client scoped to one repository.
type GitHubClient struct {
	repo       GitHubRepo
	token      string
	apiBase    string
	httpClient *http.Client
	userAgent  string
}

// NewGitHubClient builds a client for repo. APIBase overrides the derived endpoint
// verbatim, which is what httptest-backed tests rely on.
func NewGitHubClient(repo GitHubRepo, opts GitHubClientOptions) *GitHubClient {
	apiBase := strings.TrimSpace(opts.APIBase)
	if apiBase == "" {
		apiBase = repo.APIBase
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	userAgent := strings.TrimSpace(opts.UserAgent)
	if userAgent == "" {
		userAgent = "sofa"
	}
	return &GitHubClient{
		repo:       repo,
		token:      opts.Token,
		apiBase:    strings.TrimSuffix(apiBase, "/"),
		httpClient: httpClient,
		userAgent:  userAgent,
	}
}

// FindOpenPullRequest returns the first open pull request for headBranch into
// baseBranch, or nil when none exists.
func (c *GitHubClient) FindOpenPullRequest(ctx context.Context, headBranch, baseBranch string) (*GitHubPullRequest, error) {
	query := url.Values{}
	query.Set("state", "open")
	query.Set("head", c.repo.Owner+":"+headBranch)
	query.Set("base", baseBranch)

	data, err := c.do(ctx, "find", http.MethodGet, c.pullsPath(), query, nil)
	if err != nil {
		return nil, err
	}
	var payload []githubPRAPIPull
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("github_pr find pull request: decode response: %s", c.redact(err.Error()))
	}
	if len(payload) == 0 {
		return nil, nil
	}
	pull := payload[0].toPullRequest()
	return &pull, nil
}

// UpdatePullRequest publishes a new title and body for an existing pull request.
func (c *GitHubClient) UpdatePullRequest(ctx context.Context, number int, title, body string) (*GitHubPullRequest, error) {
	payload := struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}{Title: title, Body: body}

	data, err := c.do(ctx, "update", http.MethodPatch, fmt.Sprintf("%s/%d", c.pullsPath(), number), nil, payload)
	if err != nil {
		return nil, err
	}
	var pull githubPRAPIPull
	if err := json.Unmarshal(data, &pull); err != nil {
		return nil, fmt.Errorf("github_pr update pull request: decode response: %s", c.redact(err.Error()))
	}
	out := pull.toPullRequest()
	return &out, nil
}

// CreatePullRequest opens a new pull request.
func (c *GitHubClient) CreatePullRequest(ctx context.Context, in GitHubPullRequestInput) (*GitHubPullRequest, error) {
	data, err := c.do(ctx, "create", http.MethodPost, c.pullsPath(), nil, in)
	if err != nil {
		return nil, err
	}
	var pull githubPRAPIPull
	if err := json.Unmarshal(data, &pull); err != nil {
		return nil, fmt.Errorf("github_pr create pull request: decode response: %s", c.redact(err.Error()))
	}
	out := pull.toPullRequest()
	return &out, nil
}

// WebPullRequestURL renders the browser URL of a pull request.
func (c *GitHubClient) WebPullRequestURL(number int) string {
	return fmt.Sprintf("%s/%s/%s/pull/%d", c.repo.WebBase, c.repo.Owner, c.repo.Name, number)
}

func (c *GitHubClient) pullsPath() string {
	return fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(c.repo.Owner), url.PathEscape(c.repo.Name))
}

func (c *GitHubClient) do(
	ctx context.Context,
	operation, method, pathname string,
	query url.Values,
	payload any,
) ([]byte, error) {
	endpoint := c.apiBase + pathname
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("github_pr %s pull request: encode request: %s", operation, c.redact(err.Error()))
		}
		body = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("github_pr %s pull request: build request: %s", operation, c.redact(err.Error()))
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", githubPRAPIVersion)
	request.Header.Set("User-Agent", c.userAgent)
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.httpClient.Do(request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("github_pr %s pull request: %s", operation, c.redact(err.Error()))
	}
	defer func() { _ = response.Body.Close() }()

	data, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if readErr != nil {
		return nil, fmt.Errorf("github_pr %s pull request: read response: %s", operation, c.redact(readErr.Error()))
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return data, nil
	}

	failure := fmt.Errorf("github_pr %s pull request: HTTP %d: %s",
		operation, response.StatusCode, c.errorDetail(data))
	if githubPRRetryableStatus(response.StatusCode) {
		return nil, failure
	}
	return nil, Permanent(failure)
}

// githubPRRetryableStatus classifies rate limits, request timeouts and server faults as
// retryable; every other 4xx is a permanent client error.
func githubPRRetryableStatus(status int) bool {
	if status == http.StatusTooManyRequests || status == http.StatusRequestTimeout {
		return true
	}
	return status >= 500
}

func (c *GitHubClient) errorDetail(data []byte) string {
	text := c.redact(strings.TrimSpace(string(data)))
	return githubPRSafeCut(text, githubPRErrorBodyLimit)
}

func (c *GitHubClient) redact(text string) string {
	if c.token == "" {
		return text
	}
	return strings.ReplaceAll(text, c.token, "[REDACTED]")
}

// githubPRSafeCut truncates text to at most limit bytes without splitting a UTF-8 rune.
func githubPRSafeCut(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

type githubPRAPIPull struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	NodeID  string `json:"node_id"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Draft   bool   `json:"draft"`
	State   string `json:"state"`
	Head    struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (p githubPRAPIPull) toPullRequest() GitHubPullRequest {
	return GitHubPullRequest{
		Number:  p.Number,
		HTMLURL: p.HTMLURL,
		NodeID:  p.NodeID,
		HeadSHA: p.Head.SHA,
		BaseRef: p.Base.Ref,
		Title:   p.Title,
		Body:    p.Body,
		Draft:   p.Draft,
		State:   p.State,
	}
}
