// Package jsoncodec provides small JSON decoding helpers shared by persisted
// nib state types that must stay free of pointer-receiver methods under the
// hookspurity HP005 gate.
package jsoncodec

import (
	"bytes"
	"encoding/json"
)

// SliceBody is the JSON object projection of a bounded ledger: a limit plus an
// oldest-first entries slice. It is embedded by persisted domain state types so
// the promoted UnmarshalJSON receives the address of the embedded field inside
// the destination value.
//
// Decoding always leaves Entries non-nil. Legacy snapshots written before the
// explicit "entries" array existed omit the key entirely; decoding one into an
// already-initialized ledger must therefore clear any stale hydrated entries
// instead of leaving the destination untouched.
type SliceBody[T any] struct {
	Limit   int `json:"limit"`
	Entries []T `json:"entries,omitempty"`
}

// UnmarshalJSON decodes the ledger projection, replacing Limit and Entries only
// after the whole payload decodes successfully.
func (b *SliceBody[T]) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil
	}
	var raw struct {
		Limit   *int `json:"limit"`
		Entries *[]T `json:"entries"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Limit != nil {
		b.Limit = *raw.Limit
	}
	if raw.Entries == nil || *raw.Entries == nil {
		b.Entries = []T{}
	} else {
		b.Entries = *raw.Entries
	}
	return nil
}
