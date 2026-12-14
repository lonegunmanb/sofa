package runner

import (
	"strings"

	nibexecutor "github.com/lonegunmanb/sofa/internal/legacy/worker/executor"
	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/zclconf/go-cty/cty"
)

// toRetryOverride projects the wire retry override onto the provider retry policy.
func toRetryOverride(retry nibexecutor.ActionRetry) provider.RetryOverride {
	return provider.RetryOverride{
		LifecycleRetries:  retry.LifecycleRetries,
		ModelCallRetries:  retry.ModelCallRetries,
		Interval:          retry.Interval,
		MaxInterval:       retry.MaxInterval,
		ErrorMessageRegex: retry.ErrorMessageRegex,
	}
}

// actionUpdatedFields derives the 050 hand-off fields from an output object. Only known, non-null
// attributes contribute; missing attributes stay empty.
func actionUpdatedFields(output cty.Value) (url, branch, sha string) {
	if output == cty.NilVal || !output.IsKnown() || output.IsNull() || !output.Type().IsObjectType() {
		return "", "", ""
	}
	return actionOutputString(output, "url", "pr_url"),
		actionOutputString(output, "ref", "head_branch"),
		actionOutputString(output, "commit_sha", "head_sha")
}

func actionOutputString(output cty.Value, names ...string) string {
	attributes := output.Type().AttributeTypes()
	for _, name := range names {
		if _, ok := attributes[name]; !ok {
			continue
		}
		value := output.GetAttr(name)
		if value == cty.NilVal || !value.IsKnown() || value.IsNull() || value.Type() != cty.String {
			continue
		}
		if text := value.AsString(); strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}
