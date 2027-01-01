package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

const (
	// DefaultContainerWorkingDir is the container workspace mount and default working directory.
	DefaultContainerWorkingDir = "/workspace"
	// DefaultContainerRoot is the domain-neutral workspace-external container system root.
	DefaultContainerRoot = "/.nib"
	// DefaultContainerHomeDir is the default HOME directory rendered into managed containers.
	DefaultContainerHomeDir = "/tmp/nib-home"
	// ContainerPluginPort is the fixed TCP port listened on inside containers on non-Linux hosts.
	ContainerPluginPort = 19500
	// compat: legacy /.sofa runtime path retained for nested-engine callers.
	// ContainerNestingSocketDir is the directory shared by the sidecar engine and its clients.
	ContainerNestingSocketDir = "/.sofa/engine"
	// ContainerNestingSocketPath is the nested engine daemon socket path inside containers.
	ContainerNestingSocketPath = "/.sofa/engine/engine.sock"
	// ContainerNestingSocketURI is the nested engine daemon socket URI exposed to clients.
	ContainerNestingSocketURI = "unix:///.sofa/engine/engine.sock"
	// compat: legacy /.sofa runtime path retained for Stage 16 dual-root plugin callers.
	// ContainerPluginDir is the shared go-plugin socket directory mounted into managed containers
	// on Linux hosts so every session can create a fresh socket without a restart.
	ContainerPluginDir = "/.sofa/rw/plugin"
	// compat: legacy Stage 16 dual-root paths retained for sofa role-mount callers.
	// ContainerHarnessDir, ContainerSkillsDir, ContainerToolsDir and ContainerSessionStoreDir are
	// the in-container roots of the per-role trees mounted into a shared node container.
	ContainerHarnessDir      = "/.sofa/harness"
	ContainerSkillsDir       = "/.sofa/ro/skills"
	ContainerToolsDir        = "/.sofa/ro/tools"
	ContainerSessionStoreDir = "/.sofa/rw/session-store"
	// ContainerNibRORoot and ContainerNibRWRoot are the two dual security-domain roots of the
	// shared node container. Read-only runtime inputs live under <ContainerRoot>/ro and writable
	// state lives under <ContainerRoot>/rw.
	// compat: legacy sofa container root retained as the default dual-root constant.
	ContainerNibRORoot = "/.sofa/ro"
	ContainerNibRWRoot = "/.sofa/rw"
	// compat: legacy Stage 16 constant names retained for sofa callers.
	ContainerSofaRORoot = ContainerNibRORoot
	// compat: legacy Stage 16 constant names retained for sofa callers.
	ContainerSofaRWRoot = ContainerNibRWRoot
	// Canonical read-only subtree paths under ContainerNibRORoot.
	ContainerROBundleDir        = ContainerNibRORoot + "/bundle"
	ContainerROImportsDir       = ContainerNibRORoot + "/imports"
	ContainerROSkillsDir        = ContainerNibRORoot + "/skills"
	ContainerROToolsDir         = ContainerNibRORoot + "/tools"
	ContainerROPreviousEpochDir = ContainerNibRORoot + "/prev_epoch"
	ContainerROEngineTLSDir     = ContainerNibRORoot + "/engine-tls"
	// Canonical writable subtree paths under ContainerNibRWRoot.
	ContainerRWArtifactsDir    = ContainerNibRWRoot + "/artifacts"
	ContainerRWSessionStoreDir = ContainerNibRWRoot + "/session-store"
	ContainerRWToolIPCDir      = ContainerNibRWRoot + "/tool-ipc"
	ContainerRWPluginDir       = ContainerNibRWRoot + "/plugin"
	// compat: legacy Stage 16 dual-root path retained for sofa role-mount callers.
	// ContainerToolIPCDir is the workspace-external root of the out-of-band tool result channel.
	// It is mounted writable but never part of the workspace, so a tool can hand a structured
	// result back without it ever entering a commit or a QC diff.
	ContainerToolIPCDir = "/.sofa/rw/tool-ipc"
	// compat: legacy Stage 16 dual-root path retained for sofa role-mount callers.
	// ContainerPreviousEpochDir is the read-only previous-baseline reference root mounted into a
	// shared node container. It contains workspace/ and artifacts/ for the rework's prior attempt.
	ContainerPreviousEpochDir = "/.sofa/ro/prev_epoch"
	// CommandResultOutputLimit bounds the trailing output captured for a passed command.
	CommandResultOutputLimit = 8 << 10
)

// ContainerHarnessSlotDir returns the deduplicated read-only harness mount path for slot index.
func ContainerHarnessSlotDir(index int) string {
	return ContainerHarnessDir + "/h" + strconv.Itoa(index)
}

// NodeContainerBlockingScript is the long-lived PID 1 of a node container: it traps
// TERM/INT so a runtime stop/remove returns promptly, and otherwise sleeps forever.
const NodeContainerBlockingScript = "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"

// NodeContainerDualRootBlockingScript is the long-lived PID 1 of a dual-root node container when
// no compatibility symlinks are configured: it traps TERM/INT so a runtime stop/remove returns
// promptly and otherwise sleeps forever.
const NodeContainerDualRootBlockingScript = "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"

const nodeContainerDualRootSymlinkScriptTemplate = "trap 'exit 0' TERM INT; if [ -w %[1]s ]; then for p in %[2]s; do dst=\"%[3]s/${p%%%%:*}\"; src=\"${p#*:}\"; if [ ! -e \"$dst\" ] || [ -L \"$dst\" ]; then ln -sfn \"$src\" \"$dst\" 2>/dev/null || true; fi; done; fi; while :; do sleep 3600 & wait $!; done"

// renderNodeContainerDualRootBlockingScript renders the dual-root blocking script with
// deterministic caller-supplied compatibility symlinks. Keys are symlink basenames under
// aliasRoot and values are targets relative to aliasRoot. Empty input returns the base script
// unchanged.
func renderNodeContainerDualRootBlockingScript(aliasRoot string, extraSymlinks map[string]string) string {
	if len(extraSymlinks) == 0 {
		return NodeContainerDualRootBlockingScript
	}
	if strings.TrimSpace(aliasRoot) == "" {
		aliasRoot = DefaultContainerRoot
	}
	aliases := make([]string, 0, len(extraSymlinks))
	for alias := range extraSymlinks {
		aliases = append(aliases, alias)
	}
	slices.Sort(aliases)
	pairs := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		pair := alias + ":" + extraSymlinks[alias]
		if !shellSafeSymlinkPair(pair) {
			pair = shellSingleQuote(pair)
		}
		pairs = append(pairs, pair)
	}
	escapedRoot := escapeShellDoubleQuoted(aliasRoot)
	testRoot := escapedRoot
	if !shellSafeContainerRoot(aliasRoot) {
		testRoot = `"` + escapedRoot + `"`
	}
	return fmt.Sprintf(nodeContainerDualRootSymlinkScriptTemplate, testRoot, strings.Join(pairs, " "), escapedRoot)
}

// shellSafeSymlinkPair reports whether an alias:target pair can be placed in a shell word list
// without quoting. Anything outside the conservative safe set is single-quoted so spaces and
// other POSIX path characters survive the for-loop word splitting intact.
func shellSafeSymlinkPair(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("/_.-:+@,", r):
		default:
			return false
		}
	}
	return true
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func escapeShellDoubleQuoted(value string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(value)
}

func shellSafeContainerRoot(value string) bool {
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("/._-:@+,=", r):
		default:
			return false
		}
	}
	return true
}

// Platform identifies the container engine target Linux OS/architecture pair.
type Platform = installer.Platform

// BindMount describes a host-to-container bind mount specification.
type BindMount struct {
	Source   string
	Target   string
	ReadOnly bool
	Overlay  bool
}

// FlagValue formats the mount for `-v` / `--volume`.
func (m BindMount) FlagValue() string {
	if m.Overlay {
		return m.Source + ":" + m.Target + ":O"
	}
	mode := "rw"
	if m.ReadOnly {
		mode = "ro"
	}
	return m.Source + ":" + m.Target + ":" + mode
}

// appendBindMountArg renders one bind mount using -v when the target can be represented by
// the colon-delimited volume grammar and falls back to Docker/Podman/nerdctl's structured
// --mount form when a valid POSIX target (or source) contains a colon.
func appendBindMountArg(args []string, mount BindMount) []string {
	if mount.Overlay {
		return append(args, "-v", mount.Source+":"+mount.Target+":O")
	}
	if !strings.Contains(mount.Target, ":") && !strings.Contains(mount.Source, ":") {
		return append(args, "-v", mount.FlagValue())
	}
	spec := "type=bind,source=" + mount.Source + ",target=" + mount.Target
	if mount.ReadOnly {
		spec += ",readonly"
	}
	return append(args, "--mount", spec)
}

// SessionMountLayout describes all non-secret container runtime flags and bind mounts.
// By design it never derives environment from the host process and exposes no arbitrary
// secret env map: only fixed non-sensitive variables, the validated ephemeral LLM proxy
// token, validated HandshakeEnv entries, and explicitly supplied Env (KEY=VALUE) entries
// for non-secret runtime plumbing are forwarded.
type SessionMountLayout struct {
	// Brand controls generated container, sidecar, network, volume, and diagnostic prefixes.
	// A zero Brand defaults to brand.DefaultNib().
	Brand             brand.Config
	Sandbox           sandboxspec.SandboxConfig
	HostOS            string
	ContainerName     string
	Detached          bool
	PublishPluginPort bool
	// ExtraPluginPorts are additional container ports published to a random loopback host port
	// when PublishPluginPort is true.
	ExtraPluginPorts  []int
	ForAgentSession   bool
	Entrypoint        string
	WorkingDir        string
	Args              []string
	HostWorkspaceDir  string
	ReadOnlyWorkspace bool
	WritablePaths     []string
	// EphemeralWritablePaths are workspace-relative write grants for attempt-local artifacts
	// (caches, dependency trees) that are mounted writable but excluded from persistent Git
	// staging, unauthorized checks, and require_clean_worktree snapshots.
	EphemeralWritablePaths []string
	BundleDir              string
	SkillsDir              string
	ImportsDir             string
	ArtifactsDir           string
	ReadOnlyArtifacts      bool
	ToolsDir               string
	HarnessDir             string
	SessionStoreDir        string
	PluginSocketDir        string
	// LLMProxySocketPath, LLMProxyToken, and LLMProxyUpstreamHost configure the optional
	// per-Attempt host UDS model egress gateway. All three are set together or all three
	// are empty; the socket is mounted read-only at ContainerLLMProxySocketPath.
	LLMProxySocketPath   string
	LLMProxyToken        string
	LLMProxyUpstreamHost string
	// PreviousEpochDir is the host root of the read-only previous-baseline reference. It is mounted
	// at ContainerPreviousEpochDir when non-empty.
	PreviousEpochDir string
	// ToolIPCDir is the host directory mounted at ContainerToolIPCDir: the workspace-external
	// per-call result channel. It is deliberately excluded from ReadOnlyWorkspace handling.
	ToolIPCDir string
	// ContainerRoot is the in-container root under which runtime system mounts are derived.
	// Empty defaults to DefaultContainerRoot.
	ContainerRoot string
	// HomeDir is the in-container HOME directory. Empty defaults to DefaultContainerHomeDir.
	HomeDir string
	// ExtraMounts are runtime-managed additional bind mounts rendered after the system mounts
	// and before the LLM proxy mount.
	ExtraMounts          []BindMount
	NestingStorageVolume string
	// NestingEnv carries the dispatch-resolved container_nesting env_refs values. It is
	// forwarded only to the nesting Sidecar container, never to the primary container.
	NestingEnv   map[string]string
	HandshakeEnv []string
	Env          []string
	// AllocatedDevices are the concrete devices leased to this execution. Empty preserves the
	// unconstrained behaviour; each NVIDIA GPU becomes one CDI --device flag.
	AllocatedDevices []model.AllocatedDevice
	// RoleMounts are additional non-role-scoped bind mounts rendered after the single-role
	// system mounts and before the workspace mounts. A shared node container uses them to carry
	// multiple role-scoped harness/skills/tools/session-store trees at once.
	RoleMounts []BindMount
	// ExtraSymlinks are best-effort compatibility symlinks created under the validated dual-root
	// alias root (the shared parent of the dual-root mount targets) by the dual-root blocking
	// script. Keys are symlink basenames and values are targets relative to that root.
	ExtraSymlinks map[string]string
	// SharedNodeContainer marks the single long-lived node container whose PID 1 must be the
	// NodeContainerBlockingScript itself: --init is omitted so catatonit never pushes the keeper
	// shell to PID 2 (ReapProcesses spares only PID 1). Other detached containers keep --init.
	SharedNodeContainer bool
	// NibRORootDir and NibRWRootDir are the host roots of the dual security-domain mount model.
	// When both are non-empty they are mounted at <ContainerRoot>/ro:ro and <ContainerRoot>/rw:rw
	// and replace every legacy per-subtree system mount. Setting exactly one is an error.
	NibRORootDir string
	NibRWRootDir string
	// compat: legacy Stage 16 field names retained for sofa callers.
	SofaRORootDir string
	// compat: legacy Stage 16 field names retained for sofa callers.
	SofaRWRootDir string
}

