package runtime

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	actionruntime "github.com/lonegunmanb/sofa/internal/action/runtime"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	trapspec "github.com/lonegunmanb/sofa/internal/trap/spec"
	"github.com/zclconf/go-cty/cty"
)

// githubPRCheckReportLimit caps the aggregated CI rework report in bytes.
const githubPRCheckReportLimit = 16000

// GitHubPRClient is the consumer-boundary view of the `049` GitHub REST client. It exists so
// one poll tick can be exercised against an httptest server without exposing client internals.
type GitHubPRClient interface {
	GetPullRequest(ctx context.Context, number int) (*actionruntime.GitHubPullRequest, error)
	ListCheckRuns(ctx context.Context, ref string) ([]actionruntime.GitHubCheckRun, error)
	ListCommitStatuses(ctx context.Context, ref string) ([]actionruntime.GitHubCommitStatus, error)
	ListReviews(ctx context.Context, number int) ([]actionruntime.GitHubReview, error)
	ListReviewComments(ctx context.Context, number int) ([]actionruntime.GitHubReviewComment, error)
}

// GitHubPRHandlerOptions configures a GitHubPRHandler. Every zero value selects a production
// default; only tests override the API endpoint, the HTTP client or the constructor seam.
type GitHubPRHandlerOptions struct {
	// APIBase overrides the derived GitHub API endpoint (httptest / Enterprise).
	APIBase string
	// HTTPClient overrides the default 30s HTTP client.
	HTTPClient *http.Client
	// LookupEnv resolves token references and declared env_refs. Nil selects os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// ResolveSourceCred returns a source block's credential references by address.
	ResolveSourceCred func(address string) (tokenRef *string, sshKeyRef *string, ok bool)
	// NewClient is an optional test seam; nil builds actionruntime.NewGitHubClient.
	NewClient func(repo actionruntime.GitHubRepo, opts actionruntime.GitHubClientOptions) GitHubPRClient
}

// GitHubPRHandler implements the `trap "github_pr"` poll contract. It holds only immutable
// options and keeps every per-tick value local, so it is safe for concurrent use.
type GitHubPRHandler struct {
	opts      GitHubPRHandlerOptions
	lookupEnv func(string) (string, bool)
}

// NewGitHubPRHandler builds the github_pr handler. Nothing is required, so the only error is
// reserved for future wiring checks and the constructor stays uniform with NewProbeHandler.
func NewGitHubPRHandler(opts GitHubPRHandlerOptions) (*GitHubPRHandler, error) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	return &GitHubPRHandler{opts: opts, lookupEnv: lookup}, nil
}

// TrapType returns the github_pr trap type label.
func (h *GitHubPRHandler) TrapType() string { return trapspec.TypeGitHubPR }

// Poll performs exactly one github_pr tick. The rule order is deterministic:
// merged -> closed && !merged -> changes_requested -> CI checks -> checks_passed -> approved
// -> WAITING. Errors are never converted into WAITING, and the frozen config is not mutated.
func (h *GitHubPRHandler) Poll(ctx context.Context, req PollRequest) (PollOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := req.Config
	address := probeAddress(req)

	if cfgType := strings.TrimSpace(cfg.Type); cfgType != "" && cfgType != trapspec.TypeGitHubPR {
		return PollOutcome{}, githubPRErrorf(
			address, "trap type %q is not %q", cfgType, trapspec.TypeGitHubPR,
		)
	}

	sourceURL, sourceAddress, err := githubPRSource(address, cfg.Source)
	if err != nil {
		return PollOutcome{}, err
	}
	number, err := githubPRNumber(address, cfg.PRNumber)
	if err != nil {
		return PollOutcome{}, err
	}
	token, err := h.resolveToken(address, cfg, sourceAddress, req)
	if err != nil {
		return PollOutcome{}, err
	}
	repo, err := actionruntime.ParseGitHubRepoURL(sourceURL)
	if err != nil {
		return PollOutcome{}, githubPRErrorf(address, "parse source url: %v", err)
	}

	client := h.client(repo, token)
	pull, err := client.GetPullRequest(ctx, number)
	if err != nil {
		return PollOutcome{}, githubPRWrap(address, err)
	}

	if outcome, done := githubPRMergedOutcome(cfg, number, sourceURL, pull); done {
		return outcome, nil
	}
	if outcome, done := githubPRClosedOutcome(number, pull); done {
		return outcome, nil
	}

	reviews, err := client.ListReviews(ctx, number)
	if err != nil {
		return PollOutcome{}, githubPRWrap(address, err)
	}
	latestReviews := latestGitHubPRReviewStates(reviews)
	if outcome, done, err := githubPRChangesRequestedOutcome(ctx, client, address, cfg, number, latestReviews); done || err != nil {
		return outcome, err
	}

	report, err := githubPREvaluateChecks(ctx, client, req, address, pull)
	if err != nil {
		return PollOutcome{}, err
	}
	if outcome, done := githubPRChecksOutcome(cfg, number, sourceURL, pull, latestReviews, report); done {
		return outcome, nil
	}

	return PollOutcome{
		State:        PollWaiting,
		Output:       cty.NilVal,
		LastObserved: githubPRWaitingObservation(report),
	}, nil
}

