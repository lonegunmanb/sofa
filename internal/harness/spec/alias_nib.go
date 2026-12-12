package spec

// Transitional aliases onto the extracted nib substrate.
//
// Deprecated: use github.com/lonegunmanb/sofa/nib/harness/spec instead. This file only exists so that
// not-yet-migrated callers keep compiling; it will be removed once the
// imports are rewritten.

import spec "github.com/lonegunmanb/sofa/nib/harness/spec"

type HarnessBlock = spec.HarnessBlock

type HarnessConfig = spec.HarnessConfig

type SignatureMode = spec.SignatureMode

const SignatureModeAttestation = spec.SignatureModeAttestation

const SignatureModeAuto = spec.SignatureModeAuto

const SignatureModeNone = spec.SignatureModeNone

const SignatureModePGP = spec.SignatureModePGP
