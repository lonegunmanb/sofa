package llmclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/redact"
)

const (
	// MaxResponseBytes caps every provider response body read from the wire.
	MaxResponseBytes = 1 << 20
	// DefaultMaxOutputTokens is used when the caller does not set a token limit.
	DefaultMaxOutputTokens = 2048
	anthropicVersion       = "2023-06-01"
)

// Options configures a minimal single-turn LLM client.
type Options struct {
	// LookupEnv resolves proxy environment variables. Defaults to os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// ProxySocketPath and ProxyVirtualToken enable llmproxy UDS routing when the
	// request credential equals ProxyVirtualToken.
	ProxySocketPath   string
	ProxyVirtualToken string
	// Redactor merges additional secret patterns into error scrubbing.
	Redactor *redact.Redactor
}

// Request describes one plain-text, non-streaming completion request.
type Request struct {
	Type            string
	Endpoint        string
	WireAPI         string
	Headers         map[string]string
	APIKey          string
	BearerToken     string
	Model           string
	ReasoningEffort string
	MaxOutputTokens int
	Prompt          string
}

// Client performs single-turn plain-text provider calls without retries or tools.
type Client struct {
	opts Options
}

// New returns a minimal LLM client. No request state is retained across calls.
func New(opts Options) *Client {
	return &Client{opts: opts}
}

// Complete sends one request and returns the provider's plain text response.
func (c *Client) Complete(ctx context.Context, req Request) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	red := c.redactorFor(req)
	normalized, err := normalizeRequest(req)
	if err != nil {
		return "", scrubError(red, err)
	}
	raw, err := c.doRequest(ctx, normalized, red)
	if err != nil {
		return "", scrubError(red, err)
	}
	text, err := parseWireResponse(normalized, raw)
	if err != nil {
		return "", scrubError(red, err)
	}
	return text, nil
}

func normalizeRequest(req Request) (Request, error) {
	req.Type = strings.ToLower(strings.TrimSpace(req.Type))
	req.WireAPI = strings.ToLower(strings.TrimSpace(req.WireAPI))
	switch req.Type {
	case "openai", "azure":
		if req.WireAPI == "" {
			req.WireAPI = "completions"
		}
		if req.WireAPI != "completions" && req.WireAPI != "responses" {
			return Request{}, fmt.Errorf("llmclient: unsupported wire_api %q", req.WireAPI)
		}
	case "anthropic":
		if req.WireAPI != "" {
			return Request{}, fmt.Errorf("llmclient: anthropic does not support wire_api %q", req.WireAPI)
		}
	default:
		return Request{}, fmt.Errorf("llmclient: unsupported provider type %q", req.Type)
	}
	if strings.TrimSpace(req.Model) == "" {
		return Request{}, errors.New("llmclient: model is required")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return Request{}, errors.New("llmclient: prompt is required")
	}
	if req.MaxOutputTokens < 0 {
		return Request{}, errors.New("llmclient: max_output_tokens must not be negative")
	}
	if req.MaxOutputTokens == 0 {
		req.MaxOutputTokens = DefaultMaxOutputTokens
	}
	if req.APIKey != "" && req.BearerToken != "" {
		return Request{}, errors.New("llmclient: api_key and bearer_token are mutually exclusive")
	}
	return req, nil
}

