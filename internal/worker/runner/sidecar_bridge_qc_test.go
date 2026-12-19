package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
)

type recordingLiveSessionOpener struct {
	records []LiveSessionRecord
	err     error
}

func (o *recordingLiveSessionOpener) Open(_ context.Context, rec LiveSessionRecord) (SidecarSessionHandle, error) {
	o.records = append(o.records, rec)
	return nil, o.err
}

func TestSlice215cSidecarBridgeRoundTripsLaunchContext(t *testing.T) {
	source := LiveSessionRecord{
		Role:                SidecarRoleWork,
		SessionID:           "work-1",
		SupportsSessionFork: true,
		HarnessName:         "codex",
		ReasoningEffort:     "high",
		HarnessEnv:          map[string]string{"QC_FLAG": "fixture"},
		Sandbox:             sandboxspec.SandboxConfig{Runtime: "host"},
		HostWorkspaceDir:    "/fixture/workspace",
		HostSessionStoreDir: "/fixture/session-store",
		WorkingDirectory:    "/fixture/workspace/sub",
		ResolveOpts:         harnessinstaller.ResolveOptions{PluginDir: "/fixture/plugins"},
	}
	reg := sessionRegistrationFor(source)
	opener := &recordingLiveSessionOpener{err: os.ErrNotExist}
	bridge := &SofaSidecarBridge{Opener: opener}
	_, err := bridge.Open(context.Background(), nibworker.SidecarOpenRecord{
		Role:                reg.Role,
		SessionID:           reg.SessionID,
		SupportsSessionFork: reg.SupportsSessionFork,
		HarnessName:         reg.HarnessName,
		RecordJSON:          reg.RecordJSON,
	})
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Len(t, opener.records, 1)
	rec := opener.records[0]

	assert.Equal(t, SidecarRoleWork, rec.Role)
	assert.Equal(t, "work-1", rec.SessionID)
	assert.True(t, rec.SupportsSessionFork)
	assert.Equal(t, "codex", rec.HarnessName)
	assert.Equal(t, "host", rec.Sandbox.Runtime)
	assert.Equal(t, "/fixture/workspace", rec.HostWorkspaceDir)
	assert.Equal(t, "/fixture/session-store", rec.HostSessionStoreDir)
	assert.Equal(t, "/fixture/workspace/sub", rec.WorkingDirectory)
	assert.Equal(t, "fixture", rec.HarnessEnv["QC_FLAG"])
	assert.Equal(t, "/fixture/plugins", rec.ResolveOpts.PluginDir)
	assert.Equal(t, "high", rec.ReasoningEffort)

	hostExecutor := &SidecarExecutor{}
	hostLaunch := hostExecutor.launchRequest(rec, true)
	assert.Equal(t, rec.ResolveOpts, hostLaunch.ResolveOpts)
	assert.Equal(t, rec.Harness, hostLaunch.Harness)
	assert.Equal(t, "/fixture/workspace", hostLaunch.MountLayout.HostWorkspaceDir)
	hostCfg := sidecarForkSessionConfig(rec, true)
	assert.Equal(t, "work-1", hostCfg.ForkFromSessionID)
	assert.Equal(t, "/fixture/workspace/sub", hostCfg.WorkingDirectory)
	assert.Equal(t, "/fixture/session-store", hostCfg.SessionStoreDirectory)
	assert.Equal(t, "high", hostCfg.ReasoningEffort)
	assert.Equal(t, "fixture", hostCfg.HarnessEnv["QC_FLAG"])
	assert.NotNil(t, hostCfg.PreToolUseHook)

	containerRec := rec
	containerRec.Sandbox.Runtime = "docker"
	containerRec.BundleDir = "/fixture/bundle"
	containerRec.ImportsDir = "/fixture/imports"
	containerRec.ArtifactsDir = "/fixture/artifacts"
	containerLaunch := hostExecutor.launchRequest(containerRec, false)
	assert.True(t, containerLaunch.MountLayout.ReadOnlyWorkspace)
	assert.True(t, containerLaunch.MountLayout.ReadOnlyArtifacts)
	assert.Equal(t, "/fixture/workspace", containerLaunch.MountLayout.HostWorkspaceDir)
	assert.Equal(t, "/fixture/session-store", containerLaunch.MountLayout.SessionStoreDir)
	assert.Equal(t, "/fixture/bundle", containerLaunch.MountLayout.BundleDir)
	assert.Equal(t, "/fixture/imports", containerLaunch.MountLayout.ImportsDir)
	assert.Equal(t, "/fixture/artifacts", containerLaunch.MountLayout.ArtifactsDir)
	containerCfg := sidecarForkSessionConfig(containerRec, false)
	assert.Equal(t, "work-1", containerCfg.ForkFromSessionID)
	assert.Nil(t, containerCfg.PreToolUseHook)
}

func TestSlice215cSidecarBridgeDecodesExplicitSnakeCaseWire(t *testing.T) {
	raw := []byte(`{
		"role":"work","session_id":"work-1","supports_session_fork":true,"harness_name":"codex",
		"sandbox":{"Runtime":"host"},
		"host_workspace_dir":"/fixture/workspace",
		"host_session_store_dir":"/fixture/session-store",
		"working_directory":"/fixture/workspace/sub",
		"harness_env":{"QC_FLAG":"fixture"},
		"resolve_opts":{"plugin_dir":"/fixture/plugins"},
		"reasoning_effort":"high"
	}`)
	var syntax map[string]any
	require.NoError(t, json.Unmarshal(raw, &syntax))
	opener := &recordingLiveSessionOpener{err: os.ErrNotExist}
	bridge := &SofaSidecarBridge{Opener: opener}
	_, err := bridge.Open(context.Background(), nibworker.SidecarOpenRecord{
		Role: "work", SessionID: "work-1", HarnessName: "codex", SupportsSessionFork: true, RecordJSON: raw,
	})
	require.True(t, errors.Is(err, os.ErrNotExist))
	require.Len(t, opener.records, 1)
	rec := opener.records[0]
	assert.Equal(t, "/fixture/workspace", rec.HostWorkspaceDir)
	assert.Equal(t, "/fixture/session-store", rec.HostSessionStoreDir)
	assert.Equal(t, "/fixture/workspace/sub", rec.WorkingDirectory)
	assert.Equal(t, "fixture", rec.HarnessEnv["QC_FLAG"])
	assert.Equal(t, "/fixture/plugins", rec.ResolveOpts.PluginDir)
	assert.Equal(t, "high", rec.ReasoningEffort)
	assert.Equal(t, "host", rec.Sandbox.Runtime)
	assert.Equal(t, harnessinstaller.Platform{}, rec.Platform)
}
