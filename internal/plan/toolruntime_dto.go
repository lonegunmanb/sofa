package plan

import (
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

// RuntimeDTO converts a planned ToolSpec into the pure Go DTO consumed by the
// nib tool runtime. cty types stay as opaque JSON and are interpreted by the
// injected internal/tool validator.
func (s ToolSpec) RuntimeDTO() toolruntime.ToolSpecDTO {
	postconditions := make([]toolruntime.PostconditionDTO, 0, len(s.Postconditions))
	for _, cond := range s.Postconditions {
		postconditions = append(postconditions, toolruntime.PostconditionDTO{
			Expression:   cond.Expression,
			ErrorMessage: cond.ErrorMessage,
		})
	}
	return toolruntime.ToolSpecDTO{
		ID:             s.ID,
		Kind:           s.Kind,
		Description:    s.Description,
		Source:         s.Source,
		Dependencies:   append([]string(nil), s.Dependencies...),
		Program:        append([]string(nil), s.Program...),
		WorkingDir:     s.WorkingDir,
		InputSchema:    append([]byte(nil), s.InputSchema...),
		InputType:      append([]byte(nil), s.InputType...),
		OutputType:     append([]byte(nil), s.OutputType...),
		QuotePaths:     cloneQuotePaths(s.QuotePaths),
		Postconditions: postconditions,
	}
}

func cloneQuotePaths(paths [][]string) [][]string {
	if len(paths) == 0 {
		return nil
	}
	out := make([][]string, len(paths))
	for i, path := range paths {
		out[i] = append([]string(nil), path...)
	}
	return out
}
