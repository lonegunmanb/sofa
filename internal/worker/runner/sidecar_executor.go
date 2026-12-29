package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/lonegunmanb/sofa/internal/sandbox"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/brand"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
)

// SidecarReadOnlyPermissionMode is the harness permission mode of a read-only sidecar session.
const SidecarReadOnlyPermissionMode = "read_only"

// SidecarReadOnlySystemPrompt keeps the forked session in a strictly read-only advisory posture:
// the operator's question is answered from the inherited context without touching the workspace.
const SidecarReadOnlySystemPrompt = "You are answering a read-only operator question about the work session above. " +
	"The workspace and every input directory are mounted read-only: never attempt to modify files, " +
	"run commands that write, create branches or commits, or open pull requests. " +
	"Answer concisely from the files you can read and from the context you already have."

// SidecarExecutor launches an independent, read-only harness session that natively forks the live
// Work or QC session of one node execution. It never reuses the source session's plugin process:
// the fork runs in its own process/container so the original session keeps its turn budget, quota
// and tool gates untouched.
type SidecarExecutor struct {
	// ContainerLauncher launches the standalone (non-node-container) sidecar process; it defaults
	// to a ContainerSessionLauncher built from Installer.
	ContainerLauncher SessionLauncher
	// HostLauncher launches the sidecar as a host subprocess; it defaults to a HostSessionLauncher
	// built from Installer with GIT_OPTIONAL_LOCKS=0 in its base environment.
	HostLauncher SessionLauncher
	// Installer prepares the harness plugin. Nil uses the process-wide default installer.
	Installer *harnessinstaller.Installer
	// StartTimeout bounds the plugin handshake.
	StartTimeout time.Duration
	// Brand overrides the sofa product prefixes. Zero keeps sofa defaults.
	Brand brand.Config

	// HostOS selects the plugin transport of the host subprocess. Empty uses the current host OS.
	HostOS string
	// HostBaseEnv supplies the inherited host environment. Nil falls back to the sanitized process
	// environment.
	HostBaseEnv func() []string
	// PluginLogger and PluginStderr receive harness plugin diagnostics; nil keeps silent defaults.
	PluginLogger hclog.Logger
	PluginStderr io.Writer
}

// SidecarSession is one open read-only forked harness session.
type SidecarSession struct {
	// SourceRole is the harness role of the session the sidecar forked from.
	SourceRole string
	// SourceSessionID is the plugin session id the sidecar forked from.
	SourceSessionID string
	// HarnessName is the harness plugin that serves the sidecar.
	HarnessName string
	// SupportsSessionFork is the live capability reported by the sidecar plugin.
	SupportsSessionFork bool

	session harnessruntime.Session
	handle  SessionHandle

	closeOnce sync.Once
	closeErr  error
}

// ID returns the sidecar plugin session id.
func (s *SidecarSession) ID() string {
	if s == nil || s.session == nil {
		return ""
	}
	return s.session.ID()
}

// RunTurn streams one answer from the forked session. It exists so *SidecarSession satisfies the
// substrate SidecarSession interface without an extra adapter.
func (s *SidecarSession) RunTurn(ctx context.Context, prompt string, onEvent func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	if s == nil {
		return harnessruntime.TurnSummary{}, errors.New("worker runner: sidecar session is not open")
	}
	session := s.Session()
	if session == nil {
		return harnessruntime.TurnSummary{}, errors.New("worker runner: sidecar session is not open")
	}
	return session.RunTurn(ctx, prompt, onEvent)
}

// Session returns the forked harness session a caller drives with RunTurn.
func (s *SidecarSession) Session() harnessruntime.Session {
	if s == nil {
		return nil
	}
	return s.session
}