// brandConfig returns the layout's effective brand configuration.
func (layout SessionMountLayout) brandConfig() brand.Config {
	if layout.Brand == (brand.Config{}) {
		return brand.DefaultNib()
	}
	return layout.Brand.WithDefaults()
}

// isDualRoot reports whether the layout enables the dual security-domain root mount model.
func (layout SessionMountLayout) isDualRoot() bool {
	return strings.TrimSpace(layout.nibRORootDir()) != "" && strings.TrimSpace(layout.nibRWRootDir()) != ""
}

// validateDualRootConfig rejects a half-configured dual-root layout instead of silently falling
// back to the legacy per-subtree mounts.
func (layout SessionMountLayout) validateDualRootConfig() error {
	return validateDualRootDirs(layout.nibRORootDir(), layout.nibRWRootDir())
}

// nibRORootDir resolves the read-only dual-root host directory, preferring the current field and
// falling back to the legacy compat field.
func (layout SessionMountLayout) nibRORootDir() string {
	if strings.TrimSpace(layout.NibRORootDir) != "" {
		return layout.NibRORootDir
	}
	return layout.SofaRORootDir // compat: legacy Stage 16 field fallback
}

// nibRWRootDir resolves the read-write dual-root host directory, preferring the current field and
// falling back to the legacy compat field.
func (layout SessionMountLayout) nibRWRootDir() string {
	if strings.TrimSpace(layout.NibRWRootDir) != "" {
		return layout.NibRWRootDir
	}
	return layout.SofaRWRootDir // compat: legacy Stage 16 field fallback
}

// brandedDualRootTargets derives the container dual-root mount targets from containerRoot using
// the brand default when containerRoot is blank.
func brandedDualRootTargets(containerRoot string) (string, string) {
	root := brand.Config{ContainerRootDir: strings.TrimSpace(containerRoot)}.WithDefaults().ContainerRootDir
	cleaned := strings.TrimRight(root, "/")
	if cleaned == "" {
		cleaned = brand.DefaultNib().ContainerRootDir
	}
	return path.Join(cleaned, "ro"), path.Join(cleaned, "rw")
}

// validateDualRootDirs fails when exactly one of the two dual-root host directories is set.
func validateDualRootDirs(nibRORootDir, nibRWRootDir string) error {
	hasRO := strings.TrimSpace(nibRORootDir) != ""
	hasRW := strings.TrimSpace(nibRWRootDir) != ""
	if hasRO != hasRW {
		return errors.New("dual-root mount layout requires both NibRORootDir and NibRWRootDir")
	}
	return nil
}

