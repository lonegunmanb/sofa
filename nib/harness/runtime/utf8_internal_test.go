package runtime

import (
	"testing"
	"unicode/utf8"

	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeHostTurnFrameSanitizesPostToolUseAdditionalContext(t *testing.T) {
	t.Parallel()
	frame := &harnessv1.HostTurnFrame{
		Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
			PostToolUseAck: &harnessv1.PostToolUseAck{
				HookCallId:        "hook-1",
				AdditionalContext: "extra \xff context",
			},
		},
	}

	sanitizeHostTurnFrame(frame)

	ack := frame.GetPostToolUseAck()
	require.NotNil(t, ack)
	assert.True(t, utf8.ValidString(ack.GetAdditionalContext()))
	assert.Equal(t, "extra \uFFFD context", ack.GetAdditionalContext())
	assert.Equal(t, "hook-1", ack.GetHookCallId())
}
