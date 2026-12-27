package admission

import "time"

func Decide() time.Time {
	return time.Now() // want `\[HP004\].*time\.Now`
}