// NormalizeContainerRoot validates and cleans a workspace-external container system root.
// An empty value selects DefaultContainerRoot. Non-empty values must be clean POSIX absolute
// paths that cannot escape through traversal or collide with the workspace mount.
func NormalizeContainerRoot(raw string) (string, error) {
	if raw == "" {
		return DefaultContainerRoot, nil
	}
	if containsPathControlOrSpace(raw) {
		return "", fmt.Errorf("container root %q must not contain control characters or whitespace", raw)
	}
	if strings.Contains(raw, `\`) {
		return "", fmt.Errorf("container root %q must use '/' separators", raw)
	}
	if !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("container root %q must be an absolute POSIX path", raw)
	}
	for _, segment := range strings.Split(raw, "/") {
		if segment == ".." {
			return "", fmt.Errorf("container root %q must not contain traversal segments", raw)
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" {
		return "", fmt.Errorf("container root %q must not be the filesystem root", raw)
	}
	if cleaned == DefaultContainerWorkingDir || strings.HasPrefix(cleaned, DefaultContainerWorkingDir+"/") {
		return "", fmt.Errorf("container root %q must not collide with %s", raw, DefaultContainerWorkingDir)
	}
	return cleaned, nil
}

// ContainerPluginDirForRoot returns the in-container go-plugin socket directory for containerRoot.
// An empty root selects DefaultContainerRoot; an invalid root fails closed to the default.
func ContainerPluginDirForRoot(containerRoot string) string {
	root, err := NormalizeContainerRoot(containerRoot)
	if err != nil {
		root = DefaultContainerRoot
	}
	return path.Join(root, "plugin")
}

// normalizeHomeDir validates and cleans the in-container HOME directory. An empty value selects
// DefaultContainerHomeDir. Non-empty values must be clean POSIX absolute paths without control
// characters or whitespace.
func normalizeHomeDir(raw string) (string, error) {
	if raw == "" {
		return DefaultContainerHomeDir, nil
	}
	if containsPathControlOrSpace(raw) {
		return "", fmt.Errorf("container home directory %q must not contain control characters or whitespace", raw)
	}
	if strings.Contains(raw, `\`) {
		return "", fmt.Errorf("container home directory %q must use '/' separators", raw)
	}
	if !strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("container home directory %q must be an absolute POSIX path", raw)
	}
	if path.Clean(raw) != raw || raw == "/" {
		return "", fmt.Errorf("container home directory %q must be a clean absolute path", raw)
	}
	return raw, nil
}

func containsPathControlOrSpace(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// ManagedContainerSpec describes a single long-lived managed container owned by the runtime.
type ManagedContainerSpec struct {
	// Brand controls generated container, sidecar, network, volume, and diagnostic prefixes.
	// A zero Brand defaults to brand.DefaultNib(); sofa callers pass brand.DefaultSofa().
	Brand             brand.Config
	ContainerName     string
	Sandbox           sandboxspec.SandboxConfig
	HostOS            string
	HostWorkspaceDir  string
	WorkingDir        string
	Entrypoint        string // empty defaults to "/bin/sh"
	ReadOnlyWorkspace bool
	WritablePaths     []string
	// EphemeralWritablePaths are mounted writable under /workspace but never persisted.
	EphemeralWritablePaths []string
	ContainerRoot          string // empty defaults to DefaultContainerRoot ("/.nib"); sofa passes "/.sofa"
	HomeDir                string // empty defaults to DefaultContainerHomeDir ("/tmp/nib-home")
	PluginSocketDir        string // used on non-isolated Linux containers when !PublishPluginPort
	SystemMounts           []BindMount
	// DualRootLayout explicitly selects the dual security-domain root layout. When true,
	// SystemMounts must include one read-only mount at <ContainerRoot>/ro and one read-write mount
	// at <ContainerRoot>/rw; the generic path never infers this mode from bind targets.
	DualRootLayout bool
	RoleMounts     []BindMount
	// ExtraSymlinks are caller-supplied best-effort compatibility symlinks rendered by the
	// dual-root blocking script. Keys are basenames and values are relative targets under the
	// shared parent of the validated dual-root mount targets.
	ExtraSymlinks        map[string]string
	ExtraPluginPorts     []int
	PublishPluginPort    bool
	LLMProxySocketPath   string
	LLMProxyToken        string
	LLMProxyUpstreamHost string
	NestingStorageVolume string
	NestingEnv           map[string]string
	AllocatedDevices     []model.AllocatedDevice
	Env                  map[string]string // rendered as KEY=VALUE sorted by key
}

// ManagedContainerHandle exposes the started managed container plus the optional nesting sidecar.
type ManagedContainerHandle struct {
	ContainerName        string
	HostPluginPort       int
	SidecarContainerName string
	// ExtraHostPluginPorts maps each extra container plugin port to the random host port the
	// runtime published for it. It is empty when no extra port was requested.
	ExtraHostPluginPorts map[int]int
}

// validateManagedPluginChannel enforces the go-plugin transport constraints for a managed
// container. An explicit PublishPluginPort request always selects TCP, while a host/runtime that
// requires TCP still rejects a UDS-only request. Returning false with no error means the
// container is pluginless or uses the bind-mounted unix socket directory on Linux.
func validateManagedPluginChannel(spec ManagedContainerSpec, hostOS string) (bool, error) {
	tcpRequired := RequiresTCPPluginTransport(hostOS, spec.Sandbox.Runtime)
	if spec.PublishPluginPort {
		return true, nil
	}
	if strings.TrimSpace(spec.PluginSocketDir) == "" {
		return false, nil
	}
	if tcpRequired {
		return false, fmt.Errorf(
			"managed container on host OS %q with runtime %q must publish the plugin port %d (the go-plugin channel is required)",
			hostOS, spec.Sandbox.Runtime, ContainerPluginPort)
	}
	return false, nil
}

// applyManagedSystemMounts validates the caller-supplied system bind mounts and maps them onto
// the layout. The generic path preserves every mount in order as an ExtraMount. Only an explicit
// DualRootLayout request promotes the canonical read-only and read-write roots to the dual-root
// fields so the existing 2+K mount planner and isolated-kernel TLS staging keep working.
func applyManagedSystemMounts(layout *SessionMountLayout, mounts []BindMount, dualRoot bool, extraSymlinks map[string]string, rootOmitted bool) error {
	extra := make([]BindMount, 0, len(mounts))
	for _, mount := range mounts {
		normalized, err := normalizeManagedSystemMount(mount)
		if err != nil {
			return err
		}
		extra = append(extra, normalized)
	}
	if !dualRoot {
		layout.ExtraMounts = extra
		return nil
	}
	roTarget, rwTarget := brandedDualRootTargets(layout.ContainerRoot)
	roIndex, rwIndex := dualRootSystemMountIndexes(extra, roTarget, rwTarget)
	if (roIndex < 0 || rwIndex < 0) && rootOmitted {
		legacyRO, legacyRW := ContainerNibRORoot, ContainerNibRWRoot
		legacyROIndex, legacyRWIndex := dualRootSystemMountIndexes(extra, legacyRO, legacyRW)
		if legacyROIndex >= 0 && legacyRWIndex >= 0 {
			roIndex, rwIndex = legacyROIndex, legacyRWIndex
			layout.ContainerRoot = path.Dir(legacyRO)
		}
	}
	if roIndex < 0 || rwIndex < 0 {
		return errors.New("dual-root mount layout requires both read-only and read-write security roots")
	}
	layout.NibRORootDir = extra[roIndex].Source
	layout.NibRWRootDir = extra[rwIndex].Source
	layout.SofaRORootDir = layout.NibRORootDir // compat: legacy Stage 16 field mirror
	layout.SofaRWRootDir = layout.NibRWRootDir // compat: legacy Stage 16 field mirror
	if err := validateExtraSymlinks(extraSymlinks); err != nil {
		return err
	}
	layout.ExtraSymlinks = maps.Clone(extraSymlinks)
	aliasRoot, err := dualRootAliasRoot(extra[roIndex].Target, extra[rwIndex].Target)
	if err != nil {
		return err
	}
	layout.Args = []string{"-c", renderNodeContainerDualRootBlockingScript(aliasRoot, extraSymlinks)}
	layout.PluginSocketDir = ""
	layout.ExtraMounts = removeBindMountIndexes(extra, roIndex, rwIndex)
	return nil
}

// dualRootAliasRoot returns the parent directory of the validated dual-root mount destinations.
// Compatibility symlinks carry targets relative to that parent, so they must be created beside
// the mounted security roots rather than under an independent ContainerRoot default.
func dualRootAliasRoot(roTarget, rwTarget string) (string, error) {
	roParent := path.Dir(path.Clean(roTarget))
	rwParent := path.Dir(path.Clean(rwTarget))
	if roParent != rwParent || roParent == "/" || roParent == "." {
		return "", fmt.Errorf("dual-root mount targets %q and %q must share a parent directory", roTarget, rwTarget)
	}
	return roParent, nil
}

// validateExtraSymlinks enforces the documented ExtraSymlinks contract before the values are
// interpolated into the shell script: each key must be a basename and each value a clean relative
// POSIX target. Spaces and other ordinary filename characters remain valid.
func validateExtraSymlinks(extraSymlinks map[string]string) error {
	for _, alias := range slices.Sorted(maps.Keys(extraSymlinks)) {
		target := extraSymlinks[alias]
		if alias == "" || alias == "." || alias == ".." || strings.ContainsAny(alias, "/\\:") || containsControlRune(alias) {
			return fmt.Errorf("extra symlink alias %q must be a non-empty basename without path separators, colons, or control characters", alias)
		}
		if target == "" || strings.HasPrefix(target, "/") || strings.Contains(target, `\`) || containsControlRune(target) {
			return fmt.Errorf("extra symlink target %q for %q must be a non-empty relative POSIX path without control characters", target, alias)
		}
		for _, segment := range strings.Split(target, "/") {
			if segment == ".." {
				return fmt.Errorf("extra symlink target %q for %q must not contain traversal segments", target, alias)
			}
		}
	}
	return nil
}

func containsControlRune(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func normalizeManagedSystemMount(mount BindMount) (BindMount, error) {
	if strings.TrimSpace(mount.Source) == "" {
		return BindMount{}, fmt.Errorf("system mount source for %s is required", mount.Target)
	}
	target, err := normalizeContainerMountTarget(mount.Target)
	if err != nil {
		return BindMount{}, fmt.Errorf("system mount: %w", err)
	}
	if isReservedLLMProxyExactMount(target) {
		return BindMount{}, fmt.Errorf("mount target %q is reserved for the llm proxy", target)
	}
	return BindMount{
		Source:   mount.Source,
		Target:   target,
		ReadOnly: mount.ReadOnly,
	}, nil
}

// normalizeManagedRoleMounts validates and normalizes role mount targets identically to the
// launcher so mount descriptors and rendered argv always agree.
func normalizeManagedRoleMounts(mounts []BindMount) ([]BindMount, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	normalized := make([]BindMount, 0, len(mounts))
	for _, mount := range mounts {
		target, err := normalizeContainerMountTarget(mount.Target)
		if err != nil {
			return nil, fmt.Errorf("role mount: %w", err)
		}
		normalized = append(normalized, BindMount{
			Source:   mount.Source,
			Target:   target,
			ReadOnly: mount.ReadOnly,
		})
	}
	return normalized, nil
}

func dualRootSystemMountIndexes(mounts []BindMount, roTarget, rwTarget string) (int, int) {
	roIndex, rwIndex := -1, -1
	for index, mount := range mounts {
		switch {
		case mount.Target == roTarget && mount.ReadOnly:
			roIndex = index
		case mount.Target == rwTarget && !mount.ReadOnly:
			rwIndex = index
		}
	}
	return roIndex, rwIndex
}

func removeBindMountIndexes(mounts []BindMount, indexes ...int) []BindMount {
	drop := make(map[int]struct{}, len(indexes))
	for _, index := range indexes {
		drop[index] = struct{}{}
	}
	out := make([]BindMount, 0, len(mounts)-len(indexes))
	for index, mount := range mounts {
		if _, skip := drop[index]; skip {
			continue
		}
		out = append(out, mount)
	}
	return out
}

// renderManagedContainerEnv validates and deterministically renders Env as KEY=VALUE entries
// sorted by key so the container argv is stable across map iteration order.
func renderManagedContainerEnv(env map[string]string) ([]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if err := validateManagedEnvKey(key); err != nil {
			return nil, err
		}
	}
	rendered := make([]string, 0, len(keys))
	for _, key := range keys {
		rendered = append(rendered, key+"="+env[key])
	}
	if err := validateLLMProxyReservedEnv(rendered); err != nil {
		return nil, err
	}
	return rendered, nil
}

func validateManagedEnvKey(key string) error {
	if key == "" {
		return errors.New("managed container env key must not be empty")
	}
	for _, r := range key {
		if r == '=' || r == 0 || unicode.IsControl(r) {
			return fmt.Errorf("managed container env key %q must not contain '=', NUL, or control characters", key)
		}
	}
	return nil
}

// ExecResult captures the stdout, stderr, and exit code of a container exec invocation.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CommandSpec describes one deterministic command executed by RunCommands.
type CommandSpec struct {
	Name                 string
	Command              []string
	WorkingDir           string
	Timeout              string
	ExpectExitCode       int
	RequireCleanWorktree bool
}

// CommandBatchSpec configures the container environment and mounts for RunCommands.
type CommandBatchSpec struct {
	Sandbox sandboxspec.SandboxConfig
	// EphemeralWritablePaths are workspace-relative write grants excluded from
	// require_clean_worktree snapshots and persistent staging.
	EphemeralWritablePaths []string
	Commands               []CommandSpec
	HostWorkspaceDir       string
	// ContainerName, when non-empty, makes RunCommands execute every command inside the
	// already-running node container instead of starting one short-lived container per command.
	ContainerName string
	// ContainerPrefix names short-lived containers. Empty defaults to "nib-cmd-"; only
	// [a-z0-9-] is allowed and path separators or whitespace are rejected.
	ContainerPrefix string
	// ContainerRoot is the in-container root. Empty defaults to DefaultContainerRoot ("/.nib").
	ContainerRoot string
	// ContainerBundleRoot is the in-container bundle mount. Empty defaults to
	// NormalizeContainerRoot(ContainerRoot) + "/bundle".
	ContainerBundleRoot  string
	BundleDir            string
	ImportsDir           string
	ArtifactsDir         string
	HostOS               string
	NestingStorageVolume string
	// NestingEnv carries the dispatch-resolved container_nesting env_refs values that are
	// forwarded exclusively to a short-lived nesting Sidecar container.
	NestingEnv map[string]string
	// AllocatedDevices drives both the container CDI flags and the host CUDA_VISIBLE_DEVICES
	// overlay, so a command can never see a card the worker was not leased.
	AllocatedDevices []model.AllocatedDevice
	// Results, when non-nil, receives one entry per command that passed, carrying its trailing
	// output.
	Results *[]CommandRunResult
}

// DefaultCommandContainerPrefix is the container-name prefix used when CommandBatchSpec leaves
// ContainerPrefix empty.
const DefaultCommandContainerPrefix = "nib-cmd-"

// ResolveCommandContainerPrefix validates a command container prefix. Empty selects
// DefaultCommandContainerPrefix; non-empty values may contain only [a-z0-9-].
func ResolveCommandContainerPrefix(prefix string) (string, error) {
	if prefix == "" {
		return DefaultCommandContainerPrefix, nil
	}
	for _, r := range prefix {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return "", fmt.Errorf("command container prefix %q must contain only [a-z0-9-]", prefix)
	}
	return prefix, nil
}

// CommandRunResult captures the trailing output of one passed command so a caller can report
// what the command printed without re-running it.
type CommandRunResult struct {
	Name       string
	ExitCode   int
	OutputTail string
}

// CommandFailure captures deterministic evidence when a command fails, times out, or leaves
// workspace modifications under require_clean_worktree = true.
type CommandFailure struct {
	CommandName string
	Command     []string
	ExitCode    int
	Expected    int
	Stdout      string
	Stderr      string
	DirtyPaths  []string
	TimedOut    bool
	// Message carries an actionable explanation for synthetic failures that exit as expected
	// (for example, `go test -run` matching zero tests). It is empty for ordinary exit-code,
	// timeout, and clean-tree failures.
	Message string
}

// Engine abstracts container platform detection, in-container exec, and deterministic commands.
type Engine interface {
	DetectPlatform(ctx context.Context) (Platform, error)
	Exec(ctx context.Context, containerName, workDir string, command []string, env map[string]string, stdin io.Reader) (ExecResult, error)
	RunCommands(ctx context.Context, spec CommandBatchSpec) (*CommandFailure, error)
	// StartManagedContainer starts a single long-lived managed container. It is called at most
	// once per execution and never for host-runtime workers.
	StartManagedContainer(ctx context.Context, spec ManagedContainerSpec) (ManagedContainerHandle, error)
	// ReapProcesses SIGKILLs every process inside the container except PID 1 and the reap
	// command itself (own PID and its ancestor chain).
	ReapProcesses(ctx context.Context, containerName string) error
	// StopManagedContainer removes the container and releases its optional nesting sidecar and
	// temporary volumes. Stopping an absent container is not an error.
	StopManagedContainer(ctx context.Context, containerName string) error
}

// VolumeManager manages runtime-native named volumes used by nested container sidecars.
type VolumeManager interface {
	CreateVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error
	RemoveVolume(ctx context.Context, sandbox sandboxspec.SandboxConfig, name string) error
}

// ComputeWorkspaceMounts calculates the /workspace and /workspace/.git bind mounts according to
// Stage 2 isolation rules:
//   - ReadOnlyWorkspace == true: single /workspace:ro mount.
//   - WritablePaths == nil: /workspace:rw + /workspace/.git:ro (if .git exists).
//   - len(WritablePaths) == 0: single /workspace:ro mount (forbids all writes).
//   - Non-empty WritablePaths: mounts /workspace:ro plus deduplicated :rw submounts for literal
//     top-level directories (auto-creating missing directories safely) and existing root files;
//     falls back to /workspace:rw + /workspace/.git:ro for root-level wildcards or missing root files.
func ComputeWorkspaceMounts(hostWorkspace string, readOnlyWorkspace bool, writablePaths []string) ([]BindMount, error) {
	return ComputeWorkspaceMountsWithEphemeral(hostWorkspace, readOnlyWorkspace, writablePaths, nil)
}

// ComputeWorkspaceMountsWithEphemeral calculates workspace mounts while keeping persistent
// writable_paths and ephemeral_writable_paths as independent scopes. Each ephemeral glob is
// narrowed to its deepest literal root (for example web/node_modules/** mounts only
// /workspace/web/node_modules:rw), leaving the workspace and sibling directories read-only.
// Ephemeral roots are validated fail-closed against traversal and symlink escapes.
func ComputeWorkspaceMountsWithEphemeral(
	hostWorkspace string,
	readOnlyWorkspace bool,
	writablePaths, ephemeralPaths []string,
) ([]BindMount, error) {
	return ComputeWorkspaceMountsWithEphemeralWithControlDirs(
		hostWorkspace, readOnlyWorkspace, writablePaths, ephemeralPaths, ReservedControlDirNames(brand.Config{}),
	)
}

// ComputeWorkspaceMountsWithEphemeralForBrand is ComputeWorkspaceMountsWithEphemeral using the
// active brand's reserved control directories.
func ComputeWorkspaceMountsWithEphemeralForBrand(
	hostWorkspace string,
	readOnlyWorkspace bool,
	writablePaths, ephemeralPaths []string,
	cfg brand.Config,
) ([]BindMount, error) {
	return ComputeWorkspaceMountsWithEphemeralWithControlDirs(
		hostWorkspace, readOnlyWorkspace, writablePaths, ephemeralPaths, ReservedControlDirNames(cfg),
	)
}

// ComputeWorkspaceMountsWithEphemeralWithControlDirs is ComputeWorkspaceMountsWithEphemeral with
// an explicit reserved control-directory deny-list.
func ComputeWorkspaceMountsWithEphemeralWithControlDirs(
	hostWorkspace string,
	readOnlyWorkspace bool,
	writablePaths, ephemeralPaths, controlDirs []string,
) ([]BindMount, error) {
	absWorkspace, err := resolveWorkspaceMountRoot(hostWorkspace)
	if err != nil {
		return nil, err
	}
	normalizedGlobs, err := validateAndNormalizeWritablePaths(writablePaths)
	if err != nil {
		return nil, err
	}
	normalizedEphemeral, err := validateAndNormalizeEphemeralWritablePathsWithControlDirs(ephemeralPaths, controlDirs)
	if err != nil {
		return nil, err
	}
	if readOnlyWorkspace {
		if len(normalizedEphemeral) > 0 {
			root, err := os.OpenRoot(absWorkspace)
			if err != nil {
				return nil, fmt.Errorf("open workspace root %q: %w", absWorkspace, err)
			}
			defer func() { _ = root.Close() }()
			if err := validateExistingEphemeralRoots(root, normalizedEphemeral); err != nil {
				return nil, err
			}
		}
		return []BindMount{{
			Source:   absWorkspace,
			Target:   DefaultContainerWorkingDir,
			ReadOnly: true,
		}}, nil
	}

	gitPath, gitExists, err := inspectWorkspaceGit(absWorkspace)
	if err != nil {
		return nil, err
	}
	if writablePaths == nil {
		if len(normalizedEphemeral) > 0 {
			root, err := os.OpenRoot(absWorkspace)
			if err != nil {
				return nil, fmt.Errorf("open workspace root %q: %w", absWorkspace, err)
			}
			defer func() { _ = root.Close() }()
			if err := validateExistingEphemeralRoots(root, normalizedEphemeral); err != nil {
				return nil, err
			}
		}
		return fullWorkspaceMounts(absWorkspace, gitPath, gitExists), nil
	}
	if len(normalizedGlobs) == 0 {
		if len(normalizedEphemeral) == 0 {
			return []BindMount{{
				Source:   absWorkspace,
				Target:   DefaultContainerWorkingDir,
				ReadOnly: true,
			}}, nil
		}
		root, err := os.OpenRoot(absWorkspace)
		if err != nil {
			return nil, fmt.Errorf("open workspace root %q: %w", absWorkspace, err)
		}
		defer func() { _ = root.Close() }()
		ephemeralSubMounts, fallbackFull, err := computeEphemeralSubMounts(root, absWorkspace, normalizedEphemeral)
		if err != nil {
			return nil, err
		}
		if fallbackFull {
			return fullWorkspaceMounts(absWorkspace, gitPath, gitExists), nil
		}
		mounts := []BindMount{{
			Source:   absWorkspace,
			Target:   DefaultContainerWorkingDir,
			ReadOnly: true,
		}}
		mounts = append(mounts, ephemeralSubMounts...)
		return mounts, nil
	}

	root, err := os.OpenRoot(absWorkspace)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %q: %w", absWorkspace, err)
	}
	defer func() { _ = root.Close() }()
	subMounts, fallbackFull, err := computeWorkspaceSubMounts(root, absWorkspace, normalizedGlobs)
	if err != nil {
		return nil, err
	}
	if fallbackFull {
		if err := validateExistingEphemeralRoots(root, normalizedEphemeral); err != nil {
			return nil, err
		}
		return fullWorkspaceMounts(absWorkspace, gitPath, gitExists), nil
	}
	ephemeralSubMounts, ephemeralFallback, err := computeEphemeralSubMounts(root, absWorkspace, normalizedEphemeral)
	if err != nil {
		return nil, err
	}
	if ephemeralFallback {
		return fullWorkspaceMounts(absWorkspace, gitPath, gitExists), nil
	}

	mounts := make([]BindMount, 0, 2+len(subMounts)+len(ephemeralSubMounts))
	mounts = append(mounts, BindMount{
		Source:   absWorkspace,
		Target:   DefaultContainerWorkingDir,
		ReadOnly: true,
	})
	mounts = append(mounts, subMounts...)
	mounts = appendDeduplicatedMounts(mounts, ephemeralSubMounts)
	if gitExists {
		mounts = append(mounts, BindMount{
			Source:   gitPath,
			Target:   DefaultContainerWorkingDir + "/.git",
			ReadOnly: true,
		})
	}
	return mounts, nil
}

func appendDeduplicatedMounts(base, extra []BindMount) []BindMount {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base))
	for _, mount := range base {
		seen[mount.Target] = struct{}{}
	}
	for _, mount := range extra {
		if _, duplicate := seen[mount.Target]; duplicate {
			continue
		}
		seen[mount.Target] = struct{}{}
		base = append(base, mount)
	}
	return base
}

func resolveWorkspaceMountRoot(hostWorkspace string) (string, error) {
	if strings.TrimSpace(hostWorkspace) == "" {
		return "", errors.New("host workspace directory is required")
	}
	absWorkspace, err := filepath.Abs(hostWorkspace)
	if err != nil {
		return "", fmt.Errorf("resolve host workspace %q: %w", hostWorkspace, err)
	}
	return filepath.Clean(absWorkspace), nil
}

func inspectWorkspaceGit(absWorkspace string) (string, bool, error) {
	gitPath := filepath.Join(absWorkspace, ".git")
	if _, err := os.Lstat(gitPath); err == nil {
		return gitPath, true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false, fmt.Errorf("inspect workspace .git %q: %w", gitPath, err)
	}
	return gitPath, false, nil
}

func fullWorkspaceMounts(absWorkspace, gitPath string, gitExists bool) []BindMount {
	mounts := []BindMount{{
		Source:   absWorkspace,
		Target:   DefaultContainerWorkingDir,
		ReadOnly: false,
	}}
	if gitExists {
		mounts = append(mounts, BindMount{
			Source:   gitPath,
			Target:   DefaultContainerWorkingDir + "/.git",
			ReadOnly: true,
		})
	}
	return mounts
}

type workspaceSubMountBuilder struct {
	root    *os.Root
	absRoot string
	seen    map[string]struct{}
	mounts  []BindMount
}

func (b *workspaceSubMountBuilder) add(hostRel string) {
	target := DefaultContainerWorkingDir + "/" + hostRel
	if _, dup := b.seen[target]; dup {
		return
	}
	b.seen[target] = struct{}{}
	b.mounts = append(b.mounts, BindMount{
		Source:   filepath.Join(b.absRoot, filepath.FromSlash(hostRel)),
		Target:   target,
		ReadOnly: false,
	})
}

func computeWorkspaceSubMounts(
	root *os.Root,
	absWorkspace string,
	globs []string,
) ([]BindMount, bool, error) {
	builder := &workspaceSubMountBuilder{
		root:    root,
		absRoot: absWorkspace,
		seen:    make(map[string]struct{}),
	}
	for _, pat := range globs {
		segs := strings.Split(pat, "/")
		first := segs[0]
		if first == "." || hasGlobMeta(first) {
			return nil, true, nil
		}
		if len(segs) == 1 {
			fallback, err := inspectWritableRootFile(root, first)
			if err != nil {
				return nil, false, err
			}
			if fallback {
				return nil, true, nil
			}
			builder.add(first)
			continue
		}
		if err := ensureWritableRootDir(root, first); err != nil {
			return nil, false, err
		}
		builder.add(first)
	}
	return builder.mounts, false, nil
}

func inspectWritableRootFile(root *os.Root, first string) (bool, error) {
	info, err := root.Lstat(first)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, fmt.Errorf("inspect writable root path %q: %w", first, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("writable_paths entry %q must not be a symlink", first)
	}
	return false, nil
}

func ensureWritableRootDir(root *os.Root, first string) error {
	info, err := root.Lstat(first)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect writable directory %q: %w", first, err)
		}
		if mkErr := root.MkdirAll(first, 0o755); mkErr != nil {
			return fmt.Errorf("create writable directory %q: %w", first, mkErr)
		}
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("writable_paths directory %q must not be a symlink", first)
	}
	if !info.IsDir() {
		return fmt.Errorf("writable_paths prefix %q exists as a non-directory", first)
	}
	return nil
}

// BuildRunArgs builds the container CLI `run` argument list while enforcing the zero-secret-env
// invariant, verbatim explicit Env forwarding, the Podman --http-proxy=false guard,
// cross-platform Agent network guard, and trailing /workspace/.git:ro mount protection.
func BuildRunArgs(layout SessionMountLayout) ([]string, error) {
	return buildRunArgs(layout, "")
}

// isolatedNestingAttach carries the isolated-kernel (Kata dual-MicroVM / gVisor DinG) nesting
// facts a primary container needs. Unlike the shared-network-namespace UDS path, the primary
// kernel keeps its own network namespace and reaches the sidecar at its bridge address over
// mutual TLS.
type isolatedNestingAttach struct {
	networkName      string
	tmpVol           string
	tlsClientHostDir string
	sidecarIP        string
	// tlsClientInNibRO marks that the client PKI was staged into <NibRORootDir>/engine-tls and is
	// therefore already visible through the <ContainerRoot>/ro mount. In that mode the primary
	// container omits the separate engine-tls bind mount.
	tlsClientInNibRO bool
}

// buildRunArgs renders the primary container arguments for a nested-engine sidecar that shares its
// network namespace.
func buildRunArgs(layout SessionMountLayout, sidecarName string) ([]string, error) {
	return buildRunArgsWithNesting(layout, sidecarName, nil)
}

// buildRunArgsWithNesting renders the primary container arguments. A non-empty sidecarName makes
// the container join the sidecar network namespace and mount the shared engine/tmp volumes; a
// non-nil iso attaches it to the dedicated isolated-kernel bridge instead.
func buildRunArgsWithNesting(layout SessionMountLayout, sidecarName string, iso *isolatedNestingAttach) ([]string, error) {
	sidecarName = strings.TrimSpace(sidecarName)
	backend, workDir, workspaceMounts, err := prepareRunArgsContext(layout, sidecarName, iso)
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

	args := appendRunModeArgs(nil, layout, sidecarName, iso, backend, workDir, homeDir)
	args, err = appendNestingEnvironmentArgs(args, layout, sidecarName, iso, containerRoot)
	if err != nil {
		return nil, err
	}
	args = appendLLMProxyEnvironmentArgs(args, layout)
	args, err = appendHandshakeEnvironmentArgs(args, layout.HandshakeEnv)
	if err != nil {
		return nil, err
	}
	args, err = appendExplicitEnvironmentArgs(args, layout.Env)
	if err != nil {
		return nil, err
	}
	args = appendSandboxResourceArgs(args, layout.Sandbox.Resources)
	args = appendContainerLaunchArgs(args, layout, sidecarName, iso)
	args, err = appendSandboxMountArgs(args, layout)
	if err != nil {
		return nil, err
	}
	args, err = appendSystemMountArgs(args, layout, containerRoot)
	if err != nil {
		return nil, err
	}
	args, err = appendLLMProxyMountArgs(args, layout)
	if err != nil {
		return nil, err
	}
	args, err = appendRoleMountArgs(args, layout.RoleMounts)
	if err != nil {
		return nil, err
	}
	args, err = appendSidecarVolumeArgs(args, layout, sidecarName, iso, containerRoot)
	if err != nil {
		return nil, err
	}
	for _, wm := range workspaceMounts {
		args = appendBindMountArg(args, wm)
	}
	deviceArgs, err := deviceRunArgs(layout.AllocatedDevices)
	if err != nil {
		return nil, err
	}
	args = append(args, deviceArgs...)
	args = append(args, layout.Sandbox.Image)
	args = append(args, layout.Args...)
	return args, nil
}

func prepareRunArgsContext(
	layout SessionMountLayout,
	sidecarName string,
	iso *isolatedNestingAttach,
) (ContainerBackend, string, []BindMount, error) {
	if err := layout.validateDualRootConfig(); err != nil {
		return ContainerBackend{}, "", nil, err
	}
	if err := validateLLMProxyConfig(layout); err != nil {
		return ContainerBackend{}, "", nil, err
	}
	if err := layout.Sandbox.Validate(); err != nil {
		return ContainerBackend{}, "", nil, err
	}
	sidecarName = strings.TrimSpace(sidecarName)
	if err := validateSidecarAttachment(layout, sidecarName); err != nil {
		return ContainerBackend{}, "", nil, err
	}
	if err := validateIsolatedAttachment(layout.Sandbox.ContainerNesting, iso); err != nil {
		return ContainerBackend{}, "", nil, err
	}

	hostOS := strings.TrimSpace(layout.HostOS)
	if hostOS == "" {
		hostOS = runtime.GOOS
	}
	backend, err := ResolveSandboxBackend(layout.Sandbox, "")
	if err != nil {
		return ContainerBackend{}, "", nil, err
	}
	if layout.ForAgentSession && RequiresTCPPluginTransport(hostOS, layout.Sandbox.Runtime) && layout.Sandbox.Network == "none" {
		return ContainerBackend{}, "", nil, fmt.Errorf(
			"agent session on host OS %q with runtime %q cannot use sandbox network = \"none\" (loopback port forwarding is required to reach harness plugins)",
			hostOS, layout.Sandbox.Runtime,
		)
	}

	workDir, err := ResolveContainerWorkDir(layout.WorkingDir)
	if err != nil {
		return ContainerBackend{}, "", nil, err
	}

	workspaceMounts, err := ComputeWorkspaceMountsWithEphemeralForBrand(
		layout.HostWorkspaceDir,
		layout.ReadOnlyWorkspace,
		layout.WritablePaths,
		layout.EphemeralWritablePaths,
		layout.Brand,
	)
	if err != nil {
		return ContainerBackend{}, "", nil, err
	}
	return backend, workDir, workspaceMounts, nil
}

func validateSidecarAttachment(layout SessionMountLayout, sidecarName string) error {
	if sidecarName == "" {
		return nil
	}
	if _, err := validateNestingSpec(layout.Sandbox.ContainerNesting); err != nil {
		return err
	}
	if _, err := validateNestingName(sidecarName, "sidecar"); err != nil {
		return err
	}
	if strings.TrimSpace(layout.ContainerName) == "" {
		return errors.New("container name is required when attaching to a sidecar")
	}
	return nil
}

func validateIsolatedAttachment(nesting *sandboxspec.ContainerNestingSpec, iso *isolatedNestingAttach) error {
	if iso == nil {
		return nil
	}
	if _, err := validateNestingSpec(nesting); err != nil {
		return err
	}
	if _, err := validateNestingName(iso.networkName, "network"); err != nil {
		return err
	}
	if _, err := validateNestingName(iso.tmpVol, "temporary volume"); err != nil {
		return err
	}
	if net.ParseIP(strings.TrimSpace(iso.sidecarIP)) == nil {
		return fmt.Errorf("isolated nesting sidecar address %q must be an IP address", iso.sidecarIP)
	}
	if !iso.tlsClientInNibRO && strings.TrimSpace(iso.tlsClientHostDir) == "" {
		return errors.New("isolated nesting requires the sidecar TLS client directory")
	}
	return nil
}

func appendRunModeArgs(
	args []string,
	layout SessionMountLayout,
	sidecarName string,
	iso *isolatedNestingAttach,
	backend ContainerBackend,
	workDir, homeDir string,
) []string {
	args = append(args, "run")
	// nerdctl rejects combining -d with --rm ("flags -d and --rm cannot be specified together");
	// detached containers are already explicitly removed via RemoveContainer on teardown.
	if !layout.Detached || backend.CLIBin != "nerdctl" {
		args = append(args, "--rm")
	}
	// The OCI runtime selector and any runtime-specific flags precede every other option so podman
	// keeps its historical argument order.
	if backend.OCIRuntime != "" {
		args = append(args, "--runtime", backend.OCIRuntime)
	}
	// The shared long-lived node container runs NodeContainerBlockingScript as PID 1 directly;
	// adding --init would place catatonit at PID 1 and the keeper shell at PID 2, causing
	// ReapProcesses (which spares only PID 1) to SIGKILL the keeper shell and destroy the container.
	if !layout.SharedNodeContainer {
		args = append(args, "--init")
	}
	args = append(args, "-w", workDir)
	switch {
	case sidecarName != "":
		args = append(args, "--network=container:"+sidecarName)
	case iso != nil:
		// Two sibling kernels cannot share one network namespace, so the primary joins the
		// dedicated CNI bridge and dials the sidecar by address.
		args = append(args, "--network", iso.networkName)
	default:
		args = append(args, "--network", layout.Sandbox.Network)
	}
	args = append(args,
		"-e", "HOME="+homeDir,
		"-e", "TMPDIR=/tmp",
		"-e", "GIT_OPTIONAL_LOCKS=0",
	)

	// Podman defaults to --http-proxy=true, forwarding host proxy variables rewritten to
	// http://_gateway:<port>. That address is unreachable inside Linux containers, so implicit
	// injection would break harness plugins and commands. Explicit Env entries still apply.
	// Docker and nerdctl do not inject proxies, so the flag is podman-only.
	if backend.DisablePodmanHTTPProxy {
		args = append(args, "--http-proxy=false")
	}
	return args
}

func appendNestingEnvironmentArgs(
	args []string,
	layout SessionMountLayout,
	sidecarName string,
	iso *isolatedNestingAttach,
	containerRoot string,
) ([]string, error) {
	// Nested engine plumbing is injected before HandshakeEnv/Env so explicit entries still win.
	if sidecarName != "" || iso != nil {
		var envEntries []string
		if iso != nil {
			envEntries = isolatedNestingEnvEntries(strings.TrimSpace(iso.sidecarIP), iso.tlsClientInNibRO, containerRoot)
		} else {
			var err error
			envEntries, err = nestingEnvEntries(layout.Sandbox.ContainerNesting)
			if err != nil {
				return nil, err
			}
		}
		for _, entry := range envEntries {
			args = append(args, "-e", entry)
		}
	}
	return args, nil
}

func appendHandshakeEnvironmentArgs(args, entries []string) ([]string, error) {
	for _, entry := range entries {
		if err := validateHandshakeEnvEntry(entry); err != nil {
			return nil, err
		}
		args = append(args, "-e", entry)
	}
	return args, nil
}

func appendExplicitEnvironmentArgs(args, entries []string) ([]string, error) {
	for _, entry := range entries {
		if err := validateExplicitEnvEntry(entry); err != nil {
			return nil, err
		}
		args = append(args, "-e", entry)
	}
	return args, nil
}

func appendSandboxResourceArgs(args []string, resources *sandboxspec.ResourcesSpec) []string {
	if resources != nil {
		if resources.CPUs != "" {
			args = append(args, "--cpus", resources.CPUs)
		}
		if resources.Memory != "" {
			args = append(args, "--memory", resources.Memory)
		}
	}
	return args
}

func appendContainerLaunchArgs(
	args []string,
	layout SessionMountLayout,
	sidecarName string,
	iso *isolatedNestingAttach,
) []string {
	if name := strings.TrimSpace(layout.ContainerName); name != "" {
		args = append(args, "--name", name)
	}
	if layout.Detached {
		args = append(args, "-d")
	}
	// An isolated-kernel primary keeps its own network namespace, so it publishes the plugin port
	// itself; only the shared-netns sidecar path owns that publication.
	if layout.PublishPluginPort && (sidecarName == "" || iso != nil) {
		args = append(args, "-p", pluginPortPublishFlag())
		for _, extraPort := range layout.ExtraPluginPorts {
			args = append(args, "-p", extraPluginPortPublishFlag(extraPort))
		}
	}
	if ep := strings.TrimSpace(layout.Entrypoint); ep != "" {
		args = append(args, "--entrypoint", ep)
	}
	return args
}

// validateSandboxOverlayMount enforces the Podman-only overlay contract before any container
// argv is rendered. Podman parses overlay mode exclusively in the colon-delimited -v grammar,
// so a colon in either path would make the overlay unrepresentable and must fail explicitly
// instead of falling back to a structured --mount flag Podman rejects.
func validateSandboxOverlayMount(runtimeName, source, target string) error {
	if strings.ToLower(strings.TrimSpace(runtimeName)) != sandboxspec.PodmanRuntime {
		return fmt.Errorf("sandbox mount %q: overlay = true is only supported with runtime = %q", target, sandboxspec.PodmanRuntime)
	}
	if strings.Contains(source, ":") || strings.Contains(target, ":") {
		return fmt.Errorf(
			"sandbox overlay mount %q: source %q and target %q must not contain ':' because Podman renders overlay mounts as -v <source>:<target>:O",
			target, source, target,
		)
	}
	return nil
}

func appendSandboxMountArgs(args []string, layout SessionMountLayout) ([]string, error) {
	for _, m := range layout.Sandbox.Mounts {
		absSource, err := filepath.Abs(m.Source)
		if err != nil {
			return nil, fmt.Errorf("resolve sandbox mount source %q: %w", m.Source, err)
		}
		source := filepath.Clean(absSource)
		target := path.Clean(m.Target)
		if m.Overlay {
			if err := validateSandboxOverlayMount(layout.Sandbox.Runtime, source, target); err != nil {
				return nil, err
			}
			args = append(args, "-v", source+":"+target+":O")
			continue
		}
		args = appendBindMountArg(args, BindMount{Source: source, Target: target, ReadOnly: m.ReadOnly})
	}
	return args, nil
}

func appendSystemMountArgs(args []string, layout SessionMountLayout, containerRoot string) ([]string, error) {
	if err := layout.validateDualRootConfig(); err != nil {
		return nil, err
	}
	var err error
	if layout.isDualRoot() {
		args, err = appendDualRootSystemMountArgs(args, layout)
	} else {
		args, err = appendLegacySystemMountArgs(args, layout, containerRoot)
	}
	if err != nil {
		return nil, err
	}
	return appendBindMountArgs(args, layout.ExtraMounts, "extra")
}

type systemMountEntry struct {
	hostDir  string
	target   string
	readOnly bool
}

func appendLegacySystemMountArgs(args []string, layout SessionMountLayout, containerRoot string) ([]string, error) {
	artifactsRO := layout.ReadOnlyWorkspace || layout.ReadOnlyArtifacts
	systemMounts := []systemMountEntry{
		{layout.BundleDir, path.Join(containerRoot, "bundle"), true},
		{layout.SkillsDir, path.Join(containerRoot, "skills"), true},
		{layout.ImportsDir, path.Join(containerRoot, "imports"), true},
		{layout.ArtifactsDir, path.Join(containerRoot, "artifacts"), artifactsRO},
		{layout.PreviousEpochDir, path.Join(containerRoot, "prev_epoch"), true},
		{layout.ToolsDir, path.Join(containerRoot, "tools"), true},
		{layout.ToolIPCDir, path.Join(containerRoot, "tool-ipc"), false},
		{layout.HarnessDir, path.Join(containerRoot, "harness"), true},
		{layout.SessionStoreDir, path.Join(containerRoot, "session-store"), false},
		{layout.PluginSocketDir, path.Join(containerRoot, "plugin"), false},
	}
	return appendSystemMountEntries(args, systemMounts)
}

func appendSystemMountEntries(args []string, mounts []systemMountEntry) ([]string, error) {
	for _, mount := range mounts {
		trimmed := strings.TrimSpace(mount.hostDir)
		if trimmed == "" {
			continue
		}
		absDir, err := filepath.Abs(trimmed)
		if err != nil {
			return nil, fmt.Errorf("resolve mount %q for %s: %w", trimmed, mount.target, err)
		}
		args = appendBindMountArg(args, BindMount{
			Source:   filepath.Clean(absDir),
			Target:   mount.target,
			ReadOnly: mount.readOnly,
		})
	}
	return args, nil
}

// appendDualRootSystemMountArgs renders only the two dual security-domain root mounts. Every
// legacy per-subtree /.sofa/* mount is represented inside those roots on the host.
func appendDualRootSystemMountArgs(args []string, layout SessionMountLayout) ([]string, error) {
	roTarget, rwTarget := brandedDualRootTargets(layout.ContainerRoot)
	roots := []struct {
		hostDir  string
		target   string
		readOnly bool
	}{
		{layout.nibRORootDir(), roTarget, true},
		{layout.nibRWRootDir(), rwTarget, false},
	}
	for _, root := range roots {
		absDir, err := filepath.Abs(strings.TrimSpace(root.hostDir))
		if err != nil {
			return nil, fmt.Errorf("resolve dual-root mount %q for %s: %w", root.hostDir, root.target, err)
		}
		args = appendBindMountArg(args, BindMount{
			Source:   filepath.Clean(absDir),
			Target:   root.target,
			ReadOnly: root.readOnly,
		})
	}
	return args, nil
}

func appendRoleMountArgs(args []string, mounts []BindMount) ([]string, error) {
	// Role mounts carry the shared node container's work+qc trees; they must precede the
	// workspace mounts so /workspace/.git:ro stays last.
	return appendBindMountArgs(args, mounts, "role")
}

func appendBindMountArgs(args []string, mounts []BindMount, kind string) ([]string, error) {
	for _, mount := range mounts {
		if strings.TrimSpace(mount.Source) == "" {
			return nil, fmt.Errorf("%s mount source for %s is required", kind, mount.Target)
		}
		target, err := normalizeContainerMountTarget(mount.Target)
		if err != nil {
			return nil, fmt.Errorf("%s mount: %w", kind, err)
		}
		absSource, err := filepath.Abs(mount.Source)
		if err != nil {
			return nil, fmt.Errorf("resolve %s mount source %q: %w", kind, mount.Source, err)
		}
		args = appendBindMountArg(args, BindMount{
			Source:   filepath.Clean(absSource),
			Target:   target,
			ReadOnly: mount.ReadOnly,
		})
	}
	return args, nil
}

func normalizeContainerMountTarget(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("container mount target is required")
	}
	if containsPathControlOrSpace(trimmed) || strings.Contains(trimmed, `\`) || !strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("container mount target %q must be an absolute POSIX path", raw)
	}
	for _, segment := range strings.Split(trimmed, "/") {
		if segment == ".." {
			return "", fmt.Errorf("container mount target %q must not contain traversal segments", raw)
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "/" {
		return "", fmt.Errorf("container mount target %q must not be the container root", raw)
	}
	return cleaned, nil
}

func appendSidecarVolumeArgs(
	args []string,
	layout SessionMountLayout,
	sidecarName string,
	iso *isolatedNestingAttach,
	containerRoot string,
) ([]string, error) {
	// Shared socket/tmp volumes must precede the workspace mounts so /workspace/.git:ro stays last.
	if sidecarName != "" {
		sockVol, tmpVol := nestingVolumeNamesFor(layout.brandConfig(), layout.ContainerName)
		args = appendBindMountArg(args, BindMount{Source: sockVol, Target: ContainerNestingSocketDir, ReadOnly: false})
		args = appendBindMountArg(args, BindMount{Source: tmpVol, Target: "/tmp", ReadOnly: false})
	}
	// The mTLS client PKI and the shared /tmp volume must also precede the workspace mounts.
	if iso != nil {
		if !iso.tlsClientInNibRO {
			absTLSClientDir, err := filepath.Abs(strings.TrimSpace(iso.tlsClientHostDir))
			if err != nil {
				return nil, fmt.Errorf("resolve sidecar TLS client directory %q: %w", iso.tlsClientHostDir, err)
			}
			args = appendBindMountArg(args, BindMount{
				Source:   filepath.Clean(absTLSClientDir),
				Target:   NestingTLSClientDir(containerRoot),
				ReadOnly: true,
			})
		}
		args = appendBindMountArg(args, BindMount{Source: iso.tmpVol, Target: "/tmp", ReadOnly: false})
	}
	return args, nil
}

// isolatedNestingEnvEntries renders the mutual-TLS client plumbing of an isolated-kernel primary
// container. Every entry points at the sidecar bridge address; no unix socket crosses the kernel
// boundary.
func isolatedNestingEnvEntries(sidecarIP string, tlsClientInNibRO bool, containerRoot string) []string {
	endpoint := "tcp://" + sidecarIP + ":" + strconv.Itoa(ContainerNestingTCPPort)
	certPath := NestingTLSClientDir(containerRoot)
	if tlsClientInNibRO {
		roTarget, _ := brandedDualRootTargets(containerRoot)
		certPath = path.Join(roTarget, "engine-tls")
	}
	return []string{
		"DOCKER_HOST=" + endpoint,
		"DOCKER_TLS_VERIFY=1",
		"DOCKER_CERT_PATH=" + certPath,
		"SOFA_NESTING_HOST=" + sidecarIP,
		"TESTCONTAINERS_HOST_OVERRIDE=" + sidecarIP,
		"TESTCONTAINERS_RYUK_DISABLED=true",
	}
}

// cdiDeviceIDPattern is the frozen alphabet for an NVIDIA CDI device id. A value outside it is
// rejected before it can reach a container runtime argv.
var cdiDeviceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

// deviceRunArgs renders one "--device nvidia.com/gpu=<id>" pair per allocated NVIDIA GPU, in
// allocation order. Apple GPUs (unified memory, no CDI vendor spec) and any other vendor/type are
// skipped: emitting a flag for them would make the container fail to start. An id that does not
// match cdiDeviceIDPattern aborts the whole arg list rather than silently widening the GPU view.
func deviceRunArgs(devices []model.AllocatedDevice) ([]string, error) {
	if len(devices) == 0 {
		return nil, nil
	}
	args := make([]string, 0, 2*len(devices))
	for _, device := range devices {
		if device.Vendor != "nvidia" || device.Type != "gpu" {
			continue
		}
		if !cdiDeviceIDPattern.MatchString(device.ID) {
			return nil, fmt.Errorf("allocated %s/%s device id %q is not a valid CDI device id", device.Vendor, device.Type, device.ID)
		}
		args = append(args, "--device", "nvidia.com/gpu="+device.ID)
	}
	return args, nil
}

// ResolveContainerWorkDir converts a workspace-relative path (or "" / ".") into a clean
// container path anchored under /workspace.
func ResolveContainerWorkDir(relOrAbs string) (string, error) {
	trimmed := strings.TrimSpace(relOrAbs)
	if trimmed == "" || trimmed == "." {
		return DefaultContainerWorkingDir, nil
	}
	if strings.Contains(trimmed, `\`) {
		return "", fmt.Errorf("container working_dir %q must use '/' separators", relOrAbs)
	}
	if strings.HasPrefix(trimmed, "/") {
		cleaned := path.Clean(trimmed)
		if cleaned != DefaultContainerWorkingDir && !strings.HasPrefix(cleaned, DefaultContainerWorkingDir+"/") {
			return "", fmt.Errorf("container working_dir %q must remain under %s", relOrAbs, DefaultContainerWorkingDir)
		}
		return cleaned, nil
	}
	if len(trimmed) >= 2 && isASCIIAlpha(trimmed[0]) && trimmed[1] == ':' {
		return "", fmt.Errorf("container working_dir %q must not contain a drive prefix", relOrAbs)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("container working_dir %q escapes workspace", relOrAbs)
	}
	if cleaned == "." {
		return DefaultContainerWorkingDir, nil
	}
	return path.Join(DefaultContainerWorkingDir, cleaned), nil
}

func validateAndNormalizeWritablePaths(writablePaths []string) ([]string, error) {
	if writablePaths == nil {
		return nil, nil
	}
	out := make([]string, 0, len(writablePaths))
	for _, raw := range writablePaths {
		if strings.TrimSpace(raw) == "" {
			return nil, errors.New("writable_paths entry must not be empty")
		}
		if strings.Contains(raw, `\`) {
			return nil, fmt.Errorf("writable_paths entry %q must use '/' separators", raw)
		}
		if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && isASCIIAlpha(raw[0]) && raw[1] == ':') {
			return nil, fmt.Errorf("writable_paths entry %q must be relative to workspace", raw)
		}
		trimmed := strings.TrimSpace(raw)
		if strings.HasSuffix(trimmed, "/") {
			trimmed += "**"
		}
		cleaned := path.Clean(trimmed)
		cleaned = strings.TrimPrefix(cleaned, "./")
		if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return nil, fmt.Errorf("writable_paths entry %q escapes workspace", raw)
		}
		if cleaned == ".git" || strings.HasPrefix(cleaned, ".git/") {
			return nil, fmt.Errorf("writable_paths entry %q must not target .git", raw)
		}
		out = append(out, cleaned)
	}
	return out, nil
}

func validateAndNormalizeEphemeralWritablePaths(ephemeralPaths []string) ([]string, error) {
	return validateAndNormalizeEphemeralWritablePathsWithControlDirs(
		ephemeralPaths, ReservedControlDirNames(brand.Config{}),
	)
}

func validateAndNormalizeEphemeralWritablePathsForBrand(ephemeralPaths []string, cfg brand.Config) ([]string, error) {
	return validateAndNormalizeEphemeralWritablePathsWithControlDirs(
		ephemeralPaths, ReservedControlDirNames(cfg),
	)
}

func validateAndNormalizeEphemeralWritablePathsWithControlDirs(ephemeralPaths, controlDirs []string) ([]string, error) {
	if ephemeralPaths == nil {
		return nil, nil
	}
	out := make([]string, 0, len(ephemeralPaths))
	for _, raw := range ephemeralPaths {
		if strings.TrimSpace(raw) == "" {
			return nil, errors.New("ephemeral_writable_paths entry must not be empty")
		}
		if strings.ContainsRune(raw, 0) {
			return nil, fmt.Errorf("ephemeral_writable_paths entry %q must not contain NUL", raw)
		}
		for _, r := range raw {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("ephemeral_writable_paths entry %q must not contain control characters", raw)
			}
		}
		if strings.Contains(raw, `\`) {
			return nil, fmt.Errorf("ephemeral_writable_paths entry %q must use '/' separators", raw)
		}
		if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && isASCIIAlpha(raw[0]) && raw[1] == ':') {
			return nil, fmt.Errorf("ephemeral_writable_paths entry %q must be relative to workspace", raw)
		}
		for _, segment := range strings.Split(raw, "/") {
			if segment == ".." {
				return nil, fmt.Errorf("ephemeral_writable_paths entry %q must not contain '..' traversal", raw)
			}
		}
		trimmed := strings.TrimSpace(raw)
		if strings.HasSuffix(trimmed, "/") {
			trimmed += "**"
		}
		cleaned := path.Clean(trimmed)
		cleaned = strings.TrimPrefix(cleaned, "./")
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return nil, fmt.Errorf("ephemeral_writable_paths entry %q must stay inside workspace", raw)
		}
		for _, segment := range strings.Split(cleaned, "/") {
			if pathTouchesControlDir(segment, controlDirs) {
				return nil, fmt.Errorf("ephemeral_writable_paths entry %q must not target reserved control paths", raw)
			}
		}
		out = append(out, cleaned)
	}
	return out, nil
}

func ephemeralLiteralRoot(pattern string) (literal string, mustBeDir, rootWildcard bool) {
	segments := strings.Split(pattern, "/")
	literalSegments := make([]string, 0, len(segments))
	for _, segment := range segments {
		if hasGlobMeta(segment) {
			if len(literalSegments) == 0 {
				return "", false, true
			}
			return strings.Join(literalSegments, "/"), true, false
		}
		literalSegments = append(literalSegments, segment)
	}
	return strings.Join(literalSegments, "/"), false, false
}

func computeEphemeralSubMounts(
	root *os.Root,
	absWorkspace string,
	patterns []string,
) ([]BindMount, bool, error) {
	if len(patterns) == 0 {
		return nil, false, nil
	}
	builder := &workspaceSubMountBuilder{
		root:    root,
		absRoot: absWorkspace,
		seen:    make(map[string]struct{}),
	}
	for _, pattern := range patterns {
		literal, mustBeDir, rootWildcard := ephemeralLiteralRoot(pattern)
		if rootWildcard {
			return nil, true, nil
		}
		hostRel, err := prepareEphemeralMountRoot(root, literal, mustBeDir)
		if err != nil {
			return nil, false, err
		}
		builder.add(hostRel)
	}
	return builder.mounts, false, nil
}

func validateExistingEphemeralRoots(root *os.Root, patterns []string) error {
	for _, pattern := range patterns {
		literal, mustBeDir, rootWildcard := ephemeralLiteralRoot(pattern)
		if rootWildcard {
			continue
		}
		if err := inspectEphemeralRoot(root, literal, mustBeDir); err != nil {
			return err
		}
	}
	return nil
}

// ValidateEphemeralRoots validates ephemeral_writable_paths against hostWorkspace and fails
// closed when any existing literal root, existing prefix, or parent component is a symlink or a
// non-directory. Missing roots are allowed because the mount planner creates the literal directory.
// It is shared by host/Podman require_clean_worktree guards and RPC worktree guards so a symlink
// escape can never be silently treated as an ephemeral write.
func ValidateEphemeralRoots(hostWorkspace string, ephemeralPaths []string) error {
	return ValidateEphemeralRootsWithControlDirs(
		hostWorkspace, ephemeralPaths, ReservedControlDirNames(brand.Config{}),
	)
}

// ValidateEphemeralRootsForBrand validates ephemeral_writable_paths using the active brand's
// reserved control directories.
func ValidateEphemeralRootsForBrand(hostWorkspace string, ephemeralPaths []string, cfg brand.Config) error {
	return ValidateEphemeralRootsWithControlDirs(hostWorkspace, ephemeralPaths, ReservedControlDirNames(cfg))
}

// ValidateEphemeralRootsWithControlDirs validates ephemeral_writable_paths using an explicit
// reserved control-directory deny-list.
func ValidateEphemeralRootsWithControlDirs(hostWorkspace string, ephemeralPaths, controlDirs []string) error {
	absWorkspace, err := resolveWorkspaceMountRoot(hostWorkspace)
	if err != nil {
		return err
	}
	normalized, err := validateAndNormalizeEphemeralWritablePathsWithControlDirs(ephemeralPaths, controlDirs)
	if err != nil {
		return err
	}
	if len(normalized) == 0 {
		return nil
	}
	root, err := os.OpenRoot(absWorkspace)
	if err != nil {
		return fmt.Errorf("open workspace root %q: %w", absWorkspace, err)
	}
	defer func() { _ = root.Close() }()
	return validateExistingEphemeralRoots(root, normalized)
}

func inspectEphemeralRoot(root *os.Root, literal string, mustBeDir bool) error {
	parts := strings.Split(literal, "/")
	for index := range parts {
		prefix := strings.Join(parts[:index+1], "/")
		info, err := root.Lstat(prefix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("inspect ephemeral_writable_paths root %q: %w", prefix, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("ephemeral_writable_paths root %q must not be a symlink", prefix)
		}
		if index < len(parts)-1 && !info.IsDir() {
			return fmt.Errorf("ephemeral_writable_paths prefix %q is not a directory", prefix)
		}
		if index == len(parts)-1 && mustBeDir && !info.IsDir() {
			return fmt.Errorf("ephemeral_writable_paths root %q must be a directory", prefix)
		}
	}
	return nil
}

func prepareEphemeralMountRoot(root *os.Root, literal string, mustBeDir bool) (string, error) {
	parts := strings.Split(literal, "/")
	existingPrefix := ""
	for index := range parts {
		prefix := strings.Join(parts[:index+1], "/")
		info, err := root.Lstat(prefix)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("ephemeral_writable_paths root %q must not be a symlink", prefix)
			}
			if index < len(parts)-1 {
				if !info.IsDir() {
					return "", fmt.Errorf("ephemeral_writable_paths prefix %q is not a directory", prefix)
				}
				existingPrefix = prefix
				continue
			}
			if mustBeDir && !info.IsDir() {
				return "", fmt.Errorf("ephemeral_writable_paths root %q must be a directory", prefix)
			}
			return literal, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect ephemeral_writable_paths root %q: %w", prefix, err)
		}
		if mustBeDir {
			if mkErr := root.MkdirAll(literal, 0o755); mkErr != nil {
				return "", fmt.Errorf("create ephemeral_writable_paths root %q: %w", literal, mkErr)
			}
			return literal, nil
		}
		if existingPrefix != "" {
			return existingPrefix, nil
		}
		first := parts[0]
		if mkErr := root.MkdirAll(first, 0o755); mkErr != nil {
			return "", fmt.Errorf("create ephemeral_writable_paths prefix %q: %w", first, mkErr)
		}
		firstInfo, statErr := root.Lstat(first)
		if statErr != nil {
			return "", fmt.Errorf("inspect ephemeral_writable_paths prefix %q: %w", first, statErr)
		}
		if firstInfo.Mode()&os.ModeSymlink != 0 || !firstInfo.IsDir() {
			return "", fmt.Errorf("ephemeral_writable_paths prefix %q must be a real directory", first)
		}
		return first, nil
	}
	return literal, nil
}

func hasGlobMeta(seg string) bool {
	return strings.ContainsAny(seg, "*?[")
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func validateHandshakeEnvEntry(entry string) error {
	key, _, ok := strings.Cut(entry, "=")
	if !ok || key == "" {
		return fmt.Errorf("handshake env entry %q must be in KEY=VALUE format", entry)
	}
	if key != "NIB_HARNESS_PLUGIN" && !strings.HasPrefix(key, "PLUGIN_") {
		return fmt.Errorf("handshake env key %q is forbidden: only NIB_HARNESS_PLUGIN and PLUGIN_* are permitted", key)
	}
	return nil
}

func validateExplicitEnvEntry(entry string) error {
	key, _, ok := strings.Cut(entry, "=")
	if !ok || key == "" {
		return fmt.Errorf("env entry %q must be in KEY=VALUE format", entry)
	}
	return nil
}

// legacyContainerSystemRoots maps retired /.sofa/* container roots to their canonical dual-root
// targets. Only exact roots and slash-delimited children are rewritten so lookalike prefixes such
// as /.sofa/bundle-evil are never touched.
var legacyContainerSystemRoots = []struct {
	legacy    string
	canonical string
}{
	{"/.sofa/artifacts", ContainerRWArtifactsDir},
	{"/.sofa/imports", ContainerROImportsDir},
	{"/.sofa/bundle", ContainerROBundleDir},
	{"/.sofa/prev_epoch", ContainerROPreviousEpochDir},
	{"/.sofa/skills", ContainerROSkillsDir},
	{"/.sofa/tools", ContainerROToolsDir},
	{"/.sofa/session-store", ContainerRWSessionStoreDir},
	{"/.sofa/tool-ipc", ContainerRWToolIPCDir},
	{"/.sofa/plugin", ContainerRWPluginDir},
	{"/.sofa/engine-tls", ContainerROEngineTLSDir},
}

// NormalizeLegacyContainerSystemPath rewrites a clean retired container system path
// (/.sofa/bundle, /.sofa/imports, /.sofa/artifacts, ...) to its canonical dual-root target.
// Exact roots and slash-delimited children are normalized; lookalike prefixes and paths with
// traversal segments are returned unchanged.
func NormalizeLegacyContainerSystemPath(raw string) string {
	if raw == "" || strings.Contains(raw, `\`) || !strings.HasPrefix(raw, "/") {
		return raw
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return raw
		}
	}
	cleaned := path.Clean(raw)
	for _, root := range legacyContainerSystemRoots {
		if cleaned == root.legacy {
			return root.canonical
		}
		if strings.HasPrefix(cleaned, root.legacy+"/") {
			return root.canonical + strings.TrimPrefix(cleaned, root.legacy)
		}
	}
	return raw
}

// ContainerCommandDirs names the host staging directories backing canonical container mounts for
// one execution. An empty field leaves that root unbacked, so legacy argv tokens naming it stay
// verbatim instead of being rewritten unconditionally.
type ContainerCommandDirs struct {
	BundleDir    string
	ImportsDir   string
	ArtifactsDir string
}

// ContainerCommandTargets selects the in-container destination roots for backed legacy and
// canonical system paths. An empty field keeps the canonical dual-root destination for that root.
type ContainerCommandTargets struct {
	BundleRoot    string
	ImportsRoot   string
	ArtifactsRoot string
}

// containerCommandTargetsForRoot returns flat in-container system roots under containerRoot.
func containerCommandTargetsForRoot(containerRoot string) ContainerCommandTargets {
	root, err := NormalizeContainerRoot(containerRoot)
	if err != nil {
		root = DefaultContainerRoot
	}
	return ContainerCommandTargets{
		BundleRoot:    path.Join(root, "bundle"),
		ImportsRoot:   path.Join(root, "imports"),
		ArtifactsRoot: path.Join(root, "artifacts"),
	}
}

// commandContainerRoot maps legacy and canonical container spellings of one backed system root to
// the host staging directory and the destination root selected for the current layout.
type commandContainerRoot struct {
	legacy    string
	canonical string
	target    string
	hostDir   string
}

func (r commandContainerRoot) aliases() []string {
	return []string{r.legacy, r.canonical}
}

// containerCommandRootsWithTargets builds the runtime-backed system-root table from the staged
// host directories available to the caller. Unconfigured roots are omitted so legacy argv tokens
// naming them are never rewritten unconditionally.
func containerCommandRootsWithTargets(dirs ContainerCommandDirs, targets ContainerCommandTargets) []commandContainerRoot {
	candidates := []struct {
		legacy    string
		canonical string
		hostDir   string
		target    string
	}{
		{"/.sofa/bundle", ContainerROBundleDir, dirs.BundleDir, targetOrCanonical(targets.BundleRoot, ContainerROBundleDir)},
		{"/.sofa/imports", ContainerROImportsDir, dirs.ImportsDir, targetOrCanonical(targets.ImportsRoot, ContainerROImportsDir)},
		{"/.sofa/artifacts", ContainerRWArtifactsDir, dirs.ArtifactsDir, targetOrCanonical(targets.ArtifactsRoot, ContainerRWArtifactsDir)},
	}
	roots := make([]commandContainerRoot, 0, len(candidates))
	for _, candidate := range candidates {
		hostDir := strings.TrimSpace(candidate.hostDir)
		if hostDir == "" {
			continue
		}
		roots = append(roots, commandContainerRoot{
			legacy:    candidate.legacy,
			canonical: candidate.canonical,
			target:    candidate.target,
			hostDir:   hostDir,
		})
	}
	return roots
}

func containerCommandRoots(bundleDir, importsDir, artifactsDir string) []commandContainerRoot {
	return containerCommandRootsWithTargets(ContainerCommandDirs{
		BundleDir:    bundleDir,
		ImportsDir:   importsDir,
		ArtifactsDir: artifactsDir,
	}, ContainerCommandTargets{})
}

// hostCommandRoots extends runtime-backed roots with their canonical spellings so host execution
// maps both legacy and canonical container references to the real host staging directory.
func hostCommandRoots(bundleDir, importsDir, artifactsDir string) []commandContainerRoot {
	return containerCommandRoots(bundleDir, importsDir, artifactsDir)
}

// RelocateContainerCommandArgs rewrites runtime-backed legacy and canonical container system paths
// (/.sofa/bundle/..., /.sofa/imports/..., /.sofa/artifacts/...) and clean bundle-relative
// arguments to their canonical dual-root container paths. A path is rewritten only when its
// backing host directory is configured and the referenced child exists there; only the root prefix
// is substituted so command-visible suffixes such as "/." keep their filesystem semantics.
func RelocateContainerCommandArgs(args []string, dirs ContainerCommandDirs, hostWorkspaceDir string) []string {
	return RelocateContainerCommandArgsWithTargets(args, dirs, ContainerCommandTargets{}, hostWorkspaceDir)
}

// RelocateContainerCommandArgsWithTargets behaves like RelocateContainerCommandArgs but writes
// matched paths under the in-container roots selected by targets. Empty target fields keep the
// canonical dual-root destinations.
func RelocateContainerCommandArgsWithTargets(
	args []string,
	dirs ContainerCommandDirs,
	targets ContainerCommandTargets,
	hostWorkspaceDir string,
) []string {
	bundleRoot := targetOrCanonical(targets.BundleRoot, ContainerROBundleDir)
	out := RelocateBundleCommandArgsWithRoot(args, dirs.BundleDir, hostWorkspaceDir, bundleRoot)
	extraRoots := containerCommandRootsWithTargets(ContainerCommandDirs{
		ImportsDir:   dirs.ImportsDir,
		ArtifactsDir: dirs.ArtifactsDir,
	}, ContainerCommandTargets{
		ImportsRoot:   targets.ImportsRoot,
		ArtifactsRoot: targets.ArtifactsRoot,
	})
	if len(extraRoots) == 0 {
		return out
	}
	return relocateLegacyCommandArgs(out, extraRoots, containerRootRewrite)
}

// RelocateBundleCommandArgsWithRoot rewrites backed legacy bundle paths and clean bundle-relative
// arguments to containerBundleRoot while preserving workspace precedence and path suffixes. An
// empty containerBundleRoot selects the neutral DefaultContainerRoot + "/bundle" destination.
func RelocateBundleCommandArgsWithRoot(args []string, bundleDir, hostWorkspaceDir, containerBundleRoot string) []string {
	targetRoot := targetOrCanonical(containerBundleRoot, path.Join(DefaultContainerRoot, "bundle"))
	roots := containerCommandRootsWithTargets(
		ContainerCommandDirs{BundleDir: bundleDir},
		ContainerCommandTargets{BundleRoot: targetRoot},
	)
	rewriteRoot := func(_ commandContainerRoot, suffix string) string {
		return targetRoot + suffix
	}
	rewriteBundle := func(cleaned string) string {
		return targetRoot + "/" + cleaned
	}
	return relocateCommandArgs(args, roots, bundleDir, hostWorkspaceDir, rewriteRoot, rewriteBundle)
}

// RelocateContainerCommandArgsForHost behaves like RelocateContainerCommandArgs but maps matched
// paths to their real host locations for execution without a container mount.
func RelocateContainerCommandArgsForHost(args []string, dirs ContainerCommandDirs, hostWorkspaceDir string) []string {
	roots := hostCommandRoots(dirs.BundleDir, dirs.ImportsDir, dirs.ArtifactsDir)
	bundleHostDir := strings.TrimSpace(dirs.BundleDir)
	rewriteBundle := func(cleaned string) string {
		return filepath.Join(filepath.Clean(bundleHostDir), filepath.FromSlash(cleaned))
	}
	return relocateCommandArgs(args, roots, dirs.BundleDir, hostWorkspaceDir, hostRootRewrite, rewriteBundle)
}

func targetOrCanonical(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback
	}
	if containsPathControlOrSpace(trimmed) || strings.Contains(trimmed, `\`) || !strings.HasPrefix(trimmed, "/") {
		return fallback
	}
	for _, segment := range strings.Split(trimmed, "/") {
		if segment == ".." {
			return fallback
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "/" {
		return fallback
	}
	return cleaned
}

func containerRootRewrite(root commandContainerRoot, suffix string) string {
	return root.target + suffix
}

func hostRootRewrite(root commandContainerRoot, suffix string) string {
	return filepath.Clean(root.hostDir) + filepath.FromSlash(suffix)
}

// relocateCommandArgs applies runtime-backed legacy-root relocation first, then clean
// bundle-relative argument relocation. Lookalike prefixes, traversal segments, unbacked roots and
// missing staging children are left untouched.
func relocateCommandArgs(
	args []string,
	roots []commandContainerRoot,
	bundleDir, hostWorkspaceDir string,
	rewriteRoot func(commandContainerRoot, string) string,
	rewriteBundle func(string) string,
) []string {
	if len(args) == 0 {
		return nil
	}
	out := relocateLegacyCommandArgs(args, roots, rewriteRoot)
	return relocateBundleArgs(out, bundleDir, hostWorkspaceDir, rewriteBundle)
}

func relocateLegacyCommandArgs(args []string, roots []commandContainerRoot, rewriteRoot func(commandContainerRoot, string) string) []string {
	out := slices.Clone(args)
	for i, arg := range out {
		root, suffix, ok := matchCommandContainerRoot(arg, roots)
		if !ok {
			continue
		}
		out[i] = rewriteRoot(root, suffix)
	}
	return out
}

// matchCommandContainerRoot reports the runtime-backed root matching raw and the verbatim suffix
// after that root. Both legacy and canonical spellings are matched. Only exact roots and
// slash-delimited children match; lookalike prefixes, backslashes, traversal segments, unbacked
// roots and missing staging children never match.
func matchCommandContainerRoot(raw string, roots []commandContainerRoot) (commandContainerRoot, string, bool) {
	if raw == "" || strings.Contains(raw, `\`) || !strings.HasPrefix(raw, "/") {
		return commandContainerRoot{}, "", false
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return commandContainerRoot{}, "", false
		}
	}
	for _, root := range roots {
		for _, alias := range root.aliases() {
			suffix, ok := trimLegacyRootPrefix(raw, alias)
			if !ok {
				continue
			}
			if !commandRootChildExists(root, suffix) {
				continue
			}
			return root, suffix, true
		}
	}
	return commandContainerRoot{}, "", false
}

func trimLegacyRootPrefix(raw, legacyRoot string) (string, bool) {
	if raw == legacyRoot {
		return "", true
	}
	if strings.HasPrefix(raw, legacyRoot+"/") {
		return strings.TrimPrefix(raw, legacyRoot), true
	}
	return "", false
}

func commandRootChildExists(root commandContainerRoot, suffix string) bool {
	cleaned := path.Clean(suffix)
	rel := strings.TrimPrefix(cleaned, "/")
	if rel == "." {
		rel = ""
	}
	_, err := os.Stat(filepath.Join(root.hostDir, filepath.FromSlash(rel)))
	return err == nil
}

// relocateBundleArgs is the shared selection core for bundle-argument relocation. rewrite maps a
// cleaned bundle-relative path (e.g. "config/x.sh") to the path form the target runtime uses.
func relocateBundleArgs(args []string, bundleDir, hostWorkspaceDir string, rewrite func(cleaned string) string) []string {
	if len(args) == 0 {
		return nil
	}
	out := slices.Clone(args)
	trimmedBundle := strings.TrimSpace(bundleDir)
	if trimmedBundle == "" {
		return out
	}
	trimmedWS := strings.TrimSpace(hostWorkspaceDir)
	for i, arg := range out {
		cleaned, ok := cleanBundleCommandArg(arg)
		if !ok {
			continue
		}
		bundlePath := filepath.Join(trimmedBundle, filepath.FromSlash(cleaned))
		if _, err := os.Stat(bundlePath); err != nil {
			continue
		}
		if trimmedWS != "" {
			wsPath := filepath.Join(trimmedWS, filepath.FromSlash(cleaned))
			if _, err := os.Stat(wsPath); err == nil {
				continue
			}
		}
		out[i] = rewrite(cleaned)
	}
	return out
}

func cleanBundleCommandArg(raw string) (string, bool) {
	if raw == "" || strings.Contains(raw, `\`) || strings.HasPrefix(raw, "/") {
		return "", false
	}
	if len(raw) >= 2 && isASCIIAlpha(raw[0]) && raw[1] == ':' {
		return "", false
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(raw)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if strings.HasPrefix(cleaned, "config/") || strings.HasPrefix(cleaned, "modules/") {
		return cleaned, true
	}
	return "", false
}

// pluginPortPublishFlag returns the `-p` argument used to expose ContainerPluginPort. The plugin
// listener always binds the published loopback port and enforces mandatory per-session RSA-4096 mTLS.
func pluginPortPublishFlag() string {
	return fmt.Sprintf("127.0.0.1::%d", ContainerPluginPort)
}

// extraPluginPortPublishFlag returns the `-p` argument that publishes one extra container plugin
// port to a random loopback host port. The expert roles always bind loopback: their listeners are
// per-session mTLS endpoints that must never be reachable from another host.
func extraPluginPortPublishFlag(port int) string {
	return fmt.Sprintf("127.0.0.1::%d", port)
}

// normalizeExtraPluginPorts validates and copies the requested extra plugin ports. A port must be a
// real TCP port and must not collide with the frozen container plugin port.
func normalizeExtraPluginPorts(ports []int) ([]int, error) {
	if len(ports) == 0 {
		return nil, nil
	}
	out := make([]int, 0, len(ports))
	seen := make(map[int]struct{}, len(ports))
	for _, port := range ports {
		if port <= 0 || port > 65535 {
			return nil, fmt.Errorf("extra plugin port %d must be a valid TCP port", port)
		}
		if port == ContainerPluginPort {
			return nil, fmt.Errorf("extra plugin port %d collides with the container plugin port", port)
		}
		if _, dup := seen[port]; dup {
			return nil, fmt.Errorf("extra plugin port %d is requested more than once", port)
		}
		seen[port] = struct{}{}
		out = append(out, port)
	}
	return out, nil
}

// parseHostPort extracts the host port of one published `runtime port` mapping.
func parseHostPort(raw string) (int, error) {
	_, port, err := NormalizePublishedLoopbackAddr(raw)
	return port, err
}

// commandOutputTail joins the stdout and stderr of a passed command and keeps only its last
// CommandResultOutputLimit bytes, so a chatty command cannot inflate a run checkpoint.
func commandOutputTail(stdout, stderr string) string {
	combined := stdout
	if stderr != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += stderr
	}
	if len(combined) <= CommandResultOutputLimit {
		return combined
	}
	return combined[len(combined)-CommandResultOutputLimit:]
}

// appendCommandResult records the trailing output of one passed command. A nil Results slice
// keeps RunCommands a pure pass/fail check.
func appendCommandResult(spec CommandBatchSpec, name string, exitCode int, stdout, stderr string) {
	if spec.Results == nil {
		return
	}
	*spec.Results = append(*spec.Results, CommandRunResult{
		Name:       SanitizeProcessOutput(name),
		ExitCode:   exitCode,
		OutputTail: SanitizeProcessOutput(commandOutputTail(stdout, stderr)),
	})
}
