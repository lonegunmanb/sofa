package runtime

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/git"
	specpkg "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/zclconf/go-cty/cty"
)

// githubPRArtifactBodyLimit caps the PR body rendered from an artifact.
const githubPRArtifactBodyLimit = 60000

const githubPRTruncationNotice = "\n\n---\n\n_Truncated: artifact body exceeded the 60000-byte PR body limit._"

// githubPRConfigAttributes is the frozen `config {}` attribute set of `action "github_pr"`.
var githubPRConfigAttributes = map[string]struct{}{
	"from":        {},
	"into":        {},
	"head_branch": {},
	"base_branch": {},
	"title":       {},
	"body":        {},
	"draft":       {},
}

// ArtifactBodyReader loads the bytes of one artifact value at the handler boundary so the
// handler stays free of blob-store and ZIP details.
type ArtifactBodyReader interface {
	ReadBody(ctx context.Context, artifact cty.Value) ([]byte, error)
}

// GitHubPRHandlerOptions wires the built-in `github_pr` handler.
//
// The published `source` value carries no credential references, so `ResolveSourceCred`
// is the only way to reach `token_ref`/`ssh_key_ref` for the `into` source.
type GitHubPRHandlerOptions struct {
	Git               git.Adapter
	GitFactory        func(git.Adapter) git.Adapter
	ResolveSourceCred func(address string) (tokenRef *string, sshKeyRef *string, ok bool)
	Artifacts         ArtifactBodyReader
	BlobStore         blob.Store
	RegisterProtected func(ctx context.Context, remoteURL, branch string) error
	APIBase           string
	HTTPClient        *http.Client
	// RunID scopes the artifact blob lookup (`runs/<runID>/artifacts/<id>.zip`). Slice
	// 049d supplies the manifest run id when it registers the handler per run.
	RunID string
}

type githubPRHandler struct {
	opts GitHubPRHandlerOptions
}

// NewGitHubPRHandler builds the built-in `github_pr` handler.
func NewGitHubPRHandler(opts GitHubPRHandlerOptions) Handler {
	return &githubPRHandler{opts: opts}
}

func (h *githubPRHandler) Type() string { return actionspec.TypeGitHubPR }

type githubPRConfig struct {
	repo           GitHubRepo
	fromCommitSHA  string
	fromWorkBranch string
	intoURL        string
	intoAddress    string
	headBranch     string
	baseBranch     string
	title          string
	body           string
	draft          bool
}

// Execute pushes the from commit to head_branch, registers it as protected and then
// creates or updates the single open pull request for (head_branch, base_branch).
func (h *githubPRHandler) Execute(ctx context.Context, req Request) (Result, error) {
	config, err := h.decodeConfig(ctx, req)
	if err != nil {
		return Result{}, Permanent(err)
	}

	auth, err := h.resolveAuth(req, config)
	if err != nil {
		return Result{}, Permanent(err)
	}

	adapter := h.adapter(req)
	remoteSHA, err := adapter.ResolveBranchSHA(ctx, config.intoURL, config.headBranch, auth.AuthConfig)
	if err != nil {
		if !isMissingRemoteBranch(err) {
			return Result{}, fmt.Errorf("github_pr resolve remote head %s: %w", config.headBranch, err)
		}
		remoteSHA = ""
	}

	if remoteSHA != config.fromCommitSHA {
		if strings.TrimSpace(req.WorkDir) == "" {
			return Result{}, Permanent(errors.New("github_pr requires a per-attempt workspace directory"))
		}
		fetchBranch := config.fromWorkBranch
		if fetchBranch == "" {
			fetchBranch = config.baseBranch
		}
		if err := adapter.PrepareWorkspace(
			ctx, config.intoURL, fetchBranch, config.fromCommitSHA, req.WorkDir, auth.AuthConfig,
		); err != nil {
			return Result{}, fmt.Errorf("github_pr prepare workspace: %w", err)
		}
		if err := adapter.PushCommit(
			ctx, req.WorkDir, config.intoURL, config.headBranch, config.fromCommitSHA, remoteSHA, auth.AuthConfig,
		); err != nil {
			return Result{}, fmt.Errorf("github_pr push %q: %w", config.headBranch, err)
		}
		if err := h.registerProtected(ctx, config.intoURL, config.headBranch); err != nil {
			return Result{}, fmt.Errorf("github_pr register protected branch %q: %w", config.headBranch, err)
		}
	}

	client := NewGitHubClient(config.repo, GitHubClientOptions{
		Token:      auth.token,
		APIBase:    h.opts.APIBase,
		HTTPClient: h.opts.HTTPClient,
	})

	pull, err := client.FindOpenPullRequest(ctx, config.headBranch, config.baseBranch)
	if err != nil {
		return Result{}, err
	}
	if pull != nil {
		pull, err = client.UpdatePullRequest(ctx, pull.Number, config.title, config.body)
	} else {
		pull, err = client.CreatePullRequest(ctx, GitHubPullRequestInput{
			Title: config.title,
			Body:  config.body,
			Head:  config.headBranch,
			Base:  config.baseBranch,
			Draft: config.draft,
		})
	}
	if err != nil {
		return Result{}, err
	}

	return Result{Output: cty.ObjectVal(map[string]cty.Value{
		"pr_number":   cty.NumberIntVal(int64(pull.Number)),
		"pr_url":      cty.StringVal(pull.HTMLURL),
		"head_branch": cty.StringVal(config.headBranch),
		"base_branch": cty.StringVal(config.baseBranch),
		"head_sha":    cty.StringVal(config.fromCommitSHA),
	})}, nil
}

