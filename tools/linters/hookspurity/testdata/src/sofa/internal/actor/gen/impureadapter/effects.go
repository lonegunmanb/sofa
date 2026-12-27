package impureadapter

import (
	"net/http"
	"sync"
	"time"
)

var _ = (*Effects).publish

type Effects struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (e *Effects) publish(client *http.Client, req *http.Request) {
	go func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.seen[req.URL.Path] = time.Now()
		if resp, err := client.Do(req); err == nil { // #nosec G704 -- this is an analyzer fixture for forbidden HTTP imports
			_ = resp.Body.Close()
		}
	}()
}
