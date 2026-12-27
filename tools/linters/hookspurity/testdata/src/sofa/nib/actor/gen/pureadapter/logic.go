package pureadapter

import "time"

const defaultBatchSize = 4

type Logic struct {
	maxBatch int
}

func (l *Logic) BatchSize(now, deadline time.Time, queued int) int {
	if !now.Before(deadline) {
		return 0
	}
	limit := l.maxBatch
	if limit == 0 {
		limit = defaultBatchSize
	}
	return min(limit, queued)
}
