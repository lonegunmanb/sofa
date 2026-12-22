package turnrt

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type txCtrl struct {
	Count int
	M     map[string]int
	Seq   []string
	Set   []string
}

type txDomain struct {
	Flags map[string]bool
	tx    *txLog
}

func (d *txDomain) BeginTx() {
	d.tx = &txLog{}
}

func (d *txDomain) CommitTx() {
	if d.tx != nil {
		d.tx.commit()
		d.tx = nil
	}
}

func (d *txDomain) RollbackTx() {
	if d.tx != nil {
		d.tx.rollback()
		d.tx = nil
	}
}

func cloneTxCtrl(in txCtrl) txCtrl {
	out := in
	out.M = make(map[string]int, len(in.M))
	for k, v := range in.M {
		out.M[k] = v
	}
	out.Seq = append([]string(nil), in.Seq...)
	out.Set = append([]string(nil), in.Set...)
	return out
}

func cloneTxDomain(in txDomain) txDomain {
	out := in
	out.tx = nil
	out.Flags = make(map[string]bool, len(in.Flags))
	for k, v := range in.Flags {
		out.Flags[k] = v
	}
	return out
}

func newTxMachine(t *testing.T) (*Machine[txCtrl, txDomain], *int, *int) {
	t.Helper()
	ctrlClones, domClones := 0, 0
	cfg := Config[txCtrl, txDomain]{
		MachineType: "tx-test",
		MachineID:   "m-1",
		CloneCtrl: func(in txCtrl) txCtrl {
			ctrlClones++
			return cloneTxCtrl(in)
		},
		CloneDomain: func(in txDomain) txDomain {
			domClones++
			return cloneTxDomain(in)
		},
	}
	initialCtrl := txCtrl{Count: 1, M: map[string]int{"a": 1}, Seq: []string{"x"}, Set: []string{"a"}}
	initialDom := txDomain{Flags: map[string]bool{"a": true}}
	m := NewMachine(cfg, initialCtrl, initialDom)
	ctrlClones, domClones = 0, 0
	t.Cleanup(m.Close)
	return m, &ctrlClones, &domClones
}

func TestMachine_ReadOnlyFastPathSkipsCloningAndRejectsMutations(t *testing.T) {
	m, ctrlClones, domClones := newTxMachine(t)
	if err := m.RegisterReadOnlyAction("Ping", func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
		ctrl := turn.ReadControl()
		dom := turn.ReadDomain()
		if ctrl.Count != 1 || ctrl.M["a"] != 1 || !dom.Flags["a"] {
			return errors.New("unexpected live state")
		}
		return nil
	}); err != nil {
		t.Fatalf("register Ping: %v", err)
	}
	if err := m.RegisterAction("Write", func(_ context.Context, _ *Turn[txCtrl, txDomain], _ ...any) error {
		return nil
	}); err != nil {
		t.Fatalf("register Write: %v", err)
	}

	if err := m.RunReadOnly(context.Background(), "Ping"); err != nil {
		t.Fatalf("RunReadOnly(Ping): %v", err)
	}
	if *ctrlClones != 0 || *domClones != 0 {
		t.Fatalf("read-only turn cloned ctrl=%d dom=%d, want 0", *ctrlClones, *domClones)
	}
	if err := m.Run(context.Background(), "Ping"); !errors.Is(err, ErrReadOnlyAction) {
		t.Fatalf("Run(Ping) err = %v, want ErrReadOnlyAction", err)
	}
	if err := m.RunReadOnly(context.Background(), "Write"); !errors.Is(err, ErrNotReadOnlyAction) {
		t.Fatalf("RunReadOnly(Write) err = %v, want ErrNotReadOnlyAction", err)
	}

	beforeCtrl, beforeDom := m.Snapshot()
	for name, handler := range readOnlyMutationCases() {
		t.Run(name, func(t *testing.T) {
			action := "Ro" + name
			if err := m.RegisterReadOnlyAction(action, handler); err != nil {
				t.Fatalf("register %s: %v", action, err)
			}
			*ctrlClones, *domClones = 0, 0
			err := m.RunReadOnly(context.Background(), action)
			if !errors.Is(err, ErrReadOnlyMutation) {
				t.Fatalf("RunReadOnly(%s) err = %v, want ErrReadOnlyMutation", action, err)
			}
			if *ctrlClones != 0 || *domClones != 0 {
				t.Fatalf("%s cloned ctrl=%d dom=%d, want 0", name, *ctrlClones, *domClones)
			}
		})
	}
	gotCtrl, gotDom := m.Snapshot()
	if !reflect.DeepEqual(beforeCtrl, gotCtrl) || !reflect.DeepEqual(beforeDom, gotDom) {
		t.Fatalf("read-only mutations changed state: ctrl=%#v dom=%#v", gotCtrl, gotDom)
	}
}

