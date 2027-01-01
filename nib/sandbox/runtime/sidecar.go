package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lonegunmanb/sofa/nib/brand"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

const (
	nestedEnginePodman = "podman"
	nestedEngineDocker = "docker"

	// nestingStoragePodmanPath is the inner podman image store mount point.
	nestingStoragePodmanPath = "/var/lib/containers"
	// nestingStorageDockerPath is the inner rootless docker image store mount point.
	nestingStorageDockerPath = "/home/rootless/.local/share/docker"

	// nestingProbeInterval is the sidecar readiness poll interval.
	nestingProbeInterval = 250 * time.Millisecond

	// nestingCleanupTimeout bounds reverse cleanup after a failed start.
	nestingCleanupTimeout = 15 * time.Second

	registryMirrorConfPath = "/etc/containers/registries.conf.d/99-sofa-mirror.conf"

	containerNestingSocketURL = ContainerNestingSocketURI

	sidecarHomeEnv         = "NIB_SIDECAR_HOME"
	sidecarXDGRuntimeEnv   = "NIB_SIDECAR_XDG_RUNTIME_DIR"
	sidecarTLSServerDirEnv = "NIB_SIDECAR_TLS_SERVER_DIR"
	sidecarBackingDirEnv   = "NIB_SIDECAR_BACKING_DIR"
)

// registryMirrorTOMLFormat renders a podman mirror without transport security options.
const registryMirrorTOMLFormat = `[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "%s"
`

// registryMirrorTOMLInsecureFormat renders a mirror reached over plain HTTP.
const registryMirrorTOMLInsecureFormat = `[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "%s"
insecure = true
`