func (h *githubPRHandler) adapter(req Request) git.Adapter {
	adapter := h.opts.Git
	if adapter == nil {
		adapter = req.Git
	}
	if adapter == nil {
		adapter = git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv})
	}
	if h.opts.GitFactory != nil {
		adapter = h.opts.GitFactory(adapter)
	}
	return adapter
}

func (h *githubPRHandler) registerProtected(ctx context.Context, remoteURL, branch string) error {
	if h.opts.RegisterProtected == nil {
		return nil
	}
	return h.opts.RegisterProtected(ctx, remoteURL, branch)
}

// githubPRAuth is the resolved credential pair handed to both Git and the REST client.
type githubPRAuth struct {
	git.AuthConfig
	token string
}

// resolveAuth applies the frozen token precedence: a materialised GITHUB_TOKEN env var
// first, then the `into` source token_ref resolved through the scoped lookup.
func (h *githubPRHandler) resolveAuth(req Request, config githubPRConfig) (githubPRAuth, error) {
	if token := strings.TrimSpace(req.EnvVars["GITHUB_TOKEN"]); token != "" {
		ref := "GITHUB_TOKEN"
		return githubPRAuth{
			AuthConfig: git.AuthConfig{TokenRef: &ref},
			token:      token,
		}, nil
	}

	var tokenRef, sshKeyRef *string
	if h.opts.ResolveSourceCred != nil && config.intoAddress != "" {
		if resolvedToken, resolvedSSHKey, ok := h.opts.ResolveSourceCred(config.intoAddress); ok {
			tokenRef, sshKeyRef = resolvedToken, resolvedSSHKey
		}
	}

	if tokenRef != nil && strings.TrimSpace(*tokenRef) != "" {
		token := h.lookupScopedEnv(req, *tokenRef)
		if token == "" {
			return githubPRAuth{}, fmt.Errorf(
				`github_pr token_ref %q on source %q is not set or empty`, *tokenRef, config.intoAddress)
		}
		return githubPRAuth{
			AuthConfig: git.AuthConfig{TokenRef: tokenRef, SSHKeyRef: sshKeyRef},
			token:      token,
		}, nil
	}

	return githubPRAuth{}, fmt.Errorf(
		`github_pr requires a GitHub API token for %s: set env_refs["GITHUB_TOKEN"] on the action, or token_ref on source %q; an SSH key alone cannot authenticate the REST API`,
		config.repo.Host, config.intoAddress,
	)
}

