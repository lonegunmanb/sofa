// Package enumhelper provides decoy constants for the specgen enum identity
// tests: they share a spelling with a real outcome constant or a model bound
// without being the same typed object.
package enumhelper

// MergeExpired shares the spelling of a real outcome constant but is an
// untyped string constant, so it must never satisfy [SPEC003].
const MergeExpired = "expired"

// MaxQueue shares the spelling of a model bound.
const MaxQueue = 8