func githubPRMergedOutcome(cfg trapspec.TrapConfig, number int, sourceURL string, pull *actionruntime.GitHubPullRequest) (PollOutcome, bool) {
	if !pull.Merged {
		return PollOutcome{}, false
	}
	mergeSHA := strings.TrimSpace(pull.MergeCommitSHA)
	if containsGitHubPROutcome(cfg.PassOn, "merged") && mergeSHA != "" {
		return PollOutcome{
			State: PollPass,
			Output: githubPRPassOutput(number, "merged", "merged", mergeSHA, sourceURL,
				pull.BaseRef, mergeSHA),
			LastObserved:  "merged",
			UpdatedURL:    sourceURL,
			UpdatedBranch: pull.BaseRef,
			UpdatedSHA:    mergeSHA,
		}, true
	}
	return PollOutcome{State: PollWaiting, Output: cty.NilVal, LastObserved: "merged"}, true
}

func githubPRClosedOutcome(number int, pull *actionruntime.GitHubPullRequest) (PollOutcome, bool) {
	if strings.ToLower(strings.TrimSpace(pull.State)) != "closed" {
		return PollOutcome{}, false
	}
	reason := fmt.Sprintf("PR #%d was closed without being merged", number)
	return PollOutcome{
		State:        PollPRClosed,
		Output:       cty.NilVal,
		Summary:      reason,
		LastObserved: "closed",
		Details: map[string]string{
			"decision_kind": "trap_pr_closed",
			"pr_number":     strconv.Itoa(number),
			"url":           pull.HTMLURL,
			"reason":        reason,
			"options":       "continue_rework,abort_run",
		},
	}, true
}

func githubPRChangesRequestedOutcome(
	ctx context.Context,
	client GitHubPRClient,
	address string,
	cfg trapspec.TrapConfig,
	number int,
	latestReviews []githubPRLatestReview,
) (PollOutcome, bool, error) {
	changesRequested := githubPRChangesRequested(latestReviews)
	if len(changesRequested) == 0 {
		return PollOutcome{}, false, nil
	}
	rework, ok := matchGitHubPRRework(cfg, "changes_requested")
	if !ok {
		return PollOutcome{State: PollWaiting, Output: cty.NilVal, LastObserved: "changes_requested"}, true, nil
	}
	comments, err := client.ListReviewComments(ctx, number)
	if err != nil {
		return PollOutcome{}, true, githubPRWrap(address, err)
	}
	return PollOutcome{
		State:        PollRework,
		Output:       cty.NilVal,
		Summary:      renderGitHubPRReviewReport(number, changesRequested, comments),
		ReworkName:   rework.Name,
		ReworkOn:     "changes_requested",
		LastObserved: "changes_requested",
	}, true, nil
}

