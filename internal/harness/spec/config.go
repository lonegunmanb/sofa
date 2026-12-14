package spec

import (
	"maps"

	nibharnessspec "github.com/lonegunmanb/sofa/nib/harness/spec"
	"github.com/zclconf/go-cty/cty"
)

// SignatureMode is the shared harness artifact verification policy.
type SignatureMode = nibharnessspec.SignatureMode

const (
	SignatureModeAuto        = nibharnessspec.SignatureModeAuto
	SignatureModeAttestation = nibharnessspec.SignatureModeAttestation
	SignatureModePGP         = nibharnessspec.SignatureModePGP
	SignatureModeNone        = nibharnessspec.SignatureModeNone
)

// HarnessConfig is the planned harness configuration plus its cty options. The
// HCL-agnostic fields and their validation are owned by nib/harness/spec so the
// nib harness installer and lock verifier stay free of golden/cty.
type HarnessConfig struct {
	Name        string
	Source      string
	SourceHost  string
	SourceOwner string
	SourceRepo  string
	Version     string
	Signature   SignatureMode
	SigningKey  string
	EnvRefs     map[string]string
	Options     cty.Value
}

// Pure returns the HCL-agnostic subset used by the nib harness installer and
// lock verifier.
func (c HarnessConfig) Pure() nibharnessspec.HarnessConfig {
	return nibharnessspec.HarnessConfig{
		Name:        c.Name,
		Source:      c.Source,
		SourceHost:  c.SourceHost,
		SourceOwner: c.SourceOwner,
		SourceRepo:  c.SourceRepo,
		Version:     c.Version,
		Signature:   c.Signature,
		SigningKey:  c.SigningKey,
		EnvRefs:     c.EnvRefs,
	}
}

// HarnessConfigFromPure combines a pure planned config with its cty options.
func HarnessConfigFromPure(c nibharnessspec.HarnessConfig, options cty.Value) HarnessConfig {
	return HarnessConfig{
		Name:        c.Name,
		Source:      c.Source,
		SourceHost:  c.SourceHost,
		SourceOwner: c.SourceOwner,
		SourceRepo:  c.SourceRepo,
		Version:     c.Version,
		Signature:   c.Signature,
		SigningKey:  c.SigningKey,
		EnvRefs:     c.EnvRefs,
		Options:     options,
	}
}

// Validate checks all harness invariants and normalizes derived fields such as
// Signature defaults and parsed SourceHost/SourceOwner/SourceRepo.
func (c *HarnessConfig) Validate() error {
	base := c.Pure()
	if err := base.Validate(); err != nil {
		return err
	}
	c.Signature = base.Signature
	c.SourceHost = base.SourceHost
	c.SourceOwner = base.SourceOwner
	c.SourceRepo = base.SourceRepo
	return validateOptions(c.Options)
}

// Clone returns a deep copy of HarnessConfig with an isolated EnvRefs map.
func (c HarnessConfig) Clone() HarnessConfig {
	result := c
	if c.EnvRefs != nil {
		result.EnvRefs = maps.Clone(c.EnvRefs)
	} else {
		result.EnvRefs = map[string]string{}
	}
	return result
}
