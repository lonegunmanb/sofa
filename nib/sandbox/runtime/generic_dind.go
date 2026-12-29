package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa/nib/brand"
)

// GenericDinDSpec describes a DinD sidecar attached to a precreated network.
type GenericDinDSpec struct {
	// Brand controls generated sidecar names and diagnostics. Zero defaults to the engine brand.
	Brand       brand.Config
	SidecarName string
	Backend     ContainerBackend
	NetworkName string
	Image       string
	// TLSTempRoot is a host-private staging root for server-side TLS material. Callers must
	// supply a trusted root outside the full scratch tree; equal to or nested beneath
	// ClientExportHostDir is rejected. Empty defaults to os.TempDir().
	TLSTempRoot string
	// ClientExportHostDir is the canonical host directory exported to the main container. Leading
	// or trailing whitespace is rejected so validation and publication always target one path.
	ClientExportHostDir string
	StartupTimeout      time.Duration
}

// GenericDinDHandle identifies the sidecar and its TLS endpoints and directories.
type GenericDinDHandle struct {
	SidecarName       string
	NetworkName       string
	DockerHost        string
	ClientCertHostDir string
	OuterTLSHostDir   string
	Backend           ContainerBackend
}

// CreateSandboxNetwork creates a network owned by the sandbox caller.
func (e *PodmanEngine) CreateSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error {
	if err := validateGenericSandboxBackend(backend); err != nil {
		return err
	}
	return e.createNetwork(ctx, backend.CLIBin, name)
}

// RemoveSandboxNetwork removes the caller's sandbox network.
func (e *PodmanEngine) RemoveSandboxNetwork(ctx context.Context, backend ContainerBackend, name string) error {
	if err := validateGenericSandboxBackend(backend); err != nil {
		return err
	}
	return e.removeNetwork(ctx, backend.CLIBin, name)
}

// StartSandboxDinDSidecar starts a TLS sidecar on an existing sandbox network.
func (e *PodmanEngine) StartSandboxDinDSidecar(ctx context.Context, spec GenericDinDSpec) (GenericDinDHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := e.effectiveBrand(spec.Brand)
	if strings.TrimSpace(spec.SidecarName) == "" {
		spec.SidecarName = cfg.AppName + "-dind-" + uuid.NewString()[:12]
	}
	normalized, err := normalizeGenericDinDSpec(spec)
	if err != nil {
		return GenericDinDHandle{}, err
	}
	attempt, err := e.reserveGenericDinDAttempt(normalized.SidecarName, normalized.Backend, sidecarResources{})
	if err != nil {
		return GenericDinDHandle{}, err
	}
	bundle, err := PrepareSidecarTLSBundle(normalized.TLSTempRoot)
	if err != nil {
		e.releaseGenericDinDAttempt(attempt)
		return GenericDinDHandle{}, err
	}
	if !e.attachGenericDinDTLSDir(&attempt, bundle.OuterHostDir) {
		_ = os.RemoveAll(bundle.OuterHostDir)
		e.releaseGenericDinDAttempt(attempt)
		return GenericDinDHandle{}, errors.New("DinD sidecar start was fenced before launch")
	}
	runArgs, err := buildGenericDinDSidecarRunArgs(normalized, bundle, cfg)
	if err != nil {
		e.abortGenericDinDStart(attempt, bundle.OuterHostDir)
		return GenericDinDHandle{}, err
	}
	if err := e.startGenericDinDSidecar(ctx, normalized, attempt, runArgs); err != nil {
		return GenericDinDHandle{}, err
	}
	sidecarIP, err := e.awaitGenericDinDSidecar(ctx, normalized.Backend, normalized.SidecarName, bundle, normalized.StartupTimeout)
	if err != nil {
		return GenericDinDHandle{}, e.rollbackGenericDinDSidecar(attempt, err)
	}
	if err := exportGenericDinDClientCerts(normalized.ClientExportHostDir, bundle); err != nil {
		return GenericDinDHandle{}, e.rollbackGenericDinDSidecar(attempt, err)
	}
	if !e.ownsGenericDinDAttempt(attempt) {
		return GenericDinDHandle{}, e.fencedGenericDinDStartError(attempt)
	}
	return GenericDinDHandle{
		SidecarName:       normalized.SidecarName,
		NetworkName:       normalized.NetworkName,
		DockerHost:        "tcp://" + net.JoinHostPort(sidecarIP, strconv.Itoa(ContainerNestingTCPPort)),
		ClientCertHostDir: normalized.ClientExportHostDir,
		OuterTLSHostDir:   bundle.OuterHostDir,
		Backend:           normalized.Backend,
	}, nil
}

