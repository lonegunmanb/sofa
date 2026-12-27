package runtime

import (
	"errors"
	"fmt"
	"net"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// ContainerLLMProxySocketDir is the workspace-external container directory
	// reserved for the LLM proxy socket mount.
	ContainerLLMProxySocketDir = "/.nib"
	// ContainerLLMProxySocketPath is the fixed in-container path of the host UDS
	// LLM egress gateway.
	ContainerLLMProxySocketPath = "/.nib/llm-proxy.sock"
	// EnvLLMProxySocket, EnvLLMProxyToken, and EnvLLMProxyUpstream are the only
	// proxy-related container environment variables injected by the runtime.
	EnvLLMProxySocket   = "SOFA_LLM_PROXY_SOCKET"
	EnvLLMProxyToken    = "SOFA_LLM_PROXY_TOKEN" //nolint:gosec // G101: environment variable name constant, not a credential
	EnvLLMProxyUpstream = "SOFA_LLM_PROXY_UPSTREAM"
)

func validateLLMProxyConfig(layout SessionMountLayout) error {
	if err := validateLLMProxyReservedMounts(layout); err != nil {
		return err
	}
	if err := validateLLMProxyReservedEnv(layout.Env); err != nil {
		return err
	}
	if err := validateLLMProxyReservedEnv(layout.HandshakeEnv); err != nil {
		return err
	}
	return validateLLMProxyTriple(layout.LLMProxySocketPath, layout.LLMProxyToken, layout.LLMProxyUpstreamHost)
}

func validateLLMProxyReservedMounts(layout SessionMountLayout) error {
	for _, mount := range layout.Sandbox.Mounts {
		if isReservedLLMProxyMount(mount.Target) {
			return fmt.Errorf("mount target %q is reserved for the llm proxy", mount.Target)
		}
	}
	for _, mount := range layout.RoleMounts {
		if isReservedLLMProxyExactMount(mount.Target) {
			return fmt.Errorf("mount target %q is reserved for the llm proxy", mount.Target)
		}
	}
	for _, mount := range layout.ExtraMounts {
		if isReservedLLMProxyExactMount(mount.Target) {
			return fmt.Errorf("mount target %q is reserved for the llm proxy", mount.Target)
		}
	}
	return nil
}

func isReservedLLMProxyMount(target string) bool {
	cleaned := path.Clean(target)
	return cleaned == ContainerLLMProxySocketDir ||
		cleaned == ContainerLLMProxySocketPath ||
		strings.HasPrefix(cleaned, ContainerLLMProxySocketDir+"/")
}

// isReservedLLMProxyExactMount guards runtime-managed mounts that may coexist with sibling
// subdirectories under ContainerLLMProxySocketDir (for example /.nib/harness or /.nib/bundle).
// Only the exact socket directory (which would shadow the whole directory) and the exact socket
// path (which would overwrite the active socket) are reserved.
func isReservedLLMProxyExactMount(target string) bool {
	cleaned := path.Clean(target)
	return cleaned == ContainerLLMProxySocketDir || cleaned == ContainerLLMProxySocketPath
}

func validateLLMProxyReservedEnv(entries []string) error {
	for _, entry := range entries {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "SOFA_LLM_PROXY_") {
			return fmt.Errorf("env key %q is reserved for the llm proxy", key)
		}
	}
	return nil
}

func validateLLMProxyTriple(socketPath, token, upstreamHost string) error {
	configured := socketPath != "" || token != "" || upstreamHost != ""
	if !configured {
		return nil
	}
	if socketPath == "" || token == "" || upstreamHost == "" {
		return errors.New("llm proxy configuration requires socket path, token, and upstream host together")
	}
	if err := validateLLMProxySocketPath(socketPath); err != nil {
		return err
	}
	if err := validateLLMProxyToken(token); err != nil {
		return err
	}
	return validateLLMProxyUpstreamHost(upstreamHost)
}

func validateLLMProxySocketPath(socketPath string) error {
	if strings.TrimSpace(socketPath) != socketPath || containsLLMProxyControl(socketPath) {
		return errors.New("llm proxy socket path must not contain whitespace or control characters")
	}
	if !filepath.IsAbs(socketPath) {
		return fmt.Errorf("llm proxy socket path %q must be absolute", socketPath)
	}
	return nil
}

func validateLLMProxyToken(token string) error {
	if len(token) < 32 || len(token) > 256 {
		return fmt.Errorf("llm proxy token length %d must be between 32 and 256 characters", len(token))
	}
	for index := 0; index < len(token); index++ {
		value := token[index]
		if (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z') ||
			(value >= '0' && value <= '9') || value == '-' || value == '_' {
			continue
		}
		return errors.New("llm proxy token must use only base64url characters")
	}
	return nil
}

func validateLLMProxyUpstreamHost(host string) error {
	if host == "" || strings.TrimSpace(host) != host || containsLLMProxyControl(host) {
		return fmt.Errorf("llm proxy upstream host %q contains whitespace or control characters", host)
	}
	if strings.ContainsAny(host, "/\\@?#") {
		return fmt.Errorf("llm proxy upstream host %q must be a bare host or host:port", host)
	}
	hostPart := host
	if parsedHost, port, err := net.SplitHostPort(host); err == nil {
		if parsedHost == "" {
			return errors.New("llm proxy upstream host is empty")
		}
		portValue, convErr := strconv.Atoi(port)
		if convErr != nil || portValue < 1 || portValue > 65535 {
			return fmt.Errorf("llm proxy upstream port %q is invalid", port)
		}
		hostPart = parsedHost
	} else if strings.Count(host, ":") == 1 {
		return fmt.Errorf("llm proxy upstream host %q has an invalid port suffix", host)
	}
	if ip := net.ParseIP(strings.Trim(hostPart, "[]")); ip != nil {
		return nil
	}
	if err := validateLLMProxyHostname(strings.TrimSuffix(strings.ToLower(hostPart), ".")); err != nil {
		return fmt.Errorf("llm proxy upstream host %q is invalid: %w", host, err)
	}
	return nil
}

func validateLLMProxyHostname(host string) error {
	if len(host) == 0 || len(host) > 253 {
		return errors.New("hostname length is invalid")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("hostname label is invalid")
		}
		for index := 0; index < len(label); index++ {
			value := label[index]
			if (value >= 'a' && value <= 'z') || (value >= '0' && value <= '9') || value == '-' {
				continue
			}
			return errors.New("hostname contains an invalid character")
		}
	}
	return nil
}

func containsLLMProxyControl(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] <= 0x20 || value[index] == 0x7f {
			return true
		}
	}
	return false
}

func appendLLMProxyEnvironmentArgs(args []string, layout SessionMountLayout) []string {
	if layout.LLMProxySocketPath == "" {
		return args
	}
	return append(args,
		"-e", EnvLLMProxySocket+"="+ContainerLLMProxySocketPath,
		"-e", EnvLLMProxyToken+"="+layout.LLMProxyToken,
		"-e", EnvLLMProxyUpstream+"="+layout.LLMProxyUpstreamHost,
	)
}

func appendLLMProxyMountArgs(args []string, layout SessionMountLayout) ([]string, error) {
	if layout.LLMProxySocketPath == "" {
		return args, nil
	}
	absSocket, err := filepath.Abs(layout.LLMProxySocketPath)
	if err != nil {
		return nil, fmt.Errorf("resolve llm proxy socket path %q: %w", layout.LLMProxySocketPath, err)
	}
	return appendBindMountArg(args, BindMount{
		Source:   filepath.Clean(absSocket),
		Target:   ContainerLLMProxySocketPath,
		ReadOnly: true,
	}), nil
}
