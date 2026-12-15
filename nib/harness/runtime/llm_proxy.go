package runtime

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
)

const (
	// DefaultContainerLLMProxySocket is the fixed in-container UDS path of the
	// host LLM egress gateway.
	DefaultContainerLLMProxySocket = llmproxy.ContainerSocketPath
	// EnvLLMProxySocket, EnvLLMProxyToken, and EnvLLMProxyUpstream are the
	// harness environment variables that point a session at the UDS gateway.
	EnvLLMProxySocket   = llmproxy.EnvSocket
	EnvLLMProxyToken    = llmproxy.EnvToken
	EnvLLMProxyUpstream = llmproxy.EnvUpstream
)

// LLMProxyEndpoint describes the host UDS gateway endpoint handed to a harness
// session. SocketPath defaults to DefaultContainerLLMProxySocket.
type LLMProxyEndpoint struct {
	SocketPath   string
	VirtualToken string
	UpstreamHost string
}

// ApplyLLMProxyToSession rewrites a session so its provider and environment
// target the UDS gateway with only the ephemeral virtual token. The input
// SessionConfig, ProviderConfig, headers, and HarnessEnv are never mutated.
func ApplyLLMProxyToSession(cfg SessionConfig, endpoint LLMProxyEndpoint) (SessionConfig, error) {
	provider := cloneProviderConfig(cfg.Provider)
	var baseURL *url.URL
	if provider != nil {
		parsed, err := parseProviderBaseURL(provider.BaseURL)
		if err != nil {
			return SessionConfig{}, err
		}
		baseURL = parsed
	}
	normalized, err := normalizeLLMProxyEndpoint(endpoint, baseURL)
	if err != nil {
		return SessionConfig{}, err
	}
	adapted := cfg
	adapted.HarnessEnv = sanitizeHarnessEnv(cfg.HarnessEnv, provider)
	applyLLMProxyEnv(adapted.HarnessEnv, normalized)
	if provider != nil {
		adapted.Provider = rewriteProviderForLLMProxy(provider, normalized, baseURL)
	}
	return adapted, nil
}

// MaterializeProviderConfigForLLMProxy builds a provider configuration that
// never resolves or reads a real host credential. All API-key and bearer-token
// references are ignored in favor of the ephemeral virtual token.
func MaterializeProviderConfigForLLMProxy(
	cfg ProviderInput,
	wireModel, modelID string,
	endpoint LLMProxyEndpoint,
) (ProviderConfig, error) {
	baseURL, err := parseProviderBaseURL(cfg.Endpoint)
	if err != nil {
		return ProviderConfig{}, err
	}
	normalized, err := normalizeLLMProxyEndpoint(endpoint, baseURL)
	if err != nil {
		return ProviderConfig{}, err
	}
	provider := ProviderConfig{
		Type:      cfg.Type,
		BaseURL:   cfg.Endpoint,
		Headers:   maps.Clone(cfg.Headers),
		ModelID:   modelID,
		WireModel: wireModel,
	}
	if cfg.WireAPI != nil {
		provider.WireAPI = *cfg.WireAPI
	}
	if cfg.Transport != nil {
		provider.Transport = *cfg.Transport
	}
	rewritten := rewriteProviderForLLMProxy(&provider, normalized, baseURL)
	return *rewritten, nil
}

// NewLLMProxyHTTPClient returns an HTTP client that dials the UDS gateway and
// never follows redirects.
func NewLLMProxyHTTPClient(socketPath string) (*http.Client, error) {
	return llmproxy.NewHTTPClient(socketPath)
}

func cloneProviderConfig(provider *ProviderConfig) *ProviderConfig {
	if provider == nil {
		return nil
	}
	cloned := *provider
	cloned.Headers = maps.Clone(provider.Headers)
	return &cloned
}

func parseProviderBaseURL(raw string) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("llm proxy: parse provider base_url: %w", err)
	}
	if parsed.Hostname() == "" {
		if parsed.Scheme != "" || parsed.Host != "" {
			return nil, errors.New("llm proxy: provider base_url host is required")
		}
		return nil, errors.New("llm proxy: provider base_url must include a host")
	}
	return parsed, nil
}

