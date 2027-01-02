//go:build postgres_e2e

package pgmigrate

import (
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"
)

// NewRunnerWithAdditionalMigrations exposes newRunner to black-box
// postgres_e2e tests so a synthetic future migration can be appended to the
// shipped embedded history without widening the production API surface.
func NewRunnerWithAdditionalMigrations(pool *pgxpool.Pool, schema string, additional []Migration) (*Runner, error) {
	if pool == nil {
		return nil, errors.New("postgres pool is required")
	}
	migrations, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	migrations = append(migrations, additional...)
	return newRunner(&pgxPoolExec{pool: pool}, schema, migrations)
}
