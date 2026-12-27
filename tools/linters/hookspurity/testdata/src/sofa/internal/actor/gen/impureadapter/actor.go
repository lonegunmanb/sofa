package impureadapter

import (
	"os"
	"sync"
	"time"
)

var actorStarts int

var _ = (*Actor).start
var _ = actorStarts

type Actor struct {
	mu      sync.Mutex
	started time.Time
}

func (a *Actor) start(path string) <-chan error {
	done := make(chan error, 1)
	go func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		actorStarts++
		a.started = time.Now()
		_, err := os.Stat(path)
		done <- err
	}()
	return done
}
