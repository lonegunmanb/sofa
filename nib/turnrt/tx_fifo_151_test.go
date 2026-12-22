package turnrt

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func newTxRollbackTurn() *Turn[txCtrl, txDomain] {
	return &Turn[txCtrl, txDomain]{active: true, tx: &txLog{}}
}

func TestTxSeqRemove_HeadDropIsResliceWithUndo(t *testing.T) {
	backing := []string{"a", "b", "c", "d"}
	seq := backing[:3]
	turn := newTxRollbackTurn()

	TxSeqRemove(turn, &seq, "a")

	if len(seq) != 2 || &seq[0] != &backing[1] {
		t.Fatalf("head removal did not reslice: len=%d first=%v", len(seq), seq)
	}
	if !reflect.DeepEqual(seq, []string{"b", "c"}) {
		t.Fatalf("seq = %v", seq)
	}
	if !reflect.DeepEqual(backing, []string{"a", "b", "c", "d"}) {
		t.Fatalf("head removal mutated backing array: %v", backing)
	}

	turn.tx.rollback()
	if !reflect.DeepEqual(seq, []string{"a", "b", "c"}) || &seq[0] != &backing[0] {
		t.Fatalf("rollback did not restore header: %v", seq)
	}
	if !reflect.DeepEqual(backing, []string{"a", "b", "c", "d"}) {
		t.Fatalf("rollback mutated backing array: %v", backing)
	}
}

func TestTxSeqRemove_HeadDropAppendThenRollback(t *testing.T) {
	seq := []string{"a", "b", "c"}
	turn := newTxRollbackTurn()

	TxSeqRemove(turn, &seq, "a")
	TxSeqAppend(turn, &seq, "d")
	if !reflect.DeepEqual(seq, []string{"b", "c", "d"}) {
		t.Fatalf("seq after remove+append = %v", seq)
	}

	turn.tx.rollback()
	if !reflect.DeepEqual(seq, []string{"a", "b", "c"}) {
		t.Fatalf("rollback after append = %v, want original view", seq)
	}
}

func TestTxSeqRemove_MiddleDropRollbackRestoresHeaderAndElements(t *testing.T) {
	backing := []string{"a", "b", "c", "d"}
	seq := backing
	turn := newTxRollbackTurn()

	TxSeqRemove(turn, &seq, "b")
	if !reflect.DeepEqual(seq, []string{"a", "c", "d"}) {
		t.Fatalf("seq after remove = %v", seq)
	}
	TxSeqAppend(turn, &seq, "x")
	if !reflect.DeepEqual(seq, []string{"a", "c", "d", "x"}) {
		t.Fatalf("seq after append = %v", seq)
	}

	turn.tx.rollback()
	if !reflect.DeepEqual(seq, []string{"a", "b", "c", "d"}) {
		t.Fatalf("rollback = %v, want full original sequence", seq)
	}
	if len(seq) != 4 {
		t.Fatalf("rollback len = %d, want 4", len(seq))
	}
	if !reflect.DeepEqual(backing, []string{"a", "b", "c", "d"}) {
		t.Fatalf("backing = %v", backing)
	}
}

func TestTxSeqRemove_RepeatedHeadDropsRollbackRestoresEachHeader(t *testing.T) {
	seq := []string{"a", "b", "c", "d"}
	turn := newTxRollbackTurn()

	TxSeqRemove(turn, &seq, "a")
	TxSeqRemove(turn, &seq, "b")
	if !reflect.DeepEqual(seq, []string{"c", "d"}) {
		t.Fatalf("seq after two head drops = %v", seq)
	}

	turn.tx.rollback()
	if !reflect.DeepEqual(seq, []string{"a", "b", "c", "d"}) {
		t.Fatalf("rollback = %v", seq)
	}
}

