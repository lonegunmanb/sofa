// Package variableschema is the compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias, constant re-export or
// plain function forward to github.com/lonegunmanb/sofa/nib/variableschema. New
// code must import nib/variableschema directly; slice 191 deletes this package.
package variableschema

import (
	"context"

	nibvariableschema "github.com/lonegunmanb/sofa/nib/variableschema"
)

// Version is the schema protocol version emitted by variableschema.Document.
const Version = nibvariableschema.Version

// Document describes all root variable declarations extracted from a configuration.
type Document = nibvariableschema.Document

// Variable describes the static type, nullability, sensitivity, and default metadata of one root variable.
type Variable = nibvariableschema.Variable

// Inspect extracts static root variable schemas from directory without requiring values for required variables.
func Inspect(ctx context.Context, directory string) (Document, error) {
	return nibvariableschema.Inspect(ctx, directory)
}

// Marshal encodes a Document as pretty-formatted deterministic JSON.
func Marshal(document Document) ([]byte, error) {
	return nibvariableschema.Marshal(document)
}

// FormatText formats a Document as a human-readable summary with sensitive defaults redacted.
func FormatText(document Document) string {
	return nibvariableschema.FormatText(document)
}
