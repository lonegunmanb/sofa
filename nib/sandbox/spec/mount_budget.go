package spec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

const (
	// ContainerdMountLabelByteLimit is containerd's hardcoded cap on len(key)+len(value) for a
	// single container label (containerd labels.Validate). It cannot be raised through
	// nerdctl.toml or config.toml.
	ContainerdMountLabelByteLimit = 4096

	// ContainerdNerdctlMountsLabelKey is nerdctl's label that carries the serialized container
	// mounts. Unlike docker/podman, nerdctl persists every bind mount in this one label, so a
	// mount-heavy worker can overflow containerd's per-label limit at container creation.
	ContainerdNerdctlMountsLabelKey = "nerdctl/mounts"

	// WorstCaseMountHostPathBytes bounds the absolute host path of the per-execution root that
	// owns workspace/, bundle/, imports/, artifacts/, the role trees, and the plugin socket.
	// nerdctl writes the resolved host path into every mount entry, and issue #40 observed
	// ~110-byte workspace paths on Windows/WSL, where one writable_paths entry costs roughly
	// 280-350 label bytes.
	WorstCaseMountHostPathBytes = 110

	defaultContainerWorkspaceTarget = "/workspace"

	// Nerdctl's default rootful data store is /var/lib/nerdctl/<address-hash>/volumes/<namespace>,
	// where the address hash is the first 8 hex characters of SHA-256 of the resolved containerd
	// address (/run/containerd/containerd.sock -> 1935db59) and the default namespace is
	// "default". A named volume is mounted from <store>/<volume>/_data, and nerdctl serializes
	// that resolved path plus Driver="local" into the nerdctl/mounts label.
	defaultNerdctlRootfulDataRoot = "/var/lib/nerdctl"
	defaultNerdctlRootfulAddress  = "/run/containerd/containerd.sock"
	defaultNerdctlNamespace       = "default"
	nerdctlVolumesDirName         = "volumes"
	nerdctlVolumeDataDirName      = "_data"
)

// NerdctlVolumeStoreConfig holds the effective nerdctl configuration inputs that determine the
// resolved backing directory of a named volume. Unset fields fall back to nerdctl's built-in
// rootful defaults via WithDefaults.
type NerdctlVolumeStoreConfig struct {
	DataRoot  string
	Namespace string
	Address   string
}

// DefaultNerdctlVolumeStoreConfig returns nerdctl's built-in rootful defaults.
func DefaultNerdctlVolumeStoreConfig() NerdctlVolumeStoreConfig {
	return NerdctlVolumeStoreConfig{
		DataRoot:  defaultNerdctlRootfulDataRoot,
		Namespace: defaultNerdctlNamespace,
		Address:   defaultNerdctlRootfulAddress,
	}
}

// WithDefaults fills unset fields with nerdctl's built-in rootful defaults.
func (c NerdctlVolumeStoreConfig) WithDefaults() NerdctlVolumeStoreConfig {
	if strings.TrimSpace(c.DataRoot) == "" {
		c.DataRoot = defaultNerdctlRootfulDataRoot
	}
	if strings.TrimSpace(c.Namespace) == "" {
		c.Namespace = defaultNerdctlNamespace
	}
	if strings.TrimSpace(c.Address) == "" {
		c.Address = defaultNerdctlRootfulAddress
	}
	return c
}

// NerdctlAddressHash returns nerdctl's 8-hex-character data-store directory derived from the
// containerd address (the first 8 hex digits of SHA-256 over the symlink-resolved address with
// any unix:// prefix stripped). nerdctl fails when EvalSymlinks cannot resolve the socket; here an
// unresolvable socket falls back to the raw path because the hash is always 8 hex characters and
// therefore does not change the serialized mount label length. The default
// /run/containerd/containerd.sock hashes to 1935db59.
func NerdctlAddressHash(address string) string {
	normalized := strings.TrimSpace(address)
	normalized = strings.TrimPrefix(normalized, "unix://")
	if normalized == "" {
		normalized = defaultNerdctlRootfulAddress
	}
	if resolved, err := filepath.EvalSymlinks(normalized); err == nil {
		normalized = resolved
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])[:8]
}

