package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// LiveSessionRegistry
// ---------------------------------------------------------------------------

func TestLiveSessionRegistryRegisterResolveSnapshot(t *testing.T) {
	reg := NewLiveSessionRegistry()
	_, err := reg.Resolve("")
	require.ErrorIs(t, err, ErrSidecarSessionNotFound, "an empty registry has no active role")
	require.Empty(t, reg.ActiveRole())
	require.Empty(t, reg.Snapshot())

	work := sidecarTestRecord(t, "podman")
	work.Role = SidecarRoleWork
	work.SessionID = "sess-work-1"
	require.True(t, reg.Register(work))
	assert.Equal(t, SidecarRoleWork, reg.ActiveRole())

	resolved, err := reg.Resolve("")
	require.NoError(t, err)
	assert.Equal(t, "sess-work-1", resolved.SessionID)

	resolved, err = reg.Resolve("WORK ")
	require.NoError(t, err, "role lookup must be case-insensitive and whitespace tolerant")
	assert.Equal(t, SidecarRoleWork, resolved.Role)

	_, err = reg.Resolve(SidecarRoleQC)
	require.ErrorIs(t, err, ErrSidecarSessionNotFound, "qc has not opened yet")

	qc := sidecarTestRecord(t, "podman")
	qc.Role = SidecarRoleQC
	qc.SessionID = "sess-qc-9"
	require.True(t, reg.Register(qc))
	assert.Equal(t, SidecarRoleQC, reg.ActiveRole(), "the most recent registration owns ActiveRole")

	resolved, err = reg.Resolve("")
	require.NoError(t, err)
	assert.Equal(t, "sess-qc-9", resolved.SessionID)

	snapshot := reg.Snapshot()
	require.Len(t, snapshot, 2)
	assert.Equal(t, []string{SidecarRoleWork, SidecarRoleQC}, []string{snapshot[0].Role, snapshot[1].Role},
		"snapshots must be deterministic: work before qc")

	// Snapshots and resolutions must never expose the registry's internal storage.
	snapshot[0].HarnessEnv["MUTATED"] = "1"
	work.HarnessEnv["ALSO_MUTATED"] = "1"
	snapshot[0].HarnessOptionsJSON[0] = '{'
	again, err := reg.Resolve(SidecarRoleWork)
	require.NoError(t, err)
	assert.NotContains(t, again.HarnessEnv, "MUTATED")
	assert.NotContains(t, again.HarnessEnv, "ALSO_MUTATED")
	assert.Equal(t, byte('{'), again.HarnessOptionsJSON[0], "the options JSON must be a defensive copy")

	_, err = reg.Resolve("expert3")
	require.ErrorIs(t, err, ErrSidecarSessionNotFound)
}

func TestLiveSessionRegistryRejectsArbitrationExperts(t *testing.T) {
	reg := NewLiveSessionRegistry()
	qc := sidecarTestRecord(t, "podman")
	qc.Role = SidecarRoleQC
	qc.SessionID = "sess-qc-1"
	require.True(t, reg.Register(qc))

	for _, role := range []string{"expert1", "expert2", "arbitrator", ""} {
		expert := sidecarTestRecord(t, "podman")
		expert.Role = role
		expert.SessionID = "sess-" + role
		assert.False(t, reg.Register(expert), "role %q must never be registered", role)
	}
	assert.Equal(t, SidecarRoleQC, reg.ActiveRole(),
		"duo_review experts must never overwrite ActiveRole = qc")
	assert.Len(t, reg.Snapshot(), 1)
}

// ---------------------------------------------------------------------------
// SidecarExecutor: fast fail and container mode
// ---------------------------------------------------------------------------

func TestSidecarExecutorRejectsUnsupportedForkBeforeLaunch(t *testing.T) {
	container := &sidecarRecordingLauncher{}
	host := &sidecarRecordingLauncher{}
	exec := &SidecarExecutor{ContainerLauncher: container, HostLauncher: host}

	rec := sidecarTestRecord(t, "podman")
	rec.SupportsSessionFork = false
	sidecar, err := exec.Open(context.Background(), rec)
	require.ErrorIs(t, err, ErrSidecarUnsupported)
	assert.Nil(t, sidecar)
	assert.Zero(t, container.callCount(), "an unsupported fork must never start a container")
	assert.Zero(t, host.callCount(), "an unsupported fork must never start a host process")

	hostRec := sidecarTestRecord(t, sandboxspec.HostRuntime)
	hostRec.SupportsSessionFork = false
	_, err = exec.Open(context.Background(), hostRec)
	require.ErrorIs(t, err, ErrSidecarUnsupported)
	assert.Zero(t, host.callCount())
}

