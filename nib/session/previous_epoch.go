package session

import (
	"regexp"
	"strings"
)

const (
	// ToolSofaPreviousChangedFiles lists the files changed between the previous baseline's source
	// base and final commit.
	ToolSofaPreviousChangedFiles = "sofa_previous_changed_files"
	// ToolSofaPreviousFile reads one file exactly as it existed in the previous final commit.
	ToolSofaPreviousFile = "sofa_previous_file"
	// ToolSofaPreviousDiff returns the unified diff between the previous source base and final commit.
	ToolSofaPreviousDiff = "sofa_previous_diff"
	// ToolSofaPreviousArtifact lists or reads the previous attempt's staged artifacts.
	ToolSofaPreviousArtifact = "sofa_previous_artifact"
)

// commitSHALowerPattern mirrors the frozen Git commit-SHA shape (40-hex SHA-1 or 64-hex SHA-256)
// without importing a concrete git implementation into the substrate.
var commitSHALowerPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func isValidCommitSHA(sha string) bool {
	return commitSHALowerPattern.MatchString(sha)
}

// PreviousEpochReference is the host-side, read-only view of the baseline a rework replaced.
// WorkspaceDir is a full Git checkout of SourceFinalSHA and ArtifactsDir is the restored staging
// tree. Nothing in this descriptor is ever resumed as the active workspace.
//
// The descriptor is a pure DTO: the concrete Git and filesystem inspection lives on the sofa host
// side so the substrate never has to run a Git executable.
type PreviousEpochReference struct {
	Seq uint64 `json:"seq"`
	// SourceBranch is the superseded epoch's checkpoint branch. It is where the deterministic
	// migration fetches SourceFinalSHA from on a fresh machine.
	SourceBranch   string `json:"source_branch,omitempty"`
	SourceBaseSHA  string `json:"source_base_sha"`
	SourceFinalSHA string `json:"source_final_sha"`
	WorkspaceDir   string `json:"workspace_dir"`
	ArtifactsDir   string `json:"artifacts_dir"`
	HasArtifacts   bool   `json:"has_artifacts"`
}

// Valid reports whether the reference can serve read-only queries.
func (r *PreviousEpochReference) Valid() bool {
	return r != nil &&
		isValidCommitSHA(r.SourceBaseSHA) &&
		isValidCommitSHA(r.SourceFinalSHA) &&
		strings.TrimSpace(r.WorkspaceDir) != ""
}