func TestTxSeqRemove_HeadDropCommitKeepsOldestFirstSuffix(t *testing.T) {
	seq := []string{"a", "b", "c"}
	turn := newTxRollbackTurn()

	TxSeqRemove(turn, &seq, "a")
	TxSeqAppend(turn, &seq, "d")
	turn.tx.commit()

	if len(turn.tx.undo) != 0 {
		t.Fatalf("commit retained %d undo entries", len(turn.tx.undo))
	}
	if !reflect.DeepEqual(seq, []string{"b", "c", "d"}) {
		t.Fatalf("committed seq = %v", seq)
	}
}

func TestMachine_WriteTurnRollbackJournalSurvivesDomainReplacement(t *testing.T) {
	for _, replace := range []string{"SetDomain", "SetWorkDomain"} {
		for _, mode := range []string{"error", "panic"} {
			t.Run(replace+"_"+mode, func(t *testing.T) {
				m, ctrlClones, domClones := newTxMachine(t)
				if err := m.RegisterAction("MutateReplace", func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
					dom := turn.WorkDomain()
					if dom.tx == nil {
						return errors.New("missing transaction journal")
					}
					oldA, existed := dom.Flags["a"]
					dom.tx.record(func() {
						if existed {
							dom.Flags["a"] = oldA
						} else {
							delete(dom.Flags, "a")
						}
					})
					dom.Flags["a"] = false
					dom.tx.record(func() { delete(dom.Flags, "mutated") })
					dom.Flags["mutated"] = true
					replacement := cloneTxDomain(dom)
					if replace == "SetDomain" {
						turn.SetDomain(replacement)
					} else {
						turn.SetWorkDomain(replacement)
					}
					if mode == "panic" {
						panic("injected replacement panic")
					}
					return errors.New("injected replacement error")
				}); err != nil {
					t.Fatalf("register action: %v", err)
				}
				beforeCtrl, beforeDom := m.Snapshot()
				*ctrlClones, *domClones = 0, 0
				if mode == "panic" {
					func() {
						defer func() {
							if r := recover(); r != "injected replacement panic" {
								t.Fatalf("recover = %v, want injected replacement panic", r)
							}
						}()
						_ = m.Run(context.Background(), "MutateReplace")
					}()
				} else if err := m.Run(context.Background(), "MutateReplace"); err == nil || err.Error() != "injected replacement error" {
					t.Fatalf("Run error = %v, want injected replacement error", err)
				}
				wantDomClones := 0
				if replace == "SetDomain" {
					wantDomClones = 1
				}
				if *ctrlClones != 0 || *domClones != wantDomClones {
					t.Fatalf("write turn cloned ctrl=%d dom=%d, want 0/%d", *ctrlClones, *domClones, wantDomClones)
				}
				gotCtrl, gotDom := m.Snapshot()
				if !reflect.DeepEqual(beforeCtrl, gotCtrl) || !reflect.DeepEqual(beforeDom, gotDom) {
					t.Fatalf("journal lost after replacement: ctrl=%#v dom=%#v", gotCtrl, gotDom)
				}
			})
		}
	}
}

func TestMachine_WriteTurnCommitAfterDomainReplacement(t *testing.T) {
	for _, replace := range []string{"SetDomain", "SetWorkDomain"} {
		t.Run(replace, func(t *testing.T) {
			m, _, _ := newTxMachine(t)
			if err := m.RegisterAction("CommitReplace", func(_ context.Context, turn *Turn[txCtrl, txDomain], _ ...any) error {
				dom := turn.WorkDomain()
				dom.tx.record(func() { delete(dom.Flags, "mutated") })
				dom.Flags["mutated"] = true
				replacement := cloneTxDomain(dom)
				if replace == "SetDomain" {
					turn.SetDomain(replacement)
				} else {
					turn.SetWorkDomain(replacement)
				}
				return nil
			}); err != nil {
				t.Fatalf("register action: %v", err)
			}
			if err := m.Run(context.Background(), "CommitReplace"); err != nil {
				t.Fatalf("Run: %v", err)
			}
			_, gotDom := m.Snapshot()
			if !reflect.DeepEqual(gotDom.Flags, map[string]bool{"a": true, "mutated": true}) {
				t.Fatalf("flags = %#v", gotDom.Flags)
			}
		})
	}
}