func TestSidecarExecutorContainerReadOnlyLayoutAndForkConfig(t *testing.T) {
	rec := sidecarTestRecord(t, "podman")
	rec.Sandbox.ContainerNesting = &sandboxspec.ContainerNestingSpec{Runtime: "docker", Image: "docker:27-dind"}
	rec.HarnessName = "claude"

	opener := &sidecarFakeOpener{
		caps: V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: "claude", SupportsSessionFork: true}),
		sess: &sidecarFakeSession{id: "fork-1"},
	}
	container := &sidecarRecordingLauncher{opener: opener}
	exec := &SidecarExecutor{ContainerLauncher: container}

	sidecar, err := exec.Open(context.Background(), rec)
	require.NoError(t, err)
	require.NotNil(t, sidecar)

	require.Equal(t, 1, container.callCount())
	req := container.request(0)
	assert.Nil(t, req.NodeContainer, "the sidecar must use the standalone single-session container path")
	layout := req.MountLayout

	// No nested engine, no GPU devices, no tools and no tool IPC channel.
	assert.Nil(t, req.Sandbox.ContainerNesting, "the read-only sidecar must never start a second nesting engine")
	assert.Nil(t, layout.Sandbox.ContainerNesting)
	assert.Empty(t, layout.AllocatedDevices, "the read-only sidecar must never claim the main container's CDI devices")
	assert.Empty(t, layout.NestingStorageVolume)
	assert.Empty(t, layout.ToolsDir)
	assert.Empty(t, layout.ToolIPCDir)
	assert.Empty(t, layout.RoleMounts)

	assert.True(t, layout.ReadOnlyWorkspace)
	assert.True(t, layout.ReadOnlyArtifacts)
	assert.Empty(t, layout.WritablePaths)
	assert.Equal(t, rec.HostWorkspaceDir, layout.HostWorkspaceDir)
	assert.Equal(t, rec.HostSessionStoreDir, layout.SessionStoreDir)
	assert.Equal(t, rec.BundleDir, layout.BundleDir)
	assert.Equal(t, rec.ImportsDir, layout.ImportsDir)
	assert.Equal(t, rec.ArtifactsDir, layout.ArtifactsDir)

	// The rendered container arguments must be read-only for every non-session-store mount.
	args, err := sandboxruntime.BuildRunArgs(layout)
	require.NoError(t, err)
	assert.Contains(t, sidecarMounts(args), "/workspace:ro")
	for _, target := range []string{"/.sofa/rw/artifacts", "/.sofa/ro/imports", "/.sofa/ro/bundle", "/.sofa/harness"} {
		assert.Contains(t, sidecarMounts(args), target+":ro", "%s must be mounted read-only", target)
	}
	assert.Contains(t, sidecarMounts(args), "/.sofa/rw/session-store:rw",
		"the session store must stay writable so the fork can persist its own transcript")
	assert.Empty(t, layout.SofaRORootDir, "the sidecar must not mount the whole sofa-ro root")
	assert.Empty(t, layout.SofaRWRootDir, "the sidecar must not mount the whole sofa-rw root")
	for _, mount := range sidecarMounts(args) {
		assert.False(t, strings.HasSuffix(mount, ":/.sofa/ro:ro"), "the sidecar must never mount the whole sofa-ro root")
		assert.False(t, strings.HasSuffix(mount, ":/.sofa/rw:rw"), "the sidecar must never mount the whole sofa-rw root")
	}

	forkCfg := opener.config(0)
	assert.Equal(t, rec.SessionID, forkCfg.ForkFromSessionID)
	assert.Empty(t, forkCfg.ResumeSessionID)
	assert.Equal(t, sandboxruntime.ContainerSessionStoreDir, forkCfg.SessionStoreDirectory,
		"the sidecar session store must be /.sofa/rw/session-store, never the shared container's work/QC subtree")
	assert.Equal(t, sandboxruntime.DefaultContainerWorkingDir, forkCfg.WorkingDirectory)
	assert.Equal(t, "read_only", forkCfg.PermissionMode)
	assert.Empty(t, forkCfg.HostTools, "the read-only sidecar must expose zero host tools")
	assert.Empty(t, forkCfg.ToolHandlers)
	assert.Empty(t, forkCfg.MCPServers)
	assert.Equal(t, rec.Model, forkCfg.Model)
	assert.Equal(t, rec.Profile, forkCfg.Profile)
	assert.Equal(t, rec.ReasoningEffort, forkCfg.ReasoningEffort)
	require.NotNil(t, forkCfg.Provider)
	assert.Equal(t, rec.Provider.APIKey, forkCfg.Provider.APIKey)
	assert.Equal(t, rec.HarnessEnv, forkCfg.HarnessEnv)
	assert.Equal(t, rec.HarnessOptionsJSON, forkCfg.HarnessOptionsJSON)
	assert.NotEmpty(t, strings.TrimSpace(forkCfg.SystemPrompt), "the sidecar must carry its own read-only prompt")
	assert.Nil(t, forkCfg.PreToolUseHook, "container sidecars rely on the read-only mounts, not a host hook")

	assert.Equal(t, "fork-1", sidecar.ID())
	assert.Equal(t, rec.SessionID, sidecar.SourceSessionID)
	assert.Equal(t, SidecarRoleWork, sidecar.SourceRole)
	assert.Equal(t, "claude", sidecar.HarnessName)
	assert.True(t, sidecar.SupportsSessionFork)

	require.NoError(t, sidecar.Close(context.Background()))
}

