package runner

import (
	"strings"

	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/provider"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/zclconf/go-cty/cty"
)

// rehydrateVerifiedProviderCredentials restores inline provider credentials
// from a verified plan archive for the active providers only. It returns a
// cloned provider catalog plus the raw inline values that must be registered
// with the task redactor. The payload itself is never mutated.
func rehydrateVerifiedProviderCredentials(verified *plan.Plan, payload SofaWorkerTaskPayload) (map[string]provider.Config, []string) {
	providers := cloneProviderCatalog(payload.ModelProviders)
	if verified == nil || len(providers) == 0 {
		return providers, nil
	}
	verifiedProviders := buildVerifiedProviderIndex(verified)
	modulePrefix := payloadProviderModulePrefix(payload.NodeAddr, verifiedProviders)
	selections := activeProviderSelections(payload.Worker, providers, verifiedProviders, modulePrefix)
	var secrets []string
	for _, selection := range selections {
		payloadCfg, ok := providers[selection.payloadKey]
		if !ok {
			continue
		}
		verifiedCfg, ok := verifiedProviders.canonical[selection.canonicalKey]
		if !ok {
			continue
		}
		baseCfg := payloadCfg
		if canonicalCfg, exists := providers[selection.canonicalKey]; exists {
			baseCfg = canonicalCfg
		}
		rehydrated, values := mergeInlineProviderCredentials(baseCfg, verifiedCfg)
		providers[selection.payloadKey] = rehydrated
		if _, exists := providers[selection.canonicalKey]; exists && selection.canonicalKey != selection.payloadKey {
			providers[selection.canonicalKey] = rehydrated.Clone()
		}
		secrets = append(secrets, values...)
	}
	return providers, secrets
}

func cloneProviderCatalog(input map[string]provider.Config) map[string]provider.Config {
	if input == nil {
		return nil
	}
	out := make(map[string]provider.Config, len(input))
	for name, cfg := range input {
		out[name] = cfg.Clone()
	}
	return out
}

type verifiedProviderIndex struct {
	canonical      map[string]provider.Config
	moduleAliases  map[string]map[string]string
	modulePrefixes []string
	globalAliases  map[string]string
	ambiguous      map[string]struct{}
}

type providerSelection struct {
	payloadKey   string
	canonicalKey string
}

func buildVerifiedProviderIndex(root *plan.Plan) *verifiedProviderIndex {
	index := &verifiedProviderIndex{
		canonical:     make(map[string]provider.Config),
		moduleAliases: make(map[string]map[string]string),
		globalAliases: make(map[string]string),
		ambiguous:     make(map[string]struct{}),
	}
	collectVerifiedProviderIndex(root, "", index)
	return index
}

func collectVerifiedProviderIndex(pl *plan.Plan, modulePrefix string, index *verifiedProviderIndex) {
	if pl == nil {
		return
	}
	for _, node := range pl.Nodes() {
		canonical, local := providerNodeAddresses(node, modulePrefix)
		if node.Kind == "model_provider" {
			if cfg, ok := decodePlanProviderCredentials(node.Config); ok {
				if _, exists := index.canonical[canonical]; !exists {
					index.canonical[canonical] = cfg
					index.addAlias(modulePrefix, local, canonical)
					index.addAlias(modulePrefix, planNodeSimpleName(local), canonical)
				}
			}
		}
		if node.Module == nil || node.Module.Plan == nil {
			continue
		}
		childPrefix := strings.TrimSpace(node.Module.CanonicalAddress)
		if childPrefix == "" {
			childPrefix = canonical
		}
		if childPrefix != "" {
			index.modulePrefixes = append(index.modulePrefixes, childPrefix)
		}
		collectVerifiedProviderIndex(node.Module.Plan, childPrefix, index)
	}
}