func (h *githubPRHandler) lookupScopedEnv(req Request, name string) string {
	if value := strings.TrimSpace(req.EnvVars[name]); value != "" {
		return value
	}
	if req.LookupEnv != nil {
		if value, ok := req.LookupEnv(name); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Config decoding
// ---------------------------------------------------------------------------

func (h *githubPRHandler) decodeConfig(ctx context.Context, req Request) (githubPRConfig, error) {
	config := req.Config
	if config == cty.NilVal || !config.IsKnown() || config.IsNull() || !config.Type().IsObjectType() {
		return githubPRConfig{}, errors.New("github_pr config is required")
	}
	if err := validateGitHubPRConfigAttributes(config); err != nil {
		return githubPRConfig{}, err
	}

	out := githubPRConfig{}
	from, err := decodeGitHubPRFrom(config)
	if err != nil {
		return githubPRConfig{}, err
	}
	out.fromCommitSHA = from.commitSHA
	out.fromWorkBranch = from.workBranch

	into, err := decodeGitHubPRInto(config)
	if err != nil {
		return githubPRConfig{}, err
	}
	out.repo = into.repo
	out.intoURL = into.url
	out.intoAddress = into.address

	if err := resolveGitHubPRBranches(&out, config, into.branch); err != nil {
		return githubPRConfig{}, err
	}

	title, err := decodeGitHubPRTitle(config)
	if err != nil {
		return githubPRConfig{}, err
	}
	out.title = title

	body, err := h.decodeBody(ctx, config)
	if err != nil {
		return githubPRConfig{}, err
	}
	out.body = body

	draft, err := decodeGitHubPRDraft(config)
	if err != nil {
		return githubPRConfig{}, err
	}
	out.draft = draft

	return out, nil
}

func validateGitHubPRConfigAttributes(config cty.Value) error {
	for _, name := range sortedKeys(config.Type().AttributeTypes()) {
		if _, ok := githubPRConfigAttributes[name]; !ok {
			return fmt.Errorf("github_pr config: unsupported argument %q", name)
		}
	}
	return nil
}

// resolveGitHubPRBranches fills head/base branch from explicit arguments or the
// from/into sources and validates their names and distinctness.
func resolveGitHubPRBranches(out *githubPRConfig, config cty.Value, intoBranch string) error {
	headBranch, err := resolveGitHubPRBranch(config, "head_branch", out.fromWorkBranch)
	if err != nil {
		return err
	}
	if err := validateGitHubPRBranch(headBranch, "head_branch", "from.work_branch"); err != nil {
		return err
	}
	out.headBranch = headBranch

	baseBranch, err := resolveGitHubPRBranch(config, "base_branch", intoBranch)
	if err != nil {
		return err
	}
	if err := validateGitHubPRBranch(baseBranch, "base_branch", "into.branch"); err != nil {
		return err
	}
	out.baseBranch = baseBranch

	if out.headBranch == out.baseBranch {
		return fmt.Errorf(
			"github_pr config: head_branch %q must differ from base_branch %q", out.headBranch, out.baseBranch)
	}
	return nil
}

func resolveGitHubPRBranch(config cty.Value, name, fallback string) (string, error) {
	branch, present, err := githubPROptionalBranch(config, name)
	if err != nil {
		return "", err
	}
	if !present {
		branch = fallback
	}
	return branch, nil
}

func validateGitHubPRBranch(branch, name, fallback string) error {
	if branch == "" {
		return fmt.Errorf("github_pr config requires %s or %s", name, fallback)
	}
	if err := specpkg.ValidateBranchName(branch); err != nil {
		return fmt.Errorf("github_pr config: %s %q is not a valid branch name: %w", name, branch, err)
	}
	return nil
}

type githubPRFrom struct {
	commitSHA  string
	workBranch string
}

func decodeGitHubPRFrom(config cty.Value) (githubPRFrom, error) {
	value, present := configAttribute(config, "from")
	if !present || value.IsNull() {
		return githubPRFrom{}, errors.New("github_pr config requires from")
	}
	if !value.IsKnown() || !value.Type().IsObjectType() {
		return githubPRFrom{}, errors.New("github_pr from must be an object")
	}

	commitSHA := ""
	if raw, ok := configAttribute(value, "commit_sha"); ok {
		commitSHA, _ = knownString(raw)
	}
	if !git.IsValidCommitSHA(commitSHA) {
		return githubPRFrom{}, fmt.Errorf("github_pr from.commit_sha %q is not a valid commit SHA", commitSHA)
	}

	out := githubPRFrom{commitSHA: commitSHA}
	if raw, ok := configAttribute(value, "work_branch"); ok {
		if workBranch, isString := knownString(raw); isString {
			out.workBranch = strings.TrimSpace(workBranch)
		}
	}
	return out, nil
}

type githubPRInto struct {
	repo    GitHubRepo
	url     string
	address string
	branch  string
}

func decodeGitHubPRInto(config cty.Value) (githubPRInto, error) {
	value, present := configAttribute(config, "into")
	if !present || value.IsNull() {
		return githubPRInto{}, errors.New("github_pr config requires into")
	}
	if !value.IsKnown() || !value.Type().IsObjectType() {
		return githubPRInto{}, errors.New("github_pr into must be an object")
	}

	urlValue, ok := configAttribute(value, "url")
	if !ok {
		return githubPRInto{}, errors.New("github_pr into.url must not be empty")
	}
	rawURL, isString := knownString(urlValue)
	if !isString || strings.TrimSpace(rawURL) == "" {
		return githubPRInto{}, errors.New("github_pr into.url must not be empty")
	}

	repo, err := ParseGitHubRepoURL(rawURL)
	if err != nil {
		return githubPRInto{}, err
	}

	out := githubPRInto{repo: repo, url: strings.TrimSpace(rawURL)}
	if raw, ok := configAttribute(value, "address"); ok {
		if address, isString := knownString(raw); isString {
			out.address = strings.TrimSpace(address)
		}
	}
	if raw, ok := configAttribute(value, "branch"); ok {
		if branch, isString := knownString(raw); isString {
			out.branch = strings.TrimSpace(branch)
		}
	}
	return out, nil
}

// githubPROptionalBranch reads an optional branch attribute. An unknown value is a
// runtime error rather than a silently applied default.
func githubPROptionalBranch(config cty.Value, name string) (string, bool, error) {
	value, present := configAttribute(config, name)
	if !present || value.IsNull() {
		return "", false, nil
	}
	if !value.IsKnown() {
		return "", false, fmt.Errorf("github_pr config: %s must be known at runtime", name)
	}
	branch, ok := knownString(value)
	if !ok {
		return "", false, fmt.Errorf("github_pr config: %s must be a string", name)
	}
	return strings.TrimSpace(branch), true, nil
}

func decodeGitHubPRTitle(config cty.Value) (string, error) {
	value, present := configAttribute(config, "title")
	if !present || value.IsNull() {
		return "", errors.New("github_pr config requires title")
	}
	if !value.IsKnown() {
		return "", errors.New("github_pr config: title must be known at runtime")
	}
	title, ok := knownString(value)
	if !ok {
		return "", errors.New("github_pr config: title must be a string")
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return "", errors.New("github_pr config: title must not be empty")
	}
	return title, nil
}

func decodeGitHubPRDraft(config cty.Value) (bool, error) {
	value, present := configAttribute(config, "draft")
	if !present || value.IsNull() {
		return false, nil
	}
	if !value.IsKnown() {
		return false, errors.New("github_pr config: draft must be known at runtime")
	}
	if !value.Type().Equals(cty.Bool) {
		return false, errors.New("github_pr config: draft must be a bool")
	}
	return value.True(), nil
}

func (h *githubPRHandler) decodeBody(ctx context.Context, config cty.Value) (string, error) {
	value, present := configAttribute(config, "body")
	if !present || value.IsNull() {
		return "", nil
	}
	if !value.IsKnown() {
		return "", errors.New("github_pr config: body must be known at runtime")
	}
	if value.Type().Equals(cty.String) {
		return value.AsString(), nil
	}
	if !value.Type().IsObjectType() {
		return "", errors.New("github_pr config: body must be a string or an artifact object")
	}

	artifactName, _ := knownString(attributeOrNil(value, "name"))
	kind, _ := knownString(attributeOrNil(value, "kind"))
	id, _ := knownString(attributeOrNil(value, "id"))
	if kind != "artifact" || strings.TrimSpace(id) == "" {
		return "", errors.New("github_pr config: body must be a string or an artifact object")
	}

	reader := h.artifactReader()
	data, err := reader.ReadBody(ctx, value)
	if err != nil {
		return "", fmt.Errorf("github_pr config: body artifact %q: %w", artifactName, err)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("github_pr config: body artifact %q is not valid UTF-8", artifactName)
	}
	body, err := githubPRTruncateBody(data)
	if err != nil {
		return "", fmt.Errorf("github_pr config: body artifact %q: %w", artifactName, err)
	}
	return body, nil
}

func attributeOrNil(value cty.Value, name string) cty.Value {
	if raw, ok := configAttribute(value, name); ok {
		return raw
	}
	return cty.NilVal
}

func (h *githubPRHandler) artifactReader() ArtifactBodyReader {
	if h.opts.Artifacts != nil {
		return h.opts.Artifacts
	}
	return githubPRArtifactReader{store: h.opts.BlobStore, runID: h.opts.RunID}
}

// githubPRTruncateBody validates UTF-8 and truncates oversized bodies at a rune boundary,
// appending a deterministic notice so the truncation is visible in the PR.
func githubPRTruncateBody(data []byte) (string, error) {
	if !utf8.Valid(data) {
		return "", errors.New("github_pr body is not valid UTF-8")
	}
	if len(data) <= githubPRArtifactBodyLimit {
		return string(data), nil
	}
	return githubPRSafeCut(string(data), githubPRArtifactBodyLimit) + githubPRTruncationNotice, nil
}

// ---------------------------------------------------------------------------
// Production artifact reader
// ---------------------------------------------------------------------------

// githubPRArtifactReader loads artifact bodies from the run's content-addressed ZIP blob.
type githubPRArtifactReader struct {
	store blob.Store
	runID string
}

func (r githubPRArtifactReader) ReadBody(ctx context.Context, artifact cty.Value) ([]byte, error) {
	if artifact == cty.NilVal || !artifact.IsKnown() || artifact.IsNull() || !artifact.Type().IsObjectType() {
		return nil, errors.New("github_pr body artifact must be an artifact object")
	}
	id, _ := knownString(attributeOrNil(artifact, "id"))
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("github_pr body artifact is missing id")
	}
	if r.store == nil {
		return nil, errors.New("github_pr body artifact requires a blob store")
	}
	runID := strings.TrimSpace(r.runID)
	if runID == "" {
		return nil, errors.New("github_pr body artifact requires the attempt run id")
	}

	key := fmt.Sprintf("runs/%s/artifacts/%s.zip", runID, id)
	object, _, err := r.store.Get(ctx, key, "")
	if err != nil {
		return nil, fmt.Errorf("github_pr body artifact %q: %w", id, err)
	}
	defer func() { _ = object.Close() }()

	archive, err := io.ReadAll(object)
	if err != nil {
		return nil, fmt.Errorf("github_pr body artifact %q: %w", id, err)
	}
	relPath, _ := knownString(attributeOrNil(artifact, "rel_path"))
	return githubPRArtifactEntry(archive, strings.TrimSpace(relPath))
}

func githubPRArtifactEntry(archive []byte, relPath string) ([]byte, error) {
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, fmt.Errorf("github_pr body artifact archive: %w", err)
	}

	candidates := make([]*zip.File, 0, len(reader.File))
	for _, file := range reader.File {
		if file.FileInfo().IsDir() {
			continue
		}
		candidates = append(candidates, file)
	}

	if relPath != "" {
		for _, file := range candidates {
			if file.Name == relPath || file.Name == "tree/"+relPath {
				return githubPRReadZipFile(file)
			}
		}
	}
	if len(candidates) == 1 {
		return githubPRReadZipFile(candidates[0])
	}
	return nil, fmt.Errorf("github_pr body artifact has no entry for %q", relPath)
}

func githubPRReadZipFile(file *zip.File) ([]byte, error) {
	handle, err := file.Open()
	if err != nil {
		return nil, fmt.Errorf("github_pr body artifact entry %q: %w", file.Name, err)
	}
	defer func() { _ = handle.Close() }()
	return io.ReadAll(handle)
}
