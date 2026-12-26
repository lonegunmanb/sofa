// Package llmproxy provides a per-Attempt host-side Unix-domain-socket model
// egress gateway. Containers receive only a virtual bearer token and a mounted
// UDS path; real upstream credentials are resolved in host memory and injected
// exclusively on allow-listed upstream requests.
package llmproxy

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	// ContainerSocketDir is the workspace-external container directory that carries
	// the read-only LLM proxy socket.
	ContainerSocketDir = "/.nib"
	// ContainerSocketPath is the fixed in-container UDS path of the LLM gateway.
	ContainerSocketPath = "/.nib/llm-proxy.sock"
	// EnvSocket, EnvToken, and EnvUpstream are the only proxy-related container env vars.
	EnvSocket   = "SOFA_LLM_PROXY_SOCKET"
	EnvToken    = "SOFA_LLM_PROXY_TOKEN" //nolint:gosec // G101: environment variable name, not a credential value
	EnvUpstream = "SOFA_LLM_PROXY_UPSTREAM"
)

// ErrorCode identifies a structured gateway failure. Values are safe to return
// to callers because they never include secret material.
type ErrorCode string

const (
	CodeInvalidToken            ErrorCode = "INVALID_TOKEN"
	CodeUpstreamNotAllowed      ErrorCode = "UPSTREAM_NOT_ALLOWED"
	CodeUpstreamRedirectBlocked ErrorCode = "UPSTREAM_REDIRECT_BLOCKED"
	CodeUpstreamFailed          ErrorCode = "UPSTREAM_FAILED"
	CodeSecretUnavailable       ErrorCode = "SECRET_UNAVAILABLE"
)

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

// Upstream defines one explicitly allowlisted model-provider egress target.
// Host is the logical Host header accepted over UDS; BaseURL is the real target.
type Upstream struct {
	Host         string
	BaseURL      string
	SecretName   string
	AuthHeader   string
	AuthScheme   string
	ExtraHeaders map[string]string
	AllowPrivate bool
}

// Config configures a Manager.
type Config struct {
	Resolver   secrets.SecretResolver
	Upstreams  []Upstream
	SocketRoot string
}

// AttemptRequest starts one isolated proxy Attempt.
type AttemptRequest struct {
	AttemptID  string
	TaskKey    string
	Owner      model.OwnerRef
	SecretRefs []model.SecretRef
	Upstreams  []Upstream
}

// Endpoint is the container-facing or host-side description of one Attempt's
// UDS gateway.
type Endpoint struct {
	SocketPath   string
	UpstreamHost string
	VirtualToken string
}

type normalizedUpstream struct {
	upstream  Upstream
	host      string
	baseURL   *url.URL
	secretKey string
}

func normalizeUpstream(up Upstream) (normalizedUpstream, error) {
	host, err := canonicalHost(up.Host)
	if err != nil {
		return normalizedUpstream{}, fmt.Errorf("llmproxy: invalid upstream host %q: %w", up.Host, err)
	}
	baseURL, err := validateUpstreamBaseURL(up.BaseURL)
	if err != nil {
		return normalizedUpstream{}, fmt.Errorf("llmproxy: invalid upstream %q base_url: %w", host, err)
	}
	if err := validateUpstreamSecret(up.SecretName); err != nil {
		return normalizedUpstream{}, fmt.Errorf("llmproxy: invalid upstream %q: %w", host, err)
	}
	if err := validateUpstreamAuth(up); err != nil {
		return normalizedUpstream{}, fmt.Errorf("llmproxy: invalid upstream %q: %w", host, err)
	}
	if err := validateExtraHeaders(up.ExtraHeaders); err != nil {
		return normalizedUpstream{}, fmt.Errorf("llmproxy: invalid upstream %q: %w", host, err)
	}
	up.Host = strings.TrimSuffix(host, ".")
	up.ExtraHeaders = cloneStringMap(up.ExtraHeaders)
	return normalizedUpstream{upstream: up, host: host, baseURL: baseURL, secretKey: up.SecretName}, nil
}

func validateUpstreamBaseURL(raw string) (*url.URL, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || containsControlOrSpace(raw) {
		return nil, errors.New("base_url is required and must not contain whitespace or control characters")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse base_url: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("base_url scheme %q must be http or https", parsed.Scheme)
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return nil, errors.New("base_url host is required")
	}
	if parsed.User != nil || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("base_url must not contain credentials, query, fragment, or opaque parts")
	}
	if err := validateBaseURLHost(parsed.Host); err != nil {
		return nil, err
	}
	parsed.Scheme = scheme
	return parsed, nil
}

func validateBaseURLHost(hostPort string) error {
	host := hostPort
	if hostname, port, err := net.SplitHostPort(hostPort); err == nil {
		if err := validatePort(port); err != nil {
			return err
		}
		host = hostname
		if host == "" {
			return errors.New("base_url host is required")
		}
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		if isMetadataIP(ip) {
			return errors.New("base_url targets a metadata address")
		}
		return nil
	}
	if _, err := canonicalHost(host); err != nil {
		return fmt.Errorf("base_url host %q is invalid: %w", host, err)
	}
	return nil
}

func validateUpstreamSecret(secretName string) error {
	if secretName == "" || strings.TrimSpace(secretName) != secretName || containsControlOrSpace(secretName) {
		return errors.New("secret_name is required and must not contain whitespace or control characters")
	}
	return nil
}

