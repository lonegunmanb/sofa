package model_test

import (
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

func TestDefaultRetryPolicy(t *testing.T) {
	policy := model.DefaultRetryPolicy()
	require.Equal(t, 10, policy.LifecycleRetries)
	require.Equal(t, 5, policy.ModelCallRetries)
	require.Equal(t, 10*time.Second, policy.Interval)
	require.Equal(t, 180*time.Second, policy.MaxInterval)
	require.Empty(t, policy.ErrorMessageRegex)
}

func TestRetryOverrideValidationAndMerge(t *testing.T) {
	lifecycle, modelCalls, interval, maxInterval := 3, 4, 2, 20
	policy, err := model.MergeRetry(model.DefaultRetryPolicy(), model.RetryOverride{
		LifecycleRetries:  &lifecycle,
		ModelCallRetries:  &modelCalls,
		Interval:          seconds(interval),
		MaxInterval:       seconds(maxInterval),
		ErrorMessageRegex: []string{"timeout"},
	})
	require.NoError(t, err)
	require.Equal(t, 3, policy.LifecycleRetries)
	require.Equal(t, 4, policy.ModelCallRetries)
	require.Equal(t, 2*time.Second, policy.Interval)
	require.Equal(t, 20*time.Second, policy.MaxInterval)
	require.Equal(t, []string{"timeout"}, policy.ErrorMessageRegex)
}

func TestRetryOverrideRejectsInvalidValues(t *testing.T) {
	negative := -1
	require.ErrorContains(t, model.RetryOverride{LifecycleRetries: &negative}.Validate(), "negative")
	require.ErrorContains(t, model.RetryOverride{
		Interval:    seconds(20),
		MaxInterval: seconds(10),
	}.Validate(), "less than")
	require.ErrorContains(t, model.RetryOverride{ErrorMessageRegex: []string{"["}}.Validate(), "compile")
}

func seconds(value int) *time.Duration {
	duration := time.Duration(value) * time.Second
	return &duration
}
