package composeutil

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestToxiproxySetEnabledAndToxics(t *testing.T) {
	t.Parallel()
	type call struct {
		method string
		path   string
		body   string
	}
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		calls = append(calls, call{method: r.Method, path: r.URL.Path, body: string(raw)})
		if r.URL.Path == "/version" {
			_, _ = w.Write([]byte(`{"version":"2.11.0"}`))
			return
		}
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "missing") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	client := NewToxiproxyClient(srv.URL)
	ctx := context.Background()
	if err := client.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	if err := client.SetEnabled(ctx, "toxi_w1_dapr", false); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	if err := client.AddTimeoutToxic(ctx, "toxi_w1_dapr", "blackhole", 0); err != nil {
		t.Fatalf("AddTimeoutToxic: %v", err)
	}
	if err := client.RemoveToxic(ctx, "toxi_w1_dapr", "missing"); err != nil {
		t.Fatalf("RemoveToxic(404) should be nil: %v", err)
	}
	if err := client.Reset(ctx); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	joined := make([]string, 0, len(calls))
	for _, c := range calls {
		joined = append(joined, c.method+" "+c.path)
	}
	found := strings.Join(joined, "\n")
	for _, want := range []string{"POST /proxies/toxi_w1_dapr", "POST /proxies/toxi_w1_dapr/toxics", "DELETE /proxies/toxi_w1_dapr/toxics/missing", "POST /reset"} {
		if !strings.Contains(found, want) {
			t.Fatalf("missing call %q in:\n%s", want, found)
		}
	}
	var enabled map[string]bool
	if err := json.Unmarshal([]byte(calls[1].body), &enabled); err != nil || enabled["enabled"] {
		t.Fatalf("SetEnabled body = %q (err %v)", calls[1].body, err)
	}
}

func TestToxiproxyWaitReadyHonoursContext(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	client := NewToxiproxyClient(srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := client.WaitReady(ctx); err == nil {
		t.Fatal("expected timeout error")
	}
}
