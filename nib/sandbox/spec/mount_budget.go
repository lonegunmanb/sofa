package spec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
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

	// WorstCaseMountHostPathBytes is a representative planning assumption for the absolute host
	// path of the per-execution root that owns sofa-ro/, sofa-rw/, and the harness mount
	// accounting. It is not a runtime cap: callers that know the resolved execution-root length
	// can pass it as hostPathBytes. The default dual-root workspace source is modeled as
	// <execRoot>/workspace (hostPathBytes + len("/workspace")); callers that know a different
	// resolved workspace root can supply it through DualRootMountBudgetOptions.WorkspaceRoot.
	WorstCaseMountHostPathBytes = 110

	defaultContainerWorkspaceTarget = "/workspace"
	defaultNodeContainerRoleRoot    = "/.nib"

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

	// worstCaseHarnessHostPathBytes is a representative planning assumption for the absolute host
	// path of one verified plugin cache HostDir mounted at /.sofa/harness/h<i>. It is not a
	// runtime cap: plugin/cache roots are configurable and may be longer than 146 bytes. Plugin
	// caches live outside the per-execution root, so their synthetic path is budgeted
	// independently from hostPathBytes.
	worstCaseHarnessHostPathBytes = 146
	minDualRootHarnessMounts      = 1
	maxDualRootHarnessMounts      = 4
	syntheticNestingVolumeSuffix  = "000000000000"

	// minimumLLMProxySocketPath is a documented lower-bound fallback for the gateway's
	// <socketRoot>/l-<random>/p.sock path when the resolved socket source is unknown. Go's
	// os.MkdirTemp suffix is an unpadded uint32 decimal string (one to ten digits), so the
	// shortest absolute POSIX path the gateway can produce is socketRoot="/" plus a one-digit
	// suffix. This fallback therefore cannot reject a layout that the exact rendered mount check
	// would accept.
	minimumLLMProxySocketPath = "/l-0/p.sock"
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

// DualRootMountBudgetOptions carries the variable dimensions of the Hybrid 2+K dual-root
// node container mount model: two security-domain roots, K deduplicated read-only harness
// mounts, optional isolated/nested-container volumes, and the optional host LLM proxy socket.
//
// WorkspaceRoot and LLMProxySocketPath are resolved runtime host paths when a caller knows them;
// leaving them empty uses the documented default models. The harness path length, execution-root
// length, and default nerdctl volume-store paths are representative planning assumptions, not
// runtime caps. In particular, actual plugin/cache roots may exceed 146 bytes.
type DualRootMountBudgetOptions struct {
	DistinctHarnesses   int
	HasContainerNesting bool
	HasLLMProxy         bool
	// ContainerRoot optionally supplies the in-container control root whose basename is reserved
	// from ephemeral_writable_paths. Empty selects the neutral nib default.
	ContainerRoot string
	// WorkspaceRoot optionally supplies the resolved host workspace root. When empty, the
	// default layout models <execRoot>/workspace using hostPathBytes + len("/workspace").
	WorkspaceRoot string
	// LLMProxySocketPath optionally supplies the resolved host LLM proxy socket source. When
	// empty and HasLLMProxy is true, minimumLLMProxySocketPath is used as a lower-bound fallback
	// so an unknown socket path cannot veto a launchable rendered layout.
	LLMProxySocketPath string
}

// DualRootNerdctlMountBudgetForDriver estimates the serialized nerdctl/mounts label for the
// dual-root node container layout: /.sofa/ro:ro, /.sofa/rw:rw, K deduplicated
// /.sofa/harness/h<i>:ro mounts, optional container_nesting named volumes, optional
// /.nib/llm-proxy.sock:ro, user sandbox mounts, and workspace mounts.
//
// Design-table reconciliation: the Stage 16 table's 1,105/1,353/1,601/1,849-byte figures assumed
// hostPathBytes=110 was also the workspace source root. The actual default workspace source is
// <execRoot>/workspace (120 bytes), so each workspace mount adds 10 bytes to those figures. The
// legacy NerdctlMountBudgetForDriver intentionally keeps its historical workspace accounting.
func DualRootNerdctlMountBudgetForDriver(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int, opts DualRootMountBudgetOptions) MountBudget {
	return DualRootNerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver, sandboxMounts, writablePaths, nil, hostPathBytes, opts)
}

