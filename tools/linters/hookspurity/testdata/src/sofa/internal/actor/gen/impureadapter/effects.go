package impureadapter

import (
	"net/http"
	"sync"
	"time"
)

type Effects struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (e *Effects) publish(client *http.Client, req *http.Request) {
	go func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.seen[req.URL.Path] = time.Now()
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
}
