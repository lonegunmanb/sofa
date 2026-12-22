package domain

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func fifo151Key(i int) PauseHandoffKey {
	return PauseHandoffKey{
		ProcessID:  "p1",
		LeaseID:    fmt.Sprintf("l%d", i),
		TaskID:     fmt.Sprintf("t%d", i),
		Generation: 1,
		Attempt:    uint64(i + 1),
	}
}

func fifo151Result(i int) PauseHandoffResult {
	return PauseHandoffResult{Accepted: true, HTTPStatus: HTTPStatusOK, Reason: fmt.Sprintf("r%d", i)}
}

func TestPauseHandoffLedger_SaturatedEvictionKeepsRetainedSlotsStable(t *testing.T) {
	ledger := newPauseHandoffLedger(2)
	keys := []PauseHandoffKey{fifo151Key(0), fifo151Key(1), fifo151Key(2), fifo151Key(3)}
	for i := 0; i < 2; i++ {
		recordPauseHandoff(&ledger, keys[i], fifo151Result(i))
	}
	sentinel := PauseHandoffKey{ProcessID: "sentinel"}
	ledger.byKey[sentinel] = 999
	retainedSlot := ledger.byKey[keys[1]]

	recordPauseHandoff(&ledger, keys[2], fifo151Result(2))

	entries := ledger.snapshotEntries()
	if len(entries) != 2 || entries[0].Key != keys[1] || entries[1].Key != keys[2] {
		t.Fatalf("saturated entries = %+v, want [%+v %+v]", entries, keys[1], keys[2])
	}
	if got := ledger.byKey[keys[1]]; got != retainedSlot {
		t.Fatalf("retained slot changed: got %d, want %d", got, retainedSlot)
	}
	if got, ok := ledger.byKey[sentinel]; !ok || got != 999 {
		t.Fatalf("byKey map was rebuilt: sentinel = (%d,%v)", got, ok)
	}
	if slot, ok := ledger.exactSlot(keys[1]); !ok || slot != retainedSlot {
		t.Fatalf("exactSlot(keys[1]) = (%d,%v), want (%d,true)", slot, ok, retainedSlot)
	}
	if slot, ok := ledger.exactSlot(keys[2]); !ok || slot < 0 || slot >= len(ledger.nodes) || slot == retainedSlot {
		t.Fatalf("exactSlot(keys[2]) = (%d,%v), want a distinct live slot", slot, ok)
	}
	if _, ok := ledger.exactSlot(keys[0]); ok {
		t.Fatalf("evicted head key remained indexed")
	}
	if _, ok := ledger.Lookup(keys[0]); ok {
		t.Fatalf("evicted head key remained lookupable")
	}

	secondRetained := ledger.byKey[keys[2]]
	recordPauseHandoff(&ledger, keys[3], fifo151Result(3))
	entries = ledger.snapshotEntries()
	if len(entries) != 2 || entries[0].Key != keys[2] || entries[1].Key != keys[3] {
		t.Fatalf("second saturated entries = %+v", entries)
	}
	if got := ledger.byKey[keys[2]]; got != secondRetained {
		t.Fatalf("retained slot changed on second eviction: got %d, want %d", got, secondRetained)
	}
	if got, ok := ledger.byKey[sentinel]; !ok || got != 999 {
		t.Fatalf("second eviction rebuilt byKey: sentinel = (%d,%v)", got, ok)
	}
}

func TestPauseHandoffLedger_SaturatedEvictionRollbackRestoresFullCommittedHistory(t *testing.T) {
	ledger := newPauseHandoffLedger(2)
	keys := []PauseHandoffKey{fifo151Key(0), fifo151Key(1), fifo151Key(2), fifo151Key(3)}
	recordPauseHandoff(&ledger, keys[0], fifo151Result(0))
	recordPauseHandoff(&ledger, keys[1], fifo151Result(1))
	ledger.tx = newTxLog()
	txReset(ledger.tx)
	before := ledger.Clone()

	recordPauseHandoff(&ledger, keys[2], fifo151Result(2))
	recordPauseHandoff(&ledger, keys[3], fifo151Result(3))
	entries := ledger.snapshotEntries()
	require.Equal(t, []PauseHandoffKey{keys[2], keys[3]}, []PauseHandoffKey{entries[0].Key, entries[1].Key})
	_, ok := ledger.Lookup(keys[0])
	require.False(t, ok)
	_, ok = ledger.Lookup(keys[1])
	require.False(t, ok)

	txRollback(ledger.tx)
	require.Equal(t, before, ledger.Clone())
	entries = ledger.snapshotEntries()
	require.Len(t, entries, 2)
	require.Equal(t, keys[0], entries[0].Key)
	require.Equal(t, keys[1], entries[1].Key)
	for i := 0; i < 2; i++ {
		res, ok := ledger.Lookup(keys[i])
		require.True(t, ok, "key %d", i)
		require.Equal(t, fifo151Result(i), res)
	}
	if _, ok := ledger.Lookup(keys[2]); ok {
		t.Fatalf("rolled-back key 2 still retained")
	}
	if _, ok := ledger.Lookup(keys[3]); ok {
		t.Fatalf("rolled-back key 3 still retained")
	}

	// The restored index/base must remain consistent for the next transaction.
	txReset(ledger.tx)
	recordPauseHandoff(&ledger, keys[2], fifo151Result(2))
	_, ok = ledger.Lookup(keys[0])
	require.False(t, ok)
	res, ok := ledger.Lookup(keys[1])
	require.True(t, ok)
	require.Equal(t, fifo151Result(1), res)
	res, ok = ledger.Lookup(keys[2])
	require.True(t, ok)
	require.Equal(t, fifo151Result(2), res)
	txCommit(ledger.tx)
}

