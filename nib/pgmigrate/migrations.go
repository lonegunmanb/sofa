package pgmigrate

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

var migrationNamePattern = regexp.MustCompile(`^([0-9]+)_(.+)\.sql$`)

// Migration describes one versioned SQL migration script.
type Migration struct {
	Version        int
	Name           string
	SQL            string
	ChecksumSHA256 string
}

func loadMigrations() ([]Migration, error) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	migrations := make([]Migration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		migration, err := loadMigrationFile(entry.Name())
		if err != nil {
			return nil, err
		}
		migrations = append(migrations, migration)
	}
	sort.Slice(migrations, func(i, j int) bool {
		return migrations[i].Version < migrations[j].Version
	})
	if err := validateMigrations(migrations); err != nil {
		return nil, err
	}
	return migrations, nil
}

func loadMigrationFile(name string) (Migration, error) {
	matches := migrationNamePattern.FindStringSubmatch(name)
	if matches == nil {
		return Migration{}, fmt.Errorf("invalid migration filename %q", name)
	}
	version, err := strconv.Atoi(matches[1])
	if err != nil || version <= 0 {
		return Migration{}, fmt.Errorf("invalid migration version in %q", name)
	}
	raw, err := migrationFiles.ReadFile("migrations/" + name)
	if err != nil {
		return Migration{}, fmt.Errorf("read embedded migration %q: %w", name, err)
	}
	normalized := normalizeMigrationSQL(string(raw))
	return Migration{
		Version:        version,
		Name:           matches[2],
		SQL:            normalized,
		ChecksumSHA256: checksumMigrationSQL(normalized),
	}, nil
}

func normalizeMigrationSQL(sql string) string {
	sql = strings.TrimPrefix(sql, "\uFEFF")
	return strings.ReplaceAll(sql, "\r\n", "\n")
}

func checksumMigrationSQL(sql string) string {
	sum := sha256.Sum256([]byte(normalizeMigrationSQL(sql)))
	return hex.EncodeToString(sum[:])
}

func validateMigrations(migrations []Migration) error {
	if len(migrations) == 0 {
		return fmt.Errorf("no postgres migrations found")
	}
	for i, migration := range migrations {
		want := i + 1
		if migration.Version != want {
			return fmt.Errorf("migration versions must be strictly consecutive from 1: got version %d at position %d, want %d", migration.Version, i, want)
		}
	}
	return nil
}