// StopSandboxDinDSidecar removes the sidecar but leaves its network to the caller.
func (e *PodmanEngine) StopSandboxDinDSidecar(ctx context.Context, handle GenericDinDHandle) error {
	if ctx == nil {
		ctx = context.Background()
	}
	name := strings.TrimSpace(handle.SidecarName)
	_, hasContainer := e.lookupContainerBackend(name)
	_, hasSidecar := e.lookupSidecar(name)
	var err error
	switch {
	case name == "":
	case hasContainer || hasSidecar:
		err = e.RemoveContainer(ctx, name)
	case strings.TrimSpace(handle.Backend.CLIBin) != "":
		err = e.removeContainerWithBin(ctx, handle.Backend, name)
	default:
		err = e.RemoveContainer(ctx, name)
	}
	if _, recorded := e.lookupSidecar(name); !recorded {
		if dir := strings.TrimSpace(handle.OuterTLSHostDir); dir != "" {
			if rmErr := os.RemoveAll(dir); rmErr != nil {
				err = errors.Join(err, fmt.Errorf("remove DinD sidecar TLS bundle %q: %w", dir, rmErr))
			}
		}
	}
	return err
}

const (
	defaultGenericDinDImage          = "docker:27-dind"
	defaultGenericDinDStartupTimeout = 30 * time.Second
)

func validateGenericSandboxBackend(backend ContainerBackend) error {
	if strings.TrimSpace(backend.CLIBin) == "" {
		return errors.New("sandbox backend CLI is required")
	}
	return nil
}

func normalizeGenericDinDSpec(spec GenericDinDSpec) (GenericDinDSpec, error) {
	if err := validateGenericSandboxBackend(spec.Backend); err != nil {
		return GenericDinDSpec{}, err
	}
	if err := validateGenericName(spec.NetworkName, "network"); err != nil {
		return GenericDinDSpec{}, err
	}
	sidecarName := strings.TrimSpace(spec.SidecarName)
	if sidecarName == "" {
		sidecarName = "nib-dind-" + uuid.NewString()[:12]
	} else if err := validateGenericName(sidecarName, "sidecar"); err != nil {
		return GenericDinDSpec{}, err
	}
	image := strings.TrimSpace(spec.Image)
	if image == "" {
		image = defaultGenericDinDImage
	}
	image, err := validateNestingImage(image)
	if err != nil {
		return GenericDinDSpec{}, err
	}
	exportDir, err := canonicalGenericClientExportDir(spec.ClientExportHostDir)
	if err != nil {
		return GenericDinDSpec{}, err
	}
	tlsRootRaw := spec.TLSTempRoot
	if strings.TrimSpace(tlsRootRaw) == "" {
		tlsRootRaw = os.TempDir()
	}
	tlsRoot, err := filepath.Abs(filepath.Clean(tlsRootRaw))
	if err != nil {
		return GenericDinDSpec{}, fmt.Errorf("resolve DinD TLS temp root %q: %w", spec.TLSTempRoot, err)
	}
	if err := validateGenericDinDTLSRootSeparation(tlsRoot, exportDir); err != nil {
		return GenericDinDSpec{}, err
	}
	timeout := spec.StartupTimeout
	if timeout <= 0 {
		timeout = defaultGenericDinDStartupTimeout
	}
	spec.NetworkName = strings.TrimSpace(spec.NetworkName)
	spec.SidecarName = sidecarName
	spec.Image = image
	spec.TLSTempRoot = tlsRoot
	spec.ClientExportHostDir = exportDir
	spec.StartupTimeout = timeout
	return spec, nil
}

func validateGenericDinDTLSRootSeparation(tlsRoot, exportDir string) error {
	tlsCanonical, err := canonicalGenericPath(tlsRoot)
	if err != nil {
		return fmt.Errorf("resolve DinD TLS temp root %q: %w", tlsRoot, err)
	}
	exportCanonical, err := canonicalGenericPath(exportDir)
	if err != nil {
		return fmt.Errorf("resolve DinD client export directory %q: %w", exportDir, err)
	}
	if sameGenericPath(tlsCanonical, exportCanonical) || isGenericPathWithin(exportCanonical, tlsCanonical) {
		return fmt.Errorf("DinD TLS temp root %q must not equal or be nested beneath client export directory %q", tlsRoot, exportDir)
	}
	return nil
}

func canonicalGenericClientExportDir(raw string) (string, error) {
	if err := validateGenericClientExportDir(raw); err != nil {
		return "", err
	}
	abs, err := filepath.Abs(filepath.Clean(raw))
	if err != nil {
		return "", fmt.Errorf("resolve DinD client export directory %q: %w", raw, err)
	}
	return abs, nil
}

func validateGenericClientExportDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("DinD client export directory is required")
	}
	if strings.ContainsRune(dir, 0) {
		return fmt.Errorf("DinD client export directory %q must not contain NUL", dir)
	}
	cleaned := filepath.Clean(dir)
	if strings.TrimSpace(cleaned) != cleaned {
		return fmt.Errorf("DinD client export directory %q must not have leading or trailing whitespace", dir)
	}
	info, err := os.Lstat(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect DinD client export directory %q: %w", cleaned, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("DinD client export directory %q must not be a symlink", cleaned)
	}
	if target, linkErr := os.Readlink(cleaned); linkErr == nil && target != "" {
		return fmt.Errorf("DinD client export directory %q must not be a symlink or junction", cleaned)
	}
	if !info.IsDir() {
		return fmt.Errorf("DinD client export path %q must be a directory", cleaned)
	}
	return rejectGenericFinalDirLink(cleaned)
}

func rejectGenericFinalDirLink(cleaned string) error {
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return fmt.Errorf("resolve DinD client export directory %q: %w", cleaned, err)
	}
	parentResolved, err := filepath.EvalSymlinks(filepath.Dir(cleaned))
	if err != nil {
		return fmt.Errorf("resolve DinD client export directory parent %q: %w", filepath.Dir(cleaned), err)
	}
	expected := filepath.Join(parentResolved, filepath.Base(cleaned))
	if !sameGenericPath(resolved, expected) {
		return fmt.Errorf("DinD client export directory %q must not be a symlink or junction", cleaned)
	}
	return nil
}

func canonicalGenericPath(raw string) (string, error) {
	abs, err := filepath.Abs(filepath.Clean(raw))
	if err != nil {
		return "", err
	}
	return resolveGenericPathLinks(abs, 0)
}

func resolveGenericPathLinks(path string, depth int) (string, error) {
	if depth > 40 {
		return "", errors.New("too many links in DinD TLS path")
	}
	current := path
	var suffix []string
	for {
		_, statErr := os.Lstat(current)
		if statErr == nil {
			break
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return "", statErr
		}
		parent := filepath.Dir(current)
		if parent == current {
			return path, nil
		}
		suffix = append([]string{filepath.Base(current)}, suffix...)
		current = parent
	}
	resolved, err := resolveExistingGenericPath(current, depth)
	if err != nil {
		return "", err
	}
	return filepath.Clean(filepath.Join(append([]string{resolved}, suffix...)...)), nil
}

func resolveExistingGenericPath(path string, depth int) (string, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil && !sameGenericPath(resolved, path) {
		return filepath.Clean(resolved), nil
	}
	if target, err := os.Readlink(path); err == nil && target != "" {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		return resolveGenericPathLinks(target, depth+1)
	}
	parent := filepath.Dir(path)
	if parent == path {
		return filepath.Clean(path), nil
	}
	parentResolved, err := resolveExistingGenericPath(parent, depth)
	if err != nil {
		return "", err
	}
	return filepath.Join(parentResolved, filepath.Base(path)), nil
}