func validateUpstreamAuth(up Upstream) error {
	if up.AuthHeader != "" {
		if strings.TrimSpace(up.AuthHeader) != up.AuthHeader || !validHeaderName(up.AuthHeader) {
			return fmt.Errorf("auth_header %q is not a valid HTTP header name", up.AuthHeader)
		}
	}
	if up.AuthScheme != "" && (strings.TrimSpace(up.AuthScheme) != up.AuthScheme || containsControlOrSpace(up.AuthScheme)) {
		return fmt.Errorf("auth_scheme %q is invalid", up.AuthScheme)
	}
	return nil
}

func validateExtraHeaders(headers map[string]string) error {
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		value := headers[name]
		if !validHeaderName(name) {
			return fmt.Errorf("extra header %q is not a valid HTTP header name", name)
		}
		if containsControl(value) {
			return fmt.Errorf("extra header %q contains control characters", name)
		}
	}
	return nil
}

func canonicalHost(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) != raw || containsControlOrSpace(raw) {
		return "", errors.New("host is required and must not contain whitespace or control characters")
	}
	if strings.ContainsAny(raw, "/\\@?#") {
		return "", errors.New("host must not contain a scheme, path, userinfo, query, or fragment")
	}
	host := raw
	if hostname, port, err := net.SplitHostPort(host); err == nil {
		if err := validatePort(port); err != nil {
			return "", err
		}
		host = hostname
	} else if strings.Count(host, ":") == 1 {
		return "", errors.New("host has an invalid port suffix")
	}
	if host == "" {
		return "", errors.New("host is empty")
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		if isMetadataIP(ip) {
			return "", errors.New("host is a metadata address")
		}
		return ip.String(), nil
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if isMetadataHostname(host) {
		return "", errors.New("host is a metadata hostname")
	}
	if err := validateHostname(host); err != nil {
		return "", err
	}
	return host, nil
}

func validateHostname(host string) error {
	if len(host) == 0 || len(host) > 253 {
		return errors.New("hostname length is invalid")
	}
	allNumeric := true
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return errors.New("hostname label length is invalid")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("hostname label must not start or end with a hyphen")
		}
		for index := 0; index < len(label); index++ {
			value := label[index]
			if value >= '0' && value <= '9' {
				continue
			}
			allNumeric = false
			if (value >= 'a' && value <= 'z') || value == '-' {
				continue
			}
			return fmt.Errorf("hostname contains invalid byte %q", value)
		}
	}
	if allNumeric {
		return errors.New("hostname must not be all numeric")
	}
	return nil
}

func validatePort(port string) error {
	value, err := strconv.Atoi(port)
	if err != nil || value < 1 || value > 65535 {
		return fmt.Errorf("port %q must be between 1 and 65535", port)
	}
	return nil
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for index := 0; index < len(name); index++ {
		if !isTokenByte(name[index]) {
			return false
		}
	}
	return true
}

func isTokenByte(value byte) bool {
	if value >= 'a' && value <= 'z' {
		return true
	}
	if value >= 'A' && value <= 'Z' {
		return true
	}
	if value >= '0' && value <= '9' {
		return true
	}
	switch value {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

func containsControlOrSpace(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] <= 0x20 || value[index] == 0x7f {
			return true
		}
	}
	return false
}

func containsControl(value string) bool {
	for index := 0; index < len(value); index++ {
		valueByte := value[index]
		if valueByte < 0x20 && valueByte != '\t' || valueByte == 0x7f {
			return true
		}
	}
	return false
}

func isMetadataHostname(host string) bool {
	normalized := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if normalized == "" {
		return false
	}
	if normalized == "metadata" || normalized == "instance-data" || normalized == "instance-data.ec2.internal" {
		return true
	}
	return strings.HasPrefix(normalized, "metadata.") || strings.HasSuffix(normalized, ".metadata.internal")
}

func isMetadataIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 169 && v4[1] == 254 {
			return true
		}
		if v4[0] == 100 && v4[1] == 100 && v4[2] == 100 && v4[3] == 200 {
			return true
		}
		if v4[0] == 192 && v4[1] == 0 && v4[2] == 0 && v4[3] == 192 {
			return true
		}
		return false
	}
	if ip.Equal(net.ParseIP("fd00:ec2::254")) {
		return true
	}
	return ip.IsLinkLocalUnicast()
}

func isPrivateOrLocalIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 0 {
			return true
		}
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
		if v4[0] == 192 && v4[1] == 0 && v4[2] == 0 {
			return true
		}
	}
	return false
}

func isForbiddenDialIP(ip net.IP, allowPrivate bool) bool {
	if isMetadataIP(ip) {
		return true
	}
	return !allowPrivate && isPrivateOrLocalIP(ip)
}

func validateVirtualToken(token string) error {
	if len(token) < 32 || len(token) > 256 {
		return fmt.Errorf("virtual token length %d must be between 32 and 256 characters", len(token))
	}
	for index := 0; index < len(token); index++ {
		value := token[index]
		if (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z') ||
			(value >= '0' && value <= '9') || value == '-' || value == '_' {
			continue
		}
		return errors.New("virtual token must use only base64url characters")
	}
	return nil
}

func validateSocketPath(socketPath string) error {
	if socketPath == "" || strings.TrimSpace(socketPath) != socketPath || containsControl(socketPath) {
		return errors.New("socket path is required and must not contain whitespace or control characters")
	}
	if !strings.HasPrefix(socketPath, "/") {
		return fmt.Errorf("socket path %q must be absolute", socketPath)
	}
	return nil
}

func cloneStringMap(source map[string]string) map[string]string {
	if source == nil {
		return nil
	}
	out := make(map[string]string, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}

func isAuthHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "authorization", "proxy-authorization", "x-api-key", "api-key", "x-goog-api-key", "x-auth-token",
		"x-sofa-llm-proxy-token":
		return true
	default:
		return false
	}
}
