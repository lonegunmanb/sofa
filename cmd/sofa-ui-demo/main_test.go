package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseOptionsDefaultsAndOverrides(t *testing.T) {
	opts, err := parseOptions(nil)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:8080", opts.Addr)
	assert.Equal(t, "", opts.UIDir)
	assert.True(t, opts.LiveLogs)
	assert.Equal(t, 1500*time.Millisecond, opts.LogInterval)

	opts, err = parseOptions([]string{"--addr=127.0.0.1:19090", "--ui-dir=web/dist", "--live-logs=false", "--log-interval=500ms"})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:19090", opts.Addr)
	assert.Equal(t, "web/dist", opts.UIDir)
	assert.False(t, opts.LiveLogs)
	assert.Equal(t, 500*time.Millisecond, opts.LogInterval)
}

func TestRunStartsAndStopsCleanlyOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- run(ctx, []string{"--addr=127.0.0.1:0", "--live-logs=false"}, &out)
	}()

	time.Sleep(150 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("cmd/sofa-ui-demo did not shut down within 5s")
	}
	assert.Contains(t, out.String(), "sofa UI demo server listening on http://")
}
