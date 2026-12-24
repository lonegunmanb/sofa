package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

const (
	defaultNerdctlTOMLPath = "/etc/nerdctl/nerdctl.toml"
	nerdctlAddressEnv      = "CONTAINERD_ADDRESS"
	nerdctlNamespaceEnv    = "CONTAINERD_NAMESPACE"
	nerdctlTOMLEnv         = "NERDCTL_TOML"
)

// ResolveNerdctlVolumeStoreConfig resolves the effective nerdctl data root, namespace, and
// containerd address the same way the nerdctl CLI does: TOML config first (NERDCTL_TOML or the
// rootful/rootless default location), then env overrides (CONTAINERD_ADDRESS and
// CONTAINERD_NAMESPACE; data_root has no env override), then built-in rootful/rootless defaults.
// An unreadable config other than os.ErrNotExist or a malformed relevant key fails closed.
func ResolveNerdctlVolumeStoreConfig() (sandboxspec.NerdctlVolumeStoreConfig, error) {
	rootless := nerdctlRootless()
	cfgPath, err := nerdctlTOMLPath(rootless)
	if err != nil {
		return sandboxspec.NerdctlVolumeStoreConfig{}, err
	}
	dataRoot, err := defaultNerdctlDataRoot(rootless)
	if err != nil {
		return sandboxspec.NerdctlVolumeStoreConfig{}, err
	}
	cfg := sandboxspec.NerdctlVolumeStoreConfig{
		DataRoot:  dataRoot,
		Namespace: "default",
		Address:   "/run/containerd/containerd.sock",
	}

	if cfgPath != "" {
		data, readErr := os.ReadFile(cfgPath) //nolint:gosec // G304: path comes from NERDCTL_TOML or nerdctl's fixed config location, matching the nerdctl CLI's own read
		switch {
		case readErr == nil:
			parsed, parseErr := parseNerdctlTOML(data)
			if parseErr != nil {
				return cfg, fmt.Errorf("resolve nerdctl config %q: %w", cfgPath, parseErr)
			}
			if parsed.Address != "" {
				cfg.Address = parsed.Address
			}
			if parsed.Namespace != "" {
				cfg.Namespace = parsed.Namespace
			}
			if parsed.DataRoot != "" {
				cfg.DataRoot = parsed.DataRoot
			}
		case !os.IsNotExist(readErr):
			return cfg, fmt.Errorf("read nerdctl config %q: %w", cfgPath, readErr)
		}
	}

	if v := strings.TrimSpace(os.Getenv(nerdctlAddressEnv)); v != "" {
		cfg.Address = v
	}
	if v := strings.TrimSpace(os.Getenv(nerdctlNamespaceEnv)); v != "" {
		cfg.Namespace = v
	}
	return cfg.WithDefaults(), nil
}

// nerdctlRootless mirrors nerdctl's rootlessutil.IsRootless: either a non-root euid, or a root
// process inside a user namespace launched by RootlessKit (which sets ROOTLESSKIT_STATE_DIR).
func nerdctlRootless() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if os.Geteuid() != 0 {
		return true
	}
	return os.Getenv("ROOTLESSKIT_STATE_DIR") != "" && runningInUserNS()
}

func runningInUserNS() bool {
	data, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		return false
	}
	line := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	fields := strings.Fields(line)
	if len(fields) != 3 {
		return false
	}
	inside, errInside := strconv.ParseUint(fields[0], 10, 64)
	outside, errOutside := strconv.ParseUint(fields[1], 10, 64)
	length, errLength := strconv.ParseUint(fields[2], 10, 64)
	if errInside != nil || errOutside != nil || errLength != nil {
		return false
	}
	return inside != 0 || outside != 0 || length != 4294967295
}

func nerdctlTOMLPath(rootless bool) (string, error) {
	if path := strings.TrimSpace(os.Getenv(nerdctlTOMLEnv)); path != "" {
		return path, nil
	}
	if !rootless {
		return defaultNerdctlTOMLPath, nil
	}
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" {
		home := os.Getenv("HOME")
		if home == "" {
			return "", fmt.Errorf("resolve nerdctl config path: XDG_CONFIG_HOME and HOME are unset")
		}
		configHome = filepath.Join(home, ".config")
	}
	return filepath.Join(configHome, "nerdctl", "nerdctl.toml"), nil
}

func defaultNerdctlDataRoot(rootless bool) (string, error) {
	if !rootless {
		return "/var/lib/nerdctl", nil
	}
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		home := os.Getenv("HOME")
		if home == "" {
			return "", fmt.Errorf("resolve nerdctl data root: XDG_DATA_HOME and HOME are unset")
		}
		dataHome = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dataHome, "nerdctl"), nil
}

// parseNerdctlTOML extracts the top-level string keys address, namespace, and data_root from a
// nerdctl.toml document. Bare and TOML-quoted keys (basic or literal strings) are decoded with
// TOML semantics. Unknown keys, sections, and comments are ignored; a relevant key with a
// non-string value fails closed.
func parseNerdctlTOML(data []byte) (sandboxspec.NerdctlVolumeStoreConfig, error) {
	var cfg sandboxspec.NerdctlVolumeStoreConfig
	topLevel := true
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			topLevel = false
			continue
		}
		if !topLevel {
			continue
		}
		rawKey, value, ok := splitTOMLAssignment(line)
		if !ok {
			continue
		}
		key, err := parseTOMLKey(rawKey)
		if err != nil {
			return cfg, fmt.Errorf("key: %w", err)
		}
		switch key {
		case "address", "namespace", "data_root":
			parsed, err := parseTOMLStringValue(value)
			if err != nil {
				return cfg, fmt.Errorf("%s: %w", key, err)
			}
			switch key {
			case "address":
				cfg.Address = parsed
			case "namespace":
				cfg.Namespace = parsed
			case "data_root":
				cfg.DataRoot = parsed
			}
		}
	}
	return cfg, nil
}

// parseTOMLKey decodes a TOML key token: quoted basic/literal strings follow TOML string escaping,
// while bare keys are returned as-is (dotted/nested keys never match the top-level config fields).
func parseTOMLKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("empty key")
	}
	if trimmed[0] == '"' || trimmed[0] == '\'' {
		return parseTOMLStringValue(trimmed)
	}
	return trimmed, nil
}

func splitTOMLAssignment(line string) (key, value string, ok bool) {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case escaped:
			escaped = false
		case inDouble && c == '\\':
			escaped = true
		case !inSingle && c == '"':
			inDouble = !inDouble
		case !inDouble && c == '\'':
			inSingle = !inSingle
		case !inDouble && !inSingle && c == '=':
			return line[:i], stripTOMLComment(line[i+1:]), true
		}
	}
	return "", "", false
}

func stripTOMLComment(value string) string {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case escaped:
			escaped = false
		case inDouble && c == '\\':
			escaped = true
		case !inSingle && c == '"':
			inDouble = !inDouble
		case !inDouble && c == '\'':
			inSingle = !inSingle
		case !inDouble && !inSingle && c == '#':
			return strings.TrimSpace(value[:i])
		}
	}
	return strings.TrimSpace(value)
}

func parseTOMLStringValue(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		unquoted, err := strconv.Unquote(trimmed)
		if err != nil {
			return "", fmt.Errorf("invalid double-quoted string: %w", err)
		}
		return unquoted, nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'' {
		return trimmed[1 : len(trimmed)-1], nil
	}
	return "", fmt.Errorf("value must be a string")
}
