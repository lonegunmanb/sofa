//go:build ignore

// Command check-go-quality runs a portable gofmt check, go vet ./..., and
// go test ./... -count=1 across Windows, macOS, and Linux (both host and
// container sandboxes) without requiring POSIX sh or tripping on Windows
// core.autocrlf CRLF checkouts or .sofa* runtime directories. It also resolves a
// reachable Go module proxy so vet/test never hang on a blackholed default proxy.
package main

import (
	"bytes"
	"fmt"
	"go/format"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// defaultGoProxy mirrors the `go` command's built-in GOPROXY default.
const defaultGoProxy = "https://proxy.golang.org,direct"

// moduleProxyFallbacks is the ordered candidate list probed when the configured
// GOPROXY chain is unreachable (air-gapped or egress-filtered sandboxes, where
// the default proxy blackholes connections and `go vet`/`go test` hang until the
// gate times out). Override with SOFA_GO_MODULE_PROXY_FALLBACKS (comma-separated).
var moduleProxyFallbacks = []string{"https://goproxy.cn", "https://goproxy.io"}

// moduleProxyProbeTimeout bounds each reachability probe so an unreachable
// proxy fails fast instead of stalling the quality gate.
const moduleProxyProbeTimeout = 4 * time.Second

// moduleProxyProbePath is a module every Go proxy can answer, used only to
// decide whether the endpoint is alive.
const moduleProxyProbePath = "/github.com/stretchr/testify/@v/list"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "check-go-quality: %v\n", err)
		os.Exit(1)
	}
}

func sanitizedEnv() []string {
	raw := os.Environ()
	dropProxy := false
	for _, kv := range raw {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "HTTP_PROXY") || strings.EqualFold(k, "HTTPS_PROXY") {
			if strings.Contains(v, "_gateway") {
				dropProxy = true
				break
			}
		}
	}
	if !dropProxy {
		return raw
	}
	out := make([]string, 0, len(raw))
	for _, kv := range raw {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "HTTP_PROXY") || strings.EqualFold(k, "HTTPS_PROXY") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// ensureReachableModuleProxy returns env with a GOPROXY the child `go` commands
// can actually reach. A working configuration is left untouched; otherwise the
// first reachable fallback mirror is selected and GOSUMDB is disabled (go.sum
// hashes still pin every module, but sum.golang.org is typically blocked in the
// same environments). When nothing is reachable the env is returned unchanged so
// the real `go` error surfaces instead of a gate timeout.
func ensureReachableModuleProxy(env []string) []string {
	chain := configuredGoProxy(env)
	if strings.TrimSpace(chain) == "off" {
		return env
	}
	if moduleProxyChainReachable(chain) {
		return env
	}
	for _, base := range moduleProxyFallbacksFor(env) {
		base = strings.TrimSpace(base)
		if base == "" || !moduleProxyReachable(base) {
			continue
		}
		fmt.Fprintf(os.Stderr, "check-go-quality: GOPROXY %q is unreachable, using %q with GOSUMDB=off\n", chain, base)
		env = setEnvValue(env, "GOPROXY", base)
		return setEnvValue(env, "GOSUMDB", "off")
	}
	fmt.Fprintf(os.Stderr, "check-go-quality: warning: no reachable Go module proxy found (configured %q); set GOPROXY or SOFA_GO_MODULE_PROXY_FALLBACKS\n", chain)
	return env
}

// moduleProxyFallbacksFor returns the candidate mirrors, honouring the
// SOFA_GO_MODULE_PROXY_FALLBACKS comma-separated override.
func moduleProxyFallbacksFor(env []string) []string {
	if v, ok := envValue(env, "SOFA_GO_MODULE_PROXY_FALLBACKS"); ok && strings.TrimSpace(v) != "" {
		return strings.Split(v, ",")
	}
	return moduleProxyFallbacks
}

// configuredGoProxy resolves the effective GOPROXY: an explicit environment
// value wins, otherwise the `go env` configuration, otherwise the go default.
func configuredGoProxy(env []string) string {
	if v, ok := envValue(env, "GOPROXY"); ok && strings.TrimSpace(v) != "" {
		return v
	}
	cmd := exec.Command("go", "env", "GOPROXY")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return defaultGoProxy
	}
	if v := strings.TrimSpace(string(out)); v != "" {
		return v
	}
	return defaultGoProxy
}

// moduleProxyChainReachable reports whether any mirror in a GOPROXY chain
// answers. Unprobeable entries (`direct`, `off`) are skipped so that a chain
// consisting only of them keeps the go command's own semantics.
func moduleProxyChainReachable(chain string) bool {
	for _, element := range strings.Split(chain, ",") {
		element = strings.TrimSpace(strings.SplitN(element, "|", 2)[0])
		if !strings.HasPrefix(element, "http://") && !strings.HasPrefix(element, "https://") {
			continue
		}
		if moduleProxyReachable(element) {
			return true
		}
	}
	return false
}

// moduleProxyReachable performs a bounded probe of a single GOPROXY endpoint.
func moduleProxyReachable(base string) bool {
	url := strings.TrimSuffix(base, "/") + moduleProxyProbePath
	client := &http.Client{Timeout: moduleProxyProbeTimeout}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode < http.StatusInternalServerError
}

func envValue(env []string, key string) (string, bool) {
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

func setEnvValue(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, key) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, key+"="+value)
}

func checkGofmt(root string) ([]string, error) {
	var unformatted []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "node_modules" || name == "vendor" || name == ".venv" || strings.HasPrefix(name, ".sofa") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || !d.Type().IsRegular() {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		norm := bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
		formatted, err := format.Source(norm)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		if !bytes.Equal(norm, formatted) {
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				rel = path
			}
			unformatted = append(unformatted, filepath.ToSlash(rel))
		}
		return nil
	})
	return unformatted, err
}

func run() error {
	env := ensureReachableModuleProxy(sanitizedEnv())

	unformatted, err := checkGofmt(".")
	if err != nil {
		return fmt.Errorf("gofmt check: %w", err)
	}
	if len(unformatted) > 0 {
		fmt.Fprintf(os.Stderr, "unformatted files:\n%s\n", strings.Join(unformatted, "\n"))
		return fmt.Errorf("gofmt check failed")
	}

	vetCmd := exec.Command("go", "vet", "./...")
	vetCmd.Env = env
	vetCmd.Stdout = os.Stdout
	vetCmd.Stderr = os.Stderr
	if err := vetCmd.Run(); err != nil {
		return fmt.Errorf("go vet ./...: %w", err)
	}

	testCmd := exec.Command("go", "test", "./...", "-count=1")
	testCmd.Env = env
	testCmd.Stdout = os.Stdout
	testCmd.Stderr = os.Stderr
	if err := testCmd.Run(); err != nil {
		return fmt.Errorf("go test ./... -count=1: %w", err)
	}
	return nil
}
