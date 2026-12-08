package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

// Credential modes accepted through harness_options_json.auth_mode.
const (
	authModeAuto     = "auto"
	authModeHost     = "host"
	authModeProvider = "provider"
)

// optionSecretKeys lists option keys that must never carry a credential: sofa
// delivers provider secrets over AutoMTLS in ProviderConfig only, so accepting
// them here would create a second, unaudited credential path.
var optionSecretKeys = map[string]struct{}{
	"api_key":      {},
	"apikey":       {},
	"bearer_token": {},
	"token":        {},
	"auth_token":   {},
	"secret":       {},
	"password":     {},
}

// sessionOptions is the decoded harness_options_json payload.
type sessionOptions struct {
	AuthMode       string `json:"auth_mode"`
	CodexHome      string `json:"codex_home"`
	ProviderName   string `json:"provider_name"`
	Sandbox        string `json:"sandbox"`
	ApprovalPolicy string `json:"approval_policy"`
	CodexBin       string `json:"codex_bin"`
	WireAPI        string `json:"wire_api"`
	ModelCatalog   string `json:"model_catalog_url"`
	NetworkAccess  *bool  `json:"network_access"`
}

// parseOptions decodes and validates harness_options_json.
func parseOptions(raw []byte) (sessionOptions, *harnessv1.ErrorDetail) {
	out := sessionOptions{}
	if len(raw) == 0 {
		return out, nil
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(raw, &generic); err != nil {
		return out, invalidArgument("harness_options_json is not a JSON object: %v", err)
	}
	keys := make([]string, 0, len(generic))
	for key := range generic {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, forbidden := optionSecretKeys[strings.ToLower(key)]; forbidden {
			return out, invalidArgument("harness option %q must not carry a credential; supply it through the model_provider block", key)
		}
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, invalidArgument("harness_options_json is invalid: %v", err)
	}
	switch strings.ToLower(strings.TrimSpace(out.AuthMode)) {
	case "", authModeAuto:
		out.AuthMode = authModeAuto
	case authModeHost, authModeProvider:
		out.AuthMode = strings.ToLower(strings.TrimSpace(out.AuthMode))
	default:
		return out, invalidArgument("harness option auth_mode %q must be one of auto, host, provider", out.AuthMode)
	}
	return out, nil
}

// authResolution is the outcome of credential resolution.
type authResolution struct {
	// Mode is the resolved credential mode: host or provider.
	Mode string
	// ProviderName is the codex model_providers key, empty for host login.
	ProviderName string
	// CodexHome is the codex state directory to use.
	CodexHome string
	// ExtraEnv is the in-memory environment injected into the codex process.
	ExtraEnv map[string]string
	// ProviderConfigToml is the rendered [model_providers.<name>] table.
	ProviderConfigToml string
	// HostLogin indicates codex's own ~/.codex/auth.json session is in use.
	HostLogin bool
}

// containerDetector reports whether the plugin is running inside a sofa sandbox
// container, where host credential reuse is forbidden.
type containerDetector func() bool

// detectContainer reports whether the current process runs inside a sandbox
// container by looking for the harness bind mount and container markers.
func detectContainer() bool {
	if _, err := os.Stat(containerMarker); err == nil {
		return true
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return true
	}
	return false
}

// resolveAuth enforces the three-level credential matrix:
//
//	provider   -- any sandbox runtime, credentials arrive in ProviderConfig
//	host       -- sandbox.runtime = "host" only, reuses ~/.codex/login
//	none       -- rejected with 401
func resolveAuth(req *harnessv1.OpenSessionRequest, opts sessionOptions, container bool) (authResolution, *harnessv1.ErrorDetail) {
	res := authResolution{Mode: authModeProvider}
	provider := req.GetProvider()

	explicitProvider := provider != nil
	hostEnv := hostCredentialEnv(req.GetHarnessEnv())

	switch opts.AuthMode {
	case authModeHost:
		if explicitProvider || len(hostEnv) > 0 {
			return res, invalidArgument("harness option auth_mode=host conflicts with supplied provider credentials; configure exactly one credential source")
		}
	case authModeProvider:
		if provider == nil {
			return res, authFailure(401, "harness option auth_mode=provider requires a model_provider block with api_key or bearer_token")
		}
	default:
		if !explicitProvider && len(hostEnv) > 0 {
			return res, invalidArgument("harness env carries provider credentials (%s) but no model_provider block; configure exactly one credential source", strings.Join(hostEnv, ", "))
		}
	}

	useHost := false
	switch opts.AuthMode {
	case authModeHost:
		useHost = true
	case authModeProvider:
		useHost = false
	default:
		useHost = provider == nil
	}

	if useHost {
		if container {
			return res, authFailure(401, "host credential reuse requires sandbox.runtime = \"host\"; this session runs inside a container where the operator's codex login is unavailable")
		}
		home := strings.TrimSpace(opts.CodexHome)
		if home == "" {
			home = hostCodexHome(req.GetHarnessEnv())
		}
		if home == "" {
			return res, authFailure(401, "host credential reuse needs CODEX_HOME or a home directory; run `codex login` on the host first")
		}
		if _, err := os.Stat(filepath.Join(home, "auth.json")); err != nil {
			return res, authFailure(401, "no codex host login found in %s; run `codex login` before using auth_mode=host", home)
		}
		res.Mode = authModeHost
		res.HostLogin = true
		res.CodexHome = home
		res.ExtraEnv = map[string]string{}
		return res, nil
	}

	if provider.GetType() != "openai" && provider.GetType() != "azure" {
		return res, errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, 400,
			"codex supports provider type openai or azure, got %q", provider.GetType())
	}
	wireAPI := strings.ToLower(strings.TrimSpace(provider.GetWireApi()))
	if wireAPI == "" {
		wireAPI = strings.ToLower(strings.TrimSpace(opts.WireAPI))
	}
	if wireAPI == "" {
		wireAPI = "responses"
	}
	if wireAPI != "responses" {
		return res, errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, 400,
			"codex supports wire_api \"responses\" only, got %q", provider.GetWireApi())
	}
	if strings.TrimSpace(provider.GetBaseUrl()) == "" {
		return res, invalidArgument("model_provider.base_url is required for provider credentials")
	}

	extra := map[string]string{}
	providerName := strings.TrimSpace(opts.ProviderName)
	if providerName == "" {
		providerName = "sofa"
	}
	res.ProviderName = providerName
	res.CodexHome = strings.TrimSpace(opts.CodexHome)

	var authFields []string
	apiKey := strings.TrimSpace(provider.GetApiKey())
	bearer := strings.TrimSpace(provider.GetBearerToken())
	switch {
	case apiKey != "" && bearer != "":
		return res, invalidArgument("model_provider must set exactly one of api_key or bearer_token")
	case apiKey != "":
		extra[providerKeyEnv] = apiKey
		authFields = append(authFields, "env_key = "+tomlString(providerKeyEnv))
	case bearer != "":
		extra[providerAuthHeaderEnv] = "Bearer " + bearer
		authFields = append(authFields, "env_http_headers = { authorization = "+tomlString(providerAuthHeaderEnv)+" }")
	default:
		return res, authFailure(401, "model_provider requires api_key or bearer_token")
	}

	headers := map[string]string{}
	headerKeys := make([]string, 0, len(provider.GetHeaders()))
	for key := range provider.GetHeaders() {
		headerKeys = append(headerKeys, key)
	}
	sort.Strings(headerKeys)
	for _, key := range headerKeys {
		value, ok := sanitizeHeaderValue(provider.GetHeaders()[key])
		if !ok {
			return res, invalidArgument("model_provider header %q contains a newline", key)
		}
		if value == "" {
			continue
		}
		headers[key] = value
	}
	if len(headers) > 0 {
		authFields = append(authFields, "http_headers = "+tomlInlineTable(headers))
	}
	authFields = append(authFields, "requires_openai_auth = false")
	authFields = append(authFields, "wire_api = "+tomlString(wireAPI))
	authFields = append(authFields, "base_url = "+tomlString(strings.TrimSpace(provider.GetBaseUrl())))
	if catalog := strings.TrimSpace(opts.ModelCatalog); catalog != "" {
		authFields = append(authFields, "model_catalog_url = "+tomlString(catalog))
	}

	res.Mode = authModeProvider
	res.ExtraEnv = extra
	res.ProviderConfigToml = renderProviderTable(providerName, authFields)
	return res, nil
}