// VolumeStoreRoot returns <data_root>/<address-hash>/volumes/<namespace>.
func (c NerdctlVolumeStoreConfig) VolumeStoreRoot() string {
	resolved := c.WithDefaults()
	return path.Join(
		resolved.DataRoot,
		NerdctlAddressHash(resolved.Address),
		nerdctlVolumesDirName,
		resolved.Namespace,
	)
}

// NamedVolumeMountPath returns the resolved backing path (<store>/<name>/_data) nerdctl serializes
// for a named volume under this configuration.
func (c NerdctlVolumeStoreConfig) NamedVolumeMountPath(volumeName string) string {
	return path.Join(c.VolumeStoreRoot(), volumeName, nerdctlVolumeDataDirName)
}

// NerdctlNamedVolumeMountPath returns the resolved backing path nerdctl serializes for a named
// volume under its default rootful configuration.
func NerdctlNamedVolumeMountPath(volumeName string) string {
	return DefaultNerdctlVolumeStoreConfig().NamedVolumeMountPath(volumeName)
}

// MountBudget is the estimated size of the serialized nerdctl/mounts label for one node
// container. LabelBytes counts len(label key) + len(JSON value), matching containerd's
// validation unit.
type MountBudget struct {
	LabelBytes int
	MountCount int
	Limit      int
}

// Exceeded reports whether the estimate is over containerd's label limit.
func (b MountBudget) Exceeded() bool {
	return b.Limit > 0 && b.LabelBytes > b.Limit
}

// MountBudgetExceededError is returned by ValidateNerdctlMountBudget when a nerdctl-backed
// sandbox cannot fit its mounts into the containerd label.
type MountBudgetExceededError struct {
	Runtime           string
	LabelBytes        int
	Limit             int
	MountCount        int
	WritablePathCount int
}

func (e *MountBudgetExceededError) Error() string {
	return fmt.Sprintf(
		"sandbox runtime %q would exceed containerd's %d-byte container label limit: the estimated %q label is %d bytes for %d bind mounts (including %d distinct writable_paths entries). "+
			"nerdctl serializes every bind mount into that single label, so `sofa apply` would fail at container creation. "+
			"Reduce or broaden writable_paths (each distinct top-level directory becomes one mount), or switch this sandbox to runtime = %q or runtime = %q.",
		e.Runtime,
		e.Limit,
		ContainerdNerdctlMountsLabelKey,
		e.LabelBytes,
		e.MountCount,
		e.WritablePathCount,
		DockerRuntime,
		PodmanRuntime,
	)
}

// NerdctlMountBudgetApplies reports whether the runtime stores its mounts in containerd's
// nerdctl/mounts label. katacontainer is driven through nerdctl with the io.containerd.kata.v2
// runtime by default, so it shares the limit; kirk, docker, podman, and host do not.
func NerdctlMountBudgetApplies(runtimeName string) bool {
	return NerdctlMountBudgetAppliesForDriver(runtimeName, "")
}

// NerdctlMountBudgetAppliesForDriver is the driver-aware variant: a katacontainer sandbox driven
// through the docker CLI never touches containerd's nerdctl/mounts label, so it is unrestricted.
func NerdctlMountBudgetAppliesForDriver(runtimeName, driver string) bool {
	normalized := strings.ToLower(strings.TrimSpace(runtimeName))
	if normalized == NerdctlRuntime || normalized == "gvisor" {
		return true
	}
	if !IsIsolatedKernelRuntime(normalized) {
		return false
	}
	return strings.ToLower(strings.TrimSpace(driver)) != KataDockerDriver
}

// NerdctlMountBudget estimates the serialized nerdctl/mounts label of the shared node container.
// It mirrors the mounts rendered by NodeContainerLayout/BuildRunArgs: the fixed bundle/imports/
// artifacts (and, for nerdctl, plugin socket) mounts, the ten work/qc role mounts, the
// isolated-kernel sidecar mounts for katacontainer, the user sandbox mounts, and the workspace
// mounts computed from writable_paths. hostPathBytes <= 0 uses WorstCaseMountHostPathBytes.
//
// Non-nerdctl-backed runtimes have no such label and return the zero MountBudget.
func NerdctlMountBudget(runtimeName string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int) MountBudget {
	return NerdctlMountBudgetForDriver(runtimeName, "", sandboxMounts, writablePaths, hostPathBytes)
}

