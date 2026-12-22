package actorrt

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/lonegunmanb/sofa/nib/protocol"
)

// KeyActorEnvelope is the single Dapr state key that holds the whole
// Control + Domain + Outbox triple for every migrated Actor. One Set plus one
// Save commits a full turn atomically.
const KeyActorEnvelope = "sofa:actor:envelope"

var (
	// ErrGuardRejected signals a failed action-level precondition.
	ErrGuardRejected = errors.New("actorrt: precondition guard rejected")
	// ErrBranchContractViolation signals a Domain outcome that failed its
	// BranchRequire contract.
	ErrBranchContractViolation = errors.New("actorrt: domain outcome violated BranchRequire contract")
	// ErrUndeclaredOutcome signals a switch that reached no declared enum case.
	ErrUndeclaredOutcome = errors.New("actorrt: undeclared domain outcome enum value")
)

// PersistedEnvelope is the atomic persisted unit of one Actor turn. Outbox rows
// are existing protocol.OutboxEnvelope values, kept in FIFO order.
type PersistedEnvelope[TCtrl any, TDom any] struct {
	Control TCtrl                     `json:"control"`
	Domain  TDom                      `json:"domain"`
	Outbox  []protocol.OutboxEnvelope `json:"outbox,omitempty"` //nolint:tmgocheck // optional frozen wire/persistence DTO field omitted when empty by contract
	// NextOutboxSeq is the monotonic per-actor outbox sequence last handed out.
	// It is committed in the same atomic save as the rows it names, so a MessageID
	// can never be re-used after the head row is consumed.
	NextOutboxSeq uint64 `json:"next_outbox_seq,omitempty"`
}

// ReminderEnvelope describes one durable reminder binding. It is used by the
// in-memory harness and by generated reminder callbacks; it is never stored in
// the actor envelope itself.
type ReminderEnvelope struct {
	Name      string        `json:"name"`
	ActorType string        `json:"actor_type"`
	ActorID   string        `json:"actor_id"`
	DueTime   time.Time     `json:"due_time"`
	Period    time.Duration `json:"period,omitempty"`
}

// CloneDomain deep-copies a domain value before a Domain method may mutate it.
// A Clone() TDom method wins; otherwise the value is JSON round-tripped.
func CloneDomain[TDom any](dom TDom) (TDom, error) {
	if cloner, ok := any(dom).(interface{ Clone() TDom }); ok {
		return cloner.Clone(), nil
	}
	raw, err := json.Marshal(dom)
	if err != nil {
		var zero TDom
		return zero, fmt.Errorf("actorrt: clone domain: %w", err)
	}
	var out TDom
	if err := json.Unmarshal(raw, &out); err != nil {
		var zero TDom
		return zero, fmt.Errorf("actorrt: clone domain: %w", err)
	}
	return out, nil
}

// CloneValue deep-copies reference-bearing Go values (maps, slices, pointers,
// interfaces, arrays and exported struct fields) so detached read-only
// projections cannot alias live actor state after the turn lock is released.
// Scalar values are returned unchanged.
func CloneValue[T any](in T) T {
	cloned := cloneReflectValue(reflect.ValueOf(in))
	if !cloned.IsValid() {
		var zero T
		return zero
	}
	return cloned.Interface().(T)
}

func cloneReflectValue(v reflect.Value) reflect.Value {
	if !v.IsValid() {
		return v
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(cloneReflectValue(v.Elem()))
		return out
	case reflect.Interface:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(cloneReflectValue(v.Elem()))
		return out
	case reflect.Slice:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(cloneReflectValue(v.Index(i)))
		}
		return out
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(cloneReflectValue(v.Index(i)))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return reflect.Zero(v.Type())
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			out.SetMapIndex(cloneReflectValue(iter.Key()), cloneReflectValue(iter.Value()))
		}
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			field := out.Field(i)
			if !field.CanSet() {
				continue
			}
			field.Set(cloneReflectValue(field))
		}
		return out
	default:
		return v
	}
}