// DualRootNerdctlMountBudgetForDriverWithEphemeral is
// DualRootNerdctlMountBudgetForDriver with an independent ephemeral_writable_paths mount set.
func DualRootNerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths, ephemeralPaths []string, hostPathBytes int, opts DualRootMountBudgetOptions) MountBudget {
	if !NerdctlMountBudgetAppliesForDriver(runtimeName, driver) {
		return MountBudget{}
	}
	if hostPathBytes <= 0 {
		hostPathBytes = WorstCaseMountHostPathBytes
	}
	root := strings.Repeat("x", hostPathBytes)
	points := dualRootSystemMountPoints(runtimeName, root, opts)
	for _, sandboxMount := range sandboxMounts {
		points = append(points, bindMountPoint(
			budgetAbsoluteSource(sandboxMount.Source, root),
			path.Clean(sandboxMount.Target),
			sandboxMount.ReadOnly,
		))
	}
	if opts.HasLLMProxy {
		points = append(points, bindMountPoint(dualRootLLMProxySource(opts), "/.nib/llm-proxy.sock", true))
	}
	for _, mount := range workspaceBudgetMountsAtWithEphemeralControlDirs(
		dualRootWorkspaceRoot(root, opts), writablePaths, ephemeralPaths, ephemeralControlDirNames(opts.ContainerRoot),
	) {
		points = append(points, mountBudgetPoint(mount))
	}
	return renderedMountPointBudget(points)
}

func dualRootWorkspaceRoot(execRoot string, opts DualRootMountBudgetOptions) string {
	if resolved := resolvedBudgetPath(opts.WorkspaceRoot); resolved != "" {
		return resolved
	}
	return execRoot + defaultContainerWorkspaceTarget
}

func dualRootLLMProxySource(opts DualRootMountBudgetOptions) string {
	if resolved := resolvedBudgetPath(opts.LLMProxySocketPath); resolved != "" {
		return resolved
	}
	return minimumLLMProxySocketPath
}

func resolvedBudgetPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return path.Clean(strings.ReplaceAll(trimmed, `\`, "/"))
}

// ValidateDualRootNerdctlMountBudgetForDriver fails when the dual-root node container layout
// would exceed containerd's per-label limit on a nerdctl-backed runtime.
func ValidateDualRootNerdctlMountBudgetForDriver(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int, opts DualRootMountBudgetOptions) error {
	return ValidateDualRootNerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver, sandboxMounts, writablePaths, nil, hostPathBytes, opts)
}

// ValidateDualRootNerdctlMountBudgetForDriverWithEphemeral validates the dual-root mount budget
// including ephemeral_writable_paths mounts.
func ValidateDualRootNerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths, ephemeralPaths []string, hostPathBytes int, opts DualRootMountBudgetOptions) error {
	if !NerdctlMountBudgetAppliesForDriver(runtimeName, driver) {
		return nil
	}
	budget := DualRootNerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver, sandboxMounts, writablePaths, ephemeralPaths, hostPathBytes, opts)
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

// NodeContainerMountOptions configures the caller-defined mounts modeled by the shared node
// container budget estimator. RoleNames expands to one read-only harness mount and one writable
// session-store mount per role under RoleMountRoot; ExtraMounts appends explicit resolved mounts.
type NodeContainerMountOptions struct {
	RoleNames     []string
	RoleMountRoot string
	ExtraMounts   []MountDescriptor
}

// NerdctlMountBudget estimates the serialized nerdctl/mounts label of the shared node container.
// It mirrors the mounts rendered by NodeContainerLayout/BuildRunArgs: the fixed bundle/imports/
// artifacts/skills/tools/tool-ipc mounts, the isolated-kernel sidecar mounts for katacontainer,
// the user sandbox mounts, and the workspace mounts computed from writable_paths.
// hostPathBytes <= 0 uses WorstCaseMountHostPathBytes.
//
// Non-nerdctl-backed runtimes have no such label and return the zero MountBudget.
func NerdctlMountBudget(runtimeName string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int) MountBudget {
	return NerdctlMountBudgetForDriver(runtimeName, "", sandboxMounts, writablePaths, hostPathBytes, NodeContainerMountOptions{})
}

// NerdctlMountBudgetForDriver is the driver-aware variant used by the planner, where an isolated
// kernel sandbox driven through the docker CLI has no nerdctl/mounts label at all.
func NerdctlMountBudgetForDriver(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int, opts NodeContainerMountOptions) MountBudget {
	return NerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver, sandboxMounts, writablePaths, nil, hostPathBytes, opts)
}

// NerdctlMountBudgetForDriverWithEphemeral is NerdctlMountBudgetForDriver with an independent
// ephemeral_writable_paths mount set.
func NerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths, ephemeralPaths []string, hostPathBytes int, opts NodeContainerMountOptions) MountBudget {
	if !NerdctlMountBudgetAppliesForDriver(runtimeName, driver) {
		return MountBudget{}
	}
	if hostPathBytes <= 0 {
		hostPathBytes = WorstCaseMountHostPathBytes
	}

	root := strings.Repeat("x", hostPathBytes)
	points := make([]containerdMountPoint, 0, 24)
	for _, fixed := range nodeContainerSystemMounts(runtimeName, opts) {
		source := fixed.source
		if !fixed.namedVolume {
			source = root + fixed.source
		}
		mode := "rw"
		if fixed.readOnly {
			mode = "ro"
		}
		point := containerdMountPoint{
			Destination: fixed.target,
			Mode:        mode,
			RW:          !fixed.readOnly,
		}
		if fixed.namedVolume {
			point.Type = "volume"
			point.Name = source
		} else {
			point.Type = "bind"
			point.Source = source
		}
		points = append(points, point)
	}
	for _, extra := range opts.ExtraMounts {
		points = append(points, mountDescriptorPoint(extra))
	}
	for _, sandboxMount := range sandboxMounts {
		points = append(points, bindMountPoint(
			budgetAbsoluteSource(sandboxMount.Source, root),
			path.Clean(sandboxMount.Target),
			sandboxMount.ReadOnly,
		))
	}
	for _, mount := range workspaceBudgetMountsAtWithEphemeralControlDirs(
		root, writablePaths, ephemeralPaths, ephemeralControlDirNames(opts.RoleMountRoot),
	) {
		points = append(points, mountBudgetPoint(mount))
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
		points = append(points, mountDescriptorPoint(mount))
	}
	return renderedMountPointBudget(points)
}

// mountDescriptorPoint encodes one resolved mount descriptor into the exact containerd mount
// point nerdctl serializes. Explicit extra mounts and rendered mounts share this encoder so a
// resolved named volume keeps its name, source path, and local driver in budget accounting.
func mountDescriptorPoint(mount MountDescriptor) containerdMountPoint {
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
	return point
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
	return ValidateNerdctlMountBudgetForDriver(runtimeName, "", sandboxMounts, writablePaths, hostPathBytes, NodeContainerMountOptions{})
}

// ValidateNerdctlMountBudgetForDriver is the driver-aware variant used by the planner: only the
// effective nerdctl CLI (the isolated-kernel default, or an explicit driver = "nerdctl") stores
// mounts in the nerdctl/mounts label.
func ValidateNerdctlMountBudgetForDriver(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths []string, hostPathBytes int, opts NodeContainerMountOptions) error {
	return ValidateNerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver, sandboxMounts, writablePaths, nil, hostPathBytes, opts)
}

// ValidateNerdctlMountBudgetForDriverWithEphemeral validates the nerdctl mount budget including
// ephemeral_writable_paths mounts.
func ValidateNerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver string, sandboxMounts []MountSpec, writablePaths, ephemeralPaths []string, hostPathBytes int, opts NodeContainerMountOptions) error {
	if !NerdctlMountBudgetAppliesForDriver(runtimeName, driver) {
		return nil
	}
	budget := NerdctlMountBudgetForDriverWithEphemeral(runtimeName, driver, sandboxMounts, writablePaths, ephemeralPaths, hostPathBytes, opts)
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
	source   string
	target   string
	readOnly bool
}

func clampDistinctHarnessMounts(count int) int {
	if count <= 0 {
		return minDualRootHarnessMounts
	}
	if count > maxDualRootHarnessMounts {
		return maxDualRootHarnessMounts
	}
	return count
}

func dualRootSystemMountPoints(runtimeName, root string, opts DualRootMountBudgetOptions) []containerdMountPoint {
	points := []containerdMountPoint{
		bindMountPoint(root+"/sofa-ro", "/.sofa/ro", true),
		bindMountPoint(root+"/sofa-rw", "/.sofa/rw", false),
	}
	for index := 0; index < clampDistinctHarnessMounts(opts.DistinctHarnesses); index++ {
		points = append(points, bindMountPoint(
			worstCaseHarnessHostDir(index),
			"/.sofa/harness/h"+strconv.Itoa(index),
			true,
		))
	}
	if opts.HasContainerNesting {
		points = append(points, dualRootNestingVolumeMountPoints(runtimeName)...)
	}
	return points
}

func worstCaseHarnessHostDir(index int) string {
	slot := "/h" + strconv.Itoa(index)
	return strings.Repeat("h", worstCaseHarnessHostPathBytes-len(slot)) + slot
}

func dualRootNestingVolumeMountPoints(runtimeName string) []containerdMountPoint {
	tmpVolume := "sofa-tmp-" + syntheticNestingVolumeSuffix
	if IsIsolatedKernelRuntime(runtimeName) {
		return []containerdMountPoint{namedVolumeMountPoint(tmpVolume, "/tmp")}
	}
	sockVolume := "sofa-sock-" + syntheticNestingVolumeSuffix
	return []containerdMountPoint{
		namedVolumeMountPoint(sockVolume, "/.sofa/engine"),
		namedVolumeMountPoint(tmpVolume, "/tmp"),
	}
}

func bindMountPoint(source, target string, readOnly bool) containerdMountPoint {
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	return containerdMountPoint{
		Type:        "bind",
		Source:      source,
		Destination: target,
		Mode:        mode,
		RW:          !readOnly,
	}
}

func namedVolumeMountPoint(volumeName, target string) containerdMountPoint {
	return containerdMountPoint{
		Type:        "volume",
		Name:        volumeName,
		Source:      NerdctlNamedVolumeMountPath(volumeName),
		Destination: target,
		Driver:      "local",
		Mode:        "rw",
		RW:          true,
	}
}

func mountBudgetPoint(mount mountBudgetMount) containerdMountPoint {
	mode := "rw"
	if mount.readOnly {
		mode = "ro"
	}
	return containerdMountPoint{
		Type:        "bind",
		Source:      mount.source,
		Destination: mount.target,
		Mode:        mode,
		RW:          !mount.readOnly,
	}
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

// nodeContainerSystemMounts returns the fixed mounts of the shared node container plus the
// caller-declared role mounts. Sources are suffixes under the per-execution root except explicit
// named volumes.
func nodeContainerSystemMounts(runtimeName string, opts NodeContainerMountOptions) []nodeContainerSystemMount {
	mounts := []nodeContainerSystemMount{
		{source: "/bundle", target: "/.sofa/bundle", readOnly: true},
		{source: "/imports", target: "/.sofa/imports", readOnly: true},
		{source: "/artifacts", target: "/.sofa/artifacts"},
		{source: "/skills", target: "/.sofa/skills", readOnly: true},
		{source: "/tools", target: "/.sofa/tools", readOnly: true},
		{source: "/tool-ipc", target: "/.sofa/tool-ipc"},
	}
	roleMountRoot := strings.TrimSpace(opts.RoleMountRoot)
	if roleMountRoot == "" {
		roleMountRoot = defaultNodeContainerRoleRoot
	}
	roleMountRoot = path.Clean(roleMountRoot)
	if len(opts.RoleNames) > 0 && roleMountRoot != "." {
		seenRoles := make(map[string]struct{}, len(opts.RoleNames))
		for _, rawRole := range opts.RoleNames {
			role := strings.TrimSpace(rawRole)
			if role == "" {
				continue
			}
			if _, duplicate := seenRoles[role]; duplicate {
				continue
			}
			seenRoles[role] = struct{}{}
			mounts = append(mounts,
				nodeContainerSystemMount{source: "/harness/" + role, target: path.Join(roleMountRoot, "harness", role), readOnly: true},
				nodeContainerSystemMount{source: "/" + role + "-session-store", target: path.Join(roleMountRoot, "session-store", role)},
			)
		}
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

// workspaceBudgetMounts preserves the legacy estimator's historical workspace-root accounting:
// it treats root as the workspace source. Dual-root callers use workspaceBudgetMountsAt with the
// modeled <execRoot>/workspace root.
func workspaceBudgetMounts(root string, writablePaths []string) []mountBudgetMount {
	return workspaceBudgetMountsAt(root, writablePaths)
}

// workspaceBudgetMountsAt mirrors ComputeWorkspaceMounts for the branches that matter to the
// budget: nil writable_paths keeps the workspace writable, an explicit empty list makes it
// read-only, and non-empty lists mount /workspace read-only plus one rw submount per distinct
// top-level directory. A root-level wildcard falls back to the full writable workspace.
func workspaceBudgetMountsAt(workspaceRoot string, writablePaths []string) []mountBudgetMount {
	return workspaceBudgetMountsAtWithEphemeral(workspaceRoot, writablePaths, nil)
}

// workspaceBudgetMountsAtWithEphemeral mirrors ComputeWorkspaceMountsWithEphemeral for budget
// accounting: ephemeral globs narrow to their deepest literal directory and deduplicate by target.
func workspaceBudgetMountsAtWithEphemeral(workspaceRoot string, writablePaths, ephemeralPaths []string) []mountBudgetMount {
	return workspaceBudgetMountsAtWithEphemeralControlDirs(
		workspaceRoot, writablePaths, ephemeralPaths, ephemeralControlDirNames(""),
	)
}

func workspaceBudgetMountsAtWithEphemeralControlDirs(workspaceRoot string, writablePaths, ephemeralPaths, controlDirs []string) []mountBudgetMount {
	workspace := mountBudgetMount{source: workspaceRoot, target: defaultContainerWorkspaceTarget}
	git := mountBudgetMount{source: path.Join(workspaceRoot, ".git"), target: defaultContainerWorkspaceTarget + "/.git", readOnly: true}
	if writablePaths == nil {
		return []mountBudgetMount{workspace, git}
	}
	fullWorkspace := []mountBudgetMount{workspace, git}
	if len(writablePaths) == 0 {
		ephemeralMounts, fallback := ephemeralBudgetSubMounts(workspaceRoot, ephemeralPaths, controlDirs)
		if fallback {
			return fullWorkspace
		}
		workspace.readOnly = true
		mounts := make([]mountBudgetMount, 0, 2+len(ephemeralMounts))
		mounts = append(mounts, workspace)
		mounts = append(mounts, ephemeralMounts...)
		return mounts
	}

	seen := make(map[string]struct{}, len(writablePaths)+len(ephemeralPaths))
	subMounts := make([]mountBudgetMount, 0, len(writablePaths)+len(ephemeralPaths))
	for _, raw := range writablePaths {
		first := writableTopLevel(raw)
		if first == "." || hasGlobMeta(first) {
			return fullWorkspace
		}
		target := defaultContainerWorkspaceTarget + "/" + first
		if _, duplicate := seen[target]; duplicate {
			continue
		}
		seen[target] = struct{}{}
		subMounts = append(subMounts, mountBudgetMount{
			source: path.Join(workspaceRoot, first),
			target: target,
		})
	}
	ephemeralMounts, fallback := ephemeralBudgetSubMounts(workspaceRoot, ephemeralPaths, controlDirs)
	if fallback {
		return fullWorkspace
	}
	for _, mount := range ephemeralMounts {
		if _, duplicate := seen[mount.target]; duplicate {
			continue
		}
		seen[mount.target] = struct{}{}
		subMounts = append(subMounts, mount)
	}
	workspace.readOnly = true
	return append(append([]mountBudgetMount{workspace}, subMounts...), git)
}

func ephemeralBudgetSubMounts(workspaceRoot string, ephemeralPaths, controlDirs []string) ([]mountBudgetMount, bool) {
	if len(ephemeralPaths) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{}, len(ephemeralPaths))
	mounts := make([]mountBudgetMount, 0, len(ephemeralPaths))
	for _, raw := range ephemeralPaths {
		literal, fallback := ephemeralBudgetRoot(raw, controlDirs)
		if fallback {
			return nil, true
		}
		target := defaultContainerWorkspaceTarget + "/" + literal
		if _, duplicate := seen[target]; duplicate {
			continue
		}
		seen[target] = struct{}{}
		mounts = append(mounts, mountBudgetMount{
			source: path.Join(workspaceRoot, literal),
			target: target,
		})
	}
	return mounts, false
}

func ephemeralBudgetRoot(pattern string, controlDirs []string) (string, bool) {
	cleaned := strings.ReplaceAll(strings.TrimSpace(pattern), `\`, "/")
	if cleaned == "" || strings.HasPrefix(cleaned, "/") || (len(cleaned) >= 2 && cleaned[1] == ':') {
		return "", true
	}
	for _, segment := range strings.Split(cleaned, "/") {
		if segment == ".." || pathTouchesEphemeralControlDir(segment, controlDirs) {
			return "", true
		}
	}
	cleaned = strings.TrimPrefix(cleaned, "./")
	literal := make([]string, 0, 4)
	for _, segment := range strings.Split(cleaned, "/") {
		if segment == "" || segment == "." {
			continue
		}
		if hasGlobMeta(segment) {
			if len(literal) == 0 {
				return "", true
			}
			return strings.Join(literal, "/"), false
		}
		literal = append(literal, segment)
	}
	if len(literal) == 0 {
		return "", true
	}
	return strings.Join(literal, "/"), false
}

func ephemeralControlDirNames(containerRoot string) []string {
	names := []string{".git", ".nib"}
	seen := map[string]struct{}{".git": {}, ".nib": {}}
	add := func(root string) {
		base := path.Base(strings.TrimSpace(root))
		if base == "" || base == "." || base == "/" {
			return
		}
		if _, ok := seen[base]; ok {
			return
		}
		seen[base] = struct{}{}
		names = append(names, base)
	}
	if strings.TrimSpace(containerRoot) == "" {
		containerRoot = defaultNodeContainerRoleRoot
	}
	add(containerRoot)
	return names
}

func pathTouchesEphemeralControlDir(relPath string, controlDirs []string) bool {
	for _, segment := range strings.Split(relPath, "/") {
		for _, controlDir := range controlDirs {
			if strings.EqualFold(segment, controlDir) {
				return true
			}
		}
	}
	return false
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