func githubPREvaluateChecks(
	ctx context.Context,
	client GitHubPRClient,
	req PollRequest,
	address string,
	pull *actionruntime.GitHubPullRequest,
) (githubPRCheckReport, error) {
	expectedSHA := callerCommitSHA(req.Caller)
	if expectedSHA == "" {
		expectedSHA = strings.TrimSpace(pull.HeadSHA)
	}
	runs, err := client.ListCheckRuns(ctx, expectedSHA)
	if err != nil {
		return githubPRCheckReport{}, githubPRWrap(address, err)
	}
	statuses, err := client.ListCommitStatuses(ctx, expectedSHA)
	if err != nil {
		return githubPRCheckReport{}, githubPRWrap(address, err)
	}
	return evaluateGitHubPRChecks(expectedSHA, runs, statuses), nil
}

func githubPRChecksOutcome(
	cfg trapspec.TrapConfig,
	number int,
	sourceURL string,
	pull *actionruntime.GitHubPullRequest,
	latestReviews []githubPRLatestReview,
	report githubPRCheckReport,
) (PollOutcome, bool) {
	if report.failed() {
		required := cfg.ChecksFailFast || report.Pending == 0
		rework, ok := matchGitHubPRRework(cfg, "checks_failed")
		if required && ok {
			return PollOutcome{
				State:        PollRework,
				Output:       cty.NilVal,
				Summary:      renderGitHubPRCheckReport(number, report.Failures),
				ReworkName:   rework.Name,
				ReworkOn:     "checks_failed",
				LastObserved: githubPRCheckCounts(report),
			}, true
		}
		if required {
			return PollOutcome{State: PollWaiting, Output: cty.NilVal, LastObserved: "checks_failed"}, true
		}
		return PollOutcome{
			State: PollWaiting, Output: cty.NilVal, LastObserved: githubPRCheckCounts(report),
		}, true
	}

	if report.Seen > 0 && report.Pending == 0 && containsGitHubPROutcome(cfg.PassOn, "checks_passed") {
		return PollOutcome{
			State:        PollPass,
			Output:       githubPRPassOutput(number, "checks_passed", pull.State, "", sourceURL, pull.BaseRef, pull.HeadSHA),
			LastObserved: "checks_passed",
		}, true
	}

	if containsGitHubPROutcome(cfg.PassOn, "approved") && githubPRApproved(latestReviews) {
		return PollOutcome{
			State:        PollPass,
			Output:       githubPRPassOutput(number, "approved", pull.State, "", sourceURL, pull.BaseRef, pull.HeadSHA),
			LastObserved: "approved",
		}, true
	}
	return PollOutcome{}, false
}

func (h *GitHubPRHandler) client(repo actionruntime.GitHubRepo, token string) GitHubPRClient {
	opts := actionruntime.GitHubClientOptions{
		Token:      token,
		APIBase:    h.opts.APIBase,
		HTTPClient: h.opts.HTTPClient,
	}
	if h.opts.NewClient != nil {
		return h.opts.NewClient(repo, opts)
	}
	return actionruntime.NewGitHubClient(repo, opts)
}

func (h *GitHubPRHandler) envLookup(req PollRequest) func(string) (string, bool) {
	if req.LookupEnv != nil {
		return req.LookupEnv
	}
	return h.lookupEnv
}

// resolveToken applies the frozen precedence: env_refs["GITHUB_TOKEN"] first, then the
// source block's token_ref, then a diagnostic naming both fixes. Values are never echoed.
func (h *GitHubPRHandler) resolveToken(
	address string,
	cfg trapspec.TrapConfig,
	sourceAddress string,
	req PollRequest,
) (string, error) {
	lookup := h.envLookup(req)

	if ref, ok := cfg.EnvRefs["GITHUB_TOKEN"]; ok {
		name := strings.TrimSpace(ref)
		if name == "" {
			return "", githubPRErrorf(address, `env_refs["GITHUB_TOKEN"] source name must not be empty`)
		}
		if value, found := lookup(name); found && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value), nil
		}
		return "", githubPRErrorf(address, `env_refs["GITHUB_TOKEN"] (%q) is not set or empty`, name)
	}

	var tokenRef *string
	if h.opts.ResolveSourceCred != nil && strings.TrimSpace(sourceAddress) != "" {
		tokenRef, _, _ = h.opts.ResolveSourceCred(sourceAddress)
	}
	if tokenRef != nil && strings.TrimSpace(*tokenRef) != "" {
		name := strings.TrimSpace(*tokenRef)
		if value, found := lookup(name); found && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value), nil
		}
		return "", githubPRErrorf(address, `token_ref %q on source %q is not set or empty`, name, sourceAddress)
	}

	return "", githubPRErrorf(
		address,
		`requires a GitHub API token for source %q: set env_refs["GITHUB_TOKEN"] or source.token_ref; an SSH key alone cannot authenticate the REST API`,
		sourceAddress,
	)
}

