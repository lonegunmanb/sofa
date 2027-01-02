package pgmigrate

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"time"
)

// AdvisoryLockKey derives a deterministic 64-bit FNV-1a advisory lock key from
// the target PostgreSQL schema name.
func AdvisoryLockKey(schema string) int64 {
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(schema))
	return int64(hasher.Sum64()) //nolint:gosec // G115: advisory lock keys reinterpret the full 64-bit FNV-1a bit pattern as a signed bigint.
}

func setLockTimeout(ctx context.Context, conn migrationConn, timeout time.Duration) error {
	milliseconds := timeout.Milliseconds()
	if milliseconds <= 0 {
		milliseconds = 1
	}
	if _, err := conn.Exec(ctx, "SELECT set_config('lock_timeout', $1, false)", strconv.FormatInt(milliseconds, 10)); err != nil {
		return fmt.Errorf("set postgres lock_timeout: %w", err)
	}
	return nil
}

func acquireAdvisoryLock(ctx context.Context, conn migrationConn, key int64) error {
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
		return fmt.Errorf("acquire postgres advisory lock: %w", err)
	}
	return nil
}

func releaseMigrationConn(ctx context.Context, conn migrationConn, key int64, locked, timeoutSet bool) error {
	if !locked && !timeoutSet {
		conn.Release()
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseTimeout)
	defer cancel()
	if locked {
		if err := unlockAdvisoryLock(cleanupCtx, conn, key); err != nil {
			closeErr := conn.Close(cleanupCtx)
			conn.Release()
			return errors.Join(err, closeErr)
		}
	}
	if timeoutSet {
		if _, err := conn.Exec(cleanupCtx, "RESET lock_timeout"); err != nil {
			closeErr := conn.Close(cleanupCtx)
			conn.Release()
			return errors.Join(fmt.Errorf("reset postgres lock_timeout: %w", err), closeErr)
		}
	}
	conn.Release()
	return nil
}

func unlockAdvisoryLock(ctx context.Context, conn migrationConn, key int64) error {
	values, err := conn.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", key)
	if err != nil {
		return fmt.Errorf("release postgres advisory lock: %w", err)
	}
	if len(values) == 0 {
		return errors.New("release postgres advisory lock: no result")
	}
	unlocked, ok := values[0].(bool)
	if !ok || !unlocked {
		return errors.New("release postgres advisory lock: lock was not held")
	}
	return nil
}
