package artifact

import (
	"fmt"
	"path"
	"strings"

	"github.com/zclconf/go-cty/cty"
)

const (
	// ContainerArtifactsRoot is the in-container root for published worker artifacts.
	ContainerArtifactsRoot = "/.sofa/artifacts"
	// ContainerImportsRoot is the in-container root for staged import_artifact trees.
	ContainerImportsRoot = "/.sofa/imports"
	// HostArtifactsRoot is the workspace-relative root for published worker artifacts.
	HostArtifactsRoot = ".sofa/artifacts"
	// HostImportsRoot is the workspace-relative root for staged import_artifact trees.
	HostImportsRoot = ".sofa/imports"
)

// ArtifactSpec is the portable, domain-agnostic declaration of one worker artifact.
type ArtifactSpec struct {
	Name        string
	Type        string
	Path        string
	Description string
	Required    bool
	NonEmpty    bool
}

// Artifact is the historical name of ArtifactSpec kept as a real type alias.
type Artifact = ArtifactSpec

// ContainerPath returns the artifact path inside a sandbox container.
func (a ArtifactSpec) ContainerPath() string {
	return path.Join(ContainerArtifactsRoot, a.Path)
}

// HostPath returns the workspace-relative artifact path resolved for host sandboxes.
func (a ArtifactSpec) HostPath() string {
	return path.Join(HostArtifactsRoot, a.Path)
}

// ArtifactPath resolves the artifact path for the bound sandbox runtime.
func (a ArtifactSpec) ArtifactPath(hostSandbox bool) string {
	if hostSandbox {
		return a.HostPath()
	}
	return a.ContainerPath()
}

// ImportSpec is the portable, domain-agnostic declaration of one import_artifact block.
type ImportSpec struct {
	Name    string
	Desc    string
	Path    string
	Sources cty.Value
}

// ImportArtifact is the historical name of ImportSpec kept as a real type alias.
type ImportArtifact = ImportSpec

// ContainerPath returns the import path inside a sandbox container.
func (i ImportSpec) ContainerPath() string {
	return path.Join(ContainerImportsRoot, effectiveImportRelPath(i))
}

// HostPath returns the workspace-relative import path resolved for host sandboxes.
func (i ImportSpec) HostPath() string {
	return path.Join(HostImportsRoot, effectiveImportRelPath(i))
}

// ImportPath resolves the import path for the bound sandbox runtime.
func (i ImportSpec) ImportPath(hostSandbox bool) string {
	if hostSandbox {
		return i.HostPath()
	}
	return i.ContainerPath()
}

// EffectiveImportRelPath returns the cleaned container-relative sub-path for an ImportSpec.
func EffectiveImportRelPath(imported ImportSpec) string {
	return effectiveImportRelPath(imported)
}

func effectiveImportRelPath(imported ImportSpec) string {
	if imported.Path != "" {
		return path.Clean(imported.Path)
	}
	return imported.Name
}

// ValidateSafeLabel verifies that a block label is non-empty and, when requested, free of path
// separators that could escape an artifact or import root.
func ValidateSafeLabel(label, scope string, forbidPathTokens bool) error {
	if strings.TrimSpace(label) == "" {
		return fmt.Errorf("%s name must not be empty", scope)
	}
	if forbidPathTokens {
		if label == "." || label == ".." || strings.ContainsAny(label, `/\`) {
			return fmt.Errorf("%s name %q must not contain path separators or '.'/'..'", scope, label)
		}
	}
	return nil
}