func TestSidecarExecutorContainerUsesStandaloneLauncherWithReadOnlyLayout(t *testing.T) {
	pluginDir := t.TempDir()
	const harnessName = "sidecarhelper"
	exeName := "sofa-harness-" + harnessName
	if goruntime.GOOS == "windows" {
		exeName += ".exe"
	}
	pluginSubDir := filepath.Join(pluginDir, "sofa-harness-"+harnessName)
	require.NoError(t, os.MkdirAll(pluginSubDir, 0o700))
	copyTestExecutable(t, filepath.Join(pluginSubDir, exeName))

	platform, err := hostPlatform()
	require.NoError(t, err)

	var observed sandboxruntime.SessionMountLayout
	calls := 0
	prev := newContainerOpener
	newContainerOpener = func(layout sandboxruntime.SessionMountLayout, _ harnessruntime.OpenerOptions) (*harnessruntime.GRPCClientOpener, error) {
		calls++
		observed = layout
		return nil, errors.New("opener seam: stop before starting the sidecar container")
	}
	t.Cleanup(func() { newContainerOpener = prev })

	rec := sidecarTestRecord(t, "podman")
	rec.HarnessName = harnessName
	rec.Harness = harnessspecHarness(harnessName)
	rec.Platform = platform
	rec.ResolveOpts = harnessinstaller.ResolveOptions{
		PluginDir:   pluginDir,
		UserHomeDir: t.TempDir(),
		WorkingDir:  t.TempDir(),
	}

	exec := &SidecarExecutor{Installer: harnessinstaller.NewInstaller(), StartTimeout: 5 * time.Second}
	sidecar, err := exec.Open(context.Background(), rec)
	require.Error(t, err, "the opener seam aborts before the container starts")
	assert.Nil(t, sidecar)
	require.Equal(t, 1, calls, "the real ContainerSessionLauncher path must be exercised")
	assert.True(t, observed.ReadOnlyWorkspace)
	assert.True(t, observed.ReadOnlyArtifacts)
	assert.Equal(t, rec.HostWorkspaceDir, observed.HostWorkspaceDir)
	assert.Equal(t, rec.HostSessionStoreDir, observed.SessionStoreDir)
	assert.Nil(t, observed.Sandbox.ContainerNesting)
	assert.NotEmpty(t, observed.HarnessDir, "the launcher must resolve the prepared harness directory itself")
}

// ---------------------------------------------------------------------------
// SidecarExecutor: host mode gates
// ---------------------------------------------------------------------------

