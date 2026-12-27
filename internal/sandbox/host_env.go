// Package sandbox holds sofa-side adapters shared by worker runners and CLI entrypoints.
package sandbox

import sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"

// SofaExtraStripEnvKeys are the sofa control-plane credentials removed from every host
// subprocess environment.
var SofaExtraStripEnvKeys = []string{"SOFA_API_TOKEN", "SOFA_HARNESS_PLUGIN"}

// SofaExtraStripEnvPrefixes are the sofa-reserved environment prefixes removed from every host
// subprocess environment.
var SofaExtraStripEnvPrefixes = []string{"SOFA_TOOL_"}

// SanitizeSofaHostBaseEnv applies the neutral host policy plus the sofa-specific strip policy.
func SanitizeSofaHostBaseEnv(environ []string) []string {
	return sandboxruntime.SanitizeHostBaseEnvWithPolicy(environ, SofaExtraStripEnvKeys, SofaExtraStripEnvPrefixes)
}

// ApplySofaHostEnvPolicy extends a HostEngineOptions value with the sofa-specific strip policy.
func ApplySofaHostEnvPolicy(opts sandboxruntime.HostEngineOptions) sandboxruntime.HostEngineOptions {
	opts.ExtraStripEnvKeys = append(append([]string(nil), opts.ExtraStripEnvKeys...), SofaExtraStripEnvKeys...)
	opts.ExtraStripEnvPrefixes = append(append([]string(nil), opts.ExtraStripEnvPrefixes...), SofaExtraStripEnvPrefixes...)
	return opts
}
