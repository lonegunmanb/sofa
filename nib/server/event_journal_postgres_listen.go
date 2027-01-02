package server

import (
	"context"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	eventJournalNotifyChannelPrefix  = "nib_ej_"
	defaultEventJournalListenInitial = 250 * time.Millisecond
	defaultEventJournalListenMax     = 30 * time.Second
	eventJournalListenerCloseTimeout = 2 * time.Second
)

var (
	defaultEventJournalListenInitialBackoff = defaultEventJournalListenInitial
	defaultEventJournalListenMaxBackoff     = defaultEventJournalListenMax
)

// eventJournalListenerConn is the dedicated LISTEN connection seam. *pgx.Conn
// satisfies it in production; unit tests inject deterministic fakes.
type eventJournalListenerConn interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	WaitForNotification(ctx context.Context) (*pgconn.Notification, error)
	Close(ctx context.Context) error
}

// eventJournalNotifyChannel returns a fixed 23-byte PostgreSQL NOTIFY channel
// name derived from schema, safely below the 63-byte identifier truncation
// limit.
func eventJournalNotifyChannel(schema string) string {
	return fmt.Sprintf("%s%016x", eventJournalNotifyChannelPrefix, fnv64a(schema))
}

func fnv64a(value string) uint64 {
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(value))
	return hasher.Sum64()
}

func (s *PostgresEventJournalStore) startListener() {
	if s == nil || s.dialListener == nil {
		return
	}
	s.listenerMu.Lock()
	defer s.listenerMu.Unlock()
	if s.listenerStarted || s.closed.Load() {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.listenerCancel = cancel
	s.listenerDone = done
	s.listenerStarted = true
	go func() {
		defer close(done)
		s.listenLoop(ctx)
	}()
}

func (s *PostgresEventJournalStore) closeListener() {
	s.listenerMu.Lock()
	cancel := s.listenerCancel
	done := s.listenerDone
	s.listenerCancel = nil
	s.listenerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (s *PostgresEventJournalStore) listenLoop(ctx context.Context) {
	initial, maximum := s.listenBackoffs()
	backoff := initial
	hadConnection := false
	for ctx.Err() == nil {
		conn, err := s.dialListener(ctx)
		if err != nil {
			if !sleepEventJournalListener(ctx, backoff) {
				return
			}
			backoff = nextEventJournalBackoff(backoff, maximum)
			continue
		}
		if _, err := conn.Exec(ctx, "LISTEN "+s.channel); err != nil {
			s.closeListenerConn(ctx, conn)
			if !sleepEventJournalListener(ctx, backoff) {
				return
			}
			backoff = nextEventJournalBackoff(backoff, maximum)
			continue
		}
		backoff = initial
		if hadConnection {
			s.subs.notify()
		}
		hadConnection = true
		s.waitEventJournalNotifications(ctx, conn)
		s.closeListenerConn(ctx, conn)
		if ctx.Err() != nil {
			return
		}
		if !sleepEventJournalListener(ctx, backoff) {
			return
		}
		backoff = nextEventJournalBackoff(backoff, maximum)
	}
}

func (s *PostgresEventJournalStore) waitEventJournalNotifications(ctx context.Context, conn eventJournalListenerConn) {
	for {
		notification, err := conn.WaitForNotification(ctx)
		if err != nil {
			return
		}
		if notification != nil && notification.Channel == s.channel {
			s.subs.notify()
		}
	}
}

func (s *PostgresEventJournalStore) closeListenerConn(ctx context.Context, conn eventJournalListenerConn) {
	if conn == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventJournalListenerCloseTimeout)
	defer cancel()
	_ = conn.Close(closeCtx)
}

func (s *PostgresEventJournalStore) listenBackoffs() (time.Duration, time.Duration) {
	initial := s.listenInitialBackoff
	if initial <= 0 {
		initial = defaultEventJournalListenInitialBackoff
	}
	maximum := s.listenMaxBackoff
	if maximum <= 0 {
		maximum = defaultEventJournalListenMaxBackoff
	}
	if maximum < initial {
		maximum = initial
	}
	return initial, maximum
}

func nextEventJournalBackoff(current, maximum time.Duration) time.Duration {
	if current <= 0 {
		return maximum
	}
	if current >= maximum/2 {
		return maximum
	}
	return current * 2
}

func sleepEventJournalListener(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