// SortedKeys returns the map keys in ascending order so generated code can walk
// maps deterministically.
func SortedKeys[K cmp.Ordered, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// SetHas reports whether the ordered set contains item.
func SetHas[T cmp.Ordered](set []T, item T) bool { return slices.Contains(set, item) }

// SetLen reports the ordered set cardinality.
func SetLen[T cmp.Ordered](set []T) int { return len(set) }

// SetPeek returns the first element of an ordered set, or the zero value of T
// when the set is empty. Generated turns peek a kind=Set control field at the
// head of a flush loop, because the set itself carries no stable position.
func SetPeek[T cmp.Ordered](set []T) T {
	var zero T
	if len(set) == 0 {
		return zero
	}
	return set[0]
}

// SetInsert returns a new sorted, deduplicated slice containing item.
func SetInsert[T cmp.Ordered](set []T, item T) []T {
	out := slices.Clone(set)
	if !slices.Contains(out, item) {
		out = append(out, item)
	}
	slices.Sort(out)
	return out
}

// SetRemove returns a new sorted slice without item.
func SetRemove[T cmp.Ordered](set []T, item T) []T {
	out := make([]T, 0, len(set))
	for _, existing := range set {
		if existing != item {
			out = append(out, existing)
		}
	}
	return out
}

// SeqLen reports the sequence length.
func SeqLen[T comparable](seq []T) int { return len(seq) }

// SeqHas reports whether the sequence contains item.
func SeqHas[T comparable](seq []T, item T) bool { return slices.Contains(seq, item) }

// SeqHead returns the first element or the zero value.
func SeqHead[T comparable](seq []T) T {
	var zero T
	if len(seq) == 0 {
		return zero
	}
	return seq[0]
}

// SeqTail returns a copy of everything after the head.
func SeqTail[T comparable](seq []T) []T {
	if len(seq) <= 1 {
		return nil
	}
	return slices.Clone(seq[1:])
}

// SeqAppend returns a copy of seq with item appended.
func SeqAppend[T comparable](seq []T, item T) []T {
	return append(slices.Clone(seq), item)
}

// SeqPrepend returns a copy of seq with item at the head.
func SeqPrepend[T comparable](item T, seq []T) []T {
	out := make([]T, 0, len(seq)+1)
	out = append(out, item)
	return append(out, seq...)
}

// SeqRemove returns a copy of seq without the first occurrence of item.
func SeqRemove[T comparable](seq []T, item T) []T {
	out := make([]T, 0, len(seq))
	removed := false
	for _, existing := range seq {
		if !removed && existing == item {
			removed = true
			continue
		}
		out = append(out, existing)
	}
	return out
}

// MapGet returns the value for key or the value zero value.
func MapGet[K cmp.Ordered, V any](m map[K]V, key K) V {
	var zero V
	if m == nil {
		return zero
	}
	return m[key]
}

// MapGetDefault returns the value for key, or fallback when key is absent.
// Generated safety invariants use it to match TLA+ total maps whose sparse Go
// representation omits default-valued keys.
func MapGetDefault[K cmp.Ordered, V comparable](m map[K]V, key K, fallback V) V {
	if val, ok := m[key]; ok {
		return val
	}
	return fallback
}

// MapTrueCount returns how many entries in a boolean map are true.
func MapTrueCount[K cmp.Ordered](m map[K]bool) int64 {
	var count int64
	for _, value := range m {
		if value {
			count++
		}
	}
	return count
}

// MapForAll reports whether pred holds for every entry in m. Generated
// CheckInvariants functions use it to evaluate key-generic invariants.
func MapForAll[K cmp.Ordered, V any](m map[K]V, pred func(K, V) bool) bool {
	for key, value := range m {
		if !pred(key, value) {
			return false
		}
	}
	return true
}

// MapNonZeroCount returns how many entries in a numeric map are non-zero.
func MapNonZeroCount[K cmp.Ordered, V ~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64](m map[K]V) int {
	count := 0
	for _, value := range m {
		if value != 0 {
			count++
		}
	}
	return count
}

// MapKeys returns the keys of m in deterministic sorted order.
func MapKeys[K cmp.Ordered, V any](m map[K]V) []K {
	return slices.Sorted(maps.Keys(m))
}

// SetUnion returns the deterministic sorted union of the input slices.
func SetUnion[T cmp.Ordered](sets ...[]T) []T {
	var out []T
	for _, set := range sets {
		out = append(out, set...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// SetForAll reports whether pred holds for every element in set.
func SetForAll[T comparable](set []T, pred func(T) bool) bool {
	for _, item := range set {
		if !pred(item) {
			return false
		}
	}
	return true
}

// SeqForAll reports whether pred holds for every element in seq.
func SeqForAll[T comparable](seq []T, pred func(T) bool) bool {
	for _, item := range seq {
		if !pred(item) {
			return false
		}
	}
	return true
}

// MapDelete returns a copy of m without key. The absent value is the TLA+ model's total-function
// stand-in for "not present"; at runtime a deleted key reads back as the Go zero value and
// never survives in the persisted projection.
func MapDelete[K cmp.Ordered, V any](m map[K]V, key K, absent V) map[K]V {
	_ = absent
	out := maps.Clone(m)
	if out == nil {
		return nil
	}
	delete(out, key)
	return out
}

// MapSet returns a copy of m with key bound to val.
func MapSet[K cmp.Ordered, V any](m map[K]V, key K, val V) map[K]V {
	out := maps.Clone(m)
	if out == nil {
		out = make(map[K]V, 1)
	}
	out[key] = val
	return out
}

// MapReset returns an empty map without cloning m. Whole-map resets therefore
// stay linear in the number of entries cleared, and the returned map never
// aliases the input snapshot.
func MapReset[K cmp.Ordered, V any](m map[K]V) map[K]V {
	_ = m
	return make(map[K]V)
}