func normalizeLLMProxyEndpoint(endpoint LLMProxyEndpoint, providerBase *url.URL) (LLMProxyEndpoint, error) {
	if err := validateHarnessLLMProxyToken(endpoint.VirtualToken); err != nil {
		return LLMProxyEndpoint{}, err
	}
	socketPath := endpoint.SocketPath
	if socketPath == "" {
		socketPath = DefaultContainerLLMProxySocket
	}
	if err := validateHarnessLLMProxySocket(socketPath); err != nil {
		return LLMProxyEndpoint{}, err
	}
	providerHost := ""
	if providerBase != nil {
		providerHost = strings.ToLower(providerBase.Hostname())
	}
	upstreamHost, err := resolveHarnessUpstreamHost(endpoint.UpstreamHost, providerHost)
	if err != nil {
		return LLMProxyEndpoint{}, err
	}
	return LLMProxyEndpoint{
		SocketPath:   socketPath,
		VirtualToken: endpoint.VirtualToken,
		UpstreamHost: upstreamHost,
	}, nil
}

func resolveHarnessUpstreamHost(raw, providerHost string) (string, error) {
	upstream := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	if upstream == "" {
		if providerHost == "" {
			return "", errors.New("llm proxy: upstream host is required")
		}
		return validateHarnessLLMProxyHost(providerHost)
	}
	validated, err := validateHarnessLLMProxyHost(upstream)
	if err != nil {
		return "", err
	}
	if providerHost != "" && !strings.EqualFold(providerHost, validated) {
		return "", fmt.Errorf("llm proxy: upstream host %q does not match provider host %q", raw, providerHost)
	}
	return validated, nil
}

func validateHarnessLLMProxyToken(token string) error {
	if len(token) < 32 || len(token) > 256 {
		return fmt.Errorf("llm proxy: virtual token length %d must be between 32 and 256 characters", len(token))
	}
	for index := 0; index < len(token); index++ {
		value := token[index]
		if (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z') ||
			(value >= '0' && value <= '9') || value == '-' || value == '_' {
			continue
		}
		return errors.New("llm proxy: virtual token must use only base64url characters")
	}
	return nil
}

func validateHarnessLLMProxySocket(socketPath string) error {
	if socketPath == "" || strings.TrimSpace(socketPath) != socketPath || containsHarnessLLMProxyControl(socketPath) {
		return errors.New("llm proxy: socket path must not contain whitespace or control characters")
	}
	if !strings.HasPrefix(socketPath, "/") {
		return fmt.Errorf("llm proxy: socket path %q must be absolute", socketPath)
	}
	return nil
}

func validateHarnessLLMProxyHost(host string) (string, error) {
	if host == "" || strings.TrimSpace(host) != host || containsHarnessLLMProxyControl(host) {
		return "", fmt.Errorf("llm proxy: upstream host %q contains whitespace or control characters", host)
	}
	if strings.ContainsAny(host, "/\\@?#") {
		return "", fmt.Errorf("llm proxy: upstream host %q must be a bare host or host:port", host)
	}
	hostPart := host
	if parsedHost, port, err := net.SplitHostPort(host); err == nil {
		if parsedHost == "" || port == "" {
			return "", errors.New("llm proxy: upstream host or port is empty")
		}
		hostPart = parsedHost
	} else if strings.Count(host, ":") == 1 {
		return "", fmt.Errorf("llm proxy: upstream host %q has an invalid port suffix", host)
	}
	if ip := net.ParseIP(strings.Trim(hostPart, "[]")); ip != nil {
		return strings.ToLower(ip.String()), nil
	}
	normalized := strings.TrimSuffix(strings.ToLower(hostPart), ".")
	for _, label := range strings.Split(normalized, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("llm proxy: upstream host %q is invalid", host)
		}
		for index := 0; index < len(label); index++ {
			value := label[index]
			if (value >= 'a' && value <= 'z') || (value >= '0' && value <= '9') || value == '-' {
				continue
			}
			return "", fmt.Errorf("llm proxy: upstream host %q is invalid", host)
		}
	}
	return normalized, nil
}

