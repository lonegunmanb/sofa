package blob

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
)

const (
	NamespaceKeyPrefix    = "ns/"
	BlobGrantModeReadOnly = "ro"
	DefaultBlobGrantTTL   = 24 * time.Hour
	MaxBlobGrantTTL       = 7 * 24 * time.Hour
)

var (
	ErrInvalidBlobGrant = errors.New("invalid blob grant")
	ErrExpiredBlobGrant = errors.New("expired blob grant")
	ErrAccessDenied     = errors.New("blob grant access denied")
)

// GrantClaims holds the claims of a read-only blob grant.
type GrantClaims struct {
	Key      string `json:"key"`
	SHA256   string `json:"sha256,omitempty"`
	OwnerNS  string `json:"owner_ns"`
	TargetNS string `json:"target_ns"`
	Exp      int64  `json:"exp"`
	Mode     string `json:"mode"`
}

// GrantSigner signs and verifies read-only blob grants.
type GrantSigner struct {
	key   []byte
	clock func() time.Time
}

const blobGrantDomain = "nib-blob-grant-v1:"

// ParseNamespaceKey splits a namespace key.
func ParseNamespaceKey(key string) (namespace, relPath string, ok bool) {
	if ValidateKey(key) != nil {
		return "", "", false
	}
	rest, found := strings.CutPrefix(key, NamespaceKeyPrefix)
	if !found {
		return "", "", false
	}
	namespace, relPath, found = strings.Cut(rest, "/")
	if !found || namespace == "" || relPath == "" {
		return "", "", false
	}
	return namespace, relPath, true
}

// NamespaceKey constructs a namespace key.
func NamespaceKey(namespace, relPath string) (string, error) {
	if !validNamespaceSegment(namespace) {
		return "", fmt.Errorf("%w: invalid namespace %q", ErrInvalidKey, namespace)
	}
	if err := ValidateKey(relPath); err != nil {
		return "", fmt.Errorf("%w: invalid relative path %q", ErrInvalidKey, relPath)
	}
	key := NamespaceKeyPrefix + namespace + "/" + relPath
	if _, _, ok := ParseNamespaceKey(key); !ok {
		return "", fmt.Errorf("%w: invalid namespace key", ErrInvalidKey)
	}
	return key, nil
}