func TestSidecarExecutorHostModeHarnessGates(t *testing.T) {
	cases := []struct {
		harness  string
		allowed  []string
		rejected []string
	}{
		{
			harness:  "claude",
			allowed:  []string{"Read", "Grep", "Glob", "LS", "NotebookRead"},
			rejected: []string{"Bash", "Write", "Edit", "Task", "agent", "mcp__sofa__sofa_pause", "shell"},
		},
		{
			harness:  "codex",
			allowed:  []string{"shell", "Bash", "read_file"},
			rejected: []string{"apply_patch", "fileChange", "Write", "Edit"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.harness, func(t *testing.T) {
			rec := sidecarTestRecord(t, sandboxspec.HostRuntime)
			rec.HarnessName = tc.harness

			opener := &sidecarFakeOpener{
				caps: V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: tc.harness, SupportsSessionFork: true}),
				sess: &sidecarFakeSession{id: "fork-host-1"},
			}
			host := &sidecarRecordingLauncher{opener: opener}
			exec := &SidecarExecutor{HostLauncher: host}

			sidecar, err := exec.Open(context.Background(), rec)
			require.NoError(t, err)
			defer func() { require.NoError(t, sidecar.Close(context.Background())) }()

			require.Equal(t, 1, host.callCount())
			req := host.request(0)
			assert.Equal(t, sandboxspec.HostRuntime, req.Sandbox.Runtime)
			assert.Nil(t, req.NodeContainer)
			assert.Empty(t, req.MountLayout.AllocatedDevices)
			assert.Empty(t, req.MountLayout.ToolsDir)

			forkCfg := opener.config(0)
			assert.Equal(t, rec.SessionID, forkCfg.ForkFromSessionID)
			assert.Equal(t, "read_only", forkCfg.PermissionMode)
			assert.Equal(t, rec.HostSessionStoreDir, forkCfg.SessionStoreDirectory)
			assert.Equal(t, rec.WorkingDirectory, forkCfg.WorkingDirectory)
			assert.Empty(t, forkCfg.HostTools)
			assert.Empty(t, forkCfg.MCPServers)
			require.NotNil(t, forkCfg.PreToolUseHook, "host sidecars must gate tools with a host hook")

			for _, tool := range tc.allowed {
				out, hookErr := forkCfg.PreToolUseHook(context.Background(), harnessruntime.PreToolUseInput{ToolName: tool})
				require.NoError(t, hookErr)
				assert.True(t, out.Allow, "%s tool %q must be allowed", tc.harness, tool)
			}
			for _, tool := range tc.rejected {
				out, hookErr := forkCfg.PreToolUseHook(context.Background(), harnessruntime.PreToolUseInput{ToolName: tool})
				require.NoError(t, hookErr)
				assert.False(t, out.Allow, "%s tool %q must be denied", tc.harness, tool)
				assert.NotEmpty(t, out.DenyReason)
			}
		})
	}
}

func TestSidecarExecutorHostBaseEnvCarriesGitOptionalLocks(t *testing.T) {
	pluginDir := t.TempDir()
	const harnessName = "sidecarhosthelper"
	exeName := "sofa-harness-" + harnessName
	if goruntime.GOOS == "windows" {
		exeName += ".exe"
	}
	pluginSubDir := filepath.Join(pluginDir, "sofa-harness-"+harnessName)
	require.NoError(t, os.MkdirAll(pluginSubDir, 0o700))
	copyTestExecutable(t, filepath.Join(pluginSubDir, exeName))

	platform, err := hostPlatform()
	require.NoError(t, err)

	var observedEnv []string
	calls := 0
	prev := newHostSubprocessOpener
	newHostSubprocessOpener = func(_ string, _ string, baseEnv []string, _ harnessruntime.OpenerOptions) (*harnessruntime.GRPCClientOpener, error) {
		calls++
		observedEnv = baseEnv
		return nil, errors.New("opener seam: stop before starting the sidecar plugin")
	}
	t.Cleanup(func() { newHostSubprocessOpener = prev })

	rec := sidecarTestRecord(t, sandboxspec.HostRuntime)
	rec.HarnessName = harnessName
	rec.Harness = harnessspecHarness(harnessName)
	rec.Platform = platform
	rec.ResolveOpts = harnessinstaller.ResolveOptions{
		PluginDir:   pluginDir,
		UserHomeDir: t.TempDir(),
		WorkingDir:  t.TempDir(),
	}

	exec := &SidecarExecutor{Installer: harnessinstaller.NewInstaller(), StartTimeout: 5 * time.Second}
	_, err = exec.Open(context.Background(), rec)
	require.Error(t, err, "the opener seam aborts before the plugin starts")
	require.Equal(t, 1, calls)

	assert.Equal(t, 1, sidecarEnvCount(observedEnv, "GIT_OPTIONAL_LOCKS"),
		"the host sidecar must inject GIT_OPTIONAL_LOCKS exactly once")
	assert.Equal(t, "0", sidecarEnvValue(observedEnv, "GIT_OPTIONAL_LOCKS"),
		"a read-only git status must never create .git/index.lock")

	// The default host launcher seam must be the real host launcher carrying that env.
	launcher, ok := exec.hostLauncher().(*HostSessionLauncher)
	require.True(t, ok)
	require.NotNil(t, launcher.BaseEnv)
	assert.Equal(t, "0", sidecarEnvValue(launcher.baseEnv(), "GIT_OPTIONAL_LOCKS"))

	t.Setenv("GIT_OPTIONAL_LOCKS", "1")
	assert.Equal(t, "0", sidecarEnvValue(withSidecarGitOptionalLocks(os.Environ()), "GIT_OPTIONAL_LOCKS"),
		"an inherited value must be replaced, not duplicated")
	assert.Equal(t, 1, sidecarEnvCount(withSidecarGitOptionalLocks([]string{"GIT_OPTIONAL_LOCKS=1", "PATH=/bin"}), "GIT_OPTIONAL_LOCKS"))
}

