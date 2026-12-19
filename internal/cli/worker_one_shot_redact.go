package cli

import (
	"maps"
	"strings"

	"github.com/zclconf/go-cty/cty"
)

// oneShotRedactedValue matches the [REDACTED] convention used by the action/trap runtimes.
const oneShotRedactedValue = "[REDACTED]"

// oneShotRedactMinLength avoids mangling payloads with very short values.
const oneShotRedactMinLength = 3

// pollTrapRedactor scrubs every resolved environment value the current poll hands out (probe
// env_refs sources and github_pr source credential refs) from the text and typed values the
// worker serializes back to the RunActor.
type pollTrapRedactor struct {
	secrets []string
}

func newPollTrapRedactor(secrets []string) *pollTrapRedactor {
	return &pollTrapRedactor{secrets: secrets}
}

func (r *pollTrapRedactor) active() bool {
	return r != nil && len(r.secrets) > 0
}

func (r *pollTrapRedactor) redactText(text string) string {
	if !r.active() || text == "" {
		return text
	}
	for _, secret := range r.secrets {
		if len(secret) < oneShotRedactMinLength {
			continue
		}
		text = strings.ReplaceAll(text, secret, oneShotRedactedValue)
	}
	return text
}

// redactValue scrubs every string leaf of a typed value while preserving its exact type, so
// output stays decodable by the RunActor and after.<host>.<step>.output keeps its shape.
func (r *pollTrapRedactor) redactValue(val cty.Value) cty.Value {
	if !r.active() || val == cty.NilVal || val.IsNull() || !val.IsKnown() {
		return val
	}
	transformed, err := cty.Transform(val, func(_ cty.Path, v cty.Value) (cty.Value, error) {
		if v == cty.NilVal || v.IsNull() || !v.IsKnown() || !v.Type().Equals(cty.String) {
			return v, nil
		}
		redacted := r.redactText(v.AsString())
		if redacted == v.AsString() {
			return v, nil
		}
		return cty.StringVal(redacted), nil
	})
	if err != nil {
		return val
	}
	return transformed
}

func (r *pollTrapRedactor) redactError(err error) error {
	if err == nil || !r.active() {
		return err
	}
	text := r.redactText(err.Error())
	if text == err.Error() {
		return err
	}
	return &pollTrapRedactedError{cause: err, text: text}
}

// pollTrapRedactedError reports scrubbed text while keeping errors.Is/errors.As working on the
// wrapped cause.
type pollTrapRedactedError struct {
	cause error
	text  string
}

func (e *pollTrapRedactedError) Error() string { return e.text }

func (e *pollTrapRedactedError) Unwrap() error { return e.cause }

// redactPollTrapDetails scrubs the decision-card details map so a tool- or API-derived value
// can never carry a resolved credential to the RunActor.
func redactPollTrapDetails(redactor *pollTrapRedactor, details map[string]string) map[string]string {
	if len(details) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(details))
	for key, value := range details {
		cloned[key] = redactor.redactText(value)
	}
	return cloned
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	return maps.Clone(src)
}
