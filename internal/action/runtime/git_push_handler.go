package runtime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	actionspec "github.com/lonegunmanb/sofa/internal/action/spec"
	"github.com/lonegunmanb/sofa/internal/git"
	specpkg "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/zclconf/go-cty/cty"
)

// gitPushConfigAttributes is the frozen `config {}` attribute set of `action "git_push"`.
var gitPushConfigAttributes = map[string]struct{}{
	"from":             {},
	"into":             {},
	"ref":              {},
	"force_with_lease": {},
}

type gitPushHandler struct {
	adapter git.Adapter
}

// NewGitPushHandler builds the built-in `git_push` handler. A nil adapter makes the
// handler fall back to Request.Git and finally to a default CLI adapter.
func NewGitPushHandler(adapter git.Adapter) Handler {
	return &gitPushHandler{adapter: adapter}
}

func (h *gitPushHandler) Type() string { return actionspec.TypeGitPush }

// BuiltinHandlers returns the host-side handlers owned by this package. Slice 049b and
// 049c append their own handlers here.
func BuiltinHandlers(adapter git.Adapter) []Handler {
	return []Handler{NewGitPushHandler(adapter)}
}

type gitPushConfig struct {
	fromCommitSHA  string
	fromWorkBranch string
	intoURL        string
	ref            string
	forceWithLease bool
	auth           git.AuthConfig
}

// Execute validates the evaluated `config {}` object and pushes from.commit_sha to
// into.url at ref.
func (h *gitPushHandler) Execute(ctx context.Context, req Request) (Result, error) {
	config, err := decodeGitPushConfig(req.Config)
	if err != nil {
		return Result{}, Permanent(err)
	}
	if strings.TrimSpace(req.WorkDir) == "" {
		return Result{}, Permanent(errors.New("git_push requires a per-attempt workspace directory"))
	}

	adapter := h.adapter
	if adapter == nil {
		adapter = req.Git
	}
	if adapter == nil {
		adapter = git.NewCLIAdapter(git.CLIAdapterOptions{LookupEnv: req.LookupEnv})
	}

	fetchBranch := config.fromWorkBranch
	if fetchBranch == "" {
		fetchBranch = config.ref
	}
	if err := adapter.PrepareWorkspace(
		ctx, config.intoURL, fetchBranch, config.fromCommitSHA, req.WorkDir, config.auth,
	); err != nil {
		return Result{}, fmt.Errorf("git_push prepare workspace: %w", err)
	}

	leaseSHA := ""
	if config.forceWithLease {
		leaseSHA, err = resolveLeaseSHA(ctx, adapter, config)
		if err != nil {
			return Result{}, fmt.Errorf("git_push resolve lease: %w", err)
		}
	}

	if err := adapter.PushCommit(
		ctx, req.WorkDir, config.intoURL, config.ref, config.fromCommitSHA, leaseSHA, config.auth,
	); err != nil {
		return Result{}, fmt.Errorf("git_push push: %w", err)
	}

	return Result{Output: cty.ObjectVal(map[string]cty.Value{
		"url":        cty.StringVal(config.intoURL),
		"ref":        cty.StringVal(config.ref),
		"commit_sha": cty.StringVal(config.fromCommitSHA),
	})}, nil
}

// resolveLeaseSHA returns the current remote head for ref. A branch that does not exist
// yet yields an empty lease so the first push may create the ref.
func resolveLeaseSHA(ctx context.Context, adapter git.Adapter, config gitPushConfig) (string, error) {
	sha, err := adapter.ResolveBranchSHA(ctx, config.intoURL, config.ref, config.auth)
	if err != nil {
		if isMissingRemoteBranch(err) {
			return "", nil
		}
		return "", err
	}
	return sha, nil
}

// isMissingRemoteBranch matches the git.CLIAdapter wording for an absent ref
// (internal/git/cli.go: `branch %q not found on repository`).
func isMissingRemoteBranch(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not found on repository")
}

func decodeGitPushConfig(config cty.Value) (gitPushConfig, error) {
	if config == cty.NilVal || !config.IsKnown() || config.IsNull() || !config.Type().IsObjectType() {
		return gitPushConfig{}, errors.New("git_push config must be an object")
	}

	attributeTypes := config.Type().AttributeTypes()
	attributeNames := make([]string, 0, len(attributeTypes))
	for name := range attributeTypes {
		attributeNames = append(attributeNames, name)
	}
	sort.Strings(attributeNames)
	for _, name := range attributeNames {
		if _, ok := gitPushConfigAttributes[name]; !ok {
			return gitPushConfig{}, fmt.Errorf("git_push config: unsupported argument %q", name)
		}
	}

	from, err := decodeGitPushFrom(config)
	if err != nil {
		return gitPushConfig{}, err
	}
	intoURL, auth, err := decodeGitPushInto(config)
	if err != nil {
		return gitPushConfig{}, err
	}

	refValue, present := configAttribute(config, "ref")
	if !present || refValue.IsNull() {
		return gitPushConfig{}, errors.New("git_push config requires ref")
	}
	ref, isString := knownString(refValue)
	if !isString {
		return gitPushConfig{}, errors.New("git_push config: ref must be a string")
	}
	if err := specpkg.ValidateBranchName(ref); err != nil {
		return gitPushConfig{}, fmt.Errorf("git_push config: %w", err)
	}

	forceWithLease := false
	if value, ok := configAttribute(config, "force_with_lease"); ok && !value.IsNull() {
		if !value.IsKnown() || !value.Type().Equals(cty.Bool) {
			return gitPushConfig{}, errors.New("git_push config: force_with_lease must be a bool")
		}
		forceWithLease = value.True()
	}

	return gitPushConfig{
		fromCommitSHA:  from.commitSHA,
		fromWorkBranch: from.workBranch,
		intoURL:        intoURL,
		ref:            ref,
		forceWithLease: forceWithLease,
		auth:           auth,
	}, nil
}

