package run

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue212PruneDivergeAdmissionsNeverPrunesExpiredCommittingRecord(t *testing.T) {
	now := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	records := &persistedDivergeAdmissions{Reservations: map[string]divergeAdmissionRecord{
		"expired-reserved": {
			Token: "expired-reserved", Phase: divergeAdmissionPhaseReserved, ExpiresAt: now.Add(-time.Minute),
		},
		"live-reserved": {
			Token: "live-reserved", Phase: divergeAdmissionPhaseReserved, ExpiresAt: now.Add(time.Minute),
		},
		"expired-committing": {
			Token: "expired-committing", Phase: divergeAdmissionPhaseCommitting, ExpiresAt: now.Add(-time.Minute),
		},
		"live-committing": {
			Token: "live-committing", Phase: divergeAdmissionPhaseCommitting, ExpiresAt: now.Add(time.Minute),
		},
	}}

	changed := pruneDivergeAdmissions(records, now)
	require.True(t, changed)
	assert.NotContains(t, records.Reservations, "expired-reserved")
	assert.Contains(t, records.Reservations, "live-reserved")
	assert.Contains(t, records.Reservations, "expired-committing",
		"an expired committing fence must never be pruned by wall clock alone")
	assert.Contains(t, records.Reservations, "live-committing")
}
