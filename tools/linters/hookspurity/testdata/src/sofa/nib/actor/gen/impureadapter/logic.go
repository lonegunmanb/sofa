package impureadapter

import (
	"net/http" // want `\[HP002\].*"net/http"`
	"os"       // want `\[HP002\].*"os"`
	"sync"     // want `\[HP001\].*import "sync"`
	"time"
)

var generation int // want `\[HP003\].*"generation"`

var (
	_ = (*Logic).Decide
	_ = generation
	_ = func(l *Logic) map[string]int { return l.cache }
	_ = schedule
	_ = readClock
	_ = load
)

type Logic struct {
	cache map[string]int // want `\[HP005\].*"cache"`
	count int
}

func (l *Logic) Decide() {
	l.count++ // want `\[HP005\].*"count"`
}

func schedule() {
	var mu sync.Mutex
	mu.Lock()
	defer mu.Unlock()
	ch := make(chan int, 1) // want `\[HP001\].*channel type`
	go func() {             // want `\[HP001\].*goroutine`
		ch <- 1 // want `\[HP001\].*channel send`
	}()
	<-ch // want `\[HP001\].*channel receive`
}

func readClock() time.Time {
	return time.Now() // want `\[HP004\].*time\.Now`
}

func load(req *http.Request, path string) (*http.Response, error) {
	if _, err := os.ReadFile(path); err != nil { // #nosec G304 -- this is an analyzer fixture for forbidden OS imports
		return nil, err
	}
	return http.DefaultClient.Do(req) // #nosec G704 -- this is an analyzer fixture for forbidden HTTP imports
}
