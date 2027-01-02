package pgstore

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OpenPool validates cfg, opens a pgxpool with search_path locked to cfg.Schema,
// and verifies connectivity with a Ping. Any error is redacted so DSN passwords
// never appear in diagnostics.
func OpenPool(ctx context.Context, cfg Config) (*pgxpool.Pool, error) {
	poolCfg, err := buildPoolConfig(cfg)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, redactedError(fmt.Errorf("create postgres pool (%s): %w", RedactDSN(cfg.DSN), err), cfg.DSN)
	}
	pingCtx, cancel := context.WithTimeout(ctx, poolCfg.ConnConfig.ConnectTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, redactedError(fmt.Errorf("ping postgres (%s): %w", RedactDSN(cfg.DSN), err), cfg.DSN)
	}
	return pool, nil
}

func buildPoolConfig(cfg Config) (*pgxpool.Config, error) {
	cfg = cfg.withDefaults()
	if err := ValidateDSN(cfg.DSN); err != nil {
		return nil, err
	}
	if err := ValidateSchemaName(cfg.Schema); err != nil {
		return nil, err
	}
	if cfg.MaxConns < 0 || cfg.MinConns < 0 || cfg.MinConns > cfg.MaxConns {
		return nil, fmt.Errorf("invalid postgres pool size: min=%d max=%d", cfg.MinConns, cfg.MaxConns)
	}
	if cfg.ConnectTimeout < 0 {
		return nil, fmt.Errorf("invalid postgres connect timeout: %s", cfg.ConnectTimeout)
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, redactedError(fmt.Errorf("parse postgres dsn (%s): %w", RedactDSN(cfg.DSN), err), cfg.DSN)
	}
	poolCfg.MaxConns = cfg.MaxConns
	poolCfg.MinConns = cfg.MinConns
	poolCfg.ConnConfig.ConnectTimeout = cfg.ConnectTimeout
	if poolCfg.ConnConfig.RuntimeParams == nil {
		poolCfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	poolCfg.ConnConfig.RuntimeParams["search_path"] = pgx.Identifier{cfg.Schema}.Sanitize()
	return poolCfg, nil
}
