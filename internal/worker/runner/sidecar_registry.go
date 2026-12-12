package runner

import (
	"strings"

	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
	harnessruntime "github.com/lonegunmanb/sofa/internal/harness/runtime"
	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxruntime "github.com/lonegunmanb/sofa/internal/sandbox/runtime"
)

// liveSessionRegistration bundles the launch inputs of one Work or QC phase so the session-open
// hook can publish a LiveSessionRecord without holding on to the phase's live handles.
type liveSessionRegistration struct {
	// Registry receives the record. A nil registry disables registration entirely.
	Registry *LiveSessionRegistry
	// Role is the harness role of the phase being opened.
	Role string
	// Layout and Base are the phase's mount layout and base session config.
	Layout sandboxruntime.SessionMountLayout
	Base   harnessruntime.SessionConfig
	// Harness, Platform and ResolveOpts reproduce the plugin build of the source session.
	Harness     harnessspec.HarnessConfig
	Platform    harnessinstaller.Platform
	ResolveOpts harnessinstaller.ResolveOptions
	// ExecRoot is the node execution root.
	ExecRoot string
}

// callback returns the session-open hook of the phase, or nil when nothing can be registered. It
// returns nil for the duo_review expert roles so an expert can never replace the active work/qc
// record.
func (r liveSessionRegistration) callback() func(string, harnessruntime.Capabilities) {
	if r.Registry == nil {
		return nil
	}
	if !isSidecarRole(r.Role) {
		// duo_review experts (and any other non-forkable role) still get a hook so the caller never
		// has to branch, but nothing is registered.
		return func(string, harnessruntime.Capabilities) {}
	}
	role := normalizeSidecarRole(r.Role)
	return func(sessionID string, caps harnessruntime.Capabilities) {
		harnessName := strings.TrimSpace(caps.HarnessName)
		if harnessName == "" {
			harnessName = strings.TrimSpace(r.Harness.Name)
		}
		r.Registry.Register(LiveSessionRecord{
			Role:                role,
			SessionID:           sessionID,
			SupportsSessionFork: caps.SupportsSessionFork,
			HarnessName:         harnessName,
			Model:               r.Base.Model,
			Profile:             r.Base.Profile,
			ReasoningEffort:     r.Base.ReasoningEffort,
			Provider:            r.Base.Provider,
			HarnessEnv:          r.Base.HarnessEnv,
			HarnessOptionsJSON:  r.Base.HarnessOptionsJSON,
			Sandbox:             r.Layout.Sandbox,
			ExecRoot:            r.ExecRoot,
			HostOS:              r.Layout.HostOS,
			BundleDir:           r.Layout.BundleDir,
			ImportsDir:          r.Layout.ImportsDir,
			ArtifactsDir:        r.Layout.ArtifactsDir,
			HostWorkspaceDir:    r.Layout.HostWorkspaceDir,
			HostSessionStoreDir: r.Layout.SessionStoreDir,
			WorkingDirectory:    r.Base.WorkingDirectory,
			HarnessDir:          r.Layout.HarnessDir,
			Harness:             r.Harness,
			Platform:            r.Platform,
			ResolveOpts:         r.ResolveOpts,
		})
	}
}
