// Package tlcrunner preserves the legacy internal import path as thin type and
// constant aliases to nib/tlcrunner. New code should import
// github.com/lonegunmanb/sofa/nib/tlcrunner directly.
package tlcrunner

import nib "github.com/lonegunmanb/sofa/nib/tlcrunner"

const (
	JarRelPath       = nib.JarRelPath
	JarMountPath     = nib.JarMountPath
	GeneratedRelDir  = nib.GeneratedRelDir
	LockRelPath      = nib.LockRelPath
	DefaultImage     = nib.DefaultImage
	DefaultMaxHeap   = nib.DefaultMaxHeap
	DefaultWorkers   = nib.DefaultWorkers
	WorkDirMountPath = nib.WorkDirMountPath
	MetaDirMountPath = nib.MetaDirMountPath
	RuntimeEnv       = nib.RuntimeEnv
	MaxHeapEnv       = nib.MaxHeapEnv
	WorkersEnv       = nib.WorkersEnv
	SkipMessage      = nib.SkipMessage
)

// Type aliases keep every former internal type, method set, and interface
// identity identical to its nib/tlcrunner owner.
type (
	CommandRunner    = nib.CommandRunner
	OSRunner         = nib.OSRunner
	ContainerRuntime = nib.ContainerRuntime
	Runner           = nib.Runner
	Result           = nib.Result
	ModelArtifact    = nib.ModelArtifact
	LockModel        = nib.LockModel
	Lock             = nib.Lock
	Decision         = nib.Decision
	SelectOptions    = nib.SelectOptions
	Verifier         = nib.Verifier
	SmartRunner      = nib.SmartRunner
	Report           = nib.Report
)

// FindRepoRoot walks up from the working directory to the owning go.mod.
func FindRepoRoot() (string, error) { return nib.FindRepoRoot() }

// FindRepoRootFrom walks up from start (or the working directory) to go.mod.
func FindRepoRootFrom(start string) (string, error) { return nib.FindRepoRootFrom(start) }

// DetectRuntime picks podman, docker, or direct host java, honoring RuntimeEnv.
func DetectRuntime(look func(string) (string, error)) (ContainerRuntime, error) {
	return nib.DetectRuntime(look)
}

// FileSHA256 returns the plain hex SHA-256 of a file's bytes.
func FileSHA256(path string) (string, error) { return nib.FileSHA256(path) }

// ResolveJarPath returns the repo-local tools/tla/tla2tools.jar if present, or
// an existing pre-baked jar referenced by TLA2TOOLS_JAR.
func ResolveJarPath(repoRoot string) string { return nib.ResolveJarPath(repoRoot) }
