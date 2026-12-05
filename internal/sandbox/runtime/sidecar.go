package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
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

// nestingSidecarName returns the sidecar container name paired with mainContainerName.
func nestingSidecarName(mainContainerName string) string {
	return "sofa-sc-" + nestingSuffix(mainContainerName)
}

// nestingVolumeNames returns the socket and temporary volume names paired with a container.
func nestingVolumeNames(mainContainerName string) (sockVol string, tmpVol string) {
	suffix := nestingSuffix(mainContainerName)
	return "sofa-sock-" + suffix, "sofa-tmp-" + suffix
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
		`export HOME="${HOME:-/tmp/sofa-home}"`,
		`export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/tmp/sofa-xdg}"`,
		`mkdir -p "$HOME" "$XDG_RUNTIME_DIR"`,
		`chmod 0700 "$XDG_RUNTIME_DIR"`,
		`if command -v dockerd-rootless.sh >/dev/null 2>&1; then exec dockerd-rootless.sh --host=` +
			ContainerNestingSocketURI + mirrorFlag + `; fi`,
		`if command -v dockerd >/dev/null 2>&1; then echo "sofa: dockerd-rootless.sh is unavailable; falling back to dockerd (requires privileged nesting)" >&2; exec dockerd --host=` +
			ContainerNestingSocketURI + mirrorFlag + `; fi`,
		`echo "sofa: nesting image provides neither dockerd-rootless.sh nor dockerd" >&2`,
		`exit 127`,
	}
	return strings.Join(steps, " && ")
}

// BuildSidecarRunArgs renders the nested container engine sidecar container arguments.
// The sidecar owns the outer network namespace and, when requested, the published plugin port.
func BuildSidecarRunArgs(layout SessionMountLayout, sidecarName, sockVol, tmpVol string) ([]string, error) {
	if err := layout.Sandbox.Validate(); err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(layout.Sandbox.Runtime)) {
	case "podman", "docker", "nerdctl":
	default:
		return nil, fmt.Errorf("container nesting sidecar requires runtime podman, docker, or nerdctl (got %q)", layout.Sandbox.Runtime)
	}

	nesting := layout.Sandbox.ContainerNesting
	runtimeName, err := validateNestingSpec(nesting)
	if err != nil {
		return nil, err
	}
	image, err := validateNestingImage(nesting.Image)
	if err != nil {
		return nil, err
	}
	mirror, err := normalizeRegistryMirror(nesting.RegistryMirror)
	if err != nil {
		return nil, err
	}
	name, err := validateNestingName(sidecarName, "sidecar")
	if err != nil {
		return nil, err
	}
	sock, err := validateNestingName(sockVol, "socket volume")
	if err != nil {
		return nil, err
	}
	tmp, err := validateNestingName(tmpVol, "temporary volume")
	if err != nil {
		return nil, err
	}

	workspaceMounts, err := ComputeWorkspaceMounts(layout.HostWorkspaceDir, layout.ReadOnlyWorkspace, layout.WritablePaths)
	if err != nil {
		return nil, err
	}

	args := []string{"run", "-d", "--name", name, "--network", layout.Sandbox.Network}
	if strings.EqualFold(strings.TrimSpace(layout.Sandbox.Runtime), "podman") {
		args = append(args, "--http-proxy=false")
	}
	args = append(args, "-e", "HOME=/tmp/sofa-home", "-e", "TMPDIR=/tmp")

	// The sidecar owns the published plugin port because the primary container shares its netns.
	if layout.PublishPluginPort {
		args = append(args, "-p", fmt.Sprintf("127.0.0.1::%d", ContainerPluginPort))
	}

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

	if nesting.Resources != nil {
		if strings.TrimSpace(nesting.Resources.CPUs) != "" {
			args = append(args, "--cpus", strings.TrimSpace(nesting.Resources.CPUs))
		}
		if strings.TrimSpace(nesting.Resources.Memory) != "" {
			args = append(args, "--memory", strings.TrimSpace(nesting.Resources.Memory))
		}
	}

	args = append(args,
		"-v", BindMount{Source: sock, Target: ContainerNestingSocketDir}.FlagValue(),
		"-v", BindMount{Source: tmp, Target: "/tmp"}.FlagValue(),
	)

	// Only an explicitly supplied image-store volume is mounted; host caches are never exposed.
	if store := strings.TrimSpace(layout.NestingStorageVolume); store != "" {
		storeVol, err := validateNestingName(store, "nesting storage volume")
		if err != nil {
			return nil, err
		}
		args = append(args, "-v", BindMount{Source: storeVol, Target: nestingStoragePath(runtimeName)}.FlagValue())
	}

	for _, wm := range workspaceMounts {
		args = append(args, "-v", wm.FlagValue())
	}

	deviceArgs, err := deviceRunArgs(layout.AllocatedDevices)
	if err != nil {
		return nil, err
	}
	// --device is an allowlist only for a sidecar whose device view is otherwise empty. A
	// privileged sidecar inherits the host device nodes wholesale, so the CDI selectors cannot
	// restrict what the nested engine sees. Reject the unsupported combination instead of
	// advertising an isolation boundary that does not exist (slice 065).
	if nesting.Privileged && len(deviceArgs) > 0 {
		return nil, fmt.Errorf(
			"container nesting cannot isolate accelerator devices when sandbox.container_nesting.privileged is true: "+
				"a privileged sidecar %q shares the host device namespace, so --device selectors for %d allocated device(s) "+
				"would not constrain the nested engine; set privileged = false or remove the device lease",
			sidecarName, len(deviceArgs)/2)
	}
	args = append(args, deviceArgs...)

	var script, payload string
	if runtimeName == nestedEngineDocker {
		payload = mirror
		script = buildDockerSidecarScript(payload != "")
	} else {
		payload, err = BuildRegistryMirrorTOML(mirror)
		if err != nil {
			return nil, err
		}
		script = buildPodmanSidecarScript(payload != "")
	}

	args = append(args, "--entrypoint", "/bin/sh", image, "-euc", script, "sh", payload)
	return args, nil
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
