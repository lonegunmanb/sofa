package runner

import (
	"encoding/json"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type liveSessionWireRecord struct {
	Role                string                    `json:"role"`
	SessionID           string                    `json:"session_id"`
	SupportsSessionFork bool                      `json:"supports_session_fork"`
	HarnessName         string                    `json:"harness_name"`
	Model               string                    `json:"model,omitempty"`
	Profile             string                    `json:"profile,omitempty"`
	ReasoningEffort     string                    `json:"reasoning_effort,omitempty"`
	HarnessEnv          map[string]string         `json:"harness_env,omitempty"`
	HarnessOptionsJSON  []byte                    `json:"harness_options_json,omitempty"`
	Sandbox             sandboxspec.SandboxConfig `json:"sandbox"`
	ExecRoot            string                    `json:"exec_root,omitempty"`
	HostOS              string                    `json:"host_os,omitempty"`
	BundleDir           string                    `json:"bundle_dir,omitempty"`
	ImportsDir          string                    `json:"imports_dir,omitempty"`
	ArtifactsDir        string                    `json:"artifacts_dir,omitempty"`
	HostWorkspaceDir    string                    `json:"host_workspace_dir,omitempty"`
	HostSessionStoreDir string                    `json:"host_session_store_dir,omitempty"`
	WorkingDirectory    string                    `json:"working_directory,omitempty"`
	HarnessDir          string                    `json:"harness_dir,omitempty"`
	Harness             harnessspec.HarnessConfig `json:"harness"`
	Platform            harnessinstaller.Platform `json:"platform"`
}

func sessionRegistrationFor(record LiveSessionRecord) nibworker.SessionRegistration {
	wire := liveSessionWireRecord{
		Role:                record.Role,
		SessionID:           record.SessionID,
		SupportsSessionFork: record.SupportsSessionFork,
		HarnessName:         record.HarnessName,
		Model:               record.Model,
		Profile:             record.Profile,
		ReasoningEffort:     record.ReasoningEffort,
		HarnessEnv:          record.HarnessEnv,
		HarnessOptionsJSON:  record.HarnessOptionsJSON,
		Sandbox:             record.Sandbox,
		ExecRoot:            record.ExecRoot,
		HostOS:              record.HostOS,
		BundleDir:           record.BundleDir,
		ImportsDir:          record.ImportsDir,
		ArtifactsDir:        record.ArtifactsDir,
		HostWorkspaceDir:    record.HostWorkspaceDir,
		HostSessionStoreDir: record.HostSessionStoreDir,
		WorkingDirectory:    record.WorkingDirectory,
		HarnessDir:          record.HarnessDir,
		Harness:             record.Harness,
		Platform:            record.Platform,
	}
	payload, err := json.Marshal(wire)
	if err != nil {
		payload = nil
	}
	return nibworker.SessionRegistration{
		Role:                record.Role,
		SessionID:           record.SessionID,
		SupportsSessionFork: record.SupportsSessionFork,
		HarnessName:         record.HarnessName,
		RecordJSON:          payload,
	}
}

// newWorkWorkspaceProbe builds the Work-phase probe for both the direct WorkerRunner path and the
// sofa.worker.v1 SofaWorkerExecutor bridge, which share buildWorkAttemptSessionConfig.
func newWorkWorkspaceProbe(p workAttemptParams) *GitWorkspaceProbe {
	return NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:           p.WorkspaceDir,
		ArtifactsDir:      p.ArtifactsDir,
		BaseSHA:           p.Req.BaseSHA,
		WritablePaths:     p.Req.Worker.WritablePaths,
		ForbiddenPrefixes: p.ForbiddenPrefixes,
	})
}

// newQCWorkspaceProbe builds the read-only QC probe used for same-snapshot dedup. QC roles are
// exempt from the read-only call cap, so only equivalent-query suppression applies.
func newQCWorkspaceProbe(req NodeExecutionRequest, p qcRoundParams) *GitWorkspaceProbe {
	return NewGitWorkspaceProbe(GitWorkspaceProbeConfig{
		WorkDir:           p.WorkspaceDir,
		ArtifactsDir:      p.ArtifactsDir,
		BaseSHA:           req.BaseSHA,
		WritablePaths:     req.Worker.WritablePaths,
		ForbiddenPrefixes: forbiddenPrefixesForPhases(sandboxspec.HostRuntime == p.QCSandbox.Runtime),
	})
}