// renderProviderTable renders the [model_providers.<name>] TOML table. codex
// >= 0.174 rejects the table unless it declares an explicit `name`, so the
// display name is always emitted first.
func renderProviderTable(name string, fields []string) string {
	var b strings.Builder
	b.WriteString("[model_providers.")
	b.WriteString(tomlKey(name))
	b.WriteString("]\n")
	b.WriteString("name = ")
	b.WriteString(tomlString(name))
	b.WriteString("\n")
	for _, field := range fields {
		b.WriteString(field)
		b.WriteString("\n")
	}
	return b.String()
}

// hostCredentialEnv lists provider credential variables leaked through
// harness_env, which would create a second unaudited credential path.
func hostCredentialEnv(env map[string]string) []string {
	var found []string
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL"} {
		if _, ok := env[key]; ok {
			found = append(found, key)
		}
	}
	sort.Strings(found)
	return found
}

// codexResolver locates the codex executable for a session.
type codexResolver func(opts sessionOptions, execPath func() (string, error), lookPath func(string) (string, error)) (string, error)

// errNoBinary reports a missing codex executable.
var errNoBinary = errors.New("codex executable not found")

// codexBinaryNames are the executable names accepted inside a bundle.
var codexBinaryNames = []string{"codex", "codex.exe"}

// resolveCodexBinary locates the codex executable for a session. Installer
// bundles ship it at <bundle>/bin/codex[.exe], so that directory is searched
// first, then the plugin directory itself for hand-assembled layouts, and
// finally $PATH for development builds.
func resolveCodexBinary(opts sessionOptions, execPath func() (string, error), lookPath func(string) (string, error)) (string, error) {
	if explicit := strings.TrimSpace(opts.CodexBin); explicit != "" {
		if info, err := os.Stat(explicit); err == nil && info.Mode().IsRegular() {
			return explicit, nil
		}
		return "", fmt.Errorf("%w: %s", errNoBinary, explicit)
	}
	if self, err := execPath(); err == nil && self != "" {
		dir := filepath.Dir(self)
		for _, searchDir := range []string{filepath.Join(dir, "bin"), dir} {
			for _, name := range codexBinaryNames {
				candidate := filepath.Join(searchDir, name)
				if info, statErr := os.Stat(candidate); statErr == nil && info.Mode().IsRegular() {
					return candidate, nil
				}
			}
		}
	}
	if found, err := lookPath("codex"); err == nil && found != "" {
		return found, nil
	}
	return "", errNoBinary
}
