package cli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/cli"
)

// TestDeleteCommandNoWaitFlag pins the async CLI contract: `--no-wait` appends `no_wait=true` and
// renders the DELETING acknowledgement returned by the server.
func TestDeleteCommandNoWaitFlag(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		gotQuery string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotQuery = r.URL.Query().Get("no_wait")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"deleted": false, "status": "DELETING"})
	}))
	defer srv.Close()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"delete", "run-1", "--no-wait", "--server", srv.URL},
		strings.NewReader(""), &outBuf, &errBuf, cli.Options{WorkingDir: t.TempDir()})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())

	mu.Lock()
	assert.Equal(t, "true", gotQuery)
	mu.Unlock()
	assert.Contains(t, outBuf.String(), "status=DELETING")
	assert.Contains(t, outBuf.String(), "deleted=false")
}

// TestDeleteCommandWithoutNoWaitFlagOmitsQuery proves the default stays synchronous.
func TestDeleteCommandWithoutNoWaitFlagOmitsQuery(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		gotQuery string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotQuery = r.URL.Query().Get("no_wait")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true, "status": "DELETED"})
	}))
	defer srv.Close()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"delete", "run-1", "--server", srv.URL},
		strings.NewReader(""), &outBuf, &errBuf, cli.Options{WorkingDir: t.TempDir()})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())

	mu.Lock()
	assert.Empty(t, gotQuery)
	mu.Unlock()
	assert.Contains(t, outBuf.String(), "status=DELETED")
}

// TestDeleteCommandTimeoutFlagOverridesDefault pins `--timeout`: a server slower than the flagged
// budget must fail the command instead of waiting out the 30s default.
func TestDeleteCommandTimeoutFlagOverridesDefault(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true, "status": "DELETED"})
	}))
	defer srv.Close()

	start := time.Now()
	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"delete", "run-1", "--timeout", "20ms", "--server", srv.URL},
		strings.NewReader(""), &outBuf, &errBuf, cli.Options{WorkingDir: t.TempDir()})
	assert.Equal(t, cli.ExitFailure, code)
	assert.Less(t, time.Since(start), 2*time.Second, "the flagged timeout must bound the HTTP call")
	assert.Contains(t, strings.ToLower(errBuf.String()), "timeout")
}

// TestDeleteCommandNoWaitSurfacesDegradedWarning proves a reminder-arming degradation is reported to
// the operator on stderr without turning the accepted async acknowledgement into a failure.
func TestDeleteCommandNoWaitSurfacesDegradedWarning(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"deleted": false,
			"status":  "DELETING",
			"warning": "arm delete reminder: dapr scheduler unavailable",
		})
	}))
	defer srv.Close()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"delete", "run-1", "--no-wait", "--server", srv.URL},
		strings.NewReader(""), &outBuf, &errBuf, cli.Options{WorkingDir: t.TempDir()})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "status=DELETING")
	assert.Contains(t, errBuf.String(), "warning: arm delete reminder: dapr scheduler unavailable")
}
