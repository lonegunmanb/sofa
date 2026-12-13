package provider

import "github.com/lonegunmanb/sofa/nib/model"

// RetryOverride is the optional retry configuration layered over a base policy.
type RetryOverride = model.RetryOverride

// RetryPolicy is the resolved retry configuration for lifecycle and model calls.
type RetryPolicy = model.RetryPolicy

// DefaultRetryPolicy returns the frozen production retry defaults.
func DefaultRetryPolicy() RetryPolicy {
	return model.DefaultRetryPolicy()
}

// MergeRetry applies override on top of base and validates the merged result.
func MergeRetry(base RetryPolicy, override RetryOverride) (RetryPolicy, error) {
	return model.MergeRetry(base, override)
}