// Close tears the forked session and its plugin process/container down. It is idempotent and safe
// to call with a nil ctx; repeated calls return the first outcome.
func (s *SidecarSession) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		var errs []error
		if s.session != nil {
			if err := s.session.Close(ctx); err != nil {
				errs = append(errs, fmt.Errorf("close sidecar session: %w", err))
			}
		}
		if s.handle != nil {
			if err := s.handle.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close sidecar launcher handle: %w", err))
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

// Open forks rec into a fresh read-only harness session. A record whose plugin cannot serve a
// native session fork is rejected with ErrSidecarUnsupported before any container or process is
// started.
func (e *SidecarExecutor) Open(ctx context.Context, rec LiveSessionRecord) (*SidecarSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !rec.SupportsSessionFork {
		return nil, fmt.Errorf("%w: harness %q session %q was not opened with fork support",
			ErrSidecarUnsupported, rec.HarnessName, rec.SessionID)
	}
	if strings.TrimSpace(rec.SessionID) == "" {
		return nil, fmt.Errorf("%w: the live session record carries no session id", ErrSidecarUnsupported)
	}

	hostMode := strings.EqualFold(strings.TrimSpace(rec.Sandbox.Runtime), sandboxspec.HostRuntime)
	req := e.launchRequest(rec, hostMode)

	launcher := e.containerLauncher()
	if hostMode {
		launcher = e.hostLauncher()
	}
	if launcher == nil {
		return nil, fmt.Errorf("worker runner: no sidecar launcher configured for sandbox runtime %q", rec.Sandbox.Runtime)
	}

	handle, err := launcher.Launch(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("launch read-only sidecar for harness %q: %w", rec.HarnessName, err)
	}
	if handle == nil {
		return nil, fmt.Errorf("launch read-only sidecar for harness %q: launcher returned no handle", rec.HarnessName)
	}

	opener := handle.Opener()
	caps, err := probeSidecarCapabilities(ctx, opener)
	if err != nil {
		_ = handle.Close()
		return nil, fmt.Errorf("%w: harness %q capability probe failed: %w", ErrSidecarUnsupported, rec.HarnessName, err)
	}
	if !caps.SupportsSessionFork {
		_ = handle.Close()
		return nil, fmt.Errorf("%w: harness %q reported no native session fork support",
			ErrSidecarUnsupported, rec.HarnessName)
	}

	forkCfg := sidecarForkSessionConfig(rec, hostMode, e.containerRoot())
	forked, err := opener.Open(ctx, forkCfg)
	if err != nil {
		_ = handle.Close()
		return nil, fmt.Errorf("open read-only sidecar session for harness %q: %w", rec.HarnessName, err)
	}

	harnessName := strings.TrimSpace(caps.HarnessName)
	if harnessName == "" {
		harnessName = rec.HarnessName
	}
	return &SidecarSession{
		SourceRole:          normalizeSidecarRole(rec.Role),
		SourceSessionID:     rec.SessionID,
		HarnessName:         harnessName,
		SupportsSessionFork: caps.SupportsSessionFork,
		session:             forked,
		handle:              handle,
	}, nil
}

// probeSidecarCapabilities probes the freshly launched plugin. A failed probe is fail-closed: it
// reports zero capabilities so a sidecar is never opened against a plugin of unknown ability.
func probeSidecarCapabilities(ctx context.Context, opener harnessruntime.Opener) (harnessruntime.Capabilities, error) {
	if opener == nil {
		return harnessruntime.Capabilities{}, errors.New("launcher returned a handle without an opener")
	}
	return opener.Capabilities(ctx)
}

// containerLauncher returns the configured container launcher, defaulting to the standalone
// per-session container path (no shared node container) built from Installer.
func (e *SidecarExecutor) containerLauncher() SessionLauncher {
	if e.ContainerLauncher != nil {
		return e.ContainerLauncher
	}
	return &ContainerSessionLauncher{
		Installer:    e.Installer,
		StartTimeout: e.StartTimeout,
	}
}

// hostLauncher returns the configured host launcher, defaulting to the host subprocess launcher
// with GIT_OPTIONAL_LOCKS=0 so a read-only git status never creates .git/index.lock.
func (e *SidecarExecutor) hostLauncher() SessionLauncher {
	if e.HostLauncher != nil {
		return e.HostLauncher
	}
	return &HostSessionLauncher{
		Installer:    e.Installer,
		BaseEnv:      func() []string { return withSidecarGitOptionalLocks(e.hostBaseEnv()) },
		StartTimeout: e.StartTimeout,
	}
}

// hostBaseEnv resolves the inherited host environment.
func (e *SidecarExecutor) hostBaseEnv() []string {
	if e.HostBaseEnv != nil {
		return e.HostBaseEnv()
	}
	return sandbox.SanitizeSofaHostBaseEnv(os.Environ())
}

// launchRequest assembles the launcher request of one sidecar. The launch is deliberately
// independent of the source session: no node container, no go_tools, no tool IPC channel, no
// nesting engine and no GPU devices.
func (e *SidecarExecutor) launchRequest(rec LiveSessionRecord, hostMode bool) SessionLaunchRequest {
	req := SessionLaunchRequest{
		Phase:        "sidecar-" + normalizeSidecarRole(rec.Role),
		Harness:      rec.Harness,
		Platform:     rec.Platform,
		ResolveOpts:  rec.ResolveOpts,
		StartTimeout: e.StartTimeout,
		PluginLogger: e.PluginLogger,
		PluginStderr: e.PluginStderr,
	}
	if hostMode {
		req.Sandbox = rec.Sandbox
		req.MountLayout = sandboxruntime.SessionMountLayout{
			Brand:            brand.DefaultSofa(),
			Sandbox:          rec.Sandbox,
			HostOS:           e.hostOS(rec),
			HostWorkspaceDir: rec.HostWorkspaceDir,
			WorkingDir:       ".",
		}
		return req
	}

	sandbox := rec.Sandbox
	sandbox.ContainerNesting = nil
	req.Sandbox = sandbox
	req.MountLayout = sandboxruntime.SessionMountLayout{
		Brand:             brand.DefaultSofa(),
		Sandbox:           sandbox,
		HostOS:            e.hostOS(rec),
		ContainerRoot:     e.containerRoot(),
		WorkingDir:        sandboxruntime.DefaultContainerWorkingDir,
		HostWorkspaceDir:  rec.HostWorkspaceDir,
		ReadOnlyWorkspace: true,
		BundleDir:         rec.BundleDir,
		ImportsDir:        rec.ImportsDir,
		ArtifactsDir:      rec.ArtifactsDir,
		ReadOnlyArtifacts: true,
		HarnessDir:        sidecarHarnessDir(rec),
		SessionStoreDir:   rec.HostSessionStoreDir,
	}
	return req
}

// sidecarHarnessDir resolves the harness tree the launcher would mount before it resolves the
// prepared plugin. The session launcher always overwrites the layout with the prepared harness
// directory, so this value only keeps the caller-visible layout renderable.
func sidecarHarnessDir(rec LiveSessionRecord) string {
	if dir := strings.TrimSpace(rec.HarnessDir); dir != "" {
		return dir
	}
	root := strings.TrimSpace(rec.ExecRoot)
	if root == "" {
		return ""
	}
	dir := root + string(os.PathSeparator) + "sidecar-harness"
	_ = os.MkdirAll(dir, 0o700)
	return dir
}

// hostOS resolves the plugin transport host family: the executor override wins, then the source
// session host, then the current process host.
func (e *SidecarExecutor) hostOS(rec LiveSessionRecord) string {
	if host := strings.TrimSpace(e.HostOS); host != "" {
		return host
	}
	if host := strings.TrimSpace(rec.HostOS); host != "" {
		return host
	}
	return goruntime.GOOS
}

func (e *SidecarExecutor) containerRoot() string {
	if e != nil {
		if root := strings.TrimSpace(e.Brand.ContainerRootDir); root != "" {
			return root
		}
	}
	return brand.DefaultSofa().ContainerRootDir
}

// sidecarForkSessionConfig assembles the session config of the forked read-only sidecar. It shares
// only credentials and harness options with the source session: tools, MCP servers, host tools and
// skill activation are cleared, and the fork is pinned to its own session store.
func sidecarForkSessionConfig(rec LiveSessionRecord, hostMode bool, containerRoot string) harnessruntime.SessionConfig {
	cfg := harnessruntime.SessionConfig{
		ForkFromSessionID:  rec.SessionID,
		Model:              rec.Model,
		Profile:            rec.Profile,
		ReasoningEffort:    rec.ReasoningEffort,
		SystemPrompt:       SidecarReadOnlySystemPrompt,
		PermissionMode:     SidecarReadOnlyPermissionMode,
		Provider:           rec.Provider,
		HarnessEnv:         rec.HarnessEnv,
		HarnessOptionsJSON: rec.HarnessOptionsJSON,
		HostTools:          nil,
		MCPServers:         nil,
		PostToolUseHook:    nil,
		ToolHandlers:       nil,
		ExcludedTools:      harnessruntime.ToolFilter{},
		SkillDirectories:   nil,
		Skills:             nil,
		DisabledSkills:     nil,
	}
	if hostMode {
		// A host sidecar mounts nothing, so the only read-only guarantee is the tool gate.
		cfg.WorkingDirectory = rec.WorkingDirectory
		cfg.SessionStoreDirectory = rec.HostSessionStoreDir
		cfg.PreToolUseHook = sidecarHostPreToolUseHook(rec.HarnessName)
		return cfg
	}
	// The container sidecar mounts every source directory read-only and owns a single writable
	// session store, so it needs no host tool hook.
	cfg.WorkingDirectory = sandboxruntime.DefaultContainerWorkingDir
	if strings.TrimSpace(containerRoot) == "" {
		containerRoot = brand.DefaultSofa().ContainerRootDir
	}
	cfg.SessionStoreDirectory = containerRoot + "/session-store"
	cfg.PreToolUseHook = nil
	return cfg
}

// sidecarHostPreToolUseHook builds the read-only tool gate of a host sidecar. Harnesses disagree on
// built-in tool names, so the gate is an explicit allowlist per harness family and denies
// everything else, including host tools and sub-agent delegation.
func sidecarHostPreToolUseHook(harnessName string) harnessruntime.PreToolUseHook {
	name := strings.ToLower(strings.TrimSpace(harnessName))
	deny := func(tool string) (harnessruntime.PreToolUseOutput, error) {
		return harnessruntime.PreToolUseOutput{
			Allow:      false,
			DenyReason: fmt.Sprintf("read-only sidecar session: tool %q is not allowed", tool),
		}, nil
	}
	return func(_ context.Context, input harnessruntime.PreToolUseInput) (harnessruntime.PreToolUseOutput, error) {
		tool := strings.TrimSpace(input.ToolName)
		if session.IsReadOnlyBuiltInTool(tool) {
			return harnessruntime.PreToolUseOutput{Allow: true}, nil
		}
		if name == "codex" {
			// codex exposes shell as its single command tool; a read-only sidecar keeps it so the
			// inherited context stays usable, while every mutating tool stays denied.
			switch strings.ToLower(tool) {
			case "shell", "bash":
				return harnessruntime.PreToolUseOutput{Allow: true}, nil
			}
		}
		return deny(tool)
	}
}

// withSidecarGitOptionalLocks returns env with a single GIT_OPTIONAL_LOCKS=0 entry, replacing any
// inherited value so a read-only git status never takes .git/index.lock.
func withSidecarGitOptionalLocks(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if name, _, ok := strings.Cut(entry, "="); ok && name == "GIT_OPTIONAL_LOCKS" {
			continue
		}
		out = append(out, entry)
	}
	return append(out, "GIT_OPTIONAL_LOCKS=0")
}
