package composeutil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultToxiproxyAPI is the host-published Toxiproxy control port used by the
// chaos stack.
const DefaultToxiproxyAPI = "http://127.0.0.1:8474"

// ToxiproxyClient is the minimal control API the chaos assertions need: proxy
// enable/disable (full blackhole), timeout toxics and a global reset.
type ToxiproxyClient struct {
	BaseURL string
	HTTP    *http.Client
}

// NewToxiproxyClient builds a client with a bounded default HTTP client.
func NewToxiproxyClient(baseURL string) *ToxiproxyClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultToxiproxyAPI
	}
	return &ToxiproxyClient{BaseURL: strings.TrimRight(baseURL, "/"), HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// WaitReady polls GET /version until Toxiproxy answers or ctx is done.
func (c *ToxiproxyClient) WaitReady(ctx context.Context) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		var version map[string]string
		if err := c.do(ctx, http.MethodGet, "/version", nil, &version); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("composeutil: toxiproxy not ready: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// SetEnabled enables or disables a proxy. A disabled proxy refuses new
// connections in both directions, which is the harness's full network blackhole.
func (c *ToxiproxyClient) SetEnabled(ctx context.Context, proxy string, enabled bool) error {
	body := map[string]bool{"enabled": enabled}
	return c.do(ctx, http.MethodPost, "/proxies/"+url.PathEscape(proxy), body, nil)
}

// AddTimeoutToxic installs a `timeout` toxic that stalls the named proxy.
func (c *ToxiproxyClient) AddTimeoutToxic(ctx context.Context, proxy, name string, timeout time.Duration) error {
	body := map[string]any{
		"name":       name,
		"type":       "timeout",
		"attributes": map[string]int64{"timeout": timeout.Milliseconds()},
	}
	return c.do(ctx, http.MethodPost, "/proxies/"+url.PathEscape(proxy)+"/toxics", body, nil)
}

// RemoveToxic deletes a toxic; a missing toxic is treated as already removed.
func (c *ToxiproxyClient) RemoveToxic(ctx context.Context, proxy, name string) error {
	err := c.do(ctx, http.MethodDelete, "/proxies/"+url.PathEscape(proxy)+"/toxics/"+url.PathEscape(name), nil, nil)
	if err != nil && strings.Contains(err.Error(), "status 404") {
		return nil
	}
	return err
}

// Reset clears every toxic and re-enables every proxy.
func (c *ToxiproxyClient) Reset(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/reset", nil, nil)
}

func (c *ToxiproxyClient) do(ctx context.Context, method, path string, body, out any) error {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("composeutil: encode toxiproxy request: %w", err)
		}
		payload = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, payload)
	if err != nil {
		return fmt.Errorf("composeutil: build toxiproxy request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("composeutil: toxiproxy %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if readErr != nil {
		return fmt.Errorf("composeutil: read toxiproxy response: %w", readErr)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("composeutil: toxiproxy %s %s: status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("composeutil: decode toxiproxy response: %w", err)
		}
	}
	return nil
}
