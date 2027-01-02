// Package pgstore provides pure-Go PostgreSQL connection pool configuration,
// DSN validation and redaction, schema identifier validation, and pool
// lifecycle helpers.
package pgstore

import (
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	defaultSchema         = "public"
	defaultMaxConns       = int32(16)
	defaultMinConns       = int32(1)
	defaultConnectTimeout = 10 * time.Second
)

var identifierPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// Config holds PostgreSQL pool settings.
type Config struct {
	DSN            string
	Schema         string
	MaxConns       int32
	MinConns       int32
	ConnectTimeout time.Duration
}

func (c Config) withDefaults() Config {
	if c.Schema == "" {
		c.Schema = defaultSchema
	}
	if c.MaxConns == 0 {
		c.MaxConns = defaultMaxConns
	}
	if c.MinConns == 0 {
		c.MinConns = defaultMinConns
	}
	if c.ConnectTimeout == 0 {
		c.ConnectTimeout = defaultConnectTimeout
	}
	return c
}

// ValidateSchemaName validates a PostgreSQL schema identifier against the
// strict lowercase whitelist ^[a-z_][a-z0-9_]{0,62}$.
func ValidateSchemaName(name string) error {
	if !identifierPattern.MatchString(name) {
		return fmt.Errorf("invalid postgres schema name %q: must match ^[a-z_][a-z0-9_]{0,62}$", name)
	}
	return nil
}

// QualifyTable validates schema and table identifiers and returns a safely
// quoted, schema-qualified table name.
func QualifyTable(schema, table string) (string, error) {
	if err := ValidateSchemaName(schema); err != nil {
		return "", err
	}
	if !identifierPattern.MatchString(table) {
		return "", fmt.Errorf("invalid postgres table name %q: must match ^[a-z_][a-z0-9_]{0,62}$", table)
	}
	return pgx.Identifier{schema, table}.Sanitize(), nil
}
