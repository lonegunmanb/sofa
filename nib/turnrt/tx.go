package turnrt

import (
	"cmp"
	"slices"
)

// txLog records undo closures for in-place mutations made during a write turn.
type txLog struct {
	undo []func()
}

func (l *txLog) record(fn func()) {
	if l == nil {
		return
	}
	l.undo = append(l.undo, fn)
}

func (l *txLog) rollback() {
	if l == nil {
		return
	}
	for i := len(l.undo) - 1; i >= 0; i-- {
		l.undo[i]()
	}
	l.undo = nil
}

func (l *txLog) commit() {
	if l == nil {
		return
	}
	l.undo = nil
}

func (t *Turn[TCtrl, TDom]) beginTxMutation() bool {
	if t == nil || !t.active {
		return false
	}
	if t.readOnly {
		t.violation = ErrReadOnlyMutation
		return false
	}
	return true
}

// TxMapSet sets m[key] = val transactionally, recording an undo entry when the
// map is mutated in place.
func TxMapSet[TCtrl, TDom any, K cmp.Ordered, V any](t *Turn[TCtrl, TDom], m *map[K]V, key K, val V) {
	if !t.beginTxMutation() {
		return
	}
	if *m == nil {
		t.tx.record(func() { *m = nil })
		*m = make(map[K]V, 1)
	}
	target := *m
	old, existed := target[key]
	t.tx.record(func() {
		if existed {
			target[key] = old
		} else {
			delete(target, key)
		}
	})
	target[key] = val
}

// TxMapDelete deletes key from m transactionally.
func TxMapDelete[TCtrl, TDom any, K cmp.Ordered, V any](t *Turn[TCtrl, TDom], m *map[K]V, key K, _ V) {
	if !t.beginTxMutation() {
		return
	}
	if *m == nil {
		return
	}
	target := *m
	old, existed := target[key]
	if !existed {
		return
	}
	t.tx.record(func() {
		target[key] = old
	})
	delete(target, key)
}

// TxMapReset replaces *m with a fresh empty map; the old map stays untouched.
func TxMapReset[TCtrl, TDom any, K cmp.Ordered, V any](t *Turn[TCtrl, TDom], m *map[K]V) {
	if !t.beginTxMutation() {
		return
	}
	old := *m
	t.tx.record(func() { *m = old })
	*m = make(map[K]V)
}

// TxSeqAppend appends item to *seq.
func TxSeqAppend[TCtrl, TDom any, T any](t *Turn[TCtrl, TDom], seq *[]T, item T) {
	if !t.beginTxMutation() {
		return
	}
	old := *seq
	oldLen := len(old)
	usedBacking := oldLen < cap(old)
	var backing []T
	var oldSlot T
	if usedBacking {
		backing = old[:cap(old)]
		oldSlot = backing[oldLen]
	}
	next := old
	next = append(next, item)
	t.tx.record(func() {
		if usedBacking {
			backing[oldLen] = oldSlot
		}
		*seq = old
	})
	*seq = next
}

// TxSeqPrepend prepends item to *seq using a fresh backing array.
func TxSeqPrepend[TCtrl, TDom any, T any](t *Turn[TCtrl, TDom], seq *[]T, item T) {
	if !t.beginTxMutation() {
		return
	}
	old := *seq
	out := make([]T, 0, len(old)+1)
	out = append(out, item)
	out = append(out, old...)
	t.tx.record(func() { *seq = old })
	*seq = out
}

// TxSeqRemove removes the first occurrence of item from *seq transactionally.
func TxSeqRemove[TCtrl, TDom any, T comparable](t *Turn[TCtrl, TDom], seq *[]T, item T) {
	if !t.beginTxMutation() {
		return
	}
	s := *seq
	idx := slices.Index(s, item)
	if idx < 0 {
		return
	}
	if idx == 0 {
		t.tx.record(func() {
			*seq = s
		})
		*seq = s[1:]
		return
	}
	last := len(s) - 1
	old := s[idx]
	t.tx.record(func() {
		copy(s[idx+1:], s[idx:last])
		s[idx] = old
		*seq = s
	})
	copy(s[idx:], s[idx+1:])
	var zero T
	s[last] = zero
	*seq = s[:last]
}

// TxSeqTail drops the first element of *seq using a fresh backing array.
func TxSeqTail[TCtrl, TDom any, T any](t *Turn[TCtrl, TDom], seq *[]T) {
	if !t.beginTxMutation() {
		return
	}
	old := *seq
	t.tx.record(func() { *seq = old })
	if len(old) <= 1 {
		*seq = nil
		return
	}
	*seq = slices.Clone(old[1:])
}

// TxSetInsert inserts item into the sorted set *set using a fresh backing array.
func TxSetInsert[TCtrl, TDom any, T cmp.Ordered](t *Turn[TCtrl, TDom], set *[]T, item T) {
	if !t.beginTxMutation() {
		return
	}
	i, found := slices.BinarySearch(*set, item)
	if found {
		return
	}
	s := *set
	out := make([]T, 0, len(s)+1)
	out = append(out, s[:i]...)
	out = append(out, item)
	out = append(out, s[i:]...)
	t.tx.record(func() { *set = s })
	*set = out
}

// TxSetRemove removes item from the sorted set *set using a fresh backing array.
func TxSetRemove[TCtrl, TDom any, T cmp.Ordered](t *Turn[TCtrl, TDom], set *[]T, item T) {
	if !t.beginTxMutation() {
		return
	}
	i, found := slices.BinarySearch(*set, item)
	if !found {
		return
	}
	s := *set
	out := make([]T, 0, len(s)-1)
	out = append(out, s[:i]...)
	out = append(out, s[i+1:]...)
	t.tx.record(func() { *set = s })
	*set = out
}