// ---------------------------------------------------------------------------
// SidecarSession teardown
// ---------------------------------------------------------------------------

func TestSidecarSessionCloseIsIdempotent(t *testing.T) {
	rec := sidecarTestRecord(t, "podman")
	opener := &sidecarFakeOpener{
		caps: V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: "claude", SupportsSessionFork: true}),
		sess: &sidecarFakeSession{id: "fork-close"},
	}
	container := &sidecarRecordingLauncher{opener: opener}
	exec := &SidecarExecutor{ContainerLauncher: container}

	sidecar, err := exec.Open(context.Background(), rec)
	require.NoError(t, err)

	require.NoError(t, sidecar.Close(context.Background()))
	require.NoError(t, sidecar.Close(context.Background()))
	require.NoError(t, sidecar.Close(context.Background()))

	assert.Equal(t, 1, opener.sess.closeCalls(), "the forked harness session must close exactly once")
	assert.Equal(t, 1, container.closeCount(), "the standalone sidecar container must be removed exactly once")
}

func TestSidecarExecutorFailsWhenForkCapabilityDisappears(t *testing.T) {
	rec := sidecarTestRecord(t, "podman")
	opener := &sidecarFakeOpener{
		caps: V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: "claude", SupportsSessionFork: false}),
		sess: &sidecarFakeSession{id: "fork-no"},
	}
	container := &sidecarRecordingLauncher{opener: opener}
	exec := &SidecarExecutor{ContainerLauncher: container}

	_, err := exec.Open(context.Background(), rec)
	require.ErrorIs(t, err, ErrSidecarUnsupported,
		"the opener's live capability probe must be honored even when the record claims support")
	assert.Zero(t, opener.openCalls(), "no session may be opened for a non-forking plugin")
}

// ---------------------------------------------------------------------------
// session.OnSessionOpened hook
// ---------------------------------------------------------------------------

func TestOnSessionOpenedFiresBeforeFirstTurn(t *testing.T) {
	var mu sync.Mutex
	var order []string
	register := func(label string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, label)
	}

	sess := &sidecarFakeSession{id: "sess-work-hook"}
	sess.onTurn = func(ctx context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		register("turn")
		handler := cfg.ToolHandlers[session.ToolSofaCompleteWork]
		require.NotNil(t, handler)
		raw, err := json.Marshal(map[string]any{"summary": "done"})
		require.NoError(t, err)
		_, err = handler(ctx, harnessruntime.ToolInvocation{ToolCallID: "tc-done", ToolName: session.ToolSofaCompleteWork, ArgumentsJSON: raw})
		require.NoError(t, err)
		return harnessruntime.TurnSummary{FinalContent: "done"}, nil
	}
	opener := &sidecarFakeOpener{
		caps: V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: "claude", SupportsSessionFork: true}),
		sess: sess,
	}

	var gotID string
	var gotCaps harnessruntime.Capabilities
	_, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "work",
		CheckpointEveryRounds: 5,
		OnSessionOpened: func(sessionID string, caps harnessruntime.Capabilities) {
			register("opened")
			gotID = sessionID
			gotCaps = caps
		},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"opened", "turn"}, order,
		"OnSessionOpened must fire before the first RunTurn")
	assert.Equal(t, "sess-work-hook", gotID)
	assert.True(t, gotCaps.SupportsSessionFork, "the hook must receive the live plugin capabilities")
	assert.Equal(t, "claude", gotCaps.HarnessName)
}