func sameGenericPath(left, right string) bool {
	left = filepath.Clean(left)
	right = filepath.Clean(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func isGenericPathWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func buildGenericDinDSidecarRunArgs(spec GenericDinDSpec, bundle *SidecarTLSBundle, cfg brand.Config) ([]string, error) {
	if bundle == nil || strings.TrimSpace(bundle.ServerHostDir) == "" {
		return nil, errors.New("DinD sidecar TLS server directory is required")
	}
	serverTarget := NestingTLSServerDir(DefaultContainerRoot)
	waitTicks := int(spec.StartupTimeout / (50 * time.Millisecond))
	script := buildIsolatedSidecarScriptFor(cfg, false, false, waitTicks)
	args := []string{"run", "-d"}
	if spec.Backend.OCIRuntime != "" {
		args = append(args, "--runtime", spec.Backend.OCIRuntime)
	}
	if isGenericDinDKataBackend(spec.Backend) {
		args = append(args, "--cap-add", "all", "--security-opt", "seccomp=unconfined", "--tmpfs", "/var/lib/docker:exec")
	} else {
		args = append(args, "--privileged", "--tmpfs", "/var/lib/docker:exec")
	}
	if spec.Backend.DisablePodmanHTTPProxy {
		args = append(args, "--http-proxy=false")
	}
	args = append(args, "--name", spec.SidecarName, "--network", spec.NetworkName)
	args = append(args, "-e", sidecarTLSServerDirEnv+"="+serverTarget)
	args = appendBindMountArg(args, BindMount{Source: bundle.ServerHostDir, Target: serverTarget, ReadOnly: true})
	args = append(args, "--entrypoint", "/bin/sh", spec.Image, "-c", script)
	return args, nil
}

func isGenericDinDKataBackend(backend ContainerBackend) bool {
	return backend.IsolatedKernel ||
		strings.EqualFold(strings.TrimSpace(backend.SandboxRuntime), "katacontainer") ||
		backend.OCIRuntime == KataOCIRuntime
}

type genericSidecarAttempt struct {
	container  containerAttempt
	res        sidecarResources
	sidecarSeq uint64
}

func (e *PodmanEngine) reserveGenericDinDAttempt(name string, backend ContainerBackend, res sidecarResources) (genericSidecarAttempt, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return genericSidecarAttempt{}, errors.New("sidecar name is required")
	}
	if e == nil {
		return genericSidecarAttempt{}, errors.New("podman engine is nil")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	container, err := e.reserveContainerLocked(name, backend)
	if err != nil {
		return genericSidecarAttempt{}, err
	}
	if e.sidecars == nil {
		e.sidecars = map[string]sidecarResources{}
	}
	if e.sidecarSeq == nil {
		e.sidecarSeq = map[string]uint64{}
	}
	e.nextSidecarSeq++
	seq := e.nextSidecarSeq
	e.sidecars[name] = res
	e.sidecarSeq[name] = seq
	return genericSidecarAttempt{container: container, res: res, sidecarSeq: seq}, nil
}

func (e *PodmanEngine) attachGenericDinDTLSDir(attempt *genericSidecarAttempt, dir string) bool {
	if e == nil || attempt == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if seq, ok := e.sidecarSeq[attempt.container.name]; !ok || seq != attempt.sidecarSeq {
		return false
	}
	attempt.res.tlsOuterDir = dir
	e.sidecars[attempt.container.name] = attempt.res
	return true
}

func (e *PodmanEngine) ownsGenericDinDAttempt(attempt genericSidecarAttempt) bool {
	if e == nil || attempt.container.name == "" || attempt.container.seq == 0 || attempt.sidecarSeq == 0 {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	cSeq, cOK := e.containerSeq[attempt.container.name]
	sSeq, sOK := e.sidecarSeq[attempt.container.name]
	return cOK && sOK && cSeq == attempt.container.seq && sSeq == attempt.sidecarSeq
}

func (e *PodmanEngine) releaseGenericDinDAttempt(attempt genericSidecarAttempt) {
	e.releaseContainerAttempt(attempt.container)
	if e == nil || attempt.container.name == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if seq, ok := e.sidecarSeq[attempt.container.name]; ok && seq == attempt.sidecarSeq {
		delete(e.sidecars, attempt.container.name)
		delete(e.sidecarSeq, attempt.container.name)
	}
}

func (e *PodmanEngine) abortGenericDinDStart(attempt genericSidecarAttempt, bundleDir string) {
	e.releaseGenericDinDAttempt(attempt)
	if dir := strings.TrimSpace(bundleDir); dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func (e *PodmanEngine) startGenericDinDSidecar(ctx context.Context, spec GenericDinDSpec, attempt genericSidecarAttempt, args []string) error {
	_, stderr, _, err := e.cmdRunner().Run(ctx, spec.Backend.CLIBin, args, nil)
	if err != nil {
		if isGenericNameConflict(stderr, err) {
			e.abortGenericDinDStart(attempt, attempt.res.tlsOuterDir)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("start DinD sidecar %q: %w (%s)", spec.SidecarName, err, strings.TrimSpace(stderr))
		}
		baseErr := fmt.Errorf("start DinD sidecar %q: %w (%s)", spec.SidecarName, err, strings.TrimSpace(stderr))
		if ctxErr := ctx.Err(); ctxErr != nil {
			baseErr = ctxErr
		}
		if cleanupErr := e.cleanupGenericDinDAttempt(attempt); cleanupErr != nil {
			return errors.Join(baseErr, fmt.Errorf("reconcile DinD sidecar %q: %w", spec.SidecarName, cleanupErr))
		}
		return baseErr
	}
	if !e.ownsGenericDinDAttempt(attempt) {
		return e.fencedGenericDinDStartError(attempt)
	}
	return nil
}

func (e *PodmanEngine) cleanupGenericDinDAttempt(attempt genericSidecarAttempt) error {
	if e == nil || attempt.container.name == "" {
		return nil
	}
	cleanupCtx, cancel := e.cleanupContext()
	defer cancel()
	if err := e.restoreGenericDinDAttempt(attempt); err != nil {
		return err
	}
	return e.RemoveContainer(cleanupCtx, attempt.container.name)
}

func (e *PodmanEngine) restoreGenericDinDAttempt(attempt genericSidecarAttempt) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	name := attempt.container.name
	if cSeq, ok := e.containerSeq[name]; ok {
		if cSeq != attempt.container.seq {
			return fmt.Errorf("container %q was taken over by a newer attempt", name)
		}
	} else {
		if _, exists := e.containers[name]; exists {
			return fmt.Errorf("container %q was taken over by a newer attempt", name)
		}
		if _, exists := globalContainerBackends.Load(name); exists {
			return fmt.Errorf("container %q was taken over by a newer attempt", name)
		}
	}
	if sSeq, ok := e.sidecarSeq[name]; ok {
		if sSeq != attempt.sidecarSeq {
			return fmt.Errorf("sidecar %q was taken over by a newer attempt", name)
		}
	} else if _, exists := e.sidecars[name]; exists {
		return fmt.Errorf("sidecar %q was taken over by a newer attempt", name)
	}
	if _, ok := e.containerSeq[name]; !ok {
		if e.containers == nil {
			e.containers = map[string]ContainerBackend{}
		}
		if e.containerSeq == nil {
			e.containerSeq = map[string]uint64{}
		}
		e.containers[name] = attempt.container.backend
		e.containerSeq[name] = attempt.container.seq
		globalContainerBackends.Store(name, attempt.container.backend)
	}
	if _, ok := e.sidecarSeq[name]; !ok {
		if e.sidecars == nil {
			e.sidecars = map[string]sidecarResources{}
		}
		if e.sidecarSeq == nil {
			e.sidecarSeq = map[string]uint64{}
		}
		e.sidecars[name] = attempt.res
		e.sidecarSeq[name] = attempt.sidecarSeq
	}
	return nil
}

func (e *PodmanEngine) fencedGenericDinDStartError(attempt genericSidecarAttempt) error {
	cause := fmt.Errorf("start DinD sidecar %q: start was fenced by emergency cleanup", attempt.container.name)
	if cleanupErr := e.cleanupGenericDinDAttempt(attempt); cleanupErr != nil {
		return errors.Join(cause, fmt.Errorf("clean up fenced DinD sidecar %q: %w", attempt.container.name, cleanupErr))
	}
	return cause
}

func (e *PodmanEngine) awaitGenericDinDSidecar(ctx context.Context, backend ContainerBackend, sidecarName string, bundle *SidecarTLSBundle, timeout time.Duration) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	inspectArgs := []string{"inspect", "--format", isolatedSidecarIPFormat, sidecarName}
	sidecarIP, err := e.pollIsolatedSidecar(ctx, probeCtx, sidecarName, "did not publish a bridge address",
		func(pc context.Context) (string, bool, string) {
			stdout, stderr, _, inspectErr := e.cmdRunner().Run(pc, backend.CLIBin, inspectArgs, nil)
			if inspectErr != nil {
				return "", false, strings.TrimSpace(stderr)
			}
			ip, ok := parseIsolatedSidecarIP(stdout)
			return ip, ok, ""
		})
	if err != nil {
		return "", err
	}
	if err := bundle.ActivateServerCert(sidecarIP); err != nil {
		return "", err
	}
	probeArgs := isolatedSidecarProbeArgs(sidecarName, DefaultContainerRoot)
	if _, err := e.pollIsolatedSidecar(ctx, probeCtx, sidecarName, "did not become ready",
		func(pc context.Context) (string, bool, string) {
			_, stderr, exitCode, probeErr := e.cmdRunner().Run(pc, backend.CLIBin, probeArgs, nil)
			if probeErr == nil && exitCode == 0 {
				return "", true, ""
			}
			return "", false, strings.TrimSpace(stderr)
		}); err != nil {
		return "", err
	}
	return sidecarIP, nil
}

func exportGenericDinDClientCerts(destDir string, bundle *SidecarTLSBundle) error {
	if err := validateGenericClientExportDir(destDir); err != nil {
		return err
	}
	if err := bundle.StageClientCerts(destDir); err != nil {
		return fmt.Errorf("export DinD client certificates to %q: %w", destDir, err)
	}
	return nil
}

func (e *PodmanEngine) rollbackGenericDinDSidecar(attempt genericSidecarAttempt, cause error) error {
	if cleanupErr := e.cleanupGenericDinDAttempt(attempt); cleanupErr != nil {
		return errors.Join(cause, fmt.Errorf("roll back DinD sidecar %q: %w", attempt.container.name, cleanupErr))
	}
	return cause
}
