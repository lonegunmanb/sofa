# Data Model: Slice 132

**Feature**: `specs/132-plugin-installer-and-harness-e2e/`

## 1. Installer selection

```go
// scripts/plugininstall
var Names = []string{"copilot", "agy", "codex", "claude"}

type NamesFlag []string // "-only codex,claude" → ["codex", "claude"]

func ResolveSelection(requested []string) (map[string]bool, error)
// empty request    → all four true
// duplicates       → deduplicated
// unknown name     → error "unknown plugin %q (want one of copilot, agy, codex, claude)"
```

## 2. Install layout

```
<plugin-dir>/<plugin>/<os>_<arch>/
├── bin/
│   ├── codex            (0755, regular file, never a symlink)   # codex
│   └── soffa-harness-*  (bundled CPython, no symlinks)          # claude
├── sofa-harness-codex[.exe]        (host bundle entrypoint)
├── sofa-harness-claude             (0755 launcher, Unix)
└── sofa-harness-claude.cmd         (regular file, Windows)
```

| Helper | Contract |
| --- | --- |
| `StageDir(pluginBase, os, arch)` | `<pluginBase>/<os>_<arch>` |
| `CodexEntryName(os)` | `sofa-harness-codex.exe` on windows, else `sofa-harness-codex` |
| `ClaudeEntryName(os)` | `sofa-harness-claude.cmd` on windows, else `sofa-harness-claude` |
| `VerifyRegularEntrypoint(dir, name)` | rejects a symlink, a non-regular file, or missing `0111` mode |
| `VerifyTreeHasNoSymlinks(root)` | rejects any `Lstat` symlink below `root` |

## 3. Bundler arguments

```go
func CodexBundleArgs(stageParent, targetOS, arch, codexBin, codexSrc string) []string
// --out <stageParent> --os <os> --arch <arch>
// + --codex-binary <path>            when a pre-downloaded binary is given
// + --codex-source <dir>             when -codex-src resolved to a directory
// (neither)                          → the pinned release download

func ClaudeBundleArgs(stageParent, targetOS, arch string, skipSDK bool) []string
// --out <stageParent> --os <os> --arch <arch> [--skip-sdk]
```

## 4. Codex session objects

```go
type SessionConfig struct {           // harness.proto SessionConfig (frozen)
    SessionID, Model, WorkingDirectory, SessionStoreDirectory string
    PermissionMode string
    HarnessOptionsJSON []byte
}

// codex plugin
type codexConfig struct {
    homeDir   string    // CODEX_HOME, untouched on host runtime
    model     string
    provider  string    // "openai"
    overrideArgs []string // -c mcp_servers.<rogue>.enabled=false ...
}
```

The plugin mints `sess-codex-<16 hex>` when the host sends an empty `session_id`, and returns the
minted value so the next `RunTurn` resumes the same thread.

## 5. Claude SSE stub objects (test only)

```go
type anthropicSSEStub struct {
    server *httptest.Server
    model  string
    mu     sync.Mutex
    calls  []stubCall  // one entry per /v1/messages request
    seq    int         // tool_use id sequence: toolu_stub_<n>
}

type stubCall struct {
    Path          string
    Authorization string      // must be "Bearer <provider token>" for bearer auth
    APIKey        string      // must be <provider key> for api_key auth
    Headers       http.Header // must carry X-Stub-Tenant: sofa-int
}
```

Assertions over `calls`: `SawProviderCredential()`, `SawCustomHeader()`,
`LeakedLoopbackPlaceholder()` (must be false) and, per call, `APIKey != "sofa-loopback"`.

## 6. Scripted conversation state machine (Claude E2E)

| Step | Condition in the request | Emitted response |
| --- | --- | --- |
| 1 | `allowed/feature.txt` not written yet | `Write allowed/feature.txt` |
| 2 | no `sofa_checkpoint` tool_use yet | `ToolSearch select:mcp__sofa__sofa_checkpoint`, then `mcp__sofa__sofa_checkpoint {completed,next_steps}` |
| 3 | checkpoint issued, artifact missing | `Write .sofa/artifacts/report.json` |
| 4 | artifact written, completion not accepted | `ToolSearch`, then `mcp__sofa__sofa_complete_work {summary}` |
| 5 | completion result contains `"accepted":true` | plain text, `stop_reason=end_turn` |
| QC | prompt contains `sofa_qc_submit_verdict` | `ToolSearch`, then `mcp__sofa__sofa_qc_submit_verdict {decision:"pass"...}` |

Gate interaction: after the first business tool call the host sets `checkpointPending`, which blocks
every non-checkpoint tool — hence step 2 must precede step 3. After an accepted terminal call the
host sets `roundComplete`, which blocks every further tool — hence step 5 must emit no tool.

## 7. Node execution request (shared with the codex acceptance)

```go
type NodeExecutionRequest struct {        // subset used by these tests
    RunID, NodeAddr string
    Epoch int64
    RepoURL, BasedSource, TempRoot string
    Sandboxes      map[string]sandboxspec.SandboxConfig
    Harnesses      map[string]harnessspec.HarnessConfig
    ModelProviders map[string]provider.Config
    PluginResolveOpts harnessinstaller.ResolveOptions
    Worker workerspec.Config
}

type Outcome struct {
    Status       Status        // StatusSucceeded
    WorkBranch   string        // git.WorkBranchName(runID, nodeAddr)
    CommitSHA    string        // != base SHA
    Artifacts    []Artifact    // one declared artifact, non-empty
    FailureReason string
}
```