func TestPauseHandoffLedger_MiddleRemovalRollbackRestoresOrderAndIndex(t *testing.T) {
	ledger := newPauseHandoffLedger(4)
	keys := []PauseHandoffKey{fifo151Key(0), fifo151Key(1), fifo151Key(2), fifo151Key(3), fifo151Key(4)}
	for i := 0; i < 4; i++ {
		recordPauseHandoff(&ledger, keys[i], fifo151Result(i))
	}
	ledger.tx = newTxLog()
	txReset(ledger.tx)
	before := ledger.Clone()

	removePauseHandoff(&ledger, keys[1])
	entries := ledger.snapshotEntries()
	require.Equal(t, []PauseHandoffKey{keys[0], keys[2], keys[3]}, []PauseHandoffKey{entries[0].Key, entries[1].Key, entries[2].Key})
	recordPauseHandoff(&ledger, keys[4], fifo151Result(4))
	entries = ledger.snapshotEntries()
	require.Len(t, entries, 4)
	require.Equal(t, keys[4], entries[3].Key)

	txRollback(ledger.tx)
	require.Equal(t, before, ledger.Clone())
	for i := 0; i < 4; i++ {
		res, ok := ledger.Lookup(keys[i])
		require.True(t, ok, "key %d", i)
		require.Equal(t, fifo151Result(i), res)
	}
	if _, ok := ledger.Lookup(keys[4]); ok {
		t.Fatalf("rolled-back key 4 still retained")
	}
}

func TestPauseHandoffLedger_JSONHydrationRemovalRollbackAndSaturation(t *testing.T) {
	ledger := newPauseHandoffLedger(4)
	keys := []PauseHandoffKey{fifo151Key(0), fifo151Key(1), fifo151Key(2), fifo151Key(3), fifo151Key(4)}
	for i := 0; i < 4; i++ {
		recordPauseHandoff(&ledger, keys[i], fifo151Result(i))
	}
	raw, err := json.Marshal(ledger)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "nodes")
	require.NotContains(t, string(raw), "byKey")

	var restored PauseHandoffLedger
	require.NoError(t, json.Unmarshal(raw, &restored))
	require.False(t, restored.hydrated)
	require.Len(t, restored.Entries, 4)
	for i := 0; i < 4; i++ {
		res, ok := restored.Lookup(keys[i])
		require.True(t, ok, "key %d", i)
		require.Equal(t, fifo151Result(i), res)
	}
	fuzzy := keys[2]
	fuzzy.Attempt = 0
	res, ok := restored.Lookup(fuzzy)
	require.True(t, ok)
	require.Equal(t, fifo151Result(2), res)

	restored.tx = newTxLog()
	txReset(restored.tx)
	before := restored.Clone()
	removePauseHandoff(&restored, keys[1])
	require.True(t, restored.hydrated)
	_, ok = restored.Lookup(keys[1])
	require.False(t, ok)
	recordPauseHandoff(&restored, keys[4], fifo151Result(4))
	txRollback(restored.tx)
	require.False(t, restored.hydrated)
	require.Equal(t, before, restored.Clone())
	for i := 0; i < 4; i++ {
		res, ok := restored.Lookup(keys[i])
		require.True(t, ok, "rolled-back key %d", i)
		require.Equal(t, fifo151Result(i), res)
	}
	if _, ok := restored.Lookup(keys[4]); ok {
		t.Fatalf("rolled-back hydrated key 4 still retained")
	}

	txReset(restored.tx)
	removePauseHandoff(&restored, keys[1])
	recordPauseHandoff(&restored, keys[4], fifo151Result(4))
	require.Equal(t, []PauseHandoffKey{keys[0], keys[2], keys[3], keys[4]}, entryKeys(restored.snapshotEntries()))
	recordPauseHandoff(&restored, fifo151Key(5), fifo151Result(5))
	require.Equal(t, []PauseHandoffKey{keys[2], keys[3], keys[4], fifo151Key(5)}, entryKeys(restored.snapshotEntries()))
	if _, ok := restored.Lookup(keys[0]); ok {
		t.Fatalf("saturated hydrated head key remained retained")
	}
	txCommit(restored.tx)
}