func providerNodeAddresses(node plan.NodeSpec, modulePrefix string) (string, string) {
	local := strings.TrimSpace(node.Address)
	canonical := strings.TrimSpace(node.CanonicalAddress)
	if modulePrefix != "" && strings.HasPrefix(local, modulePrefix+".") {
		local = strings.TrimPrefix(local, modulePrefix+".")
	}
	if canonical == "" {
		canonical = local
	}
	if modulePrefix != "" && canonical != "" && !strings.HasPrefix(canonical, modulePrefix+".") {
		if local != "" {
			canonical = modulePrefix + "." + local
		} else {
			canonical = modulePrefix + "." + canonical
		}
	}
	return canonical, local
}

func (index *verifiedProviderIndex) addAlias(modulePrefix, alias, canonical string) {
	alias = strings.TrimSpace(alias)
	canonical = strings.TrimSpace(canonical)
	if alias == "" || canonical == "" {
		return
	}
	aliases := index.moduleAliases[modulePrefix]
	if aliases == nil {
		aliases = make(map[string]string)
		index.moduleAliases[modulePrefix] = aliases
	}
	if existing, ok := aliases[alias]; ok && existing != canonical {
		delete(aliases, alias)
	} else {
		aliases[alias] = canonical
	}
	if existing, ok := index.globalAliases[alias]; ok && existing != canonical {
		index.ambiguous[alias] = struct{}{}
		return
	}
	if _, ambiguous := index.ambiguous[alias]; !ambiguous {
		index.globalAliases[alias] = canonical
	}
}

func payloadProviderModulePrefix(nodeAddr string, index *verifiedProviderIndex) string {
	nodeAddr = strings.TrimSpace(nodeAddr)
	best := ""
	for _, prefix := range index.modulePrefixes {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			continue
		}
		if nodeAddr == prefix || strings.HasPrefix(nodeAddr, prefix+".") {
			if len(prefix) > len(best) {
				best = prefix
			}
		}
	}
	return best
}

func activeProviderSelections(
	worker workerspec.Config,
	providers map[string]provider.Config,
	index *verifiedProviderIndex,
	modulePrefix string,
) []providerSelection {
	var selections []providerSelection
	seen := make(map[string]struct{})
	for _, ref := range activeProviderRefs(worker) {
		payloadKey := resolveProviderCatalogKey(providers, ref)
		if payloadKey == "" {
			continue
		}
		if _, duplicate := seen[payloadKey]; duplicate {
			continue
		}
		canonicalKey := resolveVerifiedProviderCanonical(index, ref, modulePrefix, payloadKey)
		if canonicalKey == "" {
			continue
		}
		seen[payloadKey] = struct{}{}
		selections = append(selections, providerSelection{payloadKey: payloadKey, canonicalKey: canonicalKey})
	}
	return selections
}

func activeProviderRefs(worker workerspec.Config) []cty.Value {
	refs := []cty.Value{worker.ModelProvider}
	if worker.QC == nil {
		return refs
	}
	if worker.QC.ModelProviderSet {
		refs = append(refs, worker.QC.ModelProvider)
	}
	if rt := worker.QC.ReviseTriage; rt != nil && rt.Enabled && workerspec.BlockAddress(rt.ModelProvider) != "" {
		refs = append(refs, rt.ModelProvider)
	}
	if worker.QC.ArbitratorConfig == nil || worker.QC.ArbitratorConfig.DuoReview == nil {
		return refs
	}
	duo := worker.QC.ArbitratorConfig.DuoReview
	for _, expert := range []struct {
		ref cty.Value
		set bool
	}{
		{ref: duo.Expert1.ModelProvider, set: duo.Expert1.ModelProviderSet},
		{ref: duo.Expert2.ModelProvider, set: duo.Expert2.ModelProviderSet},
	} {
		if expert.set || extractBlockAddress(expert.ref) != "" {
			refs = append(refs, expert.ref)
		}
	}
	return refs
}

