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
	var err error
	if strings.Contains(trimmed, "://") {
		host, path, err = parseGitHubRepoURLForm(trimmed)
	} else {
		host, path, err = parseGitHubRepoSCPForm(trimmed)
	}
	if err != nil {
		return GitHubRepo{}, err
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

// parseGitHubRepoURLForm validates an absolute URL remote and returns host/path.
func parseGitHubRepoURLForm(trimmed string) (string, string, error) {
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", "", githubPRURLf(trimmed, "invalid URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" && scheme != "ssh" {
		return "", "", githubPRURLf(trimmed, "unsupported URL scheme %q", parsed.Scheme)
	}
	if parsed.RawQuery != "" {
		return "", "", githubPRURLf(trimmed, "query strings are not supported")
	}
	if parsed.Fragment != "" {
		return "", "", githubPRURLf(trimmed, "URL fragments are not supported")
	}
	if err := validateGitHubRepoURLUser(trimmed, scheme, parsed); err != nil {
		return "", "", err
	}
	if parsed.Host == "" {
		return "", "", githubPRURLf(trimmed, "URL host must not be empty")
	}
	return parsed.Host, parsed.Path, nil
}

func validateGitHubRepoURLUser(trimmed, scheme string, parsed *url.URL) error {
	if scheme == "ssh" {
		if parsed.User == nil {
			return githubPRURLf(trimmed, "ssh remotes must use the git user")
		}
		if _, hasPassword := parsed.User.Password(); hasPassword {
			return githubPRURLf(trimmed, "embedded credentials are not supported")
		}
		if user := parsed.User.Username(); user != "git" {
			return githubPRURLf(trimmed, "ssh remote user %q is not supported; use git", user)
		}
		return nil
	}
	if parsed.User != nil {
		return githubPRURLf(trimmed, "embedded credentials are not supported")
	}
	return nil
}

// parseGitHubRepoSCPForm validates the scp-like git@host:owner/repo form.
func parseGitHubRepoSCPForm(trimmed string) (string, string, error) {
	at := strings.Index(trimmed, "@")
	colon := strings.Index(trimmed, ":")
	if at <= 0 || colon <= at {
		return "", "", githubPRURLf(trimmed,
			"URL must be absolute: https://<host>/<owner>/<repo>, ssh://git@<host>/<owner>/<repo> or git@<host>:<owner>/<repo>")
	}
	user := trimmed[:at]
	if user != "git" {
		return "", "", githubPRURLf(trimmed, "scp remote user %q is not supported; use git", user)
	}
	host := trimmed[at+1 : colon]
	path := trimmed[colon+1:]
	if strings.Contains(path, "?") {
		return "", "", githubPRURLf(trimmed, "query strings are not supported")
	}
	if strings.Contains(path, "#") {
		return "", "", githubPRURLf(trimmed, "URL fragments are not supported")
	}
	if host == "" {
		return "", "", githubPRURLf(trimmed, "URL host must not be empty")
	}
	return host, path, nil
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
	Number         int    `json:"number"`
	HTMLURL        string `json:"html_url"`
	NodeID         string `json:"node_id"`
	HeadSHA        string `json:"-"`
	BaseRef        string `json:"-"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Draft          bool   `json:"draft"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	MergeCommitSHA string `json:"merge_commit_sha"`
}

// GitHubCheckRun is one GitHub Actions check run on a commit.
type GitHubCheckRun struct {
	Name          string
	HeadSHA       string
	Status        string
	Conclusion    string
	HTMLURL       string
	OutputTitle   string
	OutputSummary string
}

// GitHubCommitStatus is one legacy commit status on a commit.
type GitHubCommitStatus struct {
	Context     string
	State       string
	Description string
	TargetURL   string
	SHA         string
}

// GitHubReview is one pull request review.
type GitHubReview struct {
	ID    int64
	User  string
	State string
	Body  string
}

// GitHubReviewComment is one inline pull request review comment.
type GitHubReviewComment struct {
	ID           int64
	Path         string
	Line         int
	OriginalLine int
	Body         string
	User         string
	HTMLURL      string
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

// GetPullRequest reads one pull request by number.
func (c *GitHubClient) GetPullRequest(ctx context.Context, number int) (*GitHubPullRequest, error) {
	data, err := c.do(ctx, "get", http.MethodGet, fmt.Sprintf("%s/%d", c.pullsPath(), number), nil, nil)
	if err != nil {
		return nil, err
	}
	var pull githubPRAPIPull
	if err := json.Unmarshal(data, &pull); err != nil {
		return nil, fmt.Errorf("github_pr get pull request: decode response: %s", c.redact(err.Error()))
	}
	out := pull.toPullRequest()
	return &out, nil
}

// ListCheckRuns reads the first page (100) of check runs for a commit ref.
func (c *GitHubClient) ListCheckRuns(ctx context.Context, ref string) ([]GitHubCheckRun, error) {
	path := fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs",
		url.PathEscape(c.repo.Owner), url.PathEscape(c.repo.Name), url.PathEscape(ref))
	query := url.Values{}
	query.Set("per_page", "100")

	data, err := c.doResource(ctx, "list", "check runs", http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		CheckRuns []githubPRAPICheckRun `json:"check_runs"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("github_pr list check runs: decode response: %s", c.redact(err.Error()))
	}
	out := make([]GitHubCheckRun, 0, len(payload.CheckRuns))
	for _, run := range payload.CheckRuns {
		out = append(out, run.toCheckRun())
	}
	return out, nil
}

// ListCommitStatuses reads the statuses embedded in a commit's combined status.
func (c *GitHubClient) ListCommitStatuses(ctx context.Context, ref string) ([]GitHubCommitStatus, error) {
	path := fmt.Sprintf("/repos/%s/%s/commits/%s/status",
		url.PathEscape(c.repo.Owner), url.PathEscape(c.repo.Name), url.PathEscape(ref))

	data, err := c.doResource(ctx, "list", "commit statuses", http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Statuses []githubPRAPIStatus `json:"statuses"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("github_pr list commit statuses: decode response: %s", c.redact(err.Error()))
	}
	out := make([]GitHubCommitStatus, 0, len(payload.Statuses))
	for _, status := range payload.Statuses {
		out = append(out, status.toCommitStatus())
	}
	return out, nil
}

