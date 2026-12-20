package llmproxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const upstreamDialTimeout = 10 * time.Second

func newUpstreamClient(allowPrivate bool) (*http.Client, *http.Transport) {
	dialer := &net.Dialer{Timeout: upstreamDialTimeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialUpstream(ctx, dialer, network, addr, allowPrivate)
		},
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   upstreamDialTimeout,
		ResponseHeaderTimeout: 5 * time.Minute,
		ExpectContinueTimeout: time.Second,
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return client, transport
}

func dialUpstream(ctx context.Context, dialer *net.Dialer, network, addr string, allowPrivate bool) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream address %q: %w", addr, err)
	}
	if host == "" || strings.TrimSpace(host) != host || containsControlOrSpace(host) {
		return nil, fmt.Errorf("invalid upstream host %q", host)
	}
	if isMetadataHostname(host) {
		return nil, errors.New("upstream metadata hostname is blocked")
	}
	targetIP, err := resolveAllowedIP(ctx, host, allowPrivate)
	if err != nil {
		return nil, err
	}
	return dialer.DialContext(ctx, network, net.JoinHostPort(targetIP.String(), port))
}

func resolveAllowedIP(ctx context.Context, host string, allowPrivate bool) (net.IP, error) {
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		if isForbiddenDialIP(ip, allowPrivate) {
			return nil, fmt.Errorf("upstream address %s is blocked by egress policy", ip.String())
		}
		return ip, nil
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve upstream host %q: %w", host, err)
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("upstream host %q resolved to no addresses", host)
	}
	for _, address := range addresses {
		if isForbiddenDialIP(address.IP, allowPrivate) {
			return nil, fmt.Errorf("upstream host %q resolved to blocked address %s", host, address.IP)
		}
	}
	return addresses[0].IP, nil
}

func buildUpstreamRequest(incoming *http.Request, up normalizedUpstream, secret string) (*http.Request, error) {
	target := upstreamTarget(up.baseURL, incoming)
	if target.Scheme != up.baseURL.Scheme || target.Host != up.baseURL.Host {
		return nil, errors.New("upstream target escaped allowlisted base URL")
	}
	//nolint:gosec // G704: scheme/host are fixed from the allowlisted base URL; Transport dialer enforces IP policy
	outReq, err := http.NewRequestWithContext(incoming.Context(), incoming.Method, target.String(), incoming.Body)
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	outReq.ContentLength = incoming.ContentLength
	copyForwardHeaders(outReq.Header, incoming.Header)
	applyExtraHeaders(outReq.Header, up.upstream.ExtraHeaders)
	injectAuthHeader(outReq.Header, up.upstream, secret)
	return outReq, nil
}

func upstreamTarget(base *url.URL, incoming *http.Request) *url.URL {
	target := *base
	target.Path = incoming.URL.Path
	if target.Path == "" {
		target.Path = "/"
	}
	target.RawPath = incoming.URL.RawPath
	target.RawQuery = incoming.URL.RawQuery
	target.ForceQuery = incoming.URL.ForceQuery
	target.Fragment = ""
	return &target
}

func copyForwardHeaders(dst, src http.Header) {
	blocked := connectionListedHeaders(src)
	for name, values := range src {
		if shouldStripForwardHeader(name, blocked) {
			continue
		}
		key := http.CanonicalHeaderKey(name)
		dst[key] = append([]string(nil), values...)
	}
	dst.Set("Accept-Encoding", "identity")
}

func shouldStripForwardHeader(name string, blocked map[string]struct{}) bool {
	canonical := http.CanonicalHeaderKey(name)
	if _, found := blocked[canonical]; found {
		return true
	}
	if isHopByHopHeader(canonical) || isAuthHeader(canonical) {
		return true
	}
	switch canonical {
	case "Accept-Encoding", "Content-Length", "Host", "Cookie":
		return true
	default:
		return false
	}
}

func applyExtraHeaders(dst http.Header, headers map[string]string) {
	for name, value := range headers {
		dst.Set(name, value)
	}
}

func injectAuthHeader(dst http.Header, up Upstream, secret string) {
	header := strings.TrimSpace(up.AuthHeader)
	if header == "" {
		header = "Authorization"
	}
	scheme := strings.TrimSpace(up.AuthScheme)
	if scheme == "" && strings.EqualFold(header, "Authorization") {
		scheme = "Bearer"
	}
	value := secret
	if scheme != "" {
		value = scheme + " " + secret
	}
	dst.Set(header, value)
}

func stripResponseHeaders(dst, src http.Header) {
	blocked := connectionListedHeaders(src)
	for name, values := range src {
		if shouldStripResponseHeader(name, blocked) {
			continue
		}
		key := http.CanonicalHeaderKey(name)
		dst[key] = append([]string(nil), values...)
	}
}

func shouldStripResponseHeader(name string, blocked map[string]struct{}) bool {
	canonical := http.CanonicalHeaderKey(name)
	if _, found := blocked[canonical]; found {
		return true
	}
	if isHopByHopHeader(canonical) || isAuthHeader(canonical) {
		return true
	}
	switch canonical {
	case "Content-Encoding", "Content-Length", "Location", "Set-Cookie":
		return true
	default:
		return false
	}
}

func connectionListedHeaders(header http.Header) map[string]struct{} {
	blocked := make(map[string]struct{})
	for _, value := range header.Values("Connection") {
		for _, item := range strings.Split(value, ",") {
			trimmed := strings.TrimSpace(item)
			if trimmed != "" {
				blocked[http.CanonicalHeaderKey(trimmed)] = struct{}{}
			}
		}
	}
	return blocked
}

func isHopByHopHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
		"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	default:
		return false
	}
}
