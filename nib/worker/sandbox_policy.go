package worker

import (
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

var (
	namedHostMountKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	allowedSandboxRuntimes   = map[string]struct{}{
		"podman":        {},
		"docker":        {},
		"nerdctl":       {},
		"katacontainer": {},
		"host":          {},
	}
)

// Validate checks the worker's static sandbox configuration.
func (p WorkerSandboxPolicy) Validate() error {
	if p.ScratchRoot != "" {
		if err := validateHostPath(p.ScratchRoot); err != nil {
			return fmt.Errorf("worker sandbox scratch_root: %w", err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(p.NamedHostMounts)) {
		spec := p.NamedHostMounts[key]
		if !namedHostMountKeyPattern.MatchString(key) {
			return fmt.Errorf("%w: invalid named host mount key %q", executor.ErrSandboxInvalidArgument, key)
		}
		if err := validateHostPath(spec.HostPath); err != nil {
			return fmt.Errorf("worker sandbox named_host_mounts[%q]: %w", key, err)
		}
		if !spec.ReadOnly {
			return fmt.Errorf("%w: named host mount %q must be read-only", executor.ErrSandboxInvalidArgument, key)
		}
	}
	for _, ns := range slices.Sorted(maps.Keys(p.Namespaces)) {
		policy := p.Namespaces[ns]
		if err := validateNamespaceKey(ns); err != nil {
			return err
		}
		if err := validateNamespacePolicy(ns, policy, p.NamedHostMounts); err != nil {
			return err
		}
	}
	return nil
}

func validateNamespaceKey(ns string) error {
	if ns == "" || strings.TrimSpace(ns) != ns {
		return fmt.Errorf("%w: invalid sandbox namespace key %q", executor.ErrSandboxInvalidArgument, ns)
	}
	return nil
}

func validateNamespacePolicy(ns string, policy NamespaceSandboxPolicy, namedMounts map[string]NamedHostMountSpec) error {
	if err := validateAllowedNamedMounts(ns, policy.AllowedNamedHostMounts, namedMounts); err != nil {
		return err
	}
	return validateAllowedRuntimes(ns, policy.AllowedRuntimes)
}

func validateAllowedNamedMounts(ns string, mounts []string, namedMounts map[string]NamedHostMountSpec) error {
	seen := make(map[string]struct{}, len(mounts))
	for _, mount := range mounts {
		if mount == "" || strings.TrimSpace(mount) != mount {
			return fmt.Errorf("%w: sandbox namespace %q has invalid named host mount %q", executor.ErrSandboxInvalidArgument, ns, mount)
		}
		if _, dup := seen[mount]; dup {
			return fmt.Errorf("%w: sandbox namespace %q has duplicate named host mount %q", executor.ErrSandboxInvalidArgument, ns, mount)
		}
		if _, ok := namedMounts[mount]; !ok {
			return fmt.Errorf("%w: sandbox namespace %q references unknown named host mount %q", executor.ErrSandboxInvalidArgument, ns, mount)
		}
		seen[mount] = struct{}{}
	}
	return nil
}

func validateAllowedRuntimes(ns string, runtimes []string) error {
	seen := make(map[string]struct{}, len(runtimes))
	for _, runtimeName := range runtimes {
		if runtimeName == "" || strings.TrimSpace(runtimeName) != runtimeName {
			return fmt.Errorf("%w: sandbox namespace %q has invalid runtime %q", executor.ErrSandboxInvalidArgument, ns, runtimeName)
		}
		if _, ok := allowedSandboxRuntimes[runtimeName]; !ok {
			return fmt.Errorf("%w: sandbox namespace %q has unsupported runtime %q", executor.ErrSandboxInvalidArgument, ns, runtimeName)
		}
		if _, dup := seen[runtimeName]; dup {
			return fmt.Errorf("%w: sandbox namespace %q has duplicate runtime %q", executor.ErrSandboxInvalidArgument, ns, runtimeName)
		}
		seen[runtimeName] = struct{}{}
	}
	return nil
}

func validateHostPath(hostPath string) error {
	if hostPath == "" || strings.TrimSpace(hostPath) == "" {
		return fmt.Errorf("%w: host path must not be empty", executor.ErrSandboxInvalidArgument)
	}
	if strings.ContainsAny(hostPath, "\x00\r\n") {
		return fmt.Errorf("%w: host path contains a control character", executor.ErrSandboxInvalidArgument)
	}
	if !filepath.IsAbs(hostPath) {
		return fmt.Errorf("%w: host path %q must be absolute", executor.ErrSandboxInvalidArgument, hostPath)
	}
	if hasUnsafeColon(hostPath) {
		return fmt.Errorf("%w: host path %q contains an unsafe colon", executor.ErrSandboxInvalidArgument, hostPath)
	}
	cleaned := filepath.Clean(hostPath)
	if filepath.Dir(cleaned) == cleaned {
		return fmt.Errorf("%w: host path %q must not be a filesystem root", executor.ErrSandboxInvalidArgument, hostPath)
	}
	return nil
}

func hasUnsafeColon(path string) bool {
	if len(path) >= 3 && isASCIIAlpha(path[0]) && path[1] == ':' && (path[2] == '/' || path[2] == '\\') {
		return strings.ContainsRune(path[3:], ':')
	}
	return strings.ContainsRune(path, ':')
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// Clone returns an independent copy of the sandbox policy.
func (p WorkerSandboxPolicy) Clone() WorkerSandboxPolicy {
	out := WorkerSandboxPolicy{ScratchRoot: p.ScratchRoot}
	if p.NamedHostMounts != nil {
		out.NamedHostMounts = make(map[string]NamedHostMountSpec, len(p.NamedHostMounts))
		for key, spec := range p.NamedHostMounts {
			out.NamedHostMounts[key] = spec
		}
	}
	if p.Namespaces != nil {
		out.Namespaces = make(map[string]NamespaceSandboxPolicy, len(p.Namespaces))
		for key, policy := range p.Namespaces {
			out.Namespaces[key] = NamespaceSandboxPolicy{
				AllowDockerNesting:     policy.AllowDockerNesting,
				AllowedNamedHostMounts: cloneStrings(policy.AllowedNamedHostMounts),
				AllowedRuntimes:        cloneStrings(policy.AllowedRuntimes),
			}
		}
	}
	return out
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// ExtractWorkerRuntimes returns the supported runtimes from worker attributes.
func ExtractWorkerRuntimes(attrs map[string]string, allowHost bool) []string {
	raw := strings.TrimSpace(attrs["runtime"])
	if raw == "" {
		return nil
	}
	seen := make(map[string]struct{}, 5)
	out := make([]string, 0, 5)
	for _, part := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if !isAllowedSandboxRuntime(name, allowHost) {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func isConcreteSandboxRuntime(name string) bool {
	switch name {
	case "podman", "docker", "nerdctl", "katacontainer":
		return true
	default:
		return false
	}
}

func isAllowedSandboxRuntime(name string, allowHost bool) bool {
	if isConcreteSandboxRuntime(name) {
		return true
	}
	return allowHost && name == "host"
}

// ResolveNamespacePolicy returns the effective sandbox policy for ns.
func (p WorkerSandboxPolicy) ResolveNamespacePolicy(ns string, workerRuntimes []string, allowHost bool) (ResolvedNamespacePolicy, error) {
	if ns == "" || strings.TrimSpace(ns) != ns {
		return ResolvedNamespacePolicy{}, executor.ErrSandboxPermissionDenied
	}
	supported := normalizeSupportedRuntimes(workerRuntimes, allowHost)
	policy, configured := p.Namespaces[ns]
	if !configured {
		return ResolvedNamespacePolicy{AllowedRuntimes: supported}, nil
	}
	resolved := ResolvedNamespacePolicy{
		AllowDockerNesting:     policy.AllowDockerNesting,
		AllowedNamedHostMounts: sortedStringCopy(policy.AllowedNamedHostMounts),
	}
	if len(policy.AllowedRuntimes) == 0 {
		resolved.AllowedRuntimes = supported
		return resolved, nil
	}
	allowed := normalizeSupportedRuntimes(policy.AllowedRuntimes, allowHost)
	resolved.AllowedRuntimes = intersectSorted(supported, allowed)
	return resolved, nil
}

func normalizeSupportedRuntimes(in []string, allowHost bool) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		name := strings.ToLower(strings.TrimSpace(raw))
		if !isAllowedSandboxRuntime(name, allowHost) {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func sortedStringCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	sort.Strings(out)
	return out
}

func intersectSorted(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(b))
	for _, value := range b {
		set[value] = struct{}{}
	}
	out := make([]string, 0, len(a))
	for _, value := range a {
		if _, ok := set[value]; ok {
			out = append(out, value)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
