package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestPortRetryBackoffExponentialAndCapped(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		attempt int
		want    time.Duration
	}{
		{attempt: 1, want: 200 * time.Millisecond},
		{attempt: 2, want: 400 * time.Millisecond},
		{attempt: 3, want: 800 * time.Millisecond},
		{attempt: 4, want: 1600 * time.Millisecond},
		{attempt: 5, want: 2 * time.Second},
		{attempt: 20, want: 2 * time.Second},
	} {
		assert.Equal(t, tc.want, portRetryBackoff(defaultPortRetryInitialBackoff, defaultPortRetryMaxBackoff, tc.attempt))
	}
}
