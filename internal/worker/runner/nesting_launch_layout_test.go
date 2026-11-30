package runner

import (
	"testing"

	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
	"github.com/stretchr/testify/assert"
)

// TestSessionLaunchRequestCarriesNestingStorageVolume pins that the caller-owned work image store
// reaches the sidecar mount layout unchanged, so 043's sidecar path receives the volume the runner
// created and will remove.
func TestSessionLaunchRequestCarriesNestingStorageVolume(t *testing.T) {
	prepared := harnessinstaller.PreparedPlugin{HostDir: "/host/plugins/copilot", ContainerPath: "/.sofa/harness/sofa-harness-copilot"}

	cases := []struct {
		name string
		req  SessionLaunchRequest
		want string
	}{
		{name: "carries the work image store", req: SessionLaunchRequest{NestingStorageVolume: "sofa-work-store-abc123"}, want: "sofa-work-store-abc123"},
		{name: "empty for verdict sidecars", req: SessionLaunchRequest{}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			layout := sessionMountLayoutFor(tc.req, prepared)
			assert.Equal(t, tc.want, layout.NestingStorageVolume)
			assert.True(t, layout.ForAgentSession, "agent session layout must always be marked")
			assert.Equal(t, prepared.HostDir, layout.HarnessDir)
			assert.Equal(t, prepared.ContainerPath, layout.Entrypoint)
		})
	}
}

// TestSessionMountLayoutForOverridesCallerMountFields guards that the launcher, not the caller,
// owns the derived mount fields.
func TestSessionMountLayoutForOverridesCallerMountFields(t *testing.T) {
	req := SessionLaunchRequest{
		MountLayout: sandboxruntime.SessionMountLayout{
			HarnessDir:           "/stale/harness",
			Entrypoint:           "/stale/entrypoint",
			ForAgentSession:      false,
			HostWorkspaceDir:     "/host/workspace",
			NestingStorageVolume: "",
		},
		NestingStorageVolume: "sofa-work-store-abc123",
	}
	prepared := harnessinstaller.PreparedPlugin{HostDir: "/host/plugins/real", ContainerPath: "/.sofa/harness/real"}

	layout := sessionMountLayoutFor(req, prepared)
	assert.Equal(t, "/host/plugins/real", layout.HarnessDir)
	assert.Equal(t, "/.sofa/harness/real", layout.Entrypoint)
	assert.True(t, layout.ForAgentSession)
	assert.Equal(t, "/host/workspace", layout.HostWorkspaceDir, "caller mount fields must be preserved")
	assert.Equal(t, "sofa-work-store-abc123", layout.NestingStorageVolume)
}
