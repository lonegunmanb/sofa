package task_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"

	"github.com/lonegunmanb/sofa/nib/actor/task"
)

func TestNormalizeErrorMessageTrimsAndValidatesUTF8(t *testing.T) {
	t.Parallel()

	assert.Empty(t, task.NormalizeErrorMessage("  \n\t  "))
	assert.Equal(t, "boom", task.NormalizeErrorMessage("  boom \n"))

	raw := "provider failed: " + string([]byte{0xff, 0xfe}) + " details"
	normalized := task.NormalizeErrorMessage(raw)
	assert.True(t, utf8.ValidString(normalized))
	assert.Contains(t, normalized, "provider failed:")
	assert.Contains(t, normalized, "details")
}

func TestNormalizeErrorMessageBoundsOnRuneBoundary(t *testing.T) {
	t.Parallel()

	exact := strings.Repeat("a", task.MaxErrorMessageBytes)
	assert.Equal(t, exact, task.NormalizeErrorMessage(exact))

	// Three-byte runes force the cut before MaxErrorMessageBytes; the result
	// must stay within the bound and remain valid UTF-8.
	oversized := "root cause: " + strings.Repeat("界", task.MaxErrorMessageBytes)
	normalized := task.NormalizeErrorMessage(oversized)
	assert.LessOrEqual(t, len(normalized), task.MaxErrorMessageBytes)
	assert.True(t, utf8.ValidString(normalized))
	assert.True(t, strings.HasPrefix(normalized, "root cause:"))
}