func TestOnSessionOpenedProbeFailureIsFailClosed(t *testing.T) {
	sess := &sidecarFakeSession{id: "sess-work-probe"}
	sess.onTurn = func(ctx context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		handler := cfg.ToolHandlers[session.ToolSofaCompleteWork]
		require.NotNil(t, handler)
		raw, err := json.Marshal(map[string]any{"summary": "done"})
		require.NoError(t, err)
		_, err = handler(ctx, harnessruntime.ToolInvocation{ToolCallID: "tc-done", ToolName: session.ToolSofaCompleteWork, ArgumentsJSON: raw})
		require.NoError(t, err)
		return harnessruntime.TurnSummary{}, nil
	}
	opener := &sidecarFakeOpener{
		capsErr: errors.New("capabilities unavailable"),
		sess:    sess,
	}

	called := 0
	_, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "work",
		CheckpointEveryRounds: 5,
		OnSessionOpened: func(_ string, caps harnessruntime.Capabilities) {
			called++
			assert.False(t, caps.SupportsSessionFork, "a failed probe must never advertise fork support")
		},
	})
	require.Error(t, err, "a failed capability probe must reject the session instead of running turns")
	assert.Contains(t, err.Error(), "capabilities unavailable")
	assert.Zero(t, called, "OnSessionOpened must not report a session whose capabilities were not validated")
}

