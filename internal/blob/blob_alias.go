// Package blob is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// variable / function forward to github.com/lonegunmanb/sofa/nib/blob. New code
// must import nib/blob directly; slice 191 deletes this package.
package blob

import (
	nibblob "github.com/lonegunmanb/sofa/nib/blob"
)

var (
	// ErrNotFound indicates the requested blob key does not exist in the store.
	ErrNotFound = nibblob.ErrNotFound
	// ErrDigestMismatch indicates a SHA-256 format or content digest mismatch.
	ErrDigestMismatch = nibblob.ErrDigestMismatch
	// ErrInvalidKey indicates a malformed or unsafe object key or prefix.
	ErrInvalidKey = nibblob.ErrInvalidKey
	// ErrUnsupportedOperation indicates the backing store deliberately refuses the
	// operation. Compute-plane stores use it to deny deletes outright.
	ErrUnsupportedOperation = nibblob.ErrUnsupportedOperation
	// ErrPresignerUnavailable reports that a Store backend cannot mint presigned URLs.
	ErrPresignerUnavailable = nibblob.ErrPresignerUnavailable
)

// DefaultPresignTTL is the lifetime used by Presigner implementations when a
// caller asks for a zero or negative TTL.
const DefaultPresignTTL = nibblob.DefaultPresignTTL

// ObjectMeta describes a stored blob object and its verified SHA-256 digest.
type ObjectMeta = nibblob.ObjectMeta

// Store defines the streaming content-verified blob storage boundary.
type Store = nibblob.Store

// PresignedURL is a short-lived, credential-free HTTP capability for a single object key.
type PresignedURL = nibblob.PresignedURL

// Presigner mints short-lived scoped object URLs without exposing credentials.
type Presigner = nibblob.Presigner

// LocalStore is the filesystem-backed Store implementation.
type LocalStore = nibblob.LocalStore

// NewLocalStore opens (and creates when missing) a filesystem blob store rooted at rootDir.
func NewLocalStore(rootDir string) (*LocalStore, error) {
	return nibblob.NewLocalStore(rootDir)
}

// ValidateKey validates that key is a relative slash-separated object path.
func ValidateKey(key string) error {
	return nibblob.ValidateKey(key)
}

// ValidatePrefix validates that prefix is a safe object key prefix.
func ValidatePrefix(prefix string) error {
	return nibblob.ValidatePrefix(prefix)
}

// IsValidSHA256Hex reports whether digest is a 64-character lowercase hex SHA-256.
func IsValidSHA256Hex(digest string) bool {
	return nibblob.IsValidSHA256Hex(digest)
}
