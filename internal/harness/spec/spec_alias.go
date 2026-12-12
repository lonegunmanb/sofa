// Package spec is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant to
// github.com/lonegunmanb/sofa/nib/harness/spec. New code must import the nib
// package directly; slice 191 deletes this package.
package spec

import (
	nibspec "github.com/lonegunmanb/sofa/nib/harness/spec"
)

const (
	SignatureModeAuto        = nibspec.SignatureModeAuto
	SignatureModeAttestation = nibspec.SignatureModeAttestation
	SignatureModePGP         = nibspec.SignatureModePGP
	SignatureModeNone        = nibspec.SignatureModeNone
)

type (
	HarnessBlock  = nibspec.HarnessBlock
	HarnessConfig = nibspec.HarnessConfig
	SignatureMode = nibspec.SignatureMode
)