func TestOnSessionOpenedFiresForQCPhase(t *testing.T) {
	sess := &sidecarFakeSession{id: "sess-qc-hook"}
	sess.onTurn = func(ctx context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error) {
		handler := cfg.ToolHandlers[session.ToolSofaQCSubmitVerdict]
		require.NotNil(t, handler)
		raw, err := json.Marshal(map[string]any{"decision": "pass", "summary": "ok"})
		require.NoError(t, err)
		_, err = handler(ctx, harnessruntime.ToolInvocation{ToolCallID: "tc-pass", ToolName: session.ToolSofaQCSubmitVerdict, ArgumentsJSON: raw})
		require.NoError(t, err)
		return harnessruntime.TurnSummary{}, nil
	}
	opener := &sidecarFakeOpener{
		caps: V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: "claude", SupportsSessionFork: true}),
		sess: sess,
	}
	ledger, err := session.NewQCLedger(map[string]string{"tests": "pass"})
	require.NoError(t, err)

	var gotID string
	var gotCaps harnessruntime.Capabilities
	_, err = session.RunQCPhase(context.Background(), session.QCSessionConfig{
		Opener: opener,
		Prompt: "audit",
		Ledger: ledger,
		OnSessionOpened: func(sessionID string, caps harnessruntime.Capabilities) {
			gotID = sessionID
			gotCaps = caps
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "sess-qc-hook", gotID, "QC must register its live session too")
	assert.True(t, gotCaps.SupportsSessionFork)
}

// ---------------------------------------------------------------------------
// Worker runner registration wiring
// ---------------------------------------------------------------------------

func TestLiveSessionRegistrationFromWorkAndQCMountLayouts(t *testing.T) {
	reg := NewLiveSessionRegistry()
	workLayout := sandboxruntime.SessionMountLayout{
		Sandbox:          sidecarTestSandbox("podman"),
		HostOS:           "linux",
		HostWorkspaceDir: "/host/work-workspace",
		SessionStoreDir:  "/host/work-session-store",
		BundleDir:        "/host/bundle",
		ImportsDir:       "/host/imports",
		ArtifactsDir:     "/host/artifacts",
		HarnessDir:       "/host/harness",
	}
	base := harnessruntime.SessionConfig{
		Model:                 "claude-sonnet-4",
		WorkingDirectory:      sandboxruntime.DefaultContainerWorkingDir,
		SessionStoreDirectory: sandboxruntime.ContainerSessionStoreDir,
		Profile:               "default",
		ReasoningEffort:       "high",
		Provider:              &harnessruntime.ProviderConfig{Type: "anthropic"},
		HarnessEnv:            map[string]string{"K": "V"},
		HarnessOptionsJSON:    []byte(`{"a":1}`),
	}
	hook := liveSessionRegistration{
		Registry:    reg,
		Role:        SidecarRoleWork,
		Layout:      workLayout,
		Base:        base,
		Harness:     harnessspecHarness("claude"),
		ExecRoot:    "/host/exec-root",
		Platform:    harnessinstaller.Platform{OS: "linux", Arch: "amd64"},
		ResolveOpts: harnessinstaller.ResolveOptions{PluginDir: "/host/plugins"},
	}.callback()

	hook("sess-work-7", V2TestCapabilitiesForTest(harnessruntime.Capabilities{HarnessName: "claude", SupportsSessionFork: true}))

	rec, err := reg.Resolve(SidecarRoleWork)
	require.NoError(t, err)
	assert.Equal(t, "sess-work-7", rec.SessionID)
	assert.Equal(t, "claude", rec.HarnessName)
	assert.True(t, rec.SupportsSessionFork)
	assert.Equal(t, "/host/work-session-store", rec.HostSessionStoreDir)
	assert.Equal(t, "/host/work-workspace", rec.HostWorkspaceDir)
	assert.Equal(t, sandboxruntime.DefaultContainerWorkingDir, rec.WorkingDirectory)
	assert.Equal(t, "/host/exec-root", rec.ExecRoot)
	assert.Equal(t, "linux", rec.HostOS, "the record must carry the source plugin-transport host")
	assert.Equal(t, "/host/artifacts", rec.ArtifactsDir)
	assert.Equal(t, "/host/imports", rec.ImportsDir)
	assert.Equal(t, "/host/bundle", rec.BundleDir)
	assert.Equal(t, "/host/harness", rec.HarnessDir)
	assert.Equal(t, "claude-sonnet-4", rec.Model)
	assert.Equal(t, "high", rec.ReasoningEffort)
	assert.Equal(t, map[string]string{"K": "V"}, rec.HarnessEnv)
	assert.Equal(t, []byte(`{"a":1}`), rec.HarnessOptionsJSON)
	assert.Equal(t, "podman", rec.Sandbox.Runtime)

	// A duo_review expert (or a nil registry) must never register.
	reg2 := NewLiveSessionRegistry()
	expertHook := liveSessionRegistration{
		Registry: reg2,
		Role:     "expert1",
		Layout:   workLayout,
		Base:     base,
		Harness:  harnessspecHarness("claude"),
	}.callback()
	expertHook("sess-expert-1", V2TestCapabilitiesForTest(harnessruntime.Capabilities{SupportsSessionFork: true}))
	assert.Empty(t, reg2.Snapshot(), "expert sessions must never enter the live session registry")

	nilHook := liveSessionRegistration{Role: SidecarRoleWork}.callback()
	assert.Nil(t, nilHook, "a run without a registry must not allocate a callback")
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func sidecarTestSandbox(runtimeName string) sandboxspec.SandboxConfig {
	sandbox := sandboxspec.SandboxConfig{Image: "ghcr.io/sofa/node:latest", Network: "bridge"}
	sandbox.Runtime = runtimeName
	if runtimeName == sandboxspec.HostRuntime {
		sandbox.Image = ""
		sandbox.Network = "host"
	}
	return sandbox
}

func harnessspecHarness(name string) harnessspec.HarnessConfig {
	return harnessspec.HarnessConfig{Name: name}
}

func sidecarTestRecord(t *testing.T, runtimeName string) LiveSessionRecord {
	t.Helper()
	execRoot := t.TempDir()
	workspace := filepath.Join(execRoot, "workspace")
	store := filepath.Join(execRoot, "work-session-store")
	for _, dir := range []string{workspace, store} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	return LiveSessionRecord{
		Role:                SidecarRoleWork,
		SessionID:           "sess-work-1",
		SupportsSessionFork: true,
		HarnessName:         "claude",
		Model:               "claude-sonnet-4",
		Profile:             "default",
		ReasoningEffort:     "medium",
		Provider:            &harnessruntime.ProviderConfig{Type: "anthropic", ModelID: "claude-sonnet-4", APIKey: "sk-test"},
		HarnessEnv:          map[string]string{"SOFA_SIDECAR": "readonly"},
		HarnessOptionsJSON:  []byte(`{"effort":"medium"}`),
		Sandbox:             sidecarTestSandbox(runtimeName),
		ExecRoot:            execRoot,
		ArtifactsDir:        filepath.Join(execRoot, "artifacts"),
		ImportsDir:          filepath.Join(execRoot, "imports"),
		BundleDir:           filepath.Join(execRoot, "bundle"),
		HostSessionStoreDir: store,
		HostWorkspaceDir:    workspace,
		WorkingDirectory:    sandboxruntime.DefaultContainerWorkingDir,
	}
}

// sidecarMounts renders the `-v source:target:mode` arguments of a container argument vector.
func sidecarMounts(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if (args[i] == "-v" || args[i] == "--volume") && i+1 < len(args) {
			spec := args[i+1]
			parts := strings.Split(spec, ":")
			if len(parts) >= 3 {
				out = append(out, strings.Join(parts[len(parts)-2:], ":"))
			}
			i++
		}
	}
	return out
}

func sidecarEnvValue(env []string, key string) string {
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			return value
		}
	}
	return ""
}

