package turnrt

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
)

type ptrCtrl151 struct {
	Slots    map[string]int
	NilMap   map[string]int
	Retries  []string
	All      []string
	Tail     []string
	Set      []int
	Direct   map[string]int
	Approved bool
}

func clonePtrCtrl151(in *ptrCtrl151) *ptrCtrl151 {
	if in == nil {
		return nil
	}
	return &ptrCtrl151{
		Slots:    maps.Clone(in.Slots),
		NilMap:   maps.Clone(in.NilMap),
		Retries:  slices.Clone(in.Retries),
		All:      slices.Clone(in.All),
		Tail:     slices.Clone(in.Tail),
		Set:      slices.Clone(in.Set),
		Direct:   maps.Clone(in.Direct),
		Approved: in.Approved,
	}
}

func mutatePointerCtrl151(turn *Turn[*ptrCtrl151, struct{}]) {
	ctrl := turn.WorkControl()
	TxMapReset(turn, &ctrl.Slots)
	TxMapSet(turn, &ctrl.Slots, "retry", 2)
	TxMapSet(turn, &ctrl.NilMap, "new", 1)
	TxSeqAppend(turn, &ctrl.Retries, "retry")
	TxSeqPrepend(turn, &ctrl.Retries, "pre")
	TxSeqTail(turn, &ctrl.Tail)
	TxSetInsert(turn, &ctrl.Set, 2)
	TxSetRemove(turn, &ctrl.Set, 1)
	turn.SetWorkControl(ctrl)
}

func newPointerCtrlMachine151(t *testing.T, cfg Config[*ptrCtrl151, struct{}], initial *ptrCtrl151) *Machine[*ptrCtrl151, struct{}] {
	t.Helper()
	m := NewMachine(cfg, initial, struct{}{})
	t.Cleanup(m.Close)
	if err := m.RegisterAction("MutateError", func(_ context.Context, turn *Turn[*ptrCtrl151, struct{}], _ ...any) error {
		mutatePointerCtrl151(turn)
		return errors.New("retry plan rejected")
	}); err != nil {
		t.Fatalf("RegisterAction MutateError: %v", err)
	}
	if err := m.RegisterAction("MutatePanic", func(_ context.Context, turn *Turn[*ptrCtrl151, struct{}], _ ...any) error {
		mutatePointerCtrl151(turn)
		panic("retry plan panicked")
	}); err != nil {
		t.Fatalf("RegisterAction MutatePanic: %v", err)
	}
	return m
}

func assertPointerCtrlPristine151(t *testing.T, got *ptrCtrl151, backing []string) {
	t.Helper()
	if !maps.Equal(got.Slots, map[string]int{"slot": 1}) {
		t.Fatalf("committed Slots mutated: %v", got.Slots)
	}
	if got.NilMap != nil {
		t.Fatalf("committed NilMap mutated: %v", got.NilMap)
	}
	if !slices.Equal(got.Retries, []string{"first"}) {
		t.Fatalf("committed Retries mutated: %v", got.Retries)
	}
	if backing[1] != "sentinel" {
		t.Fatalf("TxSeqAppend rollback altered shared backing slot: %q", backing[1])
	}
	if !slices.Equal(got.All, []string{"first", "sentinel"}) {
		t.Fatalf("TxSeqAppend rollback corrupted sibling slice: %v", got.All)
	}
	if !slices.Equal(got.Tail, []string{"a", "b", "c"}) {
		t.Fatalf("committed Tail mutated: %v", got.Tail)
	}
	if !slices.Equal(got.Set, []int{1, 3}) {
		t.Fatalf("committed Set mutated: %v", got.Set)
	}
}

func seededPointerCtrl151() (*ptrCtrl151, []string) {
	backing := []string{"first", "sentinel", "extra", "extra2"}
	return &ptrCtrl151{
		Slots:    map[string]int{"slot": 1},
		NilMap:   nil,
		Retries:  backing[:1],
		All:      backing[:2],
		Tail:     []string{"a", "b", "c"},
		Set:      []int{1, 3},
		Direct:   map[string]int{"ok": 1},
		Approved: true,
	}, backing
}

func TestPointerControl151_HelperRollbackOnError(t *testing.T) {
	initial, backing := seededPointerCtrl151()
	m := newPointerCtrlMachine151(t, Config[*ptrCtrl151, struct{}]{}, initial)
	err := m.Run(context.Background(), "MutateError")
	if err == nil || err.Error() != "retry plan rejected" {
		t.Fatalf("Run error = %v, want rejected error", err)
	}
	assertPointerCtrlPristine151(t, initial, backing)
}

func TestPointerControl151_HelperRollbackOnPanic(t *testing.T) {
	initial, backing := seededPointerCtrl151()
	m := newPointerCtrlMachine151(t, Config[*ptrCtrl151, struct{}]{}, initial)
	func() {
		defer func() {
			if recovered := recover(); recovered == nil {
				t.Fatal("expected panic from MutatePanic")
			}
		}()
		_ = m.Run(context.Background(), "MutatePanic")
	}()
	assertPointerCtrlPristine151(t, initial, backing)
}

func TestPointerControl151_CloneCtrlIsolatesDirectWrites(t *testing.T) {
	initial, _ := seededPointerCtrl151()
	m := newPointerCtrlMachine151(t, Config[*ptrCtrl151, struct{}]{
		CloneCtrl: clonePtrCtrl151,
	}, initial)
	if err := m.RegisterAction("DirectWriteError", func(_ context.Context, turn *Turn[*ptrCtrl151, struct{}], _ ...any) error {
		ctrl := turn.WorkControl()
		ctrl.Direct["leak"] = 2
		ctrl.Approved = false
		return errors.New("validation failed")
	}); err != nil {
		t.Fatalf("RegisterAction DirectWriteError: %v", err)
	}
	if err := m.Run(context.Background(), "DirectWriteError"); err == nil {
		t.Fatal("expected DirectWriteError to fail")
	}
	if !maps.Equal(initial.Direct, map[string]int{"ok": 1}) {
		t.Fatalf("committed Direct mutated: %v", initial.Direct)
	}
	if !initial.Approved {
		t.Fatal("committed Approved mutated")
	}
}
