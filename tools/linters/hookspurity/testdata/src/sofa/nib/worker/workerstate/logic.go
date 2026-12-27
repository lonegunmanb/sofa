package workerstate

import "time"

func ReadClock() time.Time {
	return time.Now()
}