func containsHarnessLLMProxyControl(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] <= 0x20 || value[index] == 0x7f {
			return true
		}
	}
	return false
}

func rewriteProviderForLLMProxy(provider *ProviderConfig, endpoint LLMProxyEndpoint, baseURL *url.URL) *ProviderConfig {
	rewritten := cloneProviderConfig(provider)
	rewritten.BaseURL = rewrittenProxyBaseURL(endpoint.UpstreamHost, baseURL)
	rewritten.APIKey = endpoint.VirtualToken
	rewritten.BearerToken = ""
	rewriteProviderAuthHeaders(rewritten.Headers, endpoint.VirtualToken, provider.APIKey, provider.BearerToken)
	return rewritten
}

func rewrittenProxyBaseURL(upstreamHost string, baseURL *url.URL) string {
	rewritten := &url.URL{Scheme: "http", Host: upstreamHost}
	if baseURL != nil {
		rewritten.Path = baseURL.Path
		rewritten.RawPath = baseURL.RawPath
	}
	return rewritten.String()
}

func rewriteProviderAuthHeaders(headers map[string]string, virtualToken string, realSecrets ...string) {
	for name, value := range headers {
		lowerName := strings.ToLower(strings.TrimSpace(name))
		switch {
		case lowerName == "proxy-authorization":
			delete(headers, name)
		case lowerName == "authorization":
			headers[name] = "Bearer " + virtualToken
		case isHarnessAuthHeader(lowerName):
			headers[name] = virtualToken
		case containsAnySecret(value, realSecrets):
			headers[name] = virtualToken
		}
	}
}

func isHarnessAuthHeader(lowerName string) bool {
	switch lowerName {
	case "x-api-key", "api-key", "x-goog-api-key", "x-auth-token":
		return true
	default:
		return false
	}
}

func containsAnySecret(value string, secrets []string) bool {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(value, secret) {
			return true
		}
	}
	return false
}

func sanitizeHarnessEnv(original map[string]string, provider *ProviderConfig) map[string]string {
	if original == nil {
		return make(map[string]string)
	}
	realSecrets := providerSecretValues(provider)
	env := make(map[string]string, len(original)+3)
	for key, value := range original {
		if strings.HasPrefix(key, "SOFA_LLM_PROXY_") {
			continue
		}
		if isKnownProviderEnvKey(key) || containsAnySecret(value, realSecrets) {
			continue
		}
		env[key] = value
	}
	return env
}

func providerSecretValues(provider *ProviderConfig) []string {
	if provider == nil {
		return nil
	}
	secrets := make([]string, 0, 4)
	if provider.APIKey != "" {
		secrets = append(secrets, provider.APIKey)
	}
	if provider.BearerToken != "" {
		secrets = append(secrets, provider.BearerToken)
	}
	for name, value := range provider.Headers {
		if !isHarnessAuthHeader(strings.ToLower(strings.TrimSpace(name))) &&
			!strings.EqualFold(name, "Authorization") {
			continue
		}
		if token := strings.TrimSpace(strings.TrimPrefix(value, "Bearer ")); token != "" {
			secrets = append(secrets, token)
		}
	}
	return secrets
}

func isKnownProviderEnvKey(key string) bool {
	switch strings.ToUpper(strings.TrimSpace(key)) {
	case "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "AZURE_OPENAI_API_KEY", "AZURE_OPENAI_AD_TOKEN",
		"GOOGLE_API_KEY", "GEMINI_API_KEY", "MISTRAL_API_KEY", "COHERE_API_KEY",
		"OPENROUTER_API_KEY", "XAI_API_KEY", "DEEPSEEK_API_KEY":
		return true
	default:
		return false
	}
}

func applyLLMProxyEnv(env map[string]string, endpoint LLMProxyEndpoint) {
	env[EnvLLMProxySocket] = endpoint.SocketPath
	env[EnvLLMProxyToken] = endpoint.VirtualToken
	env[EnvLLMProxyUpstream] = endpoint.UpstreamHost
}
