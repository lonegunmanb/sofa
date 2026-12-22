package domain

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func index151Key(lease string, attempt uint64) PauseHandoffKey {
	return PauseHandoffKey{ProcessID: "p1", TaskID: "t1", Generation: 1, LeaseID: lease, Attempt: attempt}
}

func index151Result(reason string) PauseHandoffResult {
	return PauseHandoffResult{HTTPStatus: HTTPStatusBadGateway, Reason: reason}
}

func requirePauseLookup(t *testing.T, ledger PauseHandoffLedger, key PauseHandoffKey, wantReason string) {
	t.Helper()
	res, ok := ledger.Lookup(key)
	require.True(t, ok, "key %+v", key)
	require.Equal(t, index151Result(wantReason), res)
}

func requirePauseMiss(t *testing.T, ledger PauseHandoffLedger, key PauseHandoffKey) {
	t.Helper()
	res, ok := ledger.Lookup(key)
	require.False(t, ok, "key %+v returned %+v", key, res)
}

func TestPauseHandoffLedger_SecondaryIndexesResolveFuzzyFormsAndPrecedence(t *testing.T) {
	ledger := newPauseHandoffLedger(16)
	entries := []PauseHandoffEntry{
		{Key: index151Key("L1", 1), Result: index151Result("r0")},
		{Key: index151Key("L2", 1), Result: index151Result("r1")},
		{Key: index151Key("L2", 2), Result: index151Result("r2")},
		{Key: index151Key("L3", 2), Result: index151Result("r3")},
	}
	for _, entry := range entries {
		recordPauseHandoff(&ledger, entry.Key, entry.Result)
	}

	// Lease-fenced fuzzy form returns the newest entry sharing the lease key.
	requirePauseLookup(t, ledger, index151Key("L2", 0), "r2")
	// Attempt-fenced fuzzy form returns the newest entry sharing the attempt key.
	requirePauseLookup(t, ledger, index151Key("", 1), "r1")
	requirePauseLookup(t, ledger, index151Key("", 2), "r3")
	// Exact matches keep precedence over newer fuzzy matches.
	requirePauseLookup(t, ledger, index151Key("L1", 1), "r0")
	requirePauseLookup(t, ledger, index151Key("L2", 1), "r1")

	// Fully qualified miss and partial-fence misses resolve as misses.
	requirePauseMiss(t, ledger, index151Key("L2", 99))
	requirePauseLookup(t, ledger, index151Key("L2", 2), "r2")
	requirePauseMiss(t, ledger, index151Key("L9", 0))
	requirePauseMiss(t, ledger, index151Key("", 99))
	requirePauseMiss(t, ledger, PauseHandoffKey{ProcessID: "p1", TaskID: "t1", Generation: 1})
	requirePauseMiss(t, ledger, PauseHandoffKey{ProcessID: "p-other", LeaseID: "L2", TaskID: "t1", Generation: 1})

	// A newer attempt-fenced match shadows an older one without hiding exact keys.
	newer := PauseHandoffEntry{Key: index151Key("L9", 1), Result: index151Result("r4")}
	recordPauseHandoff(&ledger, newer.Key, newer.Result)
	requirePauseLookup(t, ledger, index151Key("", 1), "r4")
	requirePauseLookup(t, ledger, index151Key("L1", 1), "r0")
	removePauseHandoff(&ledger, newer.Key)
	requirePauseLookup(t, ledger, index151Key("", 1), "r1")

	// Removing either end of a shared-key chain keeps the surviving span consistent.
	removePauseHandoff(&ledger, index151Key("L2", 2))
	requirePauseLookup(t, ledger, index151Key("L2", 0), "r1")
	requirePauseLookup(t, ledger, index151Key("", 2), "r3")
	removePauseHandoff(&ledger, index151Key("L2", 1))
	requirePauseMiss(t, ledger, index151Key("L2", 0))
	requirePauseLookup(t, ledger, index151Key("", 1), "r0")
}