// NerdctlMountBudgetForDriver is the driver-aware variant used by the planner, where an isolated
// kernel sandbox driven through the docker CLI has no nerdctl/mounts label at all.
func NerdctlMountBudgetForDriver(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int) MountBudget {
	if !NerdctlMountBudgetAppliesForDriver(runtimeName, driver) {
		return MountBudget{}
	}
	if hostPathBytes <= 0 {
		hostPathBytes = WorstCaseMountHostPathBytes
	}

	root := strings.Repeat("x", hostPathBytes)
	mounts := make([]mountBudgetMount, 0, 24)
	for _, fixed := range nodeContainerSystemMounts(runtimeName) {
		source := fixed.source
		if !fixed.namedVolume {
			source = root + fixed.source
		}
		mounts = append(mounts, mountBudgetMount{
			source:      source,
			target:      fixed.target,
			readOnly:    fixed.readOnly,
			namedVolume: fixed.namedVolume,
		})
	}
	for _, sandboxMount := range sandboxMounts {
		mounts = append(mounts, mountBudgetMount{
			source:   budgetAbsoluteSource(sandboxMount.Source, root),
			target:   path.Clean(sandboxMount.Target),
			readOnly: sandboxMount.ReadOnly,
		})
	}
	mounts = append(mounts, workspaceBudgetMounts(root, writablePaths)...)

	points := make([]containerdMountPoint, 0, len(mounts))
	for _, mount := range mounts {
		mode := "rw"
		if mount.readOnly {
			mode = "ro"
		}
		point := containerdMountPoint{
			Destination: mount.target,
			Mode:        mode,
			RW:          !mount.readOnly,
		}
		if mount.namedVolume {
			point.Type = "volume"
			point.Name = mount.source
		} else {
			point.Type = "bind"
			point.Source = mount.source
		}
		points = append(points, point)
	}
	return renderedMountPointBudget(points)
}

// MountDescriptor is one resolved container mount rendered by the launcher. It lets the executor
// validate the exact serialized nerdctl/mounts label instead of relying on a fixed-size estimate.
type MountDescriptor struct {
	Source   string
	Target   string
	ReadOnly bool
	Volume   bool
	// VolumeName is the nerdctl volume name for Volume mounts. Source then holds the resolved
	// volume backing path (<store>/<name>/_data); when VolumeName is empty, Source is treated as
	// the legacy volume-name-only form.
	VolumeName string
}

// RenderedNerdctlMountBudgetForDriver computes the exact nerdctl/mounts label size for the given
// resolved mount descriptors when the runtime/driver combination stores mounts in that label. The
// encoder matches containerdMountPoint field-for-field, including the always-present Propagation
// field.
func RenderedNerdctlMountBudgetForDriver(runtimeName, driver string, mounts []MountDescriptor) MountBudget {
	if !NerdctlMountBudgetAppliesForDriver(runtimeName, driver) {
		return MountBudget{}
	}
	points := make([]containerdMountPoint, 0, len(mounts))
	for _, mount := range mounts {
		mode := "rw"
		if mount.ReadOnly {
			mode = "ro"
		}
		point := containerdMountPoint{
			Destination: path.Clean(mount.Target),
			Mode:        mode,
			RW:          !mount.ReadOnly,
		}
		if mount.Volume {
			point.Type = "volume"
			point.Driver = "local"
			if mount.VolumeName != "" {
				point.Name = mount.VolumeName
				point.Source = mount.Source
			} else {
				point.Name = mount.Source
			}
		} else {
			point.Type = "bind"
			point.Source = mount.Source
		}
		points = append(points, point)
	}
	return renderedMountPointBudget(points)
}

