package runner

import (
	"github.com/lonegunmanb/sofa/nib/redact"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
)

func registerInlineSecrets(secretAccess nibworker.SecretAccess, values []string) nibworker.SecretAccess {
	if len(values) == 0 {
		return secretAccess
	}
	if registrar, ok := secretAccess.(nibworker.SecretRedactionRegistrar); ok {
		registrar.AddRedactionValues(values)
		return secretAccess
	}
	return newInlineSecretAccess(secretAccess, values)
}

type inlineSecretAccess struct {
	base           nibworker.SecretAccess
	values         []string
	redactor       *redact.Redactor
	strictRedactor *redact.Redactor
}

func newInlineSecretAccess(base nibworker.SecretAccess, values []string) *inlineSecretAccess {
	return &inlineSecretAccess{
		base:           base,
		values:         append([]string(nil), values...),
		redactor:       redact.New(values),
		strictRedactor: redact.NewStrict(values),
	}
}

func (s *inlineSecretAccess) ValuesForScope(scope string) map[string]string {
	if s == nil || s.base == nil {
		return nil
	}
	return s.base.ValuesForScope(scope)
}

func (s *inlineSecretAccess) RedactionValues() []string {
	if s == nil {
		return nil
	}
	values := append([]string(nil), s.values...)
	if source, ok := s.base.(nibworker.SecretRedactionSource); ok {
		values = append(values, source.RedactionValues()...)
	}
	return values
}

func scrubStrictAdapterBase(base nibworker.SecretAccess, value string) string {
	if base == nil {
		return value
	}
	if strict, ok := base.(nibworker.SecretStrictScrubber); ok {
		return strict.ScrubStrict(value)
	}
	if values := collectSecretValues(base, nil); len(values) > 0 {
		return redact.NewStrict(values).ScrubStrict(value)
	}
	return base.Scrub(value)
}

func (s *inlineSecretAccess) Scrub(value string) string {
	if s == nil {
		return value
	}
	if s.base != nil {
		value = s.base.Scrub(value)
	}
	return s.redactor.Scrub(value)
}

func (s *inlineSecretAccess) ScrubStrict(value string) string {
	if s == nil {
		return value
	}
	if s.base != nil {
		value = scrubStrictAdapterBase(s.base, value)
	}
	return s.strictRedactor.ScrubStrict(value)
}

func (s *inlineSecretAccess) ScrubStreamChunk(raw []byte) (string, []byte) {
	if s == nil {
		return string(raw), raw[len(raw):]
	}
	baseOut, baseRest := string(raw), raw[len(raw):]
	if s.base != nil {
		baseOut, baseRest = s.base.ScrubStreamChunk(raw)
	}
	scrubbed, held := s.redactor.ScrubStreamPrefix([]byte(baseOut), s.redactor.MaxPatternLen())
	if len(held) == 0 {
		return scrubbed, baseRest
	}
	combined := make([]byte, 0, len(held)+len(baseRest))
	combined = append(combined, held...)
	combined = append(combined, baseRest...)
	return scrubbed, combined
}
