// Package domain is a pure actor domain package: it owns persisted value state
// and a read-only service, and must stay free of concurrency, external I/O,
// ambient time/randomness and mutable service state.
package domain

import (
	"errors"
	"io"
	"log/slog"
	"time"
)

// Marker lets the fixture exercise a package-level interface assertion that
// must not be treated as mutable global state.
type Marker interface {
	isDomainState()
}

// DomainState is the persisted value state: maps, slices and pointers are
// legitimate here because the whole struct is stored in the actor envelope.
type DomainState struct {
	Items map[string]int
	Queue []string
	Flag  *bool
}

func (s DomainState) isDomainState() {}

// Clone deep-copies the state without mutating the receiver.
func (s DomainState) Clone() DomainState {
	out := DomainState{
		Items: make(map[string]int, len(s.Items)),
		Queue: append([]string(nil), s.Queue...),
	}
	for k, v := range s.Items {
		out.Items[k] = v
	}
	if s.Flag != nil {
		flag := *s.Flag
		out.Flag = &flag
	}
	return out
}

var _ Marker = DomainState{}

// ErrUnknown is a standard sentinel error and therefore exempt.
var ErrUnknown = errors.New("unknown state")

// Config is a pure read-only scalar configuration struct.
type Config struct {
	Name  string
	Limit int
	Delay time.Duration
}

// Handler exposes the pure evaluation surface of Logic.
type Handler interface {
	Eval(now time.Time, st DomainState) DomainState
}

// Logic is a domain service: read-only scalars plus a structured logger.
type Logic struct {
	cfg    Config
	logger *slog.Logger
}

func NewLogic(cfg Config, logger *slog.Logger) *Logic {
	return &Logic{cfg: cfg, logger: logger}
}

func (l *Logic) Eval(now time.Time, st DomainState) DomainState {
	next := st.Clone()
	if now.Before(now.Add(l.cfg.Delay)) {
		l.logger.Debug("evaluating", "name", l.cfg.Name)
	}
	if l.cfg.Limit > 0 {
		next.Items[l.cfg.Name] = l.cfg.Limit
	}
	return next
}

// IsFresh compares two caller-supplied timestamps with the deterministic
// time.Time value methods, which stay pure: only the time package-level
// factories read the physical clock.
func (l *Logic) IsFresh(a, b time.Time) bool {
	if !b.After(a) {
		return false
	}
	if b.Equal(a) || b.Before(a) || b.Sub(a) < l.cfg.Delay {
		return false
	}
	return a.Add(l.cfg.Delay).Before(b)
}

// Drain copies from any caller-supplied io.Reader; io.Reader.Read is unrelated
// to crypto/rand.Reader and must stay allowed.
func (l *Logic) Drain(r io.Reader, buf []byte) (int, error) {
	return r.Read(buf)
}

var _ Handler = (*Logic)(nil)