func (c *Client) doRequest(ctx context.Context, req Request, red *redact.Redactor) ([]byte, error) {
	body, err := buildWireBody(req)
	if err != nil {
		return nil, err
	}
	parsed, targetURL, requestPath, err := resolveTarget(req)
	if err != nil {
		return nil, err
	}
	usesProxy := c.usesProxy(req)
	httpReq, client, err := c.buildHTTPRequest(ctx, parsed, targetURL, requestPath, body, usesProxy)
	if err != nil {
		return nil, err
	}
	applyHeaders(httpReq.Header, req, usesProxy)
	if usesProxy {
		httpReq.Header.Set("Authorization", "Bearer "+c.opts.ProxyVirtualToken)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("llmclient: send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("llmclient: read response: %w", err)
	}
	if len(raw) > MaxResponseBytes {
		return nil, fmt.Errorf("llmclient: response body exceeds %d bytes", MaxResponseBytes)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		scrubbed := red.Scrub(string(raw))
		return nil, fmt.Errorf("llmclient: provider returned HTTP %d: %s", resp.StatusCode, truncateForError(scrubbed))
	}
	return raw, nil
}

func (c *Client) buildHTTPRequest(ctx context.Context, parsed *url.URL, targetURL, requestPath string, body []byte, usesProxy bool) (*http.Request, *http.Client, error) {
	if usesProxy {
		ep := llmproxy.Endpoint{
			SocketPath:   c.opts.ProxySocketPath,
			UpstreamHost: parsed.Host,
			VirtualToken: c.opts.ProxyVirtualToken,
		}
		client, err := ep.NewHTTPClient()
		if err != nil {
			return nil, nil, fmt.Errorf("llmclient: proxy client: %w", err)
		}
		httpReq, err := ep.NewRequest(ctx, http.MethodPost, requestPath, bytes.NewReader(body))
		if err != nil {
			return nil, nil, fmt.Errorf("llmclient: proxy request: %w", err)
		}
		return httpReq, client, nil
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("llmclient: build request: %w", err)
	}
	return httpReq, newDirectHTTPClient(c.lookupEnv()), nil
}

func (c *Client) usesProxy(req Request) bool {
	if strings.TrimSpace(c.opts.ProxySocketPath) == "" || c.opts.ProxyVirtualToken == "" {
		return false
	}
	credential := req.APIKey
	if credential == "" {
		credential = req.BearerToken
	}
	return credential != "" && credential == c.opts.ProxyVirtualToken
}

func (c *Client) lookupEnv() func(string) (string, bool) {
	if c.opts.LookupEnv != nil {
		return c.opts.LookupEnv
	}
	return os.LookupEnv
}

func buildWireBody(req Request) ([]byte, error) {
	switch req.Type {
	case "openai", "azure":
		return buildOpenAIWireBody(req)
	case "anthropic":
		return buildAnthropicWireBody(req)
	default:
		return nil, fmt.Errorf("llmclient: unsupported provider type %q", req.Type)
	}
}

func parseWireResponse(req Request, raw []byte) (string, error) {
	switch req.Type {
	case "openai", "azure":
		return parseOpenAIWireResponse(req, raw)
	case "anthropic":
		return parseAnthropicWireResponse(raw)
	default:
		return "", fmt.Errorf("llmclient: unsupported provider type %q", req.Type)
	}
}

func resolveTarget(req Request) (*url.URL, string, string, error) {
	parsed, err := url.Parse(req.Endpoint)
	if err != nil {
		return nil, "", "", fmt.Errorf("llmclient: parse endpoint: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, "", "", fmt.Errorf("llmclient: unsupported endpoint scheme %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return nil, "", "", errors.New("llmclient: endpoint host is required")
	}
	suffix := endpointSuffixFor(req, parsed.Path)
	baseEscaped := strings.TrimRight(parsed.EscapedPath(), "/")
	if baseEscaped != "" && !strings.HasPrefix(baseEscaped, "/") {
		baseEscaped = "/" + baseEscaped
	}
	fullEscaped := baseEscaped + suffix
	fullPath, err := url.PathUnescape(fullEscaped)
	if err != nil {
		return nil, "", "", errors.New("llmclient: invalid endpoint path encoding")
	}
	origin := &url.URL{Path: fullPath, RawPath: fullEscaped, RawQuery: parsed.RawQuery, ForceQuery: parsed.ForceQuery}
	target := *parsed
	target.Scheme = scheme
	target.Path = fullPath
	target.RawPath = fullEscaped
	target.RawQuery = parsed.RawQuery
	target.Fragment = ""
	return parsed, target.String(), origin.RequestURI(), nil
}

func endpointSuffixFor(req Request, endpointPath string) string {
	switch req.Type {
	case "anthropic":
		if strings.HasSuffix(strings.TrimRight(endpointPath, "/"), "/v1") {
			return "/messages"
		}
		return "/v1/messages"
	case "openai", "azure":
		if req.WireAPI == "responses" {
			return "/responses"
		}
		return "/chat/completions"
	default:
		return ""
	}
}

func applyHeaders(dst http.Header, req Request, usesProxy bool) {
	for name, value := range req.Headers {
		if strings.TrimSpace(name) == "" {
			continue
		}
		if usesProxy && isAuthHeaderName(strings.ToLower(strings.TrimSpace(name))) {
			continue
		}
		dst.Set(name, value)
	}
	if dst.Get("Content-Type") == "" {
		dst.Set("Content-Type", "application/json")
	}
	if req.Type == "anthropic" && dst.Get("anthropic-version") == "" {
		dst.Set("anthropic-version", anthropicVersion)
	}
	if usesProxy {
		return
	}
	switch req.Type {
	case "openai":
		if req.APIKey != "" {
			dst.Set("Authorization", "Bearer "+req.APIKey)
		} else if req.BearerToken != "" {
			dst.Set("Authorization", "Bearer "+req.BearerToken)
		}
	case "azure":
		if req.APIKey != "" {
			dst.Set("api-key", req.APIKey)
		} else if req.BearerToken != "" {
			dst.Set("Authorization", "Bearer "+req.BearerToken)
		}
	case "anthropic":
		if req.APIKey != "" {
			dst.Set("x-api-key", req.APIKey)
		} else if req.BearerToken != "" {
			dst.Set("Authorization", "Bearer "+req.BearerToken)
		}
	}
}

func newDirectHTTPClient(lookup func(string) (string, bool)) *http.Client {
	transport := cloneDefaultTransport()
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		return resolveProxyURL(lookup, req.URL)
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func cloneDefaultTransport() *http.Transport {
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		return base.Clone()
	}
	return &http.Transport{}
}

func resolveProxyURL(lookup func(string) (string, bool), target *url.URL) (*url.URL, error) {
	if target == nil {
		return nil, nil
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	if isLoopbackHost(target.Hostname()) {
		return nil, nil
	}
	scheme := strings.ToLower(target.Scheme)
	proxyRaw := ""
	if scheme == "https" {
		proxyRaw = firstLookupEnv(lookup, "HTTPS_PROXY", "https_proxy")
	}
	if proxyRaw == "" {
		proxyRaw = firstLookupEnv(lookup, "HTTP_PROXY", "http_proxy")
	}
	if proxyRaw != "" {
		if noProxyMatches(firstLookupEnv(lookup, "NO_PROXY", "no_proxy"), target) {
			return nil, nil
		}
		return parseProxyURL(proxyRaw)
	}
	if sofaRaw := firstLookupEnv(lookup, "SOFA_PROXY_URL"); sofaRaw != "" {
		if noProxyMatches(firstLookupEnv(lookup, "SOFA_NO_PROXY"), target) {
			return nil, nil
		}
		return parseProxyURL(sofaRaw)
	}
	return http.ProxyFromEnvironment(&http.Request{URL: target})
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func firstLookupEnv(lookup func(string) (string, bool), keys ...string) string {
	for _, key := range keys {
		if value, ok := lookup(key); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func parseProxyURL(raw string) (*url.URL, error) {
	candidate := raw
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		return nil, errors.New("llmclient: invalid proxy url")
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return nil, errors.New("llmclient: proxy url must include scheme and host")
	}
	return parsed, nil
}

func noProxyMatches(entries string, target *url.URL) bool {
	if entries == "" || target == nil {
		return false
	}
	host := strings.ToLower(target.Hostname())
	port := noProxyTargetPort(target)
	ip := net.ParseIP(host)
	for _, entry := range strings.Split(entries, ",") {
		if noProxyEntryMatches(strings.TrimSpace(entry), host, port, ip) {
			return true
		}
	}
	return false
}

func noProxyTargetPort(target *url.URL) string {
	if port := target.Port(); port != "" {
		return port
	}
	if strings.EqualFold(target.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(target.Scheme, "http") {
		return "80"
	}
	return ""
}

func noProxyEntryMatches(entry, host, port string, ip net.IP) bool {
	entry = strings.ToLower(strings.TrimSpace(entry))
	if entry == "" {
		return false
	}
	if entry == "*" {
		return true
	}
	if _, network, err := net.ParseCIDR(entry); err == nil {
		return ip != nil && network.Contains(ip)
	}
	entryPort := ""
	if entryHost, parsedPort, err := net.SplitHostPort(entry); err == nil {
		entryPort = parsedPort
		entry = strings.Trim(entryHost, "[]")
	}
	if entryPort != "" && entryPort != port {
		return false
	}
	if entryIP := net.ParseIP(entry); entryIP != nil {
		return ip != nil && entryIP.Equal(ip)
	}
	if ip != nil {
		return false
	}
	matchHost := false
	if strings.HasPrefix(entry, "*.") {
		entry = entry[1:]
	} else if !strings.HasPrefix(entry, ".") {
		matchHost = true
		entry = "." + entry
	}
	return strings.HasSuffix(host, entry) || (matchHost && host == entry[1:])
}

func (c *Client) redactorFor(req Request) *redact.Redactor {
	secrets := collectSecretValues(req, c.opts.ProxyVirtualToken)
	secrets = append(secrets, c.proxyEnvSecrets()...)
	if c.opts.Redactor != nil {
		return c.opts.Redactor.Merge(secrets)
	}
	return redact.NewStrict(secrets)
}

func (c *Client) proxyEnvSecrets() []string {
	lookup := c.lookupEnv()
	var secrets []string
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "SOFA_PROXY_URL", "NO_PROXY", "no_proxy", "SOFA_NO_PROXY"} {
		if value, ok := lookup(key); ok && strings.TrimSpace(value) != "" {
			secrets = append(secrets, value)
		}
	}
	return secrets
}

func collectSecretValues(req Request, proxyToken string) []string {
	var secrets []string
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			secrets = append(secrets, value)
		}
	}
	add(req.APIKey)
	add(req.BearerToken)
	add(proxyToken)
	for _, value := range req.Headers {
		add(value)
		if parts := strings.Fields(value); len(parts) > 1 {
			add(parts[len(parts)-1])
		}
	}
	return secrets
}

func isAuthHeaderName(lower string) bool {
	switch lower {
	case "authorization", "proxy-authorization", "x-api-key", "api-key", "x-goog-api-key", "x-auth-token",
		"x-sofa-llm-proxy-token":
		return true
	default:
		return false
	}
}

func scrubError(red *redact.Redactor, err error) error {
	if err == nil {
		return nil
	}
	return errors.New(red.Scrub(err.Error()))
}

func truncateForError(value string) string {
	const maxErrorBodyBytes = 2048
	if len(value) <= maxErrorBodyBytes {
		return value
	}
	cut := maxErrorBodyBytes
	for cut > 0 && (value[cut]&0xC0) == 0x80 {
		cut--
	}
	if start := strings.LastIndexByte(value[:cut], '['); start >= 0 &&
		cut < start+len(redact.Placeholder) &&
		value[start:cut] == redact.Placeholder[:cut-start] {
		cut = start
	}
	return value[:cut] + "...(truncated)"
}