// ValidateLegacyCompatPrefix validates and normalizes a legacy read prefix.
func ValidateLegacyCompatPrefix(prefix string) (string, error) {
	if prefix == "" || strings.TrimSpace(prefix) != prefix || strings.HasPrefix(prefix, "/") {
		return "", fmt.Errorf("%w: invalid legacy prefix %q", ErrInvalidKey, prefix)
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if err := ValidateKey(trimmed); err != nil {
		return "", fmt.Errorf("%w: invalid legacy prefix %q", ErrInvalidKey, prefix)
	}
	if trimmed == "ns" || strings.HasPrefix(trimmed, NamespaceKeyPrefix) {
		return "", fmt.Errorf("%w: legacy prefix %q must not target namespace keys", ErrInvalidKey, prefix)
	}
	return trimmed + "/", nil
}

// MatchesLegacyCompatPrefix reports whether a key matches a legacy read prefix.
func MatchesLegacyCompatPrefix(key string, prefixes []string) bool {
	if ValidateKey(key) != nil || strings.HasPrefix(key, NamespaceKeyPrefix) {
		return false
	}
	for _, prefix := range prefixes {
		normalized, err := ValidateLegacyCompatPrefix(prefix)
		if err != nil {
			continue
		}
		if strings.HasPrefix(key, normalized) {
			return true
		}
	}
	return false
}

// NewGrantSigner creates a signer with the given key and clock.
func NewGrantSigner(key []byte, clock func() time.Time) (*GrantSigner, error) {
	if len(key) == 0 {
		return nil, fmt.Errorf("%w: signing key must not be empty", ErrInvalidBlobGrant)
	}
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &GrantSigner{key: append([]byte(nil), key...), clock: clock}, nil
}

// Mint signs a grant.
func (s *GrantSigner) Mint(claims GrantClaims) (string, error) {
	if s == nil || len(s.key) == 0 {
		return "", ErrInvalidBlobGrant
	}
	if err := validateGrantClaims(claims); err != nil {
		return "", err
	}
	now := s.clock()
	if now.UnixNano() >= claims.Exp {
		return "", fmt.Errorf("%w: expiration must be in the future", ErrInvalidBlobGrant)
	}
	if time.Unix(0, claims.Exp).Sub(now) > MaxBlobGrantTTL {
		return "", fmt.Errorf("%w: expiration exceeds maximum TTL", ErrInvalidBlobGrant)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("%w: encode claims: %w", ErrInvalidBlobGrant, err)
	}
	encoded := base64.RawURLEncoding
	return encoded.EncodeToString(payload) + "." + encoded.EncodeToString(s.signGrantPayload(payload)), nil
}

// Verify verifies a grant for one target namespace.
func (s *GrantSigner) Verify(token, expectedKey, expectedTargetNS, expectedSHA256 string) (GrantClaims, error) {
	if !validNamespaceSegment(expectedTargetNS) {
		return GrantClaims{}, ErrInvalidBlobGrant
	}
	return s.VerifyForAllowedNamespaces(token, expectedKey, func(ns string) bool {
		return ns == expectedTargetNS
	}, expectedSHA256)
}

// VerifyForAllowedNamespaces verifies a grant for an allowed target namespace.
func (s *GrantSigner) VerifyForAllowedNamespaces(token, expectedKey string, allowNS func(string) bool, expectedSHA256 string) (GrantClaims, error) {
	claims, err := s.verifyGrantToken(token)
	if err != nil {
		return GrantClaims{}, err
	}
	if s.clock().UnixNano() > claims.Exp {
		return GrantClaims{}, ErrExpiredBlobGrant
	}
	if claims.Key != expectedKey {
		return GrantClaims{}, ErrInvalidBlobGrant
	}
	if allowNS == nil || !allowNS(claims.TargetNS) {
		return GrantClaims{}, ErrAccessDenied
	}
	if (expectedSHA256 != "" && !IsValidSHA256Hex(expectedSHA256)) ||
		(claims.SHA256 != "" && expectedSHA256 != "" && claims.SHA256 != expectedSHA256) {
		return GrantClaims{}, ErrDigestMismatch
	}
	return claims, nil
}

func (s *GrantSigner) verifyGrantToken(token string) (GrantClaims, error) {
	if s == nil || len(s.key) == 0 || token == "" || strings.IndexFunc(token, unicode.IsSpace) >= 0 {
		return GrantClaims{}, ErrInvalidBlobGrant
	}
	rawPayload, rawSig, ok := strings.Cut(token, ".")
	if !ok || rawPayload == "" || rawSig == "" || strings.Contains(rawSig, ".") {
		return GrantClaims{}, ErrInvalidBlobGrant
	}
	payload, err := base64.RawURLEncoding.DecodeString(rawPayload)
	if err != nil {
		return GrantClaims{}, ErrInvalidBlobGrant
	}
	sig, err := base64.RawURLEncoding.DecodeString(rawSig)
	if err != nil || !hmac.Equal(sig, s.signGrantPayload(payload)) {
		return GrantClaims{}, ErrInvalidBlobGrant
	}
	var claims GrantClaims
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&claims); err != nil {
		return GrantClaims{}, ErrInvalidBlobGrant
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return GrantClaims{}, ErrInvalidBlobGrant
	}
	if err := validateGrantClaims(claims); err != nil {
		return GrantClaims{}, err
	}
	return claims, nil
}

func (s *GrantSigner) signGrantPayload(payload []byte) []byte {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte(blobGrantDomain))
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

func validateGrantClaims(claims GrantClaims) error {
	ownerNS, _, ok := ParseNamespaceKey(claims.Key)
	if !ok || ownerNS != claims.OwnerNS || !validNamespaceSegment(claims.TargetNS) ||
		claims.Mode != BlobGrantModeReadOnly || claims.Exp <= 0 {
		return ErrInvalidBlobGrant
	}
	if claims.SHA256 != "" && !IsValidSHA256Hex(claims.SHA256) {
		return ErrInvalidBlobGrant
	}
	return nil
}

func validNamespaceSegment(ns string) bool {
	return ValidateKey(ns) == nil && !strings.Contains(ns, "/")
}
