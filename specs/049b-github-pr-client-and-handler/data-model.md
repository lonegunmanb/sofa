# Data Model — Slice 049b

## 1. `GitHubRepo`

```go
type GitHubRepo struct {
    Owner   string // one path segment
    Name    string // one path segment, ".git" stripped
    Host    string // hostname[:port] as written in the remote
    WebBase string // https://<host>
    APIBase string // https://api.github.com | https://<host>/api/v3
}
```

`Host == "github.com"` ⇒ `APIBase = https://api.github.com`; any other host ⇒
`https://<host>/api/v3` (no trailing slash).

## 2. `ParseGitHubRepoURL`

Accepted shapes (surrounding whitespace trimmed):

| Shape | Example |
| --- | --- |
| HTTPS(S) | `https://github.com/acme/widgets.git` |
| HTTPS(S) + trailing `/` | `https://github.com/acme/widgets/` |
| SCP | `git@github.com:acme/widgets.git` |
| SSH URL | `ssh://git@github.com:22/acme/widgets.git` |
| GHES | `https://github.example.com/acme/widgets` |

Rejected: empty input, missing repo, extra path segment, embedded credentials, `file://`,
query string, fragment, relative path. Error format:
`parse GitHub remote URL %q: <reason>`.

## 3. Client types

```go
type GitHubClientOptions struct {
    Token      string       // bearer token; never logged
    APIBase    string       // verbatim override (required for httptest.Server)
    HTTPClient *http.Client // default 30s timeout
    UserAgent  string       // default "sofa"
}

type GitHubPullRequest struct {
    Number   int
    HTMLURL  string
    NodeID   string
    HeadSHA  string
    BaseRef  string
    Title    string
    Body     string
    Draft    bool
    State    string
}

type GitHubPullRequestInput struct {
    Title string
    Body  string
    Head  string
    Base  string
    Draft bool
}
```

Methods: `FindOpenPullRequest`, `UpdatePullRequest`, `CreatePullRequest`, `WebPullRequestURL`.

Wire format (`githubPRAPIPull`): `number`, `html_url`, `node_id`, `head.sha`, `base.ref`,
`title`, `body`, `draft`, `state`. Requests send `token`, `title`, `body`, `head`, `base`,
`draft` only.

## 4. `GitHubPRHandlerOptions`

```go
type GitHubPRHandlerOptions struct {
    Git               git.Adapter
    GitFactory        func(git.Adapter) git.Adapter
    ResolveSourceCred func(address string) (tokenRef *string, sshKeyRef *string, ok bool)
    Artifacts         ArtifactBodyReader
    BlobStore         blob.Store
    RunID             string // attempt run ID for runs/<runID>/artifacts/<id>.zip
    RegisterProtected func(ctx context.Context, remoteURL, branch string) error
    APIBase           string
    HTTPClient        *http.Client
}
```

`ArtifactBodyReader` is the consumer-boundary interface:

```go
type ArtifactBodyReader interface {
    ReadBody(ctx context.Context, artifact cty.Value) ([]byte, error)
}
```

`githubPRArtifactReader` (production) loads the artifact ZIP from `blob.Store` and selects the
entry named by `rel_path` (fallback: the single non-directory entry).

## 5. Decoded config

| Attribute | Type | Required | Default | Validation |
| --- | --- | --- | --- | --- |
| `from` | object | yes | — | `commit_sha` passes `git.IsValidCommitSHA` |
| `into` | source object | yes | — | `url` non-empty and `ParseGitHubRepoURL` succeeds |
| `head_branch` | string | no | `from.work_branch` | non-empty, `spec.ValidateBranchName`, ≠ base |
| `base_branch` | string | no | `into.branch` | non-empty, `spec.ValidateBranchName`, ≠ head |
| `title` | string | yes | — | non-blank |
| `body` | string \| artifact | no | `""` | UTF-8; artifact needs `kind="artifact"` + non-empty `id` |
| `draft` | bool | no | `false` | bool |

Internal snapshot:

```go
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
```

## 6. Output

```go
cty.ObjectVal(map[string]cty.Value{
    "pr_number":   cty.NumberIntVal(int64(pr.Number)),
    "pr_url":      cty.StringVal(pr.HTMLURL),
    "head_branch": cty.StringVal(headBranch),
    "base_branch": cty.StringVal(baseBranch),
    "head_sha":    cty.StringVal(from.CommitSHA),
})
```

Type identity with 048a:

```go
cty.Object(map[string]cty.Type{
    "pr_number":   cty.Number,
    "pr_url":      cty.String,
    "head_branch": cty.String,
    "base_branch": cty.String,
    "head_sha":    cty.String,
})
```

## 7. Body truncation

`githubPRArtifactBodyLimit = 60000`. Longer bodies are cut at the last `utf8.RuneStart` boundary at
or below the limit; the deterministic suffix is
`\n\n---\n\n_Truncated: artifact body exceeded the 60000-byte PR body limit._`. Invalid UTF-8 is an
error (`githubPRTruncateBody`), never silently replaced.

## 8. State transitions

```
decode → credentials → resolve remote head → [push → register protected] → find → patch|post → output
```

A re-run with the same `(head, base)` pair always reaches `patch` because `find` returns the open
PR created previously.