// nestingNamePattern guards every runtime identifier passed to the container CLI.
var nestingNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// registryLocationPattern guards the host[:port][/namespace] registry location rendered into
// registries.conf. It deliberately excludes every shell metacharacter.
var registryLocationPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*(:[0-9]{1,5})?(/[A-Za-z0-9._-]+)*$`)

// ParseRegistryMirror translates a validated mirror URL into the registry location accepted by the
// nested engine (host[:port][/namespace]) and reports whether plain HTTP requires the insecure
// option. Every unsupported URL component is rejected instead of being silently dropped.
func ParseRegistryMirror(raw string) (location string, insecure bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, nil
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", false, fmt.Errorf("container nesting registry_mirror %q must not contain whitespace", raw)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", false, fmt.Errorf("container nesting registry_mirror %q is not a valid URL: %w", raw, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", false, fmt.Errorf("container nesting registry_mirror %q must use http or https", raw)
	}
	if parsed.Host == "" {
		return "", false, fmt.Errorf("container nesting registry_mirror %q must include a host", raw)
	}
	if parsed.User != nil {
		return "", false, fmt.Errorf("container nesting registry_mirror %q must not embed credentials", raw)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.RawPath != "" {
		return "", false, fmt.Errorf("container nesting registry_mirror %q must not contain a query, fragment, or escaped path", raw)
	}
	location = parsed.Host + strings.TrimSuffix(parsed.Path, "/")
	if !registryLocationPattern.MatchString(location) {
		return "", false, fmt.Errorf("container nesting registry_mirror %q renders an unsupported registry location %q", raw, location)
	}
	return location, parsed.Scheme == "http", nil
}

// BuildRegistryMirrorTOML renders the podman registries.conf.d mirror TOML for mirror. The mirror
// is translated into a registry location because the nested engine rejects URI schemes there.
func BuildRegistryMirrorTOML(mirror string) (string, error) {
	location, insecure, err := ParseRegistryMirror(mirror)
	if err != nil {
		return "", err
	}
	if location == "" {
		return "", nil
	}
	if insecure {
		return fmt.Sprintf(registryMirrorTOMLInsecureFormat, location), nil
	}
	return fmt.Sprintf(registryMirrorTOMLFormat, location), nil
}

// nestingSuffix derives a stable short identifier from a primary container name.
func nestingSuffix(mainContainerName string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(mainContainerName)))
	return hex.EncodeToString(sum[:])[:12]
}

// nestingSidecarNameFor returns the brand-prefixed sidecar container name paired with
// mainContainerName.
func nestingSidecarNameFor(cfg brand.Config, mainContainerName string) string {
	return cfg.WithDefaults().AppName + "-sc-" + nestingSuffix(mainContainerName)
}

// nestingVolumeNamesFor returns the brand-prefixed socket and temporary volume names paired with a
// container.
func nestingVolumeNamesFor(cfg brand.Config, mainContainerName string) (sockVol string, tmpVol string) {
	appName := cfg.WithDefaults().AppName
	suffix := nestingSuffix(mainContainerName)
	return appName + "-sock-" + suffix, appName + "-tmp-" + suffix
}

func validateNestingName(name, kind string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", fmt.Errorf("%s name is required", kind)
	}
	if !nestingNamePattern.MatchString(trimmed) {
		return "", fmt.Errorf("%s name %q must match %s", kind, trimmed, nestingNamePattern.String())
	}
	return trimmed, nil
}

func validateNestedRuntime(runtimeName string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(runtimeName))
	switch trimmed {
	case nestedEnginePodman, nestedEngineDocker:
		return trimmed, nil
	case "":
		return "", errors.New("container nesting runtime is required")
	default:
		return "", fmt.Errorf("container nesting runtime must be podman or docker (got %q)", runtimeName)
	}
}

func validateNestingImage(image string) (string, error) {
	trimmed := strings.TrimSpace(image)
	if trimmed == "" {
		return "", errors.New("container nesting image is required")
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", fmt.Errorf("container nesting image %q must not contain whitespace", image)
	}
	return trimmed, nil
}

func parseNestingStartupTimeout(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("container nesting startup_timeout is required")
	}
	timeout, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("container nesting startup_timeout %q must be a duration: %w", raw, err)
	}
	if timeout <= 0 {
		return 0, fmt.Errorf("container nesting startup_timeout %q must be a positive duration", raw)
	}
	return timeout, nil
}

// normalizeRegistryMirror validates an optional registry mirror URL and returns its trimmed form.
func normalizeRegistryMirror(raw string) (string, error) {
	if _, _, err := ParseRegistryMirror(raw); err != nil {
		return "", err
	}
	return strings.TrimSpace(raw), nil
}

// validateNestingSpec applies the defensive container-nesting checks used before rendering args.
func validateNestingSpec(nesting *sandboxspec.ContainerNestingSpec) (string, error) {
	if nesting == nil {
		return "", errors.New("container nesting spec is required")
	}
	runtimeName, err := validateNestedRuntime(nesting.Runtime)
	if err != nil {
		return "", err
	}
	if _, err := validateNestingImage(nesting.Image); err != nil {
		return "", err
	}
	if _, err := parseNestingStartupTimeout(nesting.StartupTimeout); err != nil {
		return "", err
	}
	if _, err := normalizeRegistryMirror(nesting.RegistryMirror); err != nil {
		return "", err
	}
	return runtimeName, nil
}

// nestingEnvEntries returns the fixed, non-secret nested-engine client plumbing env entries.
func nestingEnvEntries(nesting *sandboxspec.ContainerNestingSpec) ([]string, error) {
	runtimeName, err := validateNestedRuntime(nesting.Runtime)
	if err != nil {
		return nil, err
	}
	if runtimeName == nestedEngineDocker {
		return []string{"DOCKER_HOST=" + containerNestingSocketURL}, nil
	}
	return []string{
		"CONTAINER_HOST=" + containerNestingSocketURL,
		"DOCKER_HOST=" + containerNestingSocketURL,
		"TESTCONTAINERS_RYUK_DISABLED=true",
	}, nil
}

// nestingStoragePath returns the inner engine image store mount point for runtimeName.
func nestingStoragePath(runtimeName string) string {
	if runtimeName == nestedEngineDocker {
		return nestingStorageDockerPath
	}
	return nestingStoragePodmanPath
}

// buildPodmanSidecarScript renders the sidecar entrypoint script. The rendered TOML only ever
// arrives through the quoted positional argument $1, so no configuration value is interpolated
// into shell source.
func buildPodmanSidecarScript(hasMirror bool) string {
	script := "chmod 0777 " + ContainerNestingSocketDir + " /tmp"
	if hasMirror {
		script += " && mkdir -p " + path.Dir(registryMirrorConfPath) +
			` && printf '%s' "$1" > ` + registryMirrorConfPath
	}
	return script + " && exec podman system service --time=0 " + ContainerNestingSocketURI
}

// buildDockerSidecarScript renders the rootless-docker sidecar entrypoint script. The overridden
// image entrypoint no longer initializes HOME or the rootless runtime directory, so the script
// does it itself before launching a launcher that the image actually provides.
func buildDockerSidecarScript(hasMirror bool) string {
	mirrorFlag := ""
	if hasMirror {
		mirrorFlag = ` --registry-mirror="$1"`
	}
	steps := []string{
		"chmod 0777 " + ContainerNestingSocketDir + " /tmp",
		`export HOME="${` + sidecarHomeEnv + `:?}` + `"`,
		`export XDG_RUNTIME_DIR="${` + sidecarXDGRuntimeEnv + `:?}` + `"`,
		`mkdir -p "$HOME" "$XDG_RUNTIME_DIR"`,
		`chmod 0700 "$XDG_RUNTIME_DIR"`,
		`if command -v dockerd-rootless.sh >/dev/null 2>&1; then exec dockerd-rootless.sh --host=` +
			ContainerNestingSocketURI + mirrorFlag + `; fi`,
		`if command -v dockerd >/dev/null 2>&1; then echo "nib: dockerd-rootless.sh is unavailable; falling back to dockerd (requires privileged nesting)" >&2; exec dockerd --host=` +
			ContainerNestingSocketURI + mirrorFlag + `; fi`,
		`echo "nib: nesting image provides neither dockerd-rootless.sh nor dockerd" >&2`,
		`exit 127`,
	}
	return strings.Join(steps, " && ")
}

// BuildSidecarRunArgs renders the nested container engine sidecar container arguments.
// The sidecar owns the outer network namespace and, when requested, the published plugin port.
func BuildSidecarRunArgs(layout SessionMountLayout, sidecarName, sockVol, tmpVol string) ([]string, error) {
	cfg, err := validateSidecarRunArgs(layout, sidecarName, sockVol, tmpVol)
	if err != nil {
		return nil, err
	}
	if _, err := NormalizeContainerRoot(layout.ContainerRoot); err != nil {
		return nil, err
	}
	homeDir, err := normalizeHomeDir(layout.HomeDir)
	if err != nil {
		return nil, err
	}

	xdgRuntimeDir := nestingXDGRuntimeDir(homeDir)
	args := []string{"run", "-d", "--name", cfg.name, "--network", layout.Sandbox.Network}
	if cfg.outerRuntime == "podman" {
		args = append(args, "--http-proxy=false")
	}
	args = append(args,
		"-e", "HOME="+homeDir,
		"-e", sidecarHomeEnv+"="+homeDir,
		"-e", sidecarXDGRuntimeEnv+"="+xdgRuntimeDir,
		"-e", "TMPDIR=/tmp",
	)
	args = appendSidecarNestingEnvArgs(args, layout)
	args = appendSidecarPortArgs(args, layout)
	args = appendSidecarSecurityArgs(args, cfg.nesting)
	args = appendSidecarResourceArgs(args, cfg.nesting.Resources)
	args = appendBindMountArg(args, BindMount{Source: cfg.sock, Target: ContainerNestingSocketDir})
	args = appendBindMountArg(args, BindMount{Source: cfg.tmp, Target: "/tmp"})
	args, err = appendNestingStorageVolume(args, layout.NestingStorageVolume, nestingStoragePath(cfg.nestedRuntime))
	if err != nil {
		return nil, err
	}
	for _, wm := range cfg.workspaceMounts {
		args = appendBindMountArg(args, wm)
	}

	deviceArgs, err := deviceRunArgs(layout.AllocatedDevices)
	if err != nil {
		return nil, err
	}
	// --device is an allowlist only for a sidecar whose device view is otherwise empty. A
	// privileged sidecar inherits the host device nodes wholesale, so the CDI selectors cannot
	// restrict what the nested engine sees. Reject the unsupported combination instead of
	// advertising an isolation boundary that does not exist (slice 065).
	if cfg.nesting.Privileged && len(deviceArgs) > 0 {
		return nil, fmt.Errorf(
			"container nesting cannot isolate accelerator devices when sandbox.container_nesting.privileged is true: "+
				"a privileged sidecar %q shares the host device namespace, so --device selectors for %d allocated device(s) "+
				"would not constrain the nested engine; set privileged = false or remove the device lease",
			sidecarName, len(deviceArgs)/2)
	}
	args = append(args, deviceArgs...)

	script, payload, err := sidecarEntrypointScript(cfg.nestedRuntime, cfg.mirror)
	if err != nil {
		return nil, err
	}
	args = append(args, "--entrypoint", "/bin/sh", cfg.image, "-euc", script, "sh", payload)
	return args, nil
}

type sidecarRunConfig struct {
	nesting         *sandboxspec.ContainerNestingSpec
	outerRuntime    string
	nestedRuntime   string
	image           string
	mirror          string
	name            string
	sock            string
	tmp             string
	workspaceMounts []BindMount
}

func validateSidecarRunArgs(
	layout SessionMountLayout,
	sidecarName, sockVol, tmpVol string,
) (sidecarRunConfig, error) {
	if err := layout.Sandbox.Validate(); err != nil {
		return sidecarRunConfig{}, err
	}
	outerRuntime := strings.ToLower(strings.TrimSpace(layout.Sandbox.Runtime))
	switch outerRuntime {
	case "podman", "docker", "nerdctl":
	default:
		return sidecarRunConfig{}, fmt.Errorf("container nesting sidecar requires runtime podman, docker, or nerdctl (got %q)", layout.Sandbox.Runtime)
	}

	nesting := layout.Sandbox.ContainerNesting
	nestedRuntime, err := validateNestingSpec(nesting)
	if err != nil {
		return sidecarRunConfig{}, err
	}
	image, err := validateNestingImage(nesting.Image)
	if err != nil {
		return sidecarRunConfig{}, err
	}
	mirror, err := normalizeRegistryMirror(nesting.RegistryMirror)
	if err != nil {
		return sidecarRunConfig{}, err
	}
	name, err := validateNestingName(sidecarName, "sidecar")
	if err != nil {
		return sidecarRunConfig{}, err
	}
	sock, err := validateNestingName(sockVol, "socket volume")
	if err != nil {
		return sidecarRunConfig{}, err
	}
	tmp, err := validateNestingName(tmpVol, "temporary volume")
	if err != nil {
		return sidecarRunConfig{}, err
	}

	workspaceMounts, err := ComputeWorkspaceMountsWithEphemeralForBrand(
		layout.HostWorkspaceDir,
		layout.ReadOnlyWorkspace,
		layout.WritablePaths,
		layout.EphemeralWritablePaths,
		layout.Brand,
	)
	if err != nil {
		return sidecarRunConfig{}, err
	}
	return sidecarRunConfig{
		nesting:         nesting,
		outerRuntime:    outerRuntime,
		nestedRuntime:   nestedRuntime,
		image:           image,
		mirror:          mirror,
		name:            name,
		sock:            sock,
		tmp:             tmp,
		workspaceMounts: workspaceMounts,
	}, nil
}

func appendSidecarPortArgs(args []string, layout SessionMountLayout) []string {
	// The sidecar owns every published plugin port because the primary container shares its netns,
	// and each expert role needs its own loopback port to avoid a listener collision.
	if layout.PublishPluginPort {
		args = append(args, "-p", fmt.Sprintf("127.0.0.1::%d", ContainerPluginPort))
		for _, extraPort := range layout.ExtraPluginPorts {
			args = append(args, "-p", extraPluginPortPublishFlag(extraPort))
		}
	}
	return args
}

func appendSidecarSecurityArgs(args []string, nesting *sandboxspec.ContainerNestingSpec) []string {
	if nesting.Privileged {
		args = append(args, "--privileged")
	} else {
		args = append(args,
			"--security-opt", "seccomp=unconfined",
			"--security-opt", "apparmor=unconfined",
			"--security-opt", "label=disable",
			"--device", "/dev/fuse",
		)
	}
	return args
}

func appendSidecarResourceArgs(args []string, resources *sandboxspec.ResourcesSpec) []string {
	if resources != nil {
		if strings.TrimSpace(resources.CPUs) != "" {
			args = append(args, "--cpus", strings.TrimSpace(resources.CPUs))
		}
		if strings.TrimSpace(resources.Memory) != "" {
			args = append(args, "--memory", strings.TrimSpace(resources.Memory))
		}
	}
	return args
}

func appendNestingStorageVolume(args []string, raw, target string) ([]string, error) {
	// Only an explicitly supplied image-store volume is mounted; host caches are never exposed.
	if store := strings.TrimSpace(raw); store != "" {
		storeVol, err := validateNestingName(store, "nesting storage volume")
		if err != nil {
			return nil, err
		}
		args = appendNamedVolumeArg(args, storeVol, target)
	}
	return args, nil
}

func appendNamedVolumeArg(args []string, name, target string) []string {
	// Docker/Podman treat a non-absolute -v source as a named volume, but the colon-delimited
	// grammar cannot represent a target containing a colon. Keep the legacy form for ordinary
	// roots and switch to the structured volume form only when required.
	if strings.Contains(target, ":") {
		return append(args, "--mount", "type=volume,source="+name+",target="+target)
	}
	return append(args, "-v", name+":"+target+":rw")
}

func sidecarEntrypointScript(nestedRuntime, mirror string) (string, string, error) {
	if nestedRuntime == nestedEngineDocker {
		return buildDockerSidecarScript(mirror != ""), mirror, nil
	}
	payload, err := BuildRegistryMirrorTOML(mirror)
	if err != nil {
		return "", "", err
	}
	return buildPodmanSidecarScript(payload != ""), payload, nil
}

// sidecarProbeArgs renders the readiness probe for a started sidecar.
func sidecarProbeArgs(sidecarName, runtimeName string) []string {
	return []string{
		"exec",
		"-e", "CONTAINER_HOST=" + ContainerNestingSocketURI,
		"-e", "DOCKER_HOST=" + ContainerNestingSocketURI,
		sidecarName, runtimeName, "info",
	}
}

// ---------------------------------------------------------------------------
// Slice 140 — isolated-kernel (Kata dual-MicroVM) engine sidecar
// ---------------------------------------------------------------------------

// nestingNetworkNameFor returns the brand-prefixed dedicated CNI bridge shared by the primary
// MicroVM/Sentry and its engine sidecar.
func nestingNetworkNameFor(cfg brand.Config, mainContainerName string) string {
	return cfg.WithDefaults().AppName + "-net-" + nestingSuffix(mainContainerName)
}

// buildIsolatedSidecarScript renders the entrypoint of the isolated-kernel engine sidecar.
//
// Hard, hardware-verified constraints (Kata 4.4.0):
//   - the sidecar never runs --privileged (a privileged Kata MicroVM crashes the shim in VFIO
//     get_host_path), so the guest kernel is initialised by hand instead;
//   - /var/lib/docker is never backed by a virtiofs mount because overlay2 rejects it with EINVAL.
//     Kata therefore loop-mounts a sparse ext4 image from the backing volume and prefers a tmpfs
//     fallback.
//
// waitTicks is derived from startup_timeout so the mTLS readiness wait tracks configuration
// instead of a hard-coded 15s.
// buildIsolatedSidecarScriptFor renders the entrypoint with brand-controlled startup diagnostics.
func buildIsolatedSidecarScriptFor(cfg brand.Config, hasBackingVol, hasMirror bool, waitTicks int) string {
	if waitTicks < 300 {
		waitTicks = 300
	}
	logPrefix := cfg.WithDefaults().AppName
	waitTLS := fmt.Sprintf(
		`chmod 0777 /tmp && i=0 && while [ ! -s "${%s}/%s" ]; do i=$((i+1)); if [ "$i" -ge %d ]; then echo "%s: timed out waiting for sidecar mTLS bundle" >&2; exit 1; fi; sleep 0.05; done`,
		sidecarTLSServerDirEnv, sidecarTLSReadyFile, waitTicks, logPrefix,
	)
	// A kata guest without --privileged boots with /proc/sys, /sys and /sys/fs/cgroup read-only,
	// and moby#43093 wedges dockerd on a non-empty root cgroup.
	prepKataKernel := `mount -o remount,rw /proc/sys 2>/dev/null || true; ` +
		`mount -o remount,rw /sys 2>/dev/null || true; ` +
		`mount -o remount,rw /sys/fs/cgroup 2>/dev/null || true; ` +
		`if [ -f /sys/fs/cgroup/cgroup.controllers ]; then ` +
		`mkdir -p /sys/fs/cgroup/init && ` +
		`xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs 2>/dev/null || true; ` +
		`sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control 2>/dev/null || true; ` +
		`fi`
	// A non-privileged kata guest has no loop devices at all, so they are re-created before the
	// sparse 64G image is minted. A stale image left behind by a SIGKILL is repaired first.
	prepStorage := `mkdir -p /var/lib/docker && (` +
		`[ -e /dev/loop-control ] || mknod -m 0660 /dev/loop-control c 10 237 2>/dev/null || true; ` +
		`for n in 0 1 2 3 4 5 6 7; do [ -b "/dev/loop$n" ] || mknod -m 0660 "/dev/loop$n" b 7 "$n" 2>/dev/null || true; done; ` +
		`img="${` + sidecarBackingDirEnv + `}/docker.ext4"; ` +
		`if [ ! -f "$img" ]; then truncate -s 64G "$img" && mkfs.ext4 -F -q "$img"; ` +
		`else e2fsck -pf "$img" >/dev/null 2>&1 || [ "$?" -le 2 ]; fi && ` +
		`mount -o loop "$img" /var/lib/docker` +
		`) || { echo "` + logPrefix + `: warning: failed to loop-mount ${` + sidecarBackingDirEnv + `}/docker.ext4; falling back to volatile tmpfs for /var/lib/docker" >&2; mount -t tmpfs -o exec tmpfs /var/lib/docker; }`

	mirrorFlag := ""
	if hasMirror {
		mirrorFlag = ` --registry-mirror="$1"`
	}
	tlsFlags := " --host=tcp://0.0.0.0:" + strconv.Itoa(ContainerNestingTCPPort) +
		` --tlsverify` +
		` --tlscacert="${` + sidecarTLSServerDirEnv + `}/` + sidecarTLSCAFile + `"` +
		` --tlscert="${` + sidecarTLSServerDirEnv + `}/` + sidecarTLSServerCert + `"` +
		` --tlskey="${` + sidecarTLSServerDirEnv + `}/` + sidecarTLSServerKey + `"`

	steps := make([]string, 0, 4)
	steps = append(steps, prepKataKernel)
	if hasBackingVol {
		steps = append(steps, prepStorage)
	}
	steps = append(steps, waitTLS)
	// The official dind wrapper finalises securityfs/AppArmor/FD state; a kata guest keeps the
	// full bridge networking of its own Linux kernel.
	steps = append(steps,
		"if command -v dind >/dev/null 2>&1; then exec dind dockerd"+tlsFlags+mirrorFlag+"; fi",
		"exec dockerd"+tlsFlags+mirrorFlag)
	return strings.Join(steps, " && ")
}

// BuildIsolatedSidecarRunArgs renders the engine sidecar of an isolated-kernel sandbox.
func BuildIsolatedSidecarRunArgs(layout SessionMountLayout, sidecarName, networkName, tmpVol, tlsServerHostDir string) ([]string, error) {
	cfg, err := validateIsolatedSidecarRunArgs(layout, sidecarName, networkName, tmpVol, tlsServerHostDir)
	if err != nil {
		return nil, err
	}
	containerRoot, err := NormalizeContainerRoot(layout.ContainerRoot)
	if err != nil {
		return nil, err
	}
	homeDir, err := normalizeHomeDir(layout.HomeDir)
	if err != nil {
		return nil, err
	}

	args := []string{"run", "-d"}
	// --runtime must precede --name so the OCI runtime selector scopes the whole command.
	args = append(args,
		"--runtime", cfg.backend.OCIRuntime,
		"--name", cfg.name,
		"--network", cfg.network,
		"-e", "HOME="+homeDir,
		"-e", sidecarTLSServerDirEnv+"="+NestingTLSServerDir(containerRoot),
		"-e", sidecarBackingDirEnv+"="+nestingBackingDir(containerRoot),
		"-e", "TMPDIR=/tmp",
		// A privileged Kata MicroVM crashes the shim; these two flags grant the guest kernel
		// everything dockerd needs without inheriting the host device view.
		"--cap-add", "all",
		"--security-opt", "seccomp=unconfined",
	)
	args = appendSidecarNestingEnvArgs(args, layout)
	args = appendSidecarResourceArgs(args, cfg.nesting.Resources)
	args = appendBindMountArg(args, BindMount{Source: cfg.absTLSServerDir, Target: NestingTLSServerDir(containerRoot), ReadOnly: true})
	args = appendBindMountArg(args, BindMount{Source: cfg.tmp, Target: "/tmp", ReadOnly: false})

	store := strings.TrimSpace(layout.NestingStorageVolume)
	args, err = appendNestingStorageVolume(args, store, nestingBackingDir(containerRoot))
	if err != nil {
		return nil, err
	}
	if store == "" {
		args = append(args, "--tmpfs", "/var/lib/docker:exec")
	}
	for _, wm := range cfg.workspaceMounts {
		args = appendBindMountArg(args, wm)
	}

	script := buildIsolatedSidecarScriptFor(
		layout.brandConfig(),
		store != "",
		cfg.mirror != "",
		int(cfg.timeout/(50*time.Millisecond)),
	)
	args = append(args, "--entrypoint", "/bin/sh", cfg.image, "-euc", script, "sh", cfg.mirror)
	return args, nil
}

// appendSidecarNestingEnvArgs forwards the opt-in container_nesting env and the
// dispatch-resolved env_refs values to the nesting Sidecar. Resolved entries win
// over literal ones, and keys are sorted so the argv is deterministic.
func appendSidecarNestingEnvArgs(args []string, layout SessionMountLayout) []string {
	env := make(map[string]string)
	if layout.Sandbox.ContainerNesting != nil {
		for key, value := range layout.Sandbox.ContainerNesting.Env {
			env[key] = value
		}
	}
	for key, value := range layout.NestingEnv {
		env[key] = value
	}
	for _, key := range slices.Sorted(maps.Keys(env)) {
		args = append(args, "-e", key+"="+env[key])
	}
	return args
}

type isolatedSidecarRunConfig struct {
	backend         ContainerBackend
	nesting         *sandboxspec.ContainerNestingSpec
	image           string
	mirror          string
	timeout         time.Duration
	name            string
	network         string
	tmp             string
	absTLSServerDir string
	workspaceMounts []BindMount
}

func validateIsolatedSidecarRunArgs(
	layout SessionMountLayout,
	sidecarName, networkName, tmpVol, tlsServerHostDir string,
) (isolatedSidecarRunConfig, error) {
	if err := layout.Sandbox.Validate(); err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	runtimeName := strings.ToLower(strings.TrimSpace(layout.Sandbox.Runtime))
	if !sandboxspec.IsIsolatedKernelRuntime(runtimeName) {
		return isolatedSidecarRunConfig{}, fmt.Errorf("isolated container nesting sidecar requires runtime katacontainer (got %q)", layout.Sandbox.Runtime)
	}
	backend, err := ResolveSandboxBackend(layout.Sandbox, "")
	if err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	nesting := layout.Sandbox.ContainerNesting
	nestedRuntime, err := validateNestingSpec(nesting)
	if err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	if nestedRuntime != nestedEngineDocker {
		return isolatedSidecarRunConfig{}, fmt.Errorf("isolated-kernel container nesting requires the docker engine (got %q)", nesting.Runtime)
	}
	image, err := validateNestingImage(nesting.Image)
	if err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	mirror, err := normalizeRegistryMirror(nesting.RegistryMirror)
	if err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	timeout, err := parseNestingStartupTimeout(nesting.StartupTimeout)
	if err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	name, err := validateNestingName(sidecarName, "sidecar")
	if err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	network, err := validateNestingName(networkName, "network")
	if err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	tmp, err := validateNestingName(tmpVol, "temporary volume")
	if err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	tlsServerDir := strings.TrimSpace(tlsServerHostDir)
	if tlsServerDir == "" {
		return isolatedSidecarRunConfig{}, errors.New("isolated container nesting sidecar requires the sidecar TLS server directory")
	}
	absTLSServerDir, err := filepath.Abs(tlsServerDir)
	if err != nil {
		return isolatedSidecarRunConfig{}, fmt.Errorf("resolve sidecar TLS server directory %q: %w", tlsServerDir, err)
	}
	workspaceMounts, err := ComputeWorkspaceMountsWithEphemeralForBrand(
		layout.HostWorkspaceDir,
		layout.ReadOnlyWorkspace,
		layout.WritablePaths,
		layout.EphemeralWritablePaths,
		layout.Brand,
	)
	if err != nil {
		return isolatedSidecarRunConfig{}, err
	}
	return isolatedSidecarRunConfig{
		backend:         backend,
		nesting:         nesting,
		image:           image,
		mirror:          mirror,
		timeout:         timeout,
		name:            name,
		network:         network,
		tmp:             tmp,
		absTLSServerDir: absTLSServerDir,
		workspaceMounts: workspaceMounts,
	}, nil
}

// isolatedSidecarProbeArgs renders the readiness probe for an isolated-kernel engine sidecar. The
// sidecar runs as UID 0 in its own kernel, so it can read the 0600 probe credentials staged by
// PrepareSidecarTLSBundle.
func isolatedSidecarProbeArgs(sidecarName, containerRoot string) []string {
	serverDir := NestingTLSServerDir(containerRoot)
	return []string{
		"exec",
		sidecarName,
		"docker",
		"--host=tcp://127.0.0.1:" + strconv.Itoa(ContainerNestingTCPPort),
		"--tlsverify",
		"--tlscacert=" + serverDir + "/" + sidecarTLSCAFile,
		"--tlscert=" + serverDir + "/" + sidecarTLSProbeCert,
		"--tlskey=" + serverDir + "/" + sidecarTLSProbeKey,
		"info",
	}
}

func nestingBackingDir(containerRoot string) string {
	return path.Join(normalizedNestingTLSRoot(containerRoot), "docker-backing")
}

// nestingXDGRuntimeDir derives the rootless-docker sidecar runtime directory next to the
// configured HOME so a custom HomeDir never shares the default /tmp/nib-xdg path.
func nestingXDGRuntimeDir(homeDir string) string {
	parent := path.Dir(homeDir)
	if parent == "/" || parent == "." {
		return "/tmp/nib-xdg"
	}
	return path.Join(parent, "nib-xdg")
}
