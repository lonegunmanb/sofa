package llmproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NewHTTPClient returns an HTTP client that dials the given Unix socket and
// never follows redirects. It is used by host components and tests to reach an
// Attempt gateway.
func NewHTTPClient(socketPath string) (*http.Client, error) {
	if err := validateSocketPath(socketPath); err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: upstreamDialTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		DisableCompression: true,
		ForceAttemptHTTP2:  false,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// NewHTTPClient builds a UDS HTTP client for this endpoint.
func (e Endpoint) NewHTTPClient() (*http.Client, error) {
	return NewHTTPClient(e.SocketPath)
}

// NewRequest builds a logical-HTTP request addressed to the endpoint's
// allowlisted upstream host, carrying the ephemeral virtual bearer token.
func (e Endpoint) NewRequest(ctx context.Context, method, requestPath string, body io.Reader) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateEndpointRequest(e); err != nil {
		return nil, err
	}
	parsedPath, err := parseOriginPath(requestPath)
	if err != nil {
		return nil, err
	}
	target := &url.URL{
		Scheme:   "http",
		Host:     endpointURLHost(e.UpstreamHost),
		Path:     parsedPath.Path,
		RawPath:  parsedPath.RawPath,
		RawQuery: parsedPath.RawQuery,
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+e.VirtualToken)
	return req, nil
}

func validateEndpointRequest(e Endpoint) error {
	if _, err := canonicalHost(e.UpstreamHost); err != nil {
		return fmt.Errorf("llmproxy: invalid endpoint upstream host %q: %w", e.UpstreamHost, err)
	}
	if err := validateVirtualToken(e.VirtualToken); err != nil {
		return fmt.Errorf("llmproxy: invalid endpoint virtual token: %w", err)
	}
	return nil
}

func parseOriginPath(requestPath string) (*url.URL, error) {
	if requestPath == "" || strings.TrimSpace(requestPath) != requestPath || containsControl(requestPath) {
		return nil, errors.New("llmproxy: request path is required and must not contain whitespace or control characters")
	}
	if !strings.HasPrefix(requestPath, "/") {
		return nil, fmt.Errorf("llmproxy: request path %q must be origin-form", requestPath)
	}
	parsed, err := url.Parse(requestPath)
	if err != nil {
		return nil, fmt.Errorf("llmproxy: parse request path: %w", err)
	}
	if parsed.IsAbs() || parsed.Host != "" || parsed.Scheme != "" || parsed.Opaque != "" {
		return nil, errors.New("llmproxy: request path must not carry scheme or host")
	}
	if parsed.Path == "" {
		parsed.Path = "/"
	}
	return parsed, nil
}

func endpointURLHost(host string) string {
	if ip := net.ParseIP(host); ip != nil && strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}