func resolveVerifiedProviderCanonical(
	index *verifiedProviderIndex,
	ref cty.Value,
	modulePrefix, payloadKey string,
) string {
	address := extractBlockAddress(ref)
	name := strings.TrimSpace(extractBlockName(ref))
	if name == "" {
		name = workerspec.ReferenceName(ref)
	}
	if isModuleQualifiedProviderRef(address, modulePrefix, index) {
		if _, ok := index.canonical[address]; ok {
			return address
		}
		return ""
	}
	if modulePrefix != "" {
		for _, alias := range []string{address, name, payloadKey} {
			if canonical := index.lookupModuleAlias(modulePrefix, alias); canonical != "" {
				return canonical
			}
		}
	}
	if _, ok := index.canonical[address]; ok {
		return address
	}
	if _, ok := index.canonical[payloadKey]; ok {
		return payloadKey
	}
	if canonical := index.lookupModuleAlias("", address); canonical != "" {
		return canonical
	}
	if canonical := index.lookupModuleAlias("", name); canonical != "" {
		return canonical
	}
	for _, candidate := range []string{address, name, payloadKey} {
		if canonical := index.lookupUniqueAlias(candidate); canonical != "" {
			return canonical
		}
	}
	return ""
}

func isModuleQualifiedProviderRef(address, modulePrefix string, index *verifiedProviderIndex) bool {
	address = strings.TrimSpace(address)
	if address == "" {
		return false
	}
	if strings.HasPrefix(address, "module.") {
		return true
	}
	if modulePrefix != "" && (address == modulePrefix || strings.HasPrefix(address, modulePrefix+".")) {
		return true
	}
	if index == nil {
		return false
	}
	for _, prefix := range index.modulePrefixes {
		prefix = strings.TrimSpace(prefix)
		if prefix != "" && (address == prefix || strings.HasPrefix(address, prefix+".")) {
			return true
		}
	}
	return false
}

func collectActiveProviderSecretRefs(worker workerspec.Config, providers map[string]provider.Config) map[string]struct{} {
	refs := make(map[string]struct{})
	seen := make(map[string]struct{})
	for _, providerRef := range activeProviderRefs(worker) {
		payloadKey := resolveProviderCatalogKey(providers, providerRef)
		if payloadKey == "" {
			continue
		}
		if _, duplicate := seen[payloadKey]; duplicate {
			continue
		}
		seen[payloadKey] = struct{}{}
		cfg, ok := providers[payloadKey]
		if !ok {
			continue
		}
		addSecretRef(refs, cfg.APIKeyRef)
		addSecretRef(refs, cfg.BearerTokenRef)
	}
	return refs
}

func normalizeProviderRefAuth(providers map[string]provider.Config) []string {
	var secrets []string
	for name, cfg := range providers {
		if cfg.APIKeyRef == nil && cfg.BearerTokenRef == nil {
			continue
		}
		normalized, values := clearInlinePrimaryCredentials(cfg)
		if len(values) == 0 {
			continue
		}
		providers[name] = normalized
		secrets = append(secrets, values...)
	}
	return secrets
}

func clearInlinePrimaryCredentials(cfg provider.Config) (provider.Config, []string) {
	out := cfg.Clone()
	var secrets []string
	if out.APIKey != nil {
		if value := strings.TrimSpace(*out.APIKey); value != "" {
			secrets = append(secrets, *out.APIKey)
		}
		out.APIKey = nil
	}
	if out.BearerToken != nil {
		if value := strings.TrimSpace(*out.BearerToken); value != "" {
			secrets = append(secrets, *out.BearerToken)
		}
		out.BearerToken = nil
	}
	return out, secrets
}

func (index *verifiedProviderIndex) lookupModuleAlias(modulePrefix, alias string) string {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return ""
	}
	return index.moduleAliases[modulePrefix][alias]
}

func (index *verifiedProviderIndex) lookupUniqueAlias(alias string) string {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return ""
	}
	if _, ambiguous := index.ambiguous[alias]; ambiguous {
		return ""
	}
	return index.globalAliases[alias]
}

func planNodeSimpleName(address string) string {
	address = strings.TrimSpace(address)
	dot := strings.IndexByte(address, '.')
	if dot >= 0 && dot+1 < len(address) {
		rest := address[dot+1:]
		if idx := strings.IndexByte(rest, '['); idx > 0 {
			return rest[:idx]
		}
		return rest
	}
	return address
}