// githubPRSource validates the frozen source reference and reads its URL and address.
func githubPRSource(address string, source cty.Value) (string, string, error) {
	scope := fmt.Sprintf("trap %s github_pr source", address)
	if err := corespec.ValidateBlockReference(source, "source", scope); err != nil {
		return "", "", githubPRWrap(address, err)
	}
	unmarked, _ := source.UnmarkDeep()
	if !unmarked.Type().HasAttribute("url") {
		return "", "", githubPRErrorf(address, "source reference must carry a url")
	}
	urlValue := unmarked.GetAttr("url")
	if urlValue.IsNull() || !urlValue.IsKnown() || !urlValue.Type().Equals(cty.String) {
		return "", "", githubPRErrorf(address, "source url must be a known string")
	}
	sourceURL := strings.TrimSpace(urlValue.AsString())
	if sourceURL == "" {
		return "", "", githubPRErrorf(address, "source url must not be empty")
	}
	sourceAddress := strings.TrimSpace(unmarked.GetAttr("address").AsString())
	return sourceURL, sourceAddress, nil
}

// githubPRNumber requires a known, positive whole number.
func githubPRNumber(address string, value cty.Value) (int, error) {
	invalid := func() error {
		return githubPRErrorf(address, "pr_number must be a known positive integer")
	}
	if value == cty.NilVal {
		return 0, githubPRErrorf(address, "pr_number is required")
	}
	unmarked, _ := value.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.Number) {
		return 0, invalid()
	}
	number := unmarked.AsBigFloat()
	if !number.IsInt() || number.Sign() <= 0 {
		return 0, invalid()
	}
	whole, _ := number.Int(nil)
	if !whole.IsInt64() {
		return 0, invalid()
	}
	toInt := whole.Int64()
	if toInt <= 0 || int64(int(toInt)) != toInt {
		return 0, invalid()
	}
	return int(toInt), nil
}

// callerCommitSHA reads `caller.commit_sha` when it is a known, non-empty string.
func callerCommitSHA(caller cty.Value) string {
	if caller == cty.NilVal {
		return ""
	}
	unmarked, _ := caller.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.Type().IsObjectType() ||
		!unmarked.Type().HasAttribute("commit_sha") {
		return ""
	}
	value := unmarked.GetAttr("commit_sha")
	if value.IsNull() || !value.IsKnown() || !value.Type().Equals(cty.String) {
		return ""
	}
	return strings.TrimSpace(value.AsString())
}

type githubPRCheckFailure struct {
	Name    string
	URL     string
	Summary string
}

type githubPRCheckReport struct {
	Seen     int
	Pending  int
	Failures []githubPRCheckFailure
}

func (r githubPRCheckReport) failed() bool { return len(r.Failures) > 0 }

func githubPRCheckCounts(report githubPRCheckReport) string {
	return fmt.Sprintf("checks: %d failed, %d pending", len(report.Failures), report.Pending)
}

func githubPRWaitingObservation(report githubPRCheckReport) string {
	if report.Seen == 0 {
		return "no checks reported"
	}
	if report.Pending > 0 {
		return githubPRCheckCounts(report)
	}
	return "checks_passed"
}

