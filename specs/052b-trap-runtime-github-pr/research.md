# Research — 052b `trap "github_pr"` poll handler

All evidence was read from the repository at the 052a merge (`01ec61e`).

## R1 — What the `049` client already provides

`internal/action/runtime/github_client.go`:

- `ParseGitHubRepoURL` (L33) parses HTTPS, SCP and `ssh://` remotes, derives `WebBase` and
  the public or Enterprise `APIBase`, and rejects embedded credentials.
- `GitHubClient` (L160) holds repo, token, API base, HTTP client and user agent.
- `FindOpenPullRequest` (L191), `UpdatePullRequest` (L213) and `CreatePullRequest` (L232)
  are the only PR operations today.
- `do` (L254) is the single transport: bearer auth, `Accept`, `X-GitHub-Api-Version`,
  `User-Agent`, 1 MiB body cap, error-body cut, token redaction
  (`redact`, L325), and retryable/permanent classification
  (`githubPRRetryableStatus`, L313; `Permanent`, `executor.go` L365).
- `GitHubPullRequest` (L135) exposes `State`, `HeadSHA`, `BaseRef`, `HTMLURL`, title/body and
  draft, but **not** `merged` or `merge_commit_sha`; `githubPRAPIPull` (L344) and
  `toPullRequest` (L360) decode only the existing subset.

**Conclusion:** the five missing reads are additive methods on this client; no new client,
URL parser, auth path or redactor may be introduced.

## R2 — Frozen `github_pr` fields in `trapspec.TrapConfig`

`internal/trap/spec/schema.go`:

- `TrapConfig` (L31): `Address`, `Type`, `Name`, `Timeout`, `PassOn` (L43), `Reworks`
  (L45), `EnvRefs` (L73), `PollInterval` (L75), `Source` (L79), `PRNumber` (L83),
  `ChecksFailFast` (L87).
- `DefaultPollInterval = time.Minute` (L26) is already aliased by
  `runtime.DefaultTrapPollInterval` in `poller.go`.
- `ReworkConfig` (L91) gives `Name` and `On`, which is exactly what `mapProbeOutcome`
  (`probe_handler.go` L635–L649) walks in source order.
- `internal/trap/spec/github_pr.go` `decodeGitHubPRTrap` (L67) already validates `source`,
  `pr_number`, `poll_interval`, `checks_fail_fast`, `pass_on` and rework `on` values, so
  052b only needs runtime rejects for values that can remain unknown after planning.

**Conclusion:** no schema change; the handler consumes the frozen snapshot as-is and must
never mutate it (the snapshot is passed by value but contains slices and maps).

## R3 — `req.Caller.commit_sha` is the expected head SHA

`internal/applyeval/context.go` composes the caller object with `commit_sha` at L524,
L712, L776, L817 and L987; `internal/applyeval/after.go` L218 also publishes it. The value
can still be unknown at planning time (`context.go` L865 uses
`cty.UnknownVal(cty.String)`), so the runtime guard is: use it only when it is a known,
non-empty string, otherwise fall back to the freshly read `pr.HeadSHA`.

**Conclusion:** the stale-SHA guard needs no new state (no epoch persistence in 052b); it is
a per-tick comparison between the expected SHA and each check/status SHA.

## R4 — GitHub response shapes consumed

- `GET /repos/{o}/{r}/pulls/{n}`: `merged` (bool), `merge_commit_sha` (string),
  `head.sha`, `base.ref`, `state`, `html_url`, `number`.
- `GET /repos/{o}/{r}/commits/{ref}/check-runs?per_page=100`:
  `{ total_count, check_runs: [{ name, head_sha, status, conclusion, html_url,
  output: { title, summary } }] }`.
- `GET /repos/{o}/{r}/commits/{ref}/status`: `{ state, statuses: [{ context, state,
  description, target_url, sha }] }`.
- `GET /repos/{o}/{r}/pulls/{n}/reviews?per_page=100`:
  `[{ id, user: { login }, state, body }]` (chronological).
- `GET /repos/{o}/{r}/pulls/{n}/comments?per_page=100`:
  `[{ id, path, line, original_line, body, user: { login }, html_url }]`.

The contract fixes a single page of 100 items; pagination is explicitly deferred.

## R5 — Why 052c owns cards, records and rework execution

`docs/stage5/052-...md` §2 lists `internal/worker/daemon/**` and
`internal/actor/run/**` as the reminder/decision owners, and §3.3 requires
`DecisionKindTrapPRClosed`, `AdvanceForRework` and `AfterStepRecord` writes. Slice `051`
already implements those state machines (see `specs/051-*`). Putting any of it in the
handler would couple pure policy to the Actor runtime and violate Principle III.

**Conclusion:** 052b returns `PollPRClosed` plus `Details`, and `Updated*` plus `Output`;
052c translates them into cards, records and actor transitions.

## R6 — Token and environment rules

`internal/action/runtime/github_pr_handler.go` L196–L222 freezes the precedence: a
materialized `GITHUB_TOKEN` first, then `source.token_ref`, then a diagnostic that tells the
operator both fixes and notes an SSH key cannot authenticate REST. The source block's
published value (`internal/source/schema.go` L155–L166) deliberately omits credential
references, so `ResolveSourceCred(address)` is the only way to see `token_ref` /
`ssh_key_ref`.

`probe_handler.go` proves the safe environment pattern: `req.LookupEnv` wins, else the
handler option, else `os.LookupEnv`; the handler package itself never reads `os.Environ`.

**Conclusion:** 052b mirrors both patterns and never renders a token value.

## R7 — Error and redaction rules

`GitHubClient.do` already redacts the token in request/decode/HTTP errors and the client
keeps a 30 s default timeout. `probe_handler.go` wraps handler errors as
`trap <address> probe: …` and never converts an error into `WAITING`. 052b follows the same
shape with the `github_pr` label. Markdown report bodies come from GitHub review/check text,
not from environment values, and are the only place free-form text is rendered.

**Conclusion:** no extra redactor is needed; the handler must simply never interpolate the
token into its own diagnostics.

## R8 — Determinism and statelessness

The 052a `Dispatcher` guarantees requests are normalized but leaves handlers free-threaded.
`ProbeHandler` (L112–L183) stores only immutable options and resolves per-request inputs
locally; `TestDispatcherIsRaceSafe` proves the pattern is race-detector clean. 052b uses the
same shape plus deterministic sorting (by author/id and by path/line/id) so two identical
responses always yield byte-identical Markdown and rework metadata.
