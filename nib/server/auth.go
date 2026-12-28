package server

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/dapr/go-sdk/service/common"
)

const (
	// NibWebSocketSubprotocol is the canonical application subprotocol echoed on
	// authenticated upgrades.
	NibWebSocketSubprotocol  = "nib.v1"
	NibWebSocketBearerPrefix = "nib.bearer."
	// WebSocketSubprotocol is the legacy sofa.v1 subprotocol retained for wire compatibility.
	WebSocketSubprotocol = "sofa.v1"
	// WebSocketBearerPrefix carries base64url-encoded Bearer tokens in
	// Sec-WebSocket-Protocol.
	WebSocketBearerPrefix = "sofa.bearer."
)

var (
	// ErrInsecureListenAddr indicates an empty APIToken on a non-loopback or
	// non-dev listener.
	ErrInsecureListenAddr = errors.New("nib server: api_token is required unless dev mode is enabled on a loopback IP (127.0.0.1 or ::1)")
)

// ValidateListenSecurity enforces that tokenless mode is restricted to dev mode
// on loopback and that the internal Dapr callback listener is loopback-only.
func ValidateListenSecurity(publicAddr, internalAddr, apiToken string, devMode bool) error {
	return ValidateListenSecurityWithPrincipals(publicAddr, internalAddr, apiToken, 0, devMode)
}

// ValidateListenSecurityWithPrincipals validates listen addresses with optional
// bearer principals. Any configured API token or principal satisfies the
// public listener authentication requirement; the internal callback listener
// must always remain loopback-only.
func ValidateListenSecurityWithPrincipals(publicAddr, internalAddr, apiToken string, principalCount int, devMode bool) error {
	if strings.TrimSpace(apiToken) == "" && principalCount <= 0 {
		if !devMode || !isLoopbackListenAddr(publicAddr) {
			return fmt.Errorf("%w: public_addr=%q dev_mode=%v", ErrInsecureListenAddr, publicAddr, devMode)
		}
	}
	if strings.TrimSpace(internalAddr) != "" && !isLoopbackListenAddr(internalAddr) {
		return fmt.Errorf("nib server: internal dapr callback addr %q must be a loopback IP (127.0.0.1 or ::1)", internalAddr)
	}
	return nil
}

func isLoopbackListenAddr(addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return false
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func constantTimeEqual(a, b string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func extractBearerToken(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) <= len("Bearer ") || !strings.EqualFold(authz[:7], "Bearer ") {
		return "", false
	}
	token := strings.TrimSpace(authz[7:])
	if token == "" {
		return "", false
	}
	return token, true
}

func extractWebSocketAuth(r *http.Request) (token string, negotiatedSubprotocol string, hasToken bool) {
	if r == nil {
		return "", "", false
	}
	if tok, ok := extractBearerToken(r); ok {
		token, hasToken = tok, true
	}
	offerNibV1 := false
	offerSofaV1 := false
	for _, hdr := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, part := range strings.Split(hdr, ",") {
			proto := strings.TrimSpace(part)
			switch {
			case proto == NibWebSocketSubprotocol:
				offerNibV1 = true
			case proto == WebSocketSubprotocol:
				offerSofaV1 = true
			case !hasToken && strings.HasPrefix(proto, NibWebSocketBearerPrefix):
				if decoded, err := decodeBase64URLToken(strings.TrimPrefix(proto, NibWebSocketBearerPrefix)); err == nil && decoded != "" {
					token, hasToken = decoded, true
				}
			case !hasToken && strings.HasPrefix(proto, WebSocketBearerPrefix):
				if decoded, err := decodeBase64URLToken(strings.TrimPrefix(proto, WebSocketBearerPrefix)); err == nil && decoded != "" {
					token, hasToken = decoded, true
				}
			}
		}
	}
	switch {
	case offerNibV1:
		negotiatedSubprotocol = NibWebSocketSubprotocol
	case offerSofaV1:
		negotiatedSubprotocol = WebSocketSubprotocol
	}
	return token, negotiatedSubprotocol, hasToken
}

func decodeBase64URLToken(encoded string) (string, error) {
	if raw, err := base64.RawURLEncoding.DecodeString(encoded); err == nil {
		return string(raw), nil
	}
	raw, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func bearerAuthMiddleware(registry *authRegistry) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := registry.authenticateRequest(r)
			if !ok {
				writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
				return
			}
			next.ServeHTTP(w, r.WithContext(withAuthPrincipal(r.Context(), principal)))
		})
	}
}

func originAntiCSRFMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requiresOriginCheck(r) {
				if err := validateSameOriginHeader(r); err != nil {
					writeAPIError(w, http.StatusForbidden, "FORBIDDEN", err.Error())
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func requiresOriginCheck(r *http.Request) bool {
	if r == nil {
		return false
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	case http.MethodGet:
		return r.URL != nil && (r.URL.Path == "/api/v1/ws" || r.URL.Path == "/api/v1/events")
	default:
		return false
	}
}

func validateSameOriginHeader(r *http.Request) error {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return nil
	}
	if strings.EqualFold(origin, "null") {
		return errors.New("forbidden: null origin is not permitted")
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("forbidden: invalid origin header")
	}
	if !strings.EqualFold(parsed.Host, r.Host) {
		return fmt.Errorf("forbidden: origin host %q does not match request host %q", parsed.Host, r.Host)
	}
	return nil
}

func internalAppTokenMiddleware(tokenProvider func() string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			expected := ""
			if tokenProvider != nil {
				expected = tokenProvider()
			}
			got := r.Header.Get(common.APITokenKey)
			if expected != "" && !constantTimeEqual(got, expected) {
				http.Error(w, "unauthorized dapr-api-token", http.StatusUnauthorized)
				return
			}
			if expected == "" && got != "" {
				http.Error(w, "unauthorized dapr-api-token", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"code": code, "message": message})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
