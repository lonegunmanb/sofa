package other

import (
	"sync"
	"time"
)

// mu is allowed here: this package is not an actor domain package.
var mu sync.Mutex

func Now() time.Time {
	mu.Lock()
	defer mu.Unlock()
	return time.Now()
}
