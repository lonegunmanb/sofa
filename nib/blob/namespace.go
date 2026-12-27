package blob

import (
	"errors"
	"time"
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
type GrantSigner struct{}

// ParseNamespaceKey splits a namespace key.
func ParseNamespaceKey(key string) (namespace, relPath string, ok bool) { return "", "", false }

// NamespaceKey constructs a namespace key.
func NamespaceKey(namespace, relPath string) (string, error) { return "", ErrInvalidKey }

// ValidateLegacyCompatPrefix validates and normalizes a legacy read prefix.
func ValidateLegacyCompatPrefix(prefix string) (string, error) { return "", ErrInvalidKey }

// MatchesLegacyCompatPrefix reports whether a key matches a legacy read prefix.
func MatchesLegacyCompatPrefix(key string, prefixes []string) bool { return false }

// NewGrantSigner creates a signer with the given key and clock.
func NewGrantSigner(key []byte, clock func() time.Time) (*GrantSigner, error) {
	return nil, ErrInvalidBlobGrant
}

// Mint signs a grant.
func (*GrantSigner) Mint(claims GrantClaims) (string, error) { return "", ErrInvalidBlobGrant }

// Verify verifies a grant for one target namespace.
func (*GrantSigner) Verify(token, expectedKey, expectedTargetNS, expectedSHA256 string) (GrantClaims, error) {
	return GrantClaims{}, ErrInvalidBlobGrant
}

// VerifyForAllowedNamespaces verifies a grant for an allowed target namespace.
func (*GrantSigner) VerifyForAllowedNamespaces(token, expectedKey string, allowNS func(string) bool, expectedSHA256 string) (GrantClaims, error) {
	return GrantClaims{}, ErrInvalidBlobGrant
}
