// Package redact is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// function forward to github.com/lonegunmanb/sofa/nib/redact. New code must
// import nib/redact directly; slice 191 deletes this package.
package redact

import nibredact "github.com/lonegunmanb/sofa/nib/redact"

// Placeholder is the token substituted for every detected secret.
const Placeholder = nibredact.Placeholder

// Redactor scrubs known secret values out of log and event text.
type Redactor = nibredact.Redactor

// New builds a Redactor for the given secret values.
func New(secrets []string) *Redactor {
	return nibredact.New(secrets)
}