// ListReviews reads the first page (100) of reviews for a pull request.
func (c *GitHubClient) ListReviews(ctx context.Context, number int) ([]GitHubReview, error) {
	path := fmt.Sprintf("%s/%d/reviews", c.pullsPath(), number)
	query := url.Values{}
	query.Set("per_page", "100")

	data, err := c.doResource(ctx, "list", "reviews", http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	var payload []githubPRAPIReview
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("github_pr list reviews: decode response: %s", c.redact(err.Error()))
	}
	out := make([]GitHubReview, 0, len(payload))
	for _, review := range payload {
		out = append(out, review.toReview())
	}
	return out, nil
}

// ListReviewComments reads the first page (100) of inline review comments.
func (c *GitHubClient) ListReviewComments(ctx context.Context, number int) ([]GitHubReviewComment, error) {
	path := fmt.Sprintf("%s/%d/comments", c.pullsPath(), number)
	query := url.Values{}
	query.Set("per_page", "100")

	data, err := c.doResource(ctx, "list", "review comments", http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	var payload []githubPRAPIReviewComment
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("github_pr list review comments: decode response: %s", c.redact(err.Error()))
	}
	out := make([]GitHubReviewComment, 0, len(payload))
	for _, comment := range payload {
		out = append(out, comment.toReviewComment())
	}
	return out, nil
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
	return c.doResource(ctx, operation, "pull request", method, pathname, query, payload)
}

// doResource is the single transport used by every GitHub read/write. resource only varies
// the diagnostic noun; auth, redaction and error classification are identical for all calls.
func (c *GitHubClient) doResource(
	ctx context.Context,
	operation, resource, method, pathname string,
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
			return nil, fmt.Errorf("github_pr %s %s: encode request: %s", operation, resource, c.redact(err.Error()))
		}
		body = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, fmt.Errorf("github_pr %s %s: build request: %s", operation, resource, c.redact(err.Error()))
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
		return nil, fmt.Errorf("github_pr %s %s: %s", operation, resource, c.redact(err.Error()))
	}
	defer func() { _ = response.Body.Close() }()

	data, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if readErr != nil {
		return nil, fmt.Errorf("github_pr %s %s: read response: %s", operation, resource, c.redact(readErr.Error()))
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return data, nil
	}

	failure := fmt.Errorf("github_pr %s %s: HTTP %d: %s",
		operation, resource, response.StatusCode, c.errorDetail(data))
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
	Number         int    `json:"number"`
	HTMLURL        string `json:"html_url"`
	NodeID         string `json:"node_id"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Draft          bool   `json:"draft"`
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

func (p githubPRAPIPull) toPullRequest() GitHubPullRequest {
	return GitHubPullRequest{
		Number:         p.Number,
		HTMLURL:        p.HTMLURL,
		NodeID:         p.NodeID,
		HeadSHA:        p.Head.SHA,
		BaseRef:        p.Base.Ref,
		Title:          p.Title,
		Body:           p.Body,
		Draft:          p.Draft,
		State:          p.State,
		Merged:         p.Merged,
		MergeCommitSHA: p.MergeCommitSHA,
	}
}

type githubPRAPICheckRun struct {
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
	Output     struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
}

func (r githubPRAPICheckRun) toCheckRun() GitHubCheckRun {
	return GitHubCheckRun{
		Name:          r.Name,
		HeadSHA:       r.HeadSHA,
		Status:        r.Status,
		Conclusion:    r.Conclusion,
		HTMLURL:       r.HTMLURL,
		OutputTitle:   r.Output.Title,
		OutputSummary: r.Output.Summary,
	}
}

type githubPRAPIStatus struct {
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
	SHA         string `json:"sha"`
}

func (s githubPRAPIStatus) toCommitStatus() GitHubCommitStatus {
	return GitHubCommitStatus(s)
}

type githubPRAPIReview struct {
	ID   int64 `json:"id"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	State string `json:"state"`
	Body  string `json:"body"`
}

func (r githubPRAPIReview) toReview() GitHubReview {
	return GitHubReview{ID: r.ID, User: r.User.Login, State: r.State, Body: r.Body}
}

type githubPRAPIReviewComment struct {
	ID           int64  `json:"id"`
	Path         string `json:"path"`
	Line         int    `json:"line"`
	OriginalLine int    `json:"original_line"`
	Body         string `json:"body"`
	User         struct {
		Login string `json:"login"`
	} `json:"user"`
	HTMLURL string `json:"html_url"`
}

func (c githubPRAPIReviewComment) toReviewComment() GitHubReviewComment {
	return GitHubReviewComment{
		ID:           c.ID,
		Path:         c.Path,
		Line:         c.Line,
		OriginalLine: c.OriginalLine,
		Body:         c.Body,
		User:         c.User.Login,
		HTMLURL:      c.HTMLURL,
	}
}
