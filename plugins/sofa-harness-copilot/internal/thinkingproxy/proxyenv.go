package thinkingproxy

import (
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

const (
	envHTTPProxy    = "http_proxy"
	envHTTPSProxy   = "https_proxy"
	envNoProxy      = "no_proxy"
	envLLMProxySock = "sofa_llm_proxy_socket"
	envLLMProxyHost = "sofa_llm_proxy_upstream"
	loopbackNoProxy = "127.0.0.1,localhost,::1"
)

type proxyEnv struct {
	httpProxy   *url.URL
	httpsProxy  *url.URL
	noProxy     []string
	socketPath  string
	udsUpstream string
}

func resolveProxyEnv(base []string, overlay map[string]string) proxyEnv {
	merged := mergeEnv(base, overlay)
	return proxyEnv{
		httpProxy:   parseProxyURL(merged[envHTTPProxy]),
		httpsProxy:  parseProxyURL(merged[envHTTPSProxy]),
		noProxy:     splitNoProxy(merged[envNoProxy]),
		socketPath:  strings.TrimSpace(merged[envLLMProxySock]),
		udsUpstream: strings.TrimSpace(merged[envLLMProxyHost]),
	}
}

func mergeEnv(base []string, overlay map[string]string) map[string]string {
	merged := make(map[string]string, len(base)+len(overlay))
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		lower := strings.ToLower(key)
		if _, exists := merged[lower]; !exists || key == strings.ToUpper(key) {
			merged[lower] = value
		}
	}
	keys := make([]string, 0, len(overlay))
	for key := range overlay {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		iUpper := keys[i] == strings.ToUpper(keys[i])
		jUpper := keys[j] == strings.ToUpper(keys[j])
		if iUpper != jUpper {
			return !iUpper
		}
		return keys[i] < keys[j]
	})
	for _, key := range keys {
		if key == "" {
			continue
		}
		merged[strings.ToLower(key)] = overlay[key]
	}
	return merged
}

func parseProxyURL(raw string) *url.URL {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return nil
	}
	return parsed
}

func (e proxyEnv) proxyFor(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	var proxy *url.URL
	switch strings.ToLower(req.URL.Scheme) {
	case "https":
		proxy = e.httpsProxy
	case "http":
		proxy = e.httpProxy
	default:
		return nil, nil
	}
	if proxy == nil {
		return nil, nil
	}
	host := strings.TrimSuffix(strings.ToLower(req.URL.Hostname()), ".")
	if isLoopbackHostname(host) || noProxyMatches(e.noProxy, host, req.URL.Port()) {
		return nil, nil
	}
	return proxy, nil
}

func isLoopbackHostname(host string) bool {
	normalized := strings.Trim(strings.ToLower(strings.TrimSuffix(host, ".")), "[]")
	if normalized == "localhost" || strings.HasSuffix(normalized, ".localhost") {
		return true
	}
	ip := net.ParseIP(normalized)
	return ip != nil && ip.IsLoopback()
}

func splitNoProxy(raw string) []string {
	var entries []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			entries = append(entries, trimmed)
		}
	}
	return entries
}

func noProxyMatches(entries []string, host, port string) bool {
	for _, entry := range entries {
		if noProxyEntryMatches(entry, host, port) {
			return true
		}
	}
	return false
}

func noProxyEntryMatches(entry, host, port string) bool {
	if entry == "*" {
		return true
	}
	if strings.Contains(entry, "/") {
		return cidrMatches(entry, host)
	}
	entryHost, entryPort := splitHostPortLoose(entry)
	if entryPort != "" && entryPort != port {
		return false
	}
	return hostMatchesNoProxyEntry(host, entryHost)
}

func cidrMatches(entry, host string) bool {
	_, network, err := net.ParseCIDR(entry)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && network.Contains(ip)
}

func splitHostPortLoose(entry string) (string, string) {
	if host, port, err := net.SplitHostPort(entry); err == nil {
		return strings.Trim(host, "[]"), port
	}
	return strings.Trim(entry, "[]"), ""
}

func hostMatchesNoProxyEntry(host, entryHost string) bool {
	entryHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(entryHost)), ".")
	entryHost = strings.TrimPrefix(entryHost, "*")
	entryHost = strings.TrimPrefix(entryHost, ".")
	if entryHost == "" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		entryIP := net.ParseIP(entryHost)
		return entryIP != nil && ip.Equal(entryIP)
	}
	return host == entryHost || strings.HasSuffix(host, "."+entryHost)
}

func adjustChildEnvNoProxy(childEnv []string) []string {
	var upper, lower string
	hasUpper, hasLower := false, false
	for _, entry := range childEnv {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch key {
		case "NO_PROXY":
			upper = value
			hasUpper = true
		case "no_proxy":
			lower = value
			hasLower = true
		}
	}
	upperOut, lowerOut := adjustNoProxyPair(upper, lower, hasUpper, hasLower)
	out := make([]string, 0, len(childEnv)+2)
	wroteUpper, wroteLower := false, false
	for _, entry := range childEnv {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		if key == "NO_PROXY" {
			if !wroteUpper {
				out = append(out, "NO_PROXY="+upperOut)
				wroteUpper = true
			}
			continue
		}
		if key == "no_proxy" {
			if !wroteLower {
				out = append(out, "no_proxy="+lowerOut)
				wroteLower = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !wroteUpper {
		out = append(out, "NO_PROXY="+upperOut)
	}
	if !wroteLower {
		out = append(out, "no_proxy="+lowerOut)
	}
	return out
}

func adjustNoProxyPair(upper, lower string, hasUpper, hasLower bool) (string, string) {
	if strings.TrimSpace(upper) == "*" || strings.TrimSpace(lower) == "*" {
		return "*", "*"
	}
	upperOut := addLoopbackToNoProxy(upper)
	lowerOut := addLoopbackToNoProxy(lower)
	if !hasUpper && hasLower {
		upperOut = lowerOut
	}
	if !hasLower && hasUpper {
		lowerOut = upperOut
	}
	return upperOut, lowerOut
}

func addLoopbackToNoProxy(existing string) string {
	entries := splitNoProxy(existing)
	for _, entry := range entries {
		if entry == "*" {
			return "*"
		}
	}
	for _, required := range []string{"127.0.0.1", "localhost", "::1"} {
		if containsFold(entries, required) {
			continue
		}
		entries = append(entries, required)
	}
	return strings.Join(entries, ",")
}

func containsFold(entries []string, target string) bool {
	for _, entry := range entries {
		if strings.EqualFold(entry, target) {
			return true
		}
	}
	return false
}
