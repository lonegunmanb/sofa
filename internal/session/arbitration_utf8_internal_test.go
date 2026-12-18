package session

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestTruncateUTF8(t *testing.T) {
	t.Parallel()

	t.Run("early invalid byte is sanitized before truncation", func(t *testing.T) {
		t.Parallel()
		input := "\xff" + strings.Repeat("a", 20)

		got, truncated := truncateUTF8(input, 10)

		assert.True(t, truncated)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, "\uFFFD"+"aaaaaaa", got)
		assert.Len(t, got, 10)
	})

	t.Run("multi-byte rune cut at limit backs up to rune start", func(t *testing.T) {
		t.Parallel()

		got, truncated := truncateUTF8("你好世界", 4)

		assert.True(t, truncated)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, "你", got)
	})

	t.Run("complete multi-byte rune at exact limit is preserved", func(t *testing.T) {
		t.Parallel()

		got, truncated := truncateUTF8("你好世界", 6)

		assert.True(t, truncated)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, "你好", got)
	})

	t.Run("short dirty input is sanitized even when not truncated", func(t *testing.T) {
		t.Parallel()

		got, truncated := truncateUTF8("bad \xff", 100)

		assert.False(t, truncated)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, "bad \uFFFD", got)
	})
}
