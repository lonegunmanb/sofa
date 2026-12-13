package provider

import nibprovider "github.com/lonegunmanb/sofa/nib/provider"

// The retry policy is pure Go and stays available to nib/session; these
// aliases bind the relocated HCL provider schema to the same implementation.
type (
	RetryOverride = nibprovider.RetryOverride
	RetryPolicy   = nibprovider.RetryPolicy
)

var (
	DefaultRetryPolicy = nibprovider.DefaultRetryPolicy
	MergeRetry         = nibprovider.MergeRetry
)
