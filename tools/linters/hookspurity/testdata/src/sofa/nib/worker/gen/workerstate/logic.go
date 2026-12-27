package workerstate

import "time"

func ReadClock() time.Time {
	return time.Now() // want `\[HP004\].*time\.Now`
}
