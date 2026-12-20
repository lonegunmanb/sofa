package llmproxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const gatewayStreamBufferBytes = 32 << 10

// ServeHTTP enforces virtual-token authentication, origin-form-only requests,
// the upstream allowlist, and credential-injecting forwarding.
func (a *Attempt) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !a.authenticateRequest(r) {
		writeGatewayError(w, http.StatusUnauthorized, CodeInvalidToken, "invalid or revoked virtual token")
		return
	}
	if isProxyFormRequest(r) {
		writeGatewayError(w, http.StatusForbidden, CodeUpstreamNotAllowed, "proxy tunnels and absolute-form requests are forbidden")
		return
	}
	upstream, ok := a.lookupUpstream(r.Host)
	if !ok {
		writeGatewayError(w, http.StatusForbidden, CodeUpstreamNotAllowed, "upstream host is not allowlisted")
		return
	}
	a.forwardToUpstream(w, r, upstream)
}

func (a *Attempt) authenticateRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, candidate := range requestTokenCandidates(r) {
		if a.verifyToken(candidate) {
			return true
		}
	}
	return false
}

func requestTokenCandidates(r *http.Request) []string {
	var candidates []string
	for _, value := range r.Header.Values("Authorization") {
		scheme, token, found := strings.Cut(strings.TrimSpace(value), " ")
		if found && strings.EqualFold(scheme, "Bearer") {
			if trimmed := strings.TrimSpace(token); trimmed != "" {
				candidates = append(candidates, trimmed)
			}
		}
	}
	for _, header := range []string{"X-Api-Key", "X-Sofa-LLM-Proxy-Token"} {
		for _, value := range r.Header.Values(header) {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				candidates = append(candidates, trimmed)
			}
		}
	}
	return candidates
}

func isProxyFormRequest(r *http.Request) bool {
	if r == nil {
		return true
	}
	if r.Method == http.MethodConnect {
		return true
	}
	if r.URL != nil && (r.URL.IsAbs() || r.URL.Host != "") {
		return true
	}
	if r.RequestURI == "" {
		return false
	}
	return !strings.HasPrefix(r.RequestURI, "/") || strings.Contains(r.RequestURI, "://")
}

func (a *Attempt) lookupUpstream(rawHost string) (*resolvedUpstream, bool) {
	host, err := canonicalHost(rawHost)
	if err != nil {
		return nil, false
	}
	upstream, ok := a.byHost[host]
	return upstream, ok
}

func (a *Attempt) forwardToUpstream(w http.ResponseWriter, r *http.Request, upstream *resolvedUpstream) {
	lease, err := a.acquireSecrets(r.Context())
	if err != nil {
		if errors.Is(err, errAttemptRevoked) {
			writeGatewayError(w, http.StatusUnauthorized, CodeInvalidToken, "invalid or revoked virtual token")
			return
		}
		writeGatewayError(w, http.StatusServiceUnavailable, CodeSecretUnavailable, "upstream credential is unavailable")
		return
	}
	defer lease.release()

	secret := lease.values[upstream.normalized.secretKey]
	if secret == "" {
		writeGatewayError(w, http.StatusServiceUnavailable, CodeSecretUnavailable, "upstream credential is unavailable")
		return
	}
	outReq, err := buildUpstreamRequest(r, upstream.normalized, secret)
	if err != nil {
		writeGatewayError(w, http.StatusBadGateway, CodeUpstreamFailed, "failed to build upstream request")
		return
	}
	//nolint:gosec // G704: host/scheme come from the allowlisted upstream; Transport dialer enforces IP policy and redirects are blocked
	resp, err := upstream.client.Do(outReq)
	if err != nil {
		writeGatewayError(w, http.StatusBadGateway, CodeUpstreamFailed, "upstream request failed")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		writeGatewayError(w, http.StatusBadGateway, CodeUpstreamRedirectBlocked, "upstream redirects are blocked")
		return
	}
	if !isIdentityEncoding(resp.Header.Get("Content-Encoding")) {
		writeGatewayError(w, http.StatusBadGateway, CodeUpstreamFailed, "upstream content encoding is not supported")
		return
	}
	stripResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_ = a.streamResponseBody(w, resp.Body, lease)
}

func isIdentityEncoding(encoding string) bool {
	trimmed := strings.TrimSpace(encoding)
	return trimmed == "" || strings.EqualFold(trimmed, "identity")
}

func (a *Attempt) streamResponseBody(w http.ResponseWriter, body io.Reader, lease *secretLease) error {
	scrubber := lease.streamScrubber()
	flusher, _ := w.(http.Flusher)
	buffer := make([]byte, gatewayStreamBufferBytes)
	for {
		count, readErr := body.Read(buffer)
		if count > 0 {
			if err := writeStreamChunk(w, buffer[:count], scrubber); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return readErr
		}
	}
	if scrubber == nil {
		return nil
	}
	if tail := scrubber.Flush(); tail != "" {
		if _, err := io.WriteString(w, tail); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	return nil
}

func writeStreamChunk(w http.ResponseWriter, chunk []byte, scrubber *secrets.StreamScrubber) error {
	if scrubber == nil {
		_, err := w.Write(chunk)
		return err
	}
	emitted := scrubber.Write(chunk)
	if emitted == "" {
		return nil
	}
	_, err := io.WriteString(w, emitted)
	return err
}

func writeGatewayError(w http.ResponseWriter, status int, code ErrorCode, message string) {
	payload, err := json.Marshal(errorEnvelope{Error: errorBody{Code: code, Message: message}})
	if err != nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Del("Location")
	w.WriteHeader(status)
	if _, err := w.Write(payload); err != nil {
		return
	}
}