// evaluateGitHubPRChecks aggregates the expected-SHA check runs and commit statuses. A stale
// result from an older push never contributes a failure or a pending count.
func evaluateGitHubPRChecks(
	expectedSHA string,
	runs []actionruntime.GitHubCheckRun,
	statuses []actionruntime.GitHubCommitStatus,
) githubPRCheckReport {
	report := githubPRCheckReport{}
	for _, run := range runs {
		if !githubPRShaMatches(expectedSHA, run.HeadSHA, true) {
			continue
		}
		report.Seen++
		if githubPRFailedConclusion(run.Conclusion) {
			report.Failures = append(report.Failures, githubPRCheckFailure{
				Name:    githubPRCheckName(run.Name, "check run"),
				URL:     strings.TrimSpace(run.HTMLURL),
				Summary: githubPRCheckRunSummary(run),
			})
			continue
		}
		switch strings.ToLower(strings.TrimSpace(run.Status)) {
		case "queued", "in_progress":
			report.Pending++
		}
	}

	for _, status := range statuses {
		if !githubPRShaMatches(expectedSHA, status.SHA, false) {
			continue
		}
		report.Seen++
		switch strings.ToLower(strings.TrimSpace(status.State)) {
		case "failure", "error":
			report.Failures = append(report.Failures, githubPRCheckFailure{
				Name:    githubPRCheckName(status.Context, "commit status"),
				URL:     strings.TrimSpace(status.TargetURL),
				Summary: strings.TrimSpace(status.Description),
			})
		case "pending":
			report.Pending++
		}
	}

	sort.SliceStable(report.Failures, func(i, j int) bool {
		if report.Failures[i].Name != report.Failures[j].Name {
			return report.Failures[i].Name < report.Failures[j].Name
		}
		return report.Failures[i].URL < report.Failures[j].URL
	})
	return report
}

func githubPRShaMatches(expected, observed string, emptyMatches bool) bool {
	expected = strings.TrimSpace(expected)
	observed = strings.TrimSpace(observed)
	if observed == "" {
		return expected == "" || emptyMatches
	}
	return observed == expected
}

func githubPRFailedConclusion(conclusion string) bool {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "failure", "timed_out", "cancelled", "action_required":
		return true
	}
	return false
}

func githubPRCheckName(name, fallback string) string {
	if trimmed := strings.TrimSpace(name); trimmed != "" {
		return trimmed
	}
	return fallback
}

func githubPRCheckRunSummary(run actionruntime.GitHubCheckRun) string {
	parts := make([]string, 0, 2)
	if title := strings.TrimSpace(run.OutputTitle); title != "" {
		parts = append(parts, title)
	}
	if summary := strings.TrimSpace(run.OutputSummary); summary != "" {
		parts = append(parts, summary)
	}
	return strings.Join(parts, ": ")
}

// renderGitHubPRCheckReport renders one deterministic report for all aggregated failures.
func renderGitHubPRCheckReport(number int, failures []githubPRCheckFailure) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "## Failed CI checks for PR #%d\n\n", number)
	for index, failure := range failures {
		if index > 0 {
			builder.WriteString("\n")
		}
		if failure.URL == "" {
			fmt.Fprintf(&builder, "- **%s** — no link\n", failure.Name)
		} else {
			fmt.Fprintf(&builder, "- **%s** — [details](%s)\n", failure.Name, failure.URL)
		}
		summary := failure.Summary
		if summary == "" {
			summary = "no details"
		}
		fmt.Fprintf(&builder, "  %s\n", summary)
	}
	return githubPRCapReport(builder.String())
}

func githubPRCapReport(report string) string {
	if len(report) <= githubPRCheckReportLimit {
		return report
	}
	const notice = "\n\n… (report truncated)"
	cut := githubPRCheckReportLimit - len(notice)
	for cut > 0 && !utf8.RuneStart(report[cut]) {
		cut--
	}
	return report[:cut] + notice
}

type githubPRLatestReview struct {
	Author string
	State  string
	ID     int64
	Body   string
}