func readOnlyMutationCases() map[string]ActionFunc[txCtrl, txDomain] {
	return map[string]ActionFunc[txCtrl, txDomain]{
		"SetControl": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			next := turn.ReadControl()
			next.Count = 99
			turn.SetControl(next)
			return nil
		},
		"SetDomain": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			next := cloneTxDomain(turn.ReadDomain())
			next.Flags["a"] = false
			turn.SetDomain(next)
			return nil
		},
		"SetWorkControl": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			turn.SetWorkControl(turn.ReadControl())
			return nil
		},
		"SetWorkDomain": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			turn.SetWorkDomain(turn.ReadDomain())
			return nil
		},
		"TxMapSet": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			ctrl := turn.ReadControl()
			TxMapSet(turn, &ctrl.M, "b", 2)
			return nil
		},
		"TxMapDelete": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			ctrl := turn.ReadControl()
			TxMapDelete(turn, &ctrl.M, "a", 0)
			return nil
		},
		"TxSeqAppend": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			ctrl := turn.ReadControl()
			TxSeqAppend(turn, &ctrl.Seq, "y")
			return nil
		},
		"TxSetInsert": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			ctrl := turn.ReadControl()
			TxSetInsert(turn, &ctrl.Set, "b")
			return nil
		},
		"PublishWake": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			if turn.PublishWake("Ping") {
				return errors.New("wake accepted on read-only turn")
			}
			return nil
		},
		"Cut": func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
			return turn.Cut(func() error { return nil })
		},
	}
}

func applyTxMutations(turn *Turn[txCtrl, txDomain]) {
	next := turn.WorkControl()
	TxMapSet(turn, &next.M, "b", 2)
	TxMapDelete(turn, &next.M, "a", 0)
	TxMapReset(turn, &next.M)
	TxMapSet(turn, &next.M, "fresh", 7)
	TxSeqRemove(turn, &next.Seq, "x")
	TxSeqAppend(turn, &next.Seq, "y")
	TxSeqPrepend(turn, &next.Seq, "w")
	TxSeqTail(turn, &next.Seq)
	TxSetInsert(turn, &next.Set, "c")
	TxSetRemove(turn, &next.Set, "a")
	next.Count = 42
	turn.SetWorkControl(next)
	dom := turn.WorkDomain()
	if dom.tx != nil {
		oldA, existed := dom.Flags["a"]
		dom.tx.record(func() {
			if existed {
				dom.Flags["a"] = oldA
			} else {
				delete(dom.Flags, "a")
			}
		})
		dom.tx.record(func() { delete(dom.Flags, "b") })
	}
	dom.Flags["a"] = false
	dom.Flags["b"] = true
	turn.SetWorkDomain(dom)
}

func TestMachine_WriteTurnTxRollbackOnErrorAndPanic(t *testing.T) {
	for _, mode := range []string{"error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			m, ctrlClones, domClones := newTxMachine(t)
			if err := m.RegisterAction("Mutate", func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
				applyTxMutations(turn)
				if mode == "panic" {
					panic("injected panic")
				}
				return errors.New("injected error")
			}); err != nil {
				t.Fatalf("register Mutate: %v", err)
			}
			beforeCtrl, beforeDom := m.Snapshot()
			*ctrlClones, *domClones = 0, 0
			if mode == "panic" {
				func() {
					defer func() {
						if r := recover(); r != "injected panic" {
							t.Fatalf("recover = %v, want injected panic", r)
						}
					}()
					_ = m.Run(context.Background(), "Mutate")
				}()
			} else if err := m.Run(context.Background(), "Mutate"); err == nil || err.Error() != "injected error" {
				t.Fatalf("Run error = %v, want injected error", err)
			}
			if *ctrlClones != 0 || *domClones != 0 {
				t.Fatalf("write turn cloned ctrl=%d dom=%d, want 0", *ctrlClones, *domClones)
			}
			gotCtrl, gotDom := m.Snapshot()
			if !reflect.DeepEqual(beforeCtrl, gotCtrl) || !reflect.DeepEqual(beforeDom, gotDom) {
				t.Fatalf("state not rolled back: ctrl=%#v dom=%#v", gotCtrl, gotDom)
			}
		})
	}
}

func TestMachine_WriteTurnTxCommitPersistsAndSkipsCloning(t *testing.T) {
	m, ctrlClones, domClones := newTxMachine(t)
	if err := m.RegisterAction("MutateOK", func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
		applyTxMutations(turn)
		return nil
	}); err != nil {
		t.Fatalf("register MutateOK: %v", err)
	}
	if err := m.Run(context.Background(), "MutateOK"); err != nil {
		t.Fatalf("Run(MutateOK): %v", err)
	}
	if *ctrlClones != 0 || *domClones != 0 {
		t.Fatalf("write turn cloned ctrl=%d dom=%d, want 0", *ctrlClones, *domClones)
	}
	gotCtrl, gotDom := m.Snapshot()
	if gotCtrl.Count != 42 || !reflect.DeepEqual(gotCtrl.M, map[string]int{"fresh": 7}) {
		t.Fatalf("ctrl = %#v", gotCtrl)
	}
	if !reflect.DeepEqual(gotCtrl.Seq, []string{"y"}) || !reflect.DeepEqual(gotCtrl.Set, []string{"c"}) {
		t.Fatalf("ctrl containers = seq:%v set:%v", gotCtrl.Seq, gotCtrl.Set)
	}
	if !reflect.DeepEqual(gotDom.Flags, map[string]bool{"a": false, "b": true}) {
		t.Fatalf("domain flags = %#v", gotDom.Flags)
	}
}