func TestPauseHandoffLedger_SecondaryIndexesSurviveEviction(t *testing.T) {
	ledger := newPauseHandoffLedger(3)
	for i, lease := range []string{"L1", "L1", "L2"} {
		attempt := uint64(i + 1)
		recordPauseHandoff(&ledger, index151Key(lease, attempt), index151Result(fmt.Sprintf("r%d", i)))
	}
	recordPauseHandoff(&ledger, index151Key("L2", 4), index151Result("r3"))
	requirePauseMiss(t, ledger, index151Key("L1", 1))
	requirePauseLookup(t, ledger, index151Key("L1", 0), "r1")
	requirePauseMiss(t, ledger, index151Key("", 1))
	requirePauseLookup(t, ledger, index151Key("", 2), "r1")

	recordPauseHandoff(&ledger, index151Key("L2", 5), index151Result("r4"))
	requirePauseMiss(t, ledger, index151Key("L1", 0))
	requirePauseMiss(t, ledger, index151Key("", 1))
	requirePauseMiss(t, ledger, index151Key("", 2))
	requirePauseLookup(t, ledger, index151Key("", 3), "r2")
	requirePauseLookup(t, ledger, index151Key("", 4), "r3")
	requirePauseLookup(t, ledger, index151Key("L2", 0), "r4")
	requirePauseLookup(t, ledger, index151Key("", 5), "r4")
}

func TestPauseHandoffLedger_SecondaryIndexRollbackRestoresExactEquality(t *testing.T) {
	ledger := newPauseHandoffLedger(3)
	for i, lease := range []string{"L1", "L1", "L2"} {
		attempt := uint64(i + 1)
		recordPauseHandoff(&ledger, index151Key(lease, attempt), index151Result(fmt.Sprintf("r%d", i)))
	}
	ledger.tx = newTxLog()
	txReset(ledger.tx)
	before := ledger.Clone()

	removePauseHandoff(&ledger, index151Key("L1", 1))
	recordPauseHandoff(&ledger, index151Key("L2", 4), index151Result("r3"))
	recordPauseHandoff(&ledger, index151Key("L2", 5), index151Result("r4"))
	requirePauseLookup(t, ledger, index151Key("", 3), "r2")
	requirePauseLookup(t, ledger, index151Key("", 5), "r4")
	requirePauseMiss(t, ledger, index151Key("", 1))

	txRollback(ledger.tx)
	require.Equal(t, before, ledger.Clone())
	requirePauseLookup(t, ledger, index151Key("L1", 0), "r1")
	requirePauseLookup(t, ledger, index151Key("", 1), "r0")
	requirePauseLookup(t, ledger, index151Key("", 2), "r1")
	requirePauseLookup(t, ledger, index151Key("", 3), "r2")
	requirePauseLookup(t, ledger, index151Key("L2", 0), "r2")
	requirePauseMiss(t, ledger, index151Key("", 4))
}

func TestPauseHandoffLedger_SecondaryIndexJSONHydrationAndNilMapRollback(t *testing.T) {
	ledger := newPauseHandoffLedger(4)
	entries := []PauseHandoffEntry{
		{Key: index151Key("L1", 1), Result: index151Result("r0")},
		{Key: index151Key("L1", 2), Result: index151Result("r1")},
		{Key: index151Key("L2", 2), Result: index151Result("r2")},
	}
	for _, entry := range entries {
		recordPauseHandoff(&ledger, entry.Key, entry.Result)
	}
	raw, err := json.Marshal(ledger)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "leaseIndex")
	require.NotContains(t, string(raw), "attemptIndex")

	var restored PauseHandoffLedger
	require.NoError(t, json.Unmarshal(raw, &restored))
	requirePauseLookup(t, restored, index151Key("L1", 0), "r1")
	requirePauseLookup(t, restored, index151Key("", 2), "r2")
	requirePauseMiss(t, restored, index151Key("L9", 0))

	restored.tx = newTxLog()
	txReset(restored.tx)
	before := restored.Clone()
	removePauseHandoff(&restored, index151Key("L1", 1))
	recordPauseHandoff(&restored, index151Key("L3", 3), index151Result("r3"))
	txRollback(restored.tx)
	require.False(t, restored.hydrated)
	require.Equal(t, before, restored.Clone())
	requirePauseLookup(t, restored, index151Key("", 2), "r2")

	nilMaps := newPauseHandoffLedger(4)
	nilMaps.leaseIndex = nil
	nilMaps.attemptIndex = nil
	nilMaps.tx = newTxLog()
	txReset(nilMaps.tx)
	beforeNil := nilMaps.Clone()
	recordPauseHandoff(&nilMaps, index151Key("L1", 1), index151Result("z0"))
	txRollback(nilMaps.tx)
	require.Equal(t, beforeNil, nilMaps.Clone())
	require.Nil(t, nilMaps.leaseIndex)
	require.Nil(t, nilMaps.attemptIndex)
	_, ok := nilMaps.Lookup(index151Key("L1", 0))
	require.False(t, ok)
}
