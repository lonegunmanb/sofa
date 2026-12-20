package server

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// containerMarker is bind-mounted into every sofa sandbox container. Its
// presence means host credential reuse (mounted ~/.codex / OS keyring login)
// must be refused, because the host's secrets are not visible there.
const containerMarker = "/.sofa/harness"

// providerKeyEnv and providerAuthHeaderEnv carry provider credentials to the
// codex child process in memory only; they never reach codex config.toml.
const (
	providerKeyEnv        = "CODEX_BRIDGE_PROVIDER_API_KEY"
	providerAuthHeaderEnv = "CODEX_BRIDGE_PROVIDER_AUTHORIZATION"
)

// scrubbedEnvPrefixes lists every environment prefix that must never be
// inherited by the codex child process.
var scrubbedEnvPrefixes = []string{
	"OPENAI_", "ANTHROPIC_", "AZURE_OPENAI_", "CODEX_", "CODEX_BRIDGE_", "SOFA_CODEX_",
	"SOFA_HARNESS_", "SOFA_MCP_", "SOFA_API_", "PLUGIN_", "COHERE_", "GOOGLE_",
	"MISTRAL_", "GROQ_", "TOGETHER_", "HF_", "HUGGING_FACE_", "REPLICATE_",
	"AWS_SECRET", "AWS_SESSION", "AZURE_CLIENT_SECRET", "GITHUB_TOKEN",
	"GH_TOKEN", "NPM_TOKEN",
}

// scrubbedEnvExact lists individual variables that do not share a prefix.
var scrubbedEnvExact = map[string]struct{}{
	"SOFA_API_TOKEN":        {},
	"DATABASE_URL":          {},
	"SSH_AUTH_SOCK":         {},
	"CODEX_API_KEY":         {},
	"AWS_ACCESS_KEY_ID":     {},
	"AWS_SECRET_ACCESS_KEY": {},
	"ANTHROPIC_AUTH_TOKEN":  {},
	"ANTHROPIC_API_KEY":     {},
	"OPENAI_API_KEY":        {},
	"GOOGLE_API_KEY":        {},
}

// sanitizeChildEnv filters a process environment down to the variables the codex
// child process legitimately needs, dropping every credential-bearing entry.
func sanitizeChildEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		if isScrubbedEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// isScrubbedEnvKey reports whether key must not be inherited by the child.
func isScrubbedEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	if _, ok := scrubbedEnvExact[upper]; ok {
		return true
	}
	for _, prefix := range scrubbedEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// forwardHarnessEnv keeps the harness_env entries that may be handed to the
// codex child process. Credential-bearing keys are owned by resolveAuth and
// CODEX_HOME selects the codex state directory, so neither may travel here; the
// remaining entries (HTTP_PROXY/HTTPS_PROXY/NO_PROXY and custom non-sensitive
// flags) let codex reach the operator's egress proxy just like the claude
// harness does with its non-sensitive harness_env inheritance.
func forwardHarnessEnv(env map[string]string) map[string]string {
	if len(env) == 0 {
		return nil
	}
	out := make(map[string]string, len(env))
	for key, value := range env {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" || strings.ContainsAny(trimmed, "=\x00") {
			continue
		}
		if isScrubbedEnvKey(trimmed) || isAuthGovernedEnvKey(trimmed) || strings.ContainsRune(value, 0) {
			continue
		}
		out[trimmed] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// authGovernedEnvKeys lists the variables whose value resolveAuth and the
// session locator decide, never harness_env.
var authGovernedEnvKeys = map[string]struct{}{
	"CODEX_HOME": {},
}

// isAuthGovernedEnvKey reports whether resolveAuth exclusively owns key.
func isAuthGovernedEnvKey(key string) bool {
	_, governed := authGovernedEnvKeys[strings.ToUpper(strings.TrimSpace(key))]
	return governed
}

// mergeEnv overlays extra variables onto a sanitized base environment.
func mergeEnv(base []string, extra map[string]string) []string {
	merged := make(map[string]string, len(base)+len(extra))
	order := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		key, value, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		if _, seen := merged[key]; !seen {
			order = append(order, key)
		}
		merged[key] = value
	}
	keys := make([]string, 0, len(extra))
	for key := range extra {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, seen := merged[key]; !seen {
			order = append(order, key)
		}
		merged[key] = extra[key]
	}
	out := make([]string, 0, len(order))
	for _, key := range order {
		out = append(out, key+"="+merged[key])
	}
	return out
}

// hostCodexHome resolves the operator's codex home for host-login mode.
func hostCodexHome(env map[string]string) string {
	if v := strings.TrimSpace(env["CODEX_HOME"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".codex")
}

var tomlBareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// tomlString renders a TOML basic string with the escapes the codex config
// loader requires.
func tomlString(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				const hex = "0123456789abcdef"
				b.WriteByte(hex[(r>>4)&0xf])
				b.WriteByte(hex[r&0xf])
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlKey renders a TOML key, quoting it when it is not a bare key.
func tomlKey(key string) string {
	if tomlBareKey.MatchString(key) {
		return key
	}
	return tomlString(key)
}

// tomlInlineTable renders a map as a TOML inline table with sorted keys.
func tomlInlineTable(values map[string]string) string {
	if len(values) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, tomlKey(key)+" = "+tomlString(values[key]))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// tomlStringArray renders a []string as a TOML array.
func tomlStringArray(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, tomlString(value))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// sanitizeHeaderValue rejects header values that could inject additional
// headers when codex forwards them to the provider.
func sanitizeHeaderValue(value string) (string, bool) {
	if strings.ContainsAny(value, "\r\n") {
		return "", false
	}
	return strings.TrimSpace(value), true
}
