package spec

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQCHCLConvergenceConfigDecodingAndValidation(t *testing.T) {
	t.Parallel()

	t.Run("valid freeze_after_round and blocker_quotas", func(t *testing.T) {
		w, err := decodeQCWorker(t, `
    criteria           = { quality = "must pass" }
    max_qc_rounds      = 4
    freeze_after_round = 2
    blocker_quotas     = [0, 2, 1]
`, nil)
		require.NoError(t, err)
		require.NotNil(t, w.planned.QC)
		assert.Equal(t, 4, w.planned.QC.MaxQCRounds)
		assert.Equal(t, 2, w.planned.QC.FreezeAfterRound)
		assert.Equal(t, []int{0, 2, 1}, w.planned.QC.BlockerQuotas)

		cloned := w.planned.QC.Clone()
		cloned.BlockerQuotas[1] = 99
		assert.Equal(t, []int{0, 2, 1}, w.planned.QC.BlockerQuotas, "Clone must deep-copy BlockerQuotas")

		raw, err := json.Marshal(w.planned.QC)
		require.NoError(t, err)
		var decoded QCConfig
		require.NoError(t, json.Unmarshal(raw, &decoded))
		assert.Equal(t, 2, decoded.FreezeAfterRound)
		assert.Equal(t, []int{0, 2, 1}, decoded.BlockerQuotas)
	})

	t.Run("rejects non-positive freeze_after_round", func(t *testing.T) {
		_, err := decodeQCWorker(t, `
    criteria           = { quality = "must pass" }
    freeze_after_round = 0
`, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "freeze_after_round must be positive")
	})

	t.Run("rejects negative blocker_quotas entry", func(t *testing.T) {
		_, err := decodeQCWorker(t, `
    criteria       = { quality = "must pass" }
    blocker_quotas = [0, -1]
`, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "blocker_quotas entries must be non-negative")
	})
}
