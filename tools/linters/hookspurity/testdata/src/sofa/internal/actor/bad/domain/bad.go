package domain

import (
	"context" // want `\[HP002\] forbidden I/O or runtime SDK import "context"`
	"crypto/rand"
	"database/sql" // want `\[HP002\] forbidden I/O or runtime SDK import "database/sql"`
	"errors"
	"fmt"
	"hash/maphash" // want `\[HP002\] forbidden I/O or runtime SDK import "hash/maphash"`
	"log"          // want `\[HP002\] forbidden I/O or runtime SDK import "log"`
	"log/slog"
	mathrand "math/rand"
	randv2 "math/rand/v2"
	"net/http" // want `\[HP002\] forbidden I/O or runtime SDK import "net/http"`
	"net/netip"
	"net/url"
	"os"            // want `\[HP002\] forbidden I/O or runtime SDK import "os"`
	"os/exec"       // want `\[HP002\] forbidden I/O or runtime SDK import "os/exec"`
	"path/filepath" // want `\[HP002\] forbidden I/O or runtime SDK import "path/filepath"`
	"runtime"       // want `\[HP002\] forbidden I/O or runtime SDK import "runtime"`
	"runtime/debug" // want `\[HP002\] forbidden I/O or runtime SDK import "runtime/debug"`
	"sync"          // want `\[HP001\] concurrency primitive \(import "sync"\)`
	"sync/atomic"   // want `\[HP001\] concurrency primitive \(import "sync/atomic"\)`
	"time"
)

var globalCache = map[string]int{}                // want `\[HP003\] package-level mutable variable "globalCache"`
var counter int                                   // want `\[HP003\] package-level mutable variable "counter"`
var ErrFmt = fmt.Errorf("formatted: %w", errBase) // want `\[HP003\] package-level mutable variable "ErrFmt"`
var first, second = 1, 2                          // want `\[HP003\] package-level mutable variable "first"` `\[HP003\] package-level mutable variable "second"`
var ErrNonLiteral = errors.New(errorMessage)      // want `\[HP003\] package-level mutable variable "ErrNonLiteral"`

// Two names and two errors.New values: the single-name/single-value sentinel
// exemption does not apply, so each declared name is an HP003 violation.
var SentinelA, SentinelB = errors.New("a"), errors.New("b") // want `\[HP003\] package-level mutable variable "SentinelA"` `\[HP003\] package-level mutable variable "SentinelB"`

const errorMessage = "bad"

// errBase is a standard sentinel error and therefore exempt from HP003.
var errBase = errors.New("base")

func badConcurrency() {
	go func() {}()       // want `\[HP001\] concurrency primitive \(goroutine \(go statement\)\)`
	ch := make(chan int) // want `\[HP001\] concurrency primitive \(channel type\)`
	ch <- 1              // want `\[HP001\] concurrency primitive \(channel send\)`
	<-ch                 // want `\[HP001\] concurrency primitive \(channel receive\)`
	var wg sync.WaitGroup
	wg.Add(1)
	var n atomic.Int64
	n.Store(1)
}

func badClock(now, other time.Time) bool {
	_ = time.Now()                             // want `\[HP004\] non-deterministic call time\.Now`
	time.Sleep(time.Second)                    // want `\[HP004\] non-deterministic call time\.Sleep`
	_ = time.Since(now)                        // want `\[HP004\] non-deterministic call time\.Since`
	_ = time.Until(now)                        // want `\[HP004\] non-deterministic call time\.Until`
	_ = time.After(0)                          // want `\[HP004\] non-deterministic call time\.After`
	_ = time.Tick(time.Second)                 // want `\[HP004\] non-deterministic call time\.Tick`
	_ = time.NewTimer(time.Second)             // want `\[HP004\] non-deterministic call time\.NewTimer`
	_ = time.NewTicker(time.Second)            // want `\[HP004\] non-deterministic call time\.NewTicker`
	_ = time.AfterFunc(time.Second, func() {}) // want `\[HP004\] non-deterministic call time\.AfterFunc`
	_ = mathrand.Int()                         // want `\[HP004\] non-deterministic call math/rand\.Int`
	_ = randv2.IntN(10)                        // want `\[HP004\] non-deterministic call math/rand/v2\.IntN`
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)        // want `\[HP004\] non-deterministic call crypto/rand\.Read`
	_, _ = rand.Reader.Read(buf) // want `\[HP004\] non-deterministic call crypto/rand\.Reader\.Read`
	_ = now.Add(time.Second)
	_ = now.Sub(other)
	_ = now.Before(other)
	_ = now.Equal(other)
	return other.After(now)
}

func badRandMethod(r *mathrand.Rand) int {
	return r.Int() // want `\[HP004\] non-deterministic call math/rand\.Int`
}

func useImports(ctx context.Context, db *sql.DB, h *http.Client, m *maphash.Hash, u *url.URL, ip netip.Addr, logger *slog.Logger, mu *sync.Mutex, t time.Time) {
	_ = ctx
	_ = db
	_ = h
	_ = m
	_ = u
	_ = ip
	_ = logger
	_ = mu
	_ = t
	_ = os.Getenv("SOFA")
	_, _ = exec.Command("true").Output()
	_ = filepath.Join("a", "b")
	_ = runtime.GOOS
	_ = debug.SetGCPercent
	log.Println("bad")
}
