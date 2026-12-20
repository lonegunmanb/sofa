package spec

import (
	"fmt"

	"github.com/lonegunmanb/sofa/nib/model"
)

// Issue is the shared structured validation failure returned by a tool invocation.
type Issue = model.Issue

// ToolResponse is the standard typed envelope returned by Go tool invocations.
type ToolResponse[T any] struct {
	Accepted bool    `json:"accepted"`
	Output   *T      `json:"output,omitempty"`
	Issues   []Issue `json:"issues,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
}

// Validate enforces acceptance/rejection invariants on ToolResponse.
func (r ToolResponse[T]) Validate() error {
	if r.Accepted && len(r.Issues) != 0 {
		return fmt.Errorf("accepted response must not contain issues")
	}
	if !r.Accepted && r.Output != nil {
		return fmt.Errorf("rejected response must not contain output")
	}
	if !r.Accepted && len(r.Issues) == 0 {
		return fmt.Errorf("rejected response must contain at least one issue")
	}
	for index, issue := range r.Issues {
		if err := issue.Validate(); err != nil {
			return fmt.Errorf("issue %d: %w", index, err)
		}
	}
	return nil
}
