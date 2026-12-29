package artifact

import (
	"fmt"
	"path"
	"strings"

	"github.com/lonegunmanb/sofa/nib/brand"
)

const (
	// ContainerArtifactsRoot is the in-container root for published worker artifacts.
	ContainerArtifactsRoot = "/.sofa/rw/artifacts" // compat: legacy sofa container root retained for non-nib callers.
	// ContainerImportsRoot is the in-container root for staged import_artifact trees.
	ContainerImportsRoot = "/.sofa/ro/imports" // compat: legacy sofa container root retained for non-nib callers.
	// HostArtifactsRoot is the workspace-relative root for published worker artifacts.
	HostArtifactsRoot = ".sofa/artifacts" // compat: legacy sofa workspace-relative root retained for non-nib callers.
	// HostImportsRoot is the workspace-relative root for staged import_artifact trees.
	HostImportsRoot = ".sofa/imports" // compat: legacy sofa workspace-relative root retained for non-nib callers.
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

// canonicalContainerRoot returns the cleaned absolute container root for cfg, using the
// neutral nib default when the configuration is zero.
func canonicalContainerRoot(cfg brand.Config) string {
	root := strings.TrimSpace(cfg.WithDefaults().ContainerRootDir)
	if root == "" {
		root = brand.DefaultNib().ContainerRootDir
	}
	if !strings.HasPrefix(root, "/") {
		root = "/" + root
	}
	return path.Clean(root)
}

// ArtifactsRootFor returns the canonical in-container artifacts root for cfg.
func ArtifactsRootFor(cfg brand.Config) string {
	return path.Join(canonicalContainerRoot(cfg), "rw", "artifacts")
}

// ContainerPath returns the artifact path inside a sandbox container.
func (a ArtifactSpec) ContainerPath() string {
	return a.ContainerPathFor(brand.DefaultNib())
}

// ContainerPathFor returns the artifact path inside a sandbox container for cfg.
func (a ArtifactSpec) ContainerPathFor(cfg brand.Config) string {
	return path.Join(ArtifactsRootFor(cfg), a.Path)
}

// HostPath returns the workspace-relative artifact path resolved for host sandboxes.
func (a ArtifactSpec) HostPath() string {
	return a.HostPathFor(brand.DefaultNib())
}

// HostPathFor returns the workspace-relative artifact path resolved for host sandboxes for cfg.
func (a ArtifactSpec) HostPathFor(cfg brand.Config) string {
	root := strings.TrimPrefix(canonicalContainerRoot(cfg), "/")
	return path.Join(root, "artifacts", a.Path)
}

// ArtifactPath resolves the artifact path for the bound sandbox runtime.
func (a ArtifactSpec) ArtifactPath(hostSandbox bool) string {
	return a.ArtifactPathFor(brand.DefaultNib(), hostSandbox)
}

// ArtifactPathFor resolves the artifact path for the bound sandbox runtime under cfg.
func (a ArtifactSpec) ArtifactPathFor(cfg brand.Config, hostSandbox bool) string {
	if hostSandbox {
		return a.HostPathFor(cfg)
	}
	return a.ContainerPathFor(cfg)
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
