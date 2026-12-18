package thinkingproxy

import (
	"net/http"
	"net/url"
	"sort"
	"strings"

	"golang.org/x/net/http/httpproxy"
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
	proxyFunc   func(*url.URL) (*url.URL, error)
	socketPath  string
	udsUpstream string
}

func resolveProxyEnv(base []string, overlay map[string]string) proxyEnv {
	merged := mergeEnv(base, overlay)
	cfg := httpproxy.Config{
		HTTPProxy:  merged[envHTTPProxy],
		HTTPSProxy: merged[envHTTPSProxy],
		NoProxy:    merged[envNoProxy],
	}
	return proxyEnv{
		proxyFunc:   cfg.ProxyFunc(),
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

func (e proxyEnv) proxyFor(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil || e.proxyFunc == nil {
		return nil, nil
	}
	return e.proxyFunc(req.URL)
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
	for _, required := range strings.Split(loopbackNoProxy, ",") {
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
