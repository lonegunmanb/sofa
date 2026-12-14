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
	WebSearch      string `json:"web_search"`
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
	switch ws := strings.ToLower(strings.TrimSpace(out.WebSearch)); ws {
	case "", "disabled", "cached", "live":
		out.WebSearch = ws
	default:
		return out, invalidArgument("harness option web_search %q must be one of disabled, cached, live", out.WebSearch)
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
	// Provider is the structured form of ProviderConfigToml. The rendered TOML
	// cannot be reverse-parsed, and host-login sessions reuse the operator's
	// CODEX_HOME read-only, so the individual fields must survive.
	Provider providerSpec
}

// providerSpec is the structured [model_providers.<name>] table.
type providerSpec struct {
	// Name is the model_providers key and the table's display name.
	Name string
	// WireAPI is the codex wire protocol; codex supports "responses" only.
	WireAPI string
	// BaseURL is the provider endpoint.
	BaseURL string
	// EnvKey names the environment variable carrying the API key, if any.
	EnvKey string
	// AuthHeaderEnv names the environment variable carrying the Authorization
	// header value, if any.
	AuthHeaderEnv string
	// Headers are additional provider request headers.
	Headers map[string]string
	// ModelCatalogURL overrides the provider's model catalog endpoint.
	ModelCatalogURL string
}

// fields renders the table body in codex's expected key order.
func (p providerSpec) fields() []string {
	fields := make([]string, 0, 7)
	if p.EnvKey != "" {
		fields = append(fields, "env_key = "+tomlString(p.EnvKey))
	}
	if p.AuthHeaderEnv != "" {
		fields = append(fields, "env_http_headers = { authorization = "+tomlString(p.AuthHeaderEnv)+" }")
	}
	if len(p.Headers) > 0 {
		fields = append(fields, "http_headers = "+tomlInlineTable(p.Headers))
	}
	fields = append(fields,
		"requires_openai_auth = false",
		"wire_api = "+tomlString(p.WireAPI),
		"base_url = "+tomlString(p.BaseURL),
	)
	if p.ModelCatalogURL != "" {
		fields = append(fields, "model_catalog_url = "+tomlString(p.ModelCatalogURL))
	}
	return fields
}

// render produces the TOML table written into a sofa-owned CODEX_HOME.
func (p providerSpec) render() string { return renderProviderTable(p.Name, p.fields()) }

// overrides emits the table as `-c` key/value pairs. Only env var *names* and
// header names travel here, never the credential itself.
func (p providerSpec) overrides(override func(key, value string)) {
	prefix := "model_providers." + tomlKey(p.Name)
	override(prefix+".name", tomlString(p.Name))
	if p.EnvKey != "" {
		override(prefix+".env_key", tomlString(p.EnvKey))
	}
	if p.AuthHeaderEnv != "" {
		override(prefix+".env_http_headers", "{ authorization = "+tomlString(p.AuthHeaderEnv)+" }")
	}
	if len(p.Headers) > 0 {
		override(prefix+".http_headers", tomlInlineTable(p.Headers))
	}
	override(prefix+".requires_openai_auth", "false")
	override(prefix+".wire_api", tomlString(p.WireAPI))
	override(prefix+".base_url", tomlString(p.BaseURL))
	if p.ModelCatalogURL != "" {
		override(prefix+".model_catalog_url", tomlString(p.ModelCatalogURL))
	}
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

	if err := validateAuthMode(opts, provider, hostCredentialEnv(req.GetHarnessEnv())); err != nil {
		return res, err
	}
	if authUsesHost(opts, provider) {
		return resolveHostAuth(req, opts, container)
	}
	return resolveProviderAuth(res, req, opts, provider)
}

func validateAuthMode(opts sessionOptions, provider *harnessv1.ProviderConfig, hostEnv []string) *harnessv1.ErrorDetail {
	explicitProvider := provider != nil

	switch opts.AuthMode {
	case authModeHost:
		if explicitProvider || len(hostEnv) > 0 {
			return invalidArgument("harness option auth_mode=host conflicts with supplied provider credentials; configure exactly one credential source")
		}
	case authModeProvider:
		if provider == nil {
			return authFailure(401, "harness option auth_mode=provider requires a model_provider block with api_key or bearer_token")
		}
	default:
		if !explicitProvider && len(hostEnv) > 0 {
			return invalidArgument("harness env carries provider credentials (%s) but no model_provider block; configure exactly one credential source", strings.Join(hostEnv, ", "))
		}
	}
	return nil
}

func authUsesHost(opts sessionOptions, provider *harnessv1.ProviderConfig) bool {
	switch opts.AuthMode {
	case authModeHost:
		return true
	case authModeProvider:
		return false
	}
	return provider == nil
}

func resolveHostAuth(req *harnessv1.OpenSessionRequest, opts sessionOptions, container bool) (authResolution, *harnessv1.ErrorDetail) {
	res := authResolution{Mode: authModeProvider}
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

func resolveProviderAuth(res authResolution, req *harnessv1.OpenSessionRequest, opts sessionOptions, provider *harnessv1.ProviderConfig) (authResolution, *harnessv1.ErrorDetail) {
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

	spec := providerSpec{
		Name:    providerName,
		WireAPI: wireAPI,
		BaseURL: strings.TrimSpace(provider.GetBaseUrl()),
	}

	apiKey := strings.TrimSpace(provider.GetApiKey())
	token := strings.TrimSpace(provider.GetBearerToken())
	switch {
	case apiKey != "" && token != "":
		return res, invalidArgument("model_provider must set exactly one of api_key or bearer_token")
	case apiKey != "":
		extra[providerKeyEnv] = apiKey
		spec.EnvKey = providerKeyEnv
	case token != "":
		extra[providerAuthHeaderEnv] = "Bearer " + token
		spec.AuthHeaderEnv = providerAuthHeaderEnv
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
	spec.Headers = headers
	if catalog := strings.TrimSpace(opts.ModelCatalog); catalog != "" {
		spec.ModelCatalogURL = catalog
	}

	res.Mode = authModeProvider
	res.ExtraEnv = extra
	res.Provider = spec
	res.ProviderConfigToml = renderProviderTable(providerName, spec.fields())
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