// latestGitHubPRReviewStates reduces reviews to each author's latest non-empty state,
// ordered by author then id so identical responses always render identically.
func latestGitHubPRReviewStates(reviews []actionruntime.GitHubReview) []githubPRLatestReview {
	byAuthor := make(map[string]githubPRLatestReview, len(reviews))
	for _, review := range reviews {
		state := strings.ToUpper(strings.TrimSpace(review.State))
		if state == "" {
			continue
		}
		author := strings.TrimSpace(review.User)
		if author == "" {
			author = "unknown"
		}
		existing, seen := byAuthor[author]
		if seen && existing.ID > review.ID {
			continue
		}
		byAuthor[author] = githubPRLatestReview{
			Author: author,
			State:  state,
			ID:     review.ID,
			Body:   review.Body,
		}
	}
	out := make([]githubPRLatestReview, 0, len(byAuthor))
	for _, review := range byAuthor {
		out = append(out, review)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Author != out[j].Author {
			return out[i].Author < out[j].Author
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func githubPRChangesRequested(reviews []githubPRLatestReview) []githubPRLatestReview {
	out := make([]githubPRLatestReview, 0, len(reviews))
	for _, review := range reviews {
		if review.State == "CHANGES_REQUESTED" {
			out = append(out, review)
		}
	}
	return out
}

func githubPRApproved(reviews []githubPRLatestReview) bool {
	approved := false
	for _, review := range reviews {
		switch review.State {
		case "APPROVED":
			approved = true
		case "CHANGES_REQUESTED":
			return false
		}
	}
	return approved
}

// renderGitHubPRReviewReport renders the changes-requested review bodies and inline comments.
func renderGitHubPRReviewReport(
	number int,
	reviews []githubPRLatestReview,
	comments []actionruntime.GitHubReviewComment,
) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "## Review feedback for PR #%d\n", number)

	for _, review := range reviews {
		fmt.Fprintf(&builder, "\n### Changes requested by @%s\n", review.Author)
		body := strings.TrimSpace(review.Body)
		if body == "" {
			body = "(no comment body)"
		}
		builder.WriteString(body)
		builder.WriteString("\n")
	}

	if len(comments) == 0 {
		return builder.String()
	}

	sorted := append([]actionruntime.GitHubReviewComment(nil), comments...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Path != sorted[j].Path {
			return sorted[i].Path < sorted[j].Path
		}
		left, right := githubPRCommentLine(sorted[i]), githubPRCommentLine(sorted[j])
		if left != right {
			return left < right
		}
		return sorted[i].ID < sorted[j].ID
	})

	builder.WriteString("\n### Inline comments\n")
	for _, comment := range sorted {
		path := strings.TrimSpace(comment.Path)
		if path == "" {
			path = "<unknown file>"
		}
		author := strings.TrimSpace(comment.User)
		if author == "" {
			author = "unknown"
		}
		body := strings.TrimSpace(comment.Body)
		if body == "" {
			body = "(no body)"
		}
		fmt.Fprintf(&builder, "- `%s:%d` — @%s: %s\n", path, githubPRCommentLine(comment), author, body)
	}
	return builder.String()
}

func githubPRCommentLine(comment actionruntime.GitHubReviewComment) int {
	if comment.Line > 0 {
		return comment.Line
	}
	return comment.OriginalLine
}

func matchGitHubPRRework(cfg trapspec.TrapConfig, on string) (trapspec.ReworkConfig, bool) {
	for _, rework := range cfg.Reworks {
		for _, candidate := range rework.On {
			if strings.TrimSpace(candidate) == on {
				return rework, true
			}
		}
	}
	return trapspec.ReworkConfig{}, false
}

func containsGitHubPROutcome(outcomes []string, want string) bool {
	for _, outcome := range outcomes {
		if strings.TrimSpace(outcome) == want {
			return true
		}
	}
	return false
}

// githubPRPassOutput builds the frozen 7-key pass object shared by every PASS outcome.
func githubPRPassOutput(
	number int,
	outcome, state, mergeCommitSHA, url, branch, commitSHA string,
) cty.Value {
	if strings.TrimSpace(state) == "" {
		state = "open"
	}
	return cty.ObjectVal(map[string]cty.Value{
		"pr_number":        cty.NumberIntVal(int64(number)),
		"outcome":          cty.StringVal(outcome),
		"state":            cty.StringVal(state),
		"merge_commit_sha": cty.StringVal(mergeCommitSHA),
		"url":              cty.StringVal(url),
		"branch":           cty.StringVal(branch),
		"commit_sha":       cty.StringVal(commitSHA),
	})
}

func githubPRErrorf(address, format string, args ...any) error {
	return fmt.Errorf("trap %s github_pr: %s", address, fmt.Sprintf(format, args...))
}

func githubPRWrap(address string, err error) error {
	return fmt.Errorf("trap %s github_pr: %w", address, err)
}