type gitPushFrom struct {
	commitSHA  string
	workBranch string
}

func decodeGitPushFrom(config cty.Value) (gitPushFrom, error) {
	value, present := configAttribute(config, "from")
	if !present || value.IsNull() {
		return gitPushFrom{}, errors.New("git_push config requires from")
	}
	if !value.IsKnown() || !value.Type().IsObjectType() {
		return gitPushFrom{}, errors.New("git_push from must be a code-producing object")
	}
	attributeTypes := value.Type().AttributeTypes()
	for _, name := range []string{"kind", "name", "work_branch", "commit_sha"} {
		if _, ok := attributeTypes[name]; !ok {
			return gitPushFrom{}, errors.New("git_push from must be a code-producing object")
		}
	}
	kind, ok := knownString(value.GetAttr("kind"))
	if !ok || kind == "" || kind == "source" {
		return gitPushFrom{}, errors.New("git_push from must be a code-producing object")
	}
	commitSHA, _ := knownString(value.GetAttr("commit_sha"))
	if !git.IsValidCommitSHA(commitSHA) {
		return gitPushFrom{}, fmt.Errorf("git_push from.commit_sha %q is not a valid commit SHA", commitSHA)
	}

	out := gitPushFrom{commitSHA: commitSHA}
	if workBranch, ok := knownString(value.GetAttr("work_branch")); ok {
		out.workBranch = strings.TrimSpace(workBranch)
	}
	return out, nil
}

func decodeGitPushInto(config cty.Value) (string, git.AuthConfig, error) {
	value, present := configAttribute(config, "into")
	if !present || value.IsNull() {
		return "", git.AuthConfig{}, errors.New("git_push config requires into")
	}
	if !value.IsKnown() || !value.Type().IsObjectType() {
		return "", git.AuthConfig{}, errors.New("git_push into must be a source object")
	}
	kindValue, hasKind := configAttribute(value, "kind")
	if !hasKind {
		return "", git.AuthConfig{}, errors.New("git_push into must be a source object")
	}
	kind, ok := knownString(kindValue)
	if !ok || kind != "source" {
		return "", git.AuthConfig{}, errors.New("git_push into must be a source object")
	}

	urlValue, ok := configAttribute(value, "url")
	if !ok {
		return "", git.AuthConfig{}, errors.New("git_push into.url must not be empty")
	}
	url, isString := knownString(urlValue)
	if !isString || strings.TrimSpace(url) == "" {
		return "", git.AuthConfig{}, errors.New("git_push into.url must not be empty")
	}

	tokenRef, err := optionalCredentialRef(value, "token_ref")
	if err != nil {
		return "", git.AuthConfig{}, fmt.Errorf("git_push config: into.%s", err)
	}
	sshKeyRef, err := optionalCredentialRef(value, "ssh_key_ref")
	if err != nil {
		return "", git.AuthConfig{}, fmt.Errorf("git_push config: into.%s", err)
	}
	if tokenRef != nil && sshKeyRef != nil {
		return "", git.AuthConfig{}, errors.New(
			"git_push config: into.token_ref and into.ssh_key_ref are mutually exclusive",
		)
	}
	return url, git.AuthConfig{TokenRef: tokenRef, SSHKeyRef: sshKeyRef}, nil
}

// optionalCredentialRef reads an injected credential env-var name. Published source
// values omit both attributes, so an absent or null attribute means "no credentials".
func optionalCredentialRef(value cty.Value, name string) (*string, error) {
	attribute, present := configAttribute(value, name)
	if !present || attribute.IsNull() {
		return nil, nil
	}
	text, ok := knownString(attribute)
	if !ok {
		return nil, fmt.Errorf("%s must be a string", name)
	}
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("%s must not be empty", name)
	}
	return &text, nil
}

// configAttribute returns the attribute value only when the object type declares it.
func configAttribute(value cty.Value, name string) (cty.Value, bool) {
	if value == cty.NilVal || !value.IsKnown() || value.IsNull() || !value.Type().IsObjectType() {
		return cty.NilVal, false
	}
	if _, ok := value.Type().AttributeTypes()[name]; !ok {
		return cty.NilVal, false
	}
	return value.GetAttr(name), true
}

func knownString(value cty.Value) (string, bool) {
	if value == cty.NilVal || !value.IsKnown() || value.IsNull() || !value.Type().Equals(cty.String) {
		return "", false
	}
	return value.AsString(), true
}
