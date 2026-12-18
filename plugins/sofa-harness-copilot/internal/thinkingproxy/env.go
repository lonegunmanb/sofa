package thinkingproxy

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const loopbackNoProxy = "127.0.0.1,localhost,::1"

func protectNoProxy(childEnv []string) []string {
	if childEnv == nil {
		return nil
	}
	out := make([]string, 0, len(childEnv)+2)
	seen := make(map[string]struct{})
	tokens := make([]string, 0, 6)
	wildcard := false
	for _, entry := range childEnv {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(key, "NO_PROXY") {
			for _, token := range strings.Split(value, ",") {
				token = strings.TrimSpace(token)
				if token == "*" {
					wildcard = true
					continue
				}
				if token == "" {
					continue
				}
				lower := strings.ToLower(token)
				if _, exists := seen[lower]; exists {
					continue
				}
				seen[lower] = struct{}{}
				tokens = append(tokens, token)
			}
			continue
		}
		out = append(out, entry)
	}
	if wildcard {
		return append(out, "NO_PROXY=*", "no_proxy=*")
	}
	for _, token := range strings.Split(loopbackNoProxy, ",") {
		if _, exists := seen[strings.ToLower(token)]; !exists {
			seen[strings.ToLower(token)] = struct{}{}
			tokens = append(tokens, token)
		}
	}
	value := strings.Join(tokens, ",")
	return append(out, "NO_PROXY="+value, "no_proxy="+value)
}

func mergeEnv(base []string, overlay map[string]string) map[string]string {
	if base == nil {
		base = os.Environ()
	}
	merged := make(map[string]string, len(base)+len(overlay))
	upperSet := make(map[string]bool, len(base))
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		canonical := strings.ToUpper(key)
		if key == canonical {
			merged[canonical] = value
			upperSet[canonical] = true
			continue
		}
		if !upperSet[canonical] {
			merged[canonical] = value
		}
	}
	for key, value := range overlay {
		if key == "" || key == strings.ToUpper(key) {
			continue
		}
		merged[strings.ToUpper(key)] = value
	}
	for key, value := range overlay {
		if key == "" || key != strings.ToUpper(key) {
			continue
		}
		merged[strings.ToUpper(key)] = value
	}
	return merged
}

func proxyFuncFor(env map[string]string) func(*url.URL) (*url.URL, error) {
	httpProxy := parseProxyURL(env["HTTP_PROXY"])
	httpsProxy := parseProxyURL(env["HTTPS_PROXY"])
	allProxy := parseProxyURL(env["ALL_PROXY"])
	noProxy := env["NO_PROXY"]
	return func(reqURL *url.URL) (*url.URL, error) {
		if reqURL == nil {
			return nil, nil
		}
		var proxy *url.URL
		switch strings.ToLower(reqURL.Scheme) {
		case "http":
			proxy = httpProxy
		case "https":
			proxy = httpsProxy
		}
		if proxy == nil {
			proxy = allProxy
		}
		if proxy == nil || shouldBypassProxy(reqURL, noProxy) {
			return nil, nil
		}
		return proxy, nil
	}
}

func parseProxyURL(raw string) *url.URL {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		parsed, err = url.Parse("http://" + raw)
	}
	if err != nil || parsed.Host == "" {
		return nil
	}
	return parsed
}

func shouldBypassProxy(reqURL *url.URL, noProxy string) bool {
	host := strings.ToLower(reqURL.Hostname())
	if host == "" || host == "localhost" {
		return host != ""
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	for _, raw := range strings.Split(noProxy, ",") {
		if matchNoProxyToken(host, reqURL.Port(), strings.ToLower(strings.TrimSpace(raw))) {
			return true
		}
	}
	return false
}

func matchNoProxyToken(host, port, token string) bool {
	if token == "" {
		return false
	}
	if token == "*" {
		return true
	}
	hostPart, portPart := splitNoProxyHostPort(token)
	if portPart != "" && portPart != port {
		return false
	}
	if strings.Contains(hostPart, "/") {
		_, network, err := net.ParseCIDR(hostPart)
		ip := net.ParseIP(host)
		return err == nil && ip != nil && network.Contains(ip)
	}
	if ip := net.ParseIP(hostPart); ip != nil {
		return ip.Equal(net.ParseIP(host))
	}
	if strings.HasPrefix(hostPart, "*.") {
		suffix := strings.TrimPrefix(hostPart, "*")
		return strings.HasSuffix(host, suffix) && host != strings.TrimPrefix(suffix, ".")
	}
	if strings.HasPrefix(hostPart, ".") {
		return strings.HasSuffix(host, hostPart) && host != strings.TrimPrefix(hostPart, ".")
	}
	return host == hostPart || strings.HasSuffix(host, "."+hostPart)
}

func splitNoProxyHostPort(token string) (string, string) {
	if strings.HasPrefix(token, "[") {
		if idx := strings.LastIndex(token, "]:"); idx >= 0 {
			return strings.Trim(token[:idx+1], "[]"), token[idx+2:]
		}
		return strings.Trim(token, "[]"), ""
	}
	if strings.Count(token, ":") == 1 {
		host, port, found := strings.Cut(token, ":")
		if found {
			return host, port
		}
	}
	return token, ""
}

func newUpstreamTransport(env map[string]string) (*http.Transport, string, string) {
	socket := strings.TrimSpace(env["SOFA_LLM_PROXY_SOCKET"])
	upstreamHost := strings.TrimSpace(env["SOFA_LLM_PROXY_UPSTREAM"])
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if socket != "" {
		transport.Proxy = nil
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		}
	} else {
		transport.DialContext = dialer.DialContext
		proxyFn := proxyFuncFor(env)
		transport.Proxy = func(req *http.Request) (*url.URL, error) {
			if req == nil {
				return nil, nil
			}
			return proxyFn(req.URL)
		}
	}
	return transport, socket, upstreamHost
}