func decodePlanProviderCredentials(val cty.Value) (provider.Config, bool) {
	if val == cty.NilVal {
		return provider.Config{}, false
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() {
		return provider.Config{}, false
	}
	return provider.Config{
		APIKey:         planProviderStringAttr(val, "api_key"),
		APIKeyRef:      planProviderStringAttr(val, "api_key_ref"),
		BearerToken:    planProviderStringAttr(val, "bearer_token"),
		BearerTokenRef: planProviderStringAttr(val, "bearer_token_ref"),
		Headers:        planProviderAttr(val, "headers"),
	}, true
}

func planProviderAttr(val cty.Value, attr string) cty.Value {
	if val == cty.NilVal {
		return cty.NilVal
	}
	unmarked, _ := val.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().IsObjectType() || !unmarked.Type().HasAttribute(attr) {
		return cty.NilVal
	}
	return val.GetAttr(attr)
}

func planProviderStringAttr(val cty.Value, attr string) *string {
	raw := planProviderAttr(val, attr)
	if raw == cty.NilVal {
		return nil
	}
	unmarked, _ := raw.UnmarkDeep()
	if unmarked.IsNull() || !unmarked.IsKnown() || !unmarked.Type().Equals(cty.String) {
		return nil
	}
	value := strings.TrimSpace(unmarked.AsString())
	if value == "" {
		return nil
	}
	return &value
}

func resolveProviderCatalogKey(catalog map[string]provider.Config, ref cty.Value) string {
	addr := extractBlockAddress(ref)
	if addr == "" {
		return ""
	}
	if _, ok := catalog[addr]; ok {
		return addr
	}
	for _, candidate := range []string{extractBlockName(ref), workerspec.ReferenceName(ref)} {
		if candidate == "" {
			continue
		}
		if _, ok := catalog[candidate]; ok {
			return candidate
		}
	}
	return ""
}

func mergeInlineProviderCredentials(payloadCfg, verifiedCfg provider.Config) (provider.Config, []string) {
	out := payloadCfg.Clone()
	var secrets []string
	for _, value := range []*string{out.APIKey, out.BearerToken} {
		if value != nil && strings.TrimSpace(*value) != "" {
			secrets = append(secrets, *value)
		}
	}
	if out.APIKeyRef == nil && out.BearerTokenRef == nil {
		switch {
		case out.APIKey == nil && out.BearerToken == nil && verifiedCfg.APIKey != nil:
			key := *verifiedCfg.APIKey
			out.APIKey = &key
			secrets = append(secrets, key)
		case out.APIKey == nil && out.BearerToken == nil && verifiedCfg.BearerToken != nil:
			token := *verifiedCfg.BearerToken
			out.BearerToken = &token
			secrets = append(secrets, token)
		}
	}
	if verifiedCfg.Headers != cty.NilVal {
		if headers, err := provider.NormalizeHeaders(verifiedCfg.Headers); err == nil && headers != cty.NilVal && !headers.IsNull() {
			out.Headers = headers
			secrets = append(secrets, collectSensitivePlanHeaderValues(headers)...)
		}
	}
	return out, secrets
}

func collectSensitivePlanHeaderValues(headers cty.Value) []string {
	if headers == cty.NilVal {
		return nil
	}
	normalized, err := provider.NormalizeHeaders(headers)
	if err != nil || normalized == cty.NilVal || normalized.IsNull() {
		return nil
	}
	unmarked, pathMarks := normalized.UnmarkDeepWithPaths()
	sensitiveKeys, dropAll := sensitiveHeaderKeys(pathMarks)
	var values []string
	iterator := unmarked.ElementIterator()
	for iterator.Next() {
		key, value := iterator.Element()
		name := key.AsString()
		if value.IsNull() || !value.IsKnown() || !value.Type().Equals(cty.String) {
			continue
		}
		raw := value.AsString()
		if !dropAll && !sensitiveKeys[name] && !isSensitiveHeaderName(name) && !looksLikeCredentialHeaderValue(raw) {
			continue
		}
		if strings.TrimSpace(raw) != "" {
			values = append(values, raw)
		}
	}
	return values
}
