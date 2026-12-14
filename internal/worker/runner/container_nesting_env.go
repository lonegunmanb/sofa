package runner

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
)

// materializeContainerNestingEnv resolves container_nesting.env_refs values through the
// dispatch-scoped lookup while keeping literal env entries. Secret values never appear in
// error messages.
func materializeContainerNestingEnv(
	nesting *sandboxspec.ContainerNestingSpec,
	lookupEnv func(string) (string, bool),
) (map[string]string, error) {
	if nesting == nil || len(nesting.EnvRefs) == 0 {
		return nil, nil
	}
	resolved := make(map[string]string, len(nesting.EnvRefs))
	for _, key := range slices.Sorted(maps.Keys(nesting.EnvRefs)) {
		ref := nesting.EnvRefs[key]
		value, ok := "", false
		if lookupEnv != nil {
			value, ok = lookupEnv(ref)
		}
		if !ok || strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("container_nesting env_refs[%q] (%q) is not set or empty", key, ref)
		}
		resolved[key] = value
	}
	if len(resolved) == 0 {
		return nil, nil
	}
	return resolved, nil
}