// ValidateRenderedNerdctlMountBudgetForDriver fails when the exact rendered layout of a
// nerdctl-backed node container would exceed containerd's per-label limit.
func ValidateRenderedNerdctlMountBudgetForDriver(runtimeName, driver string, mounts []MountDescriptor) error {
	if !NerdctlMountBudgetAppliesForDriver(runtimeName, driver) {
		return nil
	}
	budget := RenderedNerdctlMountBudgetForDriver(runtimeName, driver, mounts)
	if !budget.Exceeded() {
		return nil
	}
	return &MountBudgetExceededError{
		Runtime:           runtimeName,
		LabelBytes:        budget.LabelBytes,
		Limit:             budget.Limit,
		MountCount:        budget.MountCount,
		WritablePathCount: renderedWritablePathCount(mounts),
	}
}

func renderedWritablePathCount(mounts []MountDescriptor) int {
	count := 0
	for _, mount := range mounts {
		if mount.Volume || mount.ReadOnly {
			continue
		}
		cleaned := path.Clean(mount.Target)
		if cleaned == defaultContainerWorkspaceTarget || cleaned == defaultContainerWorkspaceTarget+"/.git" {
			continue
		}
		if strings.HasPrefix(cleaned, defaultContainerWorkspaceTarget+"/") {
			count++
		}
	}
	return count
}

func renderedMountPointBudget(points []containerdMountPoint) MountBudget {
	encoded, err := json.Marshal(points)
	if err != nil {
		// encoding/json cannot fail for a slice of plain strings/bools.
		return MountBudget{Limit: ContainerdMountLabelByteLimit}
	}
	return MountBudget{
		LabelBytes: len(ContainerdNerdctlMountsLabelKey) + len(encoded),
		MountCount: len(points),
		Limit:      ContainerdMountLabelByteLimit,
	}
}

// ValidateNerdctlMountBudget fails when the sandbox runtime stores mounts in containerd's
// nerdctl/mounts label and the estimate exceeds ContainerdMountLabelByteLimit. Every other
// runtime is deliberately unrestricted.
func ValidateNerdctlMountBudget(runtimeName string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int) error {
	return ValidateNerdctlMountBudgetForDriver(runtimeName, "", sandboxMounts, writablePaths, hostPathBytes)
}

// ValidateNerdctlMountBudgetForDriver is the driver-aware variant used by the planner: only the
// effective nerdctl CLI (the isolated-kernel default, or an explicit driver = "nerdctl") stores
// mounts in the nerdctl/mounts label.
func ValidateNerdctlMountBudgetForDriver(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int) error {
	if !NerdctlMountBudgetAppliesForDriver(runtimeName, driver) {
		return nil
	}
	budget := NerdctlMountBudgetForDriver(runtimeName, driver, sandboxMounts, writablePaths, hostPathBytes)
	if !budget.Exceeded() {
		return nil
	}
	return &MountBudgetExceededError{
		Runtime:           runtimeName,
		LabelBytes:        budget.LabelBytes,
		Limit:             budget.Limit,
		MountCount:        budget.MountCount,
		WritablePathCount: distinctWritableTopLevels(writablePaths),
	}
}

type mountBudgetMount struct {
	source      string
	target      string
	readOnly    bool
	namedVolume bool
}

type nodeContainerSystemMount struct {
	source      string
	target      string
	readOnly    bool
	namedVolume bool
}

// containerdMountPoint mirrors nerdctl's internal dockercompat.MountPoint field-for-field, so
// marshalling it produces the exact JSON nerdctl stores in the label.
type containerdMountPoint struct {
	Type        string `json:",omitempty"`
	Name        string `json:",omitempty"`
	Source      string
	Destination string
	Driver      string `json:",omitempty"`
	Mode        string
	RW          bool
	Propagation string
}