func sidecarEnvCount(env []string, key string) int {
	count := 0
	for _, entry := range env {
		if name, _, ok := strings.Cut(entry, "="); ok && name == key {
			count++
		}
	}
	return count
}

// sidecarRecordingLauncher is a SessionLauncher that records requests and hands back a handle
// wrapping a fake opener.
type sidecarRecordingLauncher struct {
	mu       sync.Mutex
	requests []SessionLaunchRequest
	opener   harnessruntime.Opener
	handles  []*sidecarRecordingHandle
	err      error
}

func (l *sidecarRecordingLauncher) Launch(_ context.Context, req SessionLaunchRequest) (SessionHandle, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, req)
	if l.err != nil {
		return nil, l.err
	}
	handle := &sidecarRecordingHandle{opener: l.opener}
	l.handles = append(l.handles, handle)
	return handle, nil
}

func (l *sidecarRecordingLauncher) callCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.requests)
}

func (l *sidecarRecordingLauncher) request(idx int) SessionLaunchRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.requests[idx]
}

func (l *sidecarRecordingLauncher) closeCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	total := 0
	for _, h := range l.handles {
		total += h.closes
	}
	return total
}

type sidecarRecordingHandle struct {
	mu     sync.Mutex
	opener harnessruntime.Opener
	closes int
}

func (h *sidecarRecordingHandle) Opener() harnessruntime.Opener { return h.opener }
func (h *sidecarRecordingHandle) ContainerID() string           { return "sidecar-ctr" }
func (h *sidecarRecordingHandle) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closes++
	return nil
}

// sidecarFakeOpener is an Opener that records the configs it was asked to open.
type sidecarFakeOpener struct {
	mu      sync.Mutex
	caps    harnessruntime.Capabilities
	capsErr error
	sess    *sidecarFakeSession
	openErr error
	opens   []harnessruntime.SessionConfig
}

func (o *sidecarFakeOpener) Capabilities(context.Context) (harnessruntime.Capabilities, error) {
	if o.capsErr != nil {
		return V2TestCapabilitiesForTest(harnessruntime.Capabilities{}), o.capsErr
	}
	return o.caps, nil
}

func (o *sidecarFakeOpener) Open(_ context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.Session, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opens = append(o.opens, cfg)
	if o.openErr != nil {
		return nil, o.openErr
	}
	o.sess.setConfig(cfg)
	return o.sess, nil
}

func (o *sidecarFakeOpener) config(idx int) harnessruntime.SessionConfig {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opens[idx]
}

func (o *sidecarFakeOpener) openCalls() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.opens)
}

// sidecarFakeSession is a harness session driven by an optional per-turn func.
type sidecarFakeSession struct {
	id string

	mu     sync.Mutex
	cfg    harnessruntime.SessionConfig
	turns  int
	closes int
	onTurn func(ctx context.Context, cfg harnessruntime.SessionConfig) (harnessruntime.TurnSummary, error)
}

func (s *sidecarFakeSession) ID() string { return s.id }

func (s *sidecarFakeSession) setConfig(cfg harnessruntime.SessionConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
}

func (s *sidecarFakeSession) RunTurn(ctx context.Context, prompt string, _ func(harnessruntime.Event)) (harnessruntime.TurnSummary, error) {
	s.mu.Lock()
	s.turns++
	cfg := s.cfg
	onTurn := s.onTurn
	s.mu.Unlock()
	if onTurn != nil {
		return onTurn(ctx, cfg)
	}
	return harnessruntime.TurnSummary{FinalContent: "sidecar answer"}, nil
}

func (s *sidecarFakeSession) Abort(context.Context) error  { return nil }
func (s *sidecarFakeSession) Resume(context.Context) error { return nil }
func (s *sidecarFakeSession) Flush(context.Context) error  { return nil }

func (s *sidecarFakeSession) ReadMCPResource(context.Context, string, string) ([]harnessruntime.MCPResourceContent, error) {
	return nil, nil
}

func (s *sidecarFakeSession) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes++
	return nil
}

func (s *sidecarFakeSession) closeCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closes
}
