package model

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// MaxTaintsPerEntity bounds both a worker's taint set and a task's toleration set.
const MaxTaintsPerEntity = 64

// TaintTokenPattern is the frozen taint/toleration token grammar: an alphanumeric
// leading character followed by up to 127 alphanumerics or `.`, `_`, `:`, `/`, `-`.
var TaintTokenPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// ValidateTaintToken applies the frozen taint/toleration token grammar.
func ValidateTaintToken(raw string) error {
	if raw == "" {
		return fmt.Errorf("taint/toleration token must not be empty")
	}
	if len(raw) > 128 {
		return fmt.Errorf("taint/toleration token %q exceeds 128 characters", raw)
	}
	if !TaintTokenPattern.MatchString(raw) {
		return fmt.Errorf("invalid taint/toleration token %q: must match %s", raw, TaintTokenPattern.String())
	}
	return nil
}

// NormalizeTaints validates, dedupes, and sorts a taint/toleration set ascending.
func NormalizeTaints(tokens []string) ([]string, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		if err := ValidateTaintToken(token); err != nil {
			return nil, err
		}
		seen[token] = struct{}{}
	}
	if len(seen) > MaxTaintsPerEntity {
		return nil, fmt.Errorf(
			"taint/toleration set size %d exceeds maximum of %d entries",
			len(seen),
			MaxTaintsPerEntity,
		)
	}
	out := make([]string, 0, len(seen))
	for token := range seen {
		out = append(out, token)
	}
	sort.Strings(out)
	return out, nil
}

// ToleratesAll reports whether taskTolerations is a superset of (or equal to)
// workerTaints. An untainted worker is always schedulable.
func ToleratesAll(taskTolerations, workerTaints []string) bool {
	if len(workerTaints) == 0 {
		return true
	}
	if len(taskTolerations) < len(workerTaints) {
		return false
	}
	allowed := make(map[string]struct{}, len(taskTolerations))
	for _, toleration := range taskTolerations {
		allowed[toleration] = struct{}{}
	}
	for _, required := range workerTaints {
		if _, ok := allowed[required]; !ok {
			return false
		}
	}
	return true
}

// Issue describes a structured validation failure returned by a tool invocation.
type Issue struct {
	ID         string  `json:"id,omitempty"`
	Code       string  `json:"code"`
	Message    string  `json:"message"`
	Path       *string `json:"path,omitempty"`
	RepairHint *string `json:"repair_hint,omitempty"`
}

// Validate checks that required Issue fields are non-blank.
func (i Issue) Validate() error {
	if strings.TrimSpace(i.Code) == "" {
		return fmt.Errorf("issue code is required")
	}
	if strings.TrimSpace(i.Message) == "" {
		return fmt.Errorf("issue message is required")
	}
	return nil
}