// nodeContainerSystemMounts returns the fixed mounts of the shared node container. Sources are
// suffixes under the per-execution root except explicit named volumes.
func nodeContainerSystemMounts(runtimeName string) []nodeContainerSystemMount {
	mounts := []nodeContainerSystemMount{
		{source: "/bundle", target: "/.sofa/bundle", readOnly: true},
		{source: "/imports", target: "/.sofa/imports", readOnly: true},
		{source: "/artifacts", target: "/.sofa/artifacts"},
		{source: "/harness/work", target: "/.sofa/harness/work", readOnly: true},
		{source: "/harness/qc", target: "/.sofa/harness/qc", readOnly: true},
		{source: "/skills/work", target: "/.sofa/skills/work", readOnly: true},
		{source: "/skills/qc", target: "/.sofa/skills/qc", readOnly: true},
		{source: "/tools/work", target: "/.sofa/tools/work", readOnly: true},
		{source: "/tools/qc", target: "/.sofa/tools/qc", readOnly: true},
		{source: "/work-session-store", target: "/.sofa/session-store/work"},
		{source: "/qc-session-store", target: "/.sofa/session-store/qc"},
		{source: "/tool-ipc/work", target: "/.sofa/tool-ipc/work"},
		{source: "/tool-ipc/qc", target: "/.sofa/tool-ipc/qc"},
	}
	if runtimeName == KataRuntime {
		// An isolated kernel publishes the plugin port over TCP, so the socket-directory mount is
		// dropped and the mTLS client PKI plus the shared /tmp volume take its place.
		return append(mounts,
			nodeContainerSystemMount{source: "/nesting-tls-client", target: "/.sofa/nesting-tls-client", readOnly: true},
			nodeContainerSystemMount{source: "sofa-nesting-tmp", target: "/tmp", namedVolume: true},
		)
	}
	return append(mounts, nodeContainerSystemMount{source: "/plugin-sock", target: "/.sofa/plugin"})
}

// workspaceBudgetMounts mirrors ComputeWorkspaceMounts for the branches that matter to the
// budget: nil writable_paths keeps the workspace writable, an explicit empty list makes it
// read-only, and non-empty lists mount /workspace read-only plus one rw submount per distinct
// top-level directory. A root-level wildcard falls back to the full writable workspace.
func workspaceBudgetMounts(root string, writablePaths []string) []mountBudgetMount {
	// The executor additionally validates the exact rendered layout (including the /workspace
	// suffix) before starting the container; the estimate keeps the fixed root breadth so it stays
	// a conservative early gate.
	workspaceRoot := root
	workspace := mountBudgetMount{source: workspaceRoot, target: defaultContainerWorkspaceTarget}
	git := mountBudgetMount{source: workspaceRoot + "/.git", target: defaultContainerWorkspaceTarget + "/.git", readOnly: true}
	if writablePaths == nil {
		return []mountBudgetMount{workspace, git}
	}
	if len(writablePaths) == 0 {
		workspace.readOnly = true
		return []mountBudgetMount{workspace}
	}

	seen := make(map[string]struct{}, len(writablePaths))
	subMounts := make([]mountBudgetMount, 0, len(writablePaths))
	for _, raw := range writablePaths {
		first := writableTopLevel(raw)
		if first == "." || hasGlobMeta(first) {
			return []mountBudgetMount{workspace, git}
		}
		if _, duplicate := seen[first]; duplicate {
			continue
		}
		seen[first] = struct{}{}
		subMounts = append(subMounts, mountBudgetMount{
			source: workspaceRoot + "/" + first,
			target: defaultContainerWorkspaceTarget + "/" + first,
		})
	}
	workspace.readOnly = true
	return append(append([]mountBudgetMount{workspace}, subMounts...), git)
}

func writableTopLevel(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.Trim(cleaned, "/")
	if cleaned == "" {
		return "."
	}
	return strings.SplitN(cleaned, "/", 2)[0]
}

func distinctWritableTopLevels(writablePaths []string) int {
	seen := make(map[string]struct{}, len(writablePaths))
	for _, raw := range writablePaths {
		first := writableTopLevel(raw)
		if first == "." {
			continue
		}
		seen[first] = struct{}{}
	}
	return len(seen)
}

func hasGlobMeta(segment string) bool {
	return strings.ContainsAny(segment, "*?[{")
}

// budgetAbsoluteSource estimates the resolved host length of a sandbox mount source. Relative
// sources are resolved against the plan directory at apply time, so they are charged the
// worst-case root prefix.
func budgetAbsoluteSource(source, root string) string {
	trimmed := strings.TrimSpace(source)
	if filepath.IsAbs(trimmed) || path.IsAbs(strings.ReplaceAll(trimmed, `\`, "/")) {
		return filepath.Clean(trimmed)
	}
	return root + "/" + strings.TrimPrefix(strings.ReplaceAll(trimmed, `\`, "/"), "./")
}
