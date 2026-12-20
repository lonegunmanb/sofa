package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPedanticCircuitStateFromSnapshot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		snapshot   string
		wantStreak int
		wantBroken bool
		wantErr    bool
	}{
		{name: "empty snapshot yields zero state", snapshot: "", wantStreak: 0, wantBroken: false},
		{name: "whitespace snapshot yields zero state", snapshot: "  \n\t ", wantStreak: 0, wantBroken: false},
		{name: "missing fields yield zero state", snapshot: `{"criteria":{"quality":"must pass"}}`, wantStreak: 0, wantBroken: false},
		{name: "streak without trip", snapshot: `{"consecutive_pedantic_rounds":1}`, wantStreak: 1, wantBroken: false},
		{name: "tripped breaker", snapshot: `{"consecutive_pedantic_rounds":2,"qc_circuit_broken":true}`, wantStreak: 2, wantBroken: true},
		{name: "malformed json", snapshot: `{"consecutive_pedantic_rounds":`, wantErr: true},
		{name: "negative streak rejected", snapshot: `{"consecutive_pedantic_rounds":-1}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			streak, broken, err := PedanticCircuitStateFromSnapshot([]byte(tc.snapshot))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantStreak, streak)
			assert.Equal(t, tc.wantBroken, broken)
		})
	}
}
