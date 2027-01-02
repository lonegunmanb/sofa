package pgstore

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestValidateDSN(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		dsn  string
		ok   bool
	}{
		{name: "url", dsn: "postgres://u:p@127.0.0.1:5432/db?sslmode=disable", ok: true},
		{name: "postgresql url", dsn: "postgresql://u:p@127.0.0.1:5432/db", ok: true},
		{name: "kv", dsn: "host=127.0.0.1 port=5432 user=u password=topsecret dbname=db sslmode=disable", ok: true},
		{name: "empty", dsn: "", ok: false},
		{name: "whitespace", dsn: "  \t\n ", ok: false},
		{name: "invalid port", dsn: "postgres://u:topsecret@127.0.0.1:notaport/db", ok: false},
		{name: "invalid escape", dsn: "postgres://u:topsecret@host/db?sslmode=require%zz", ok: false},
		{name: "kv missing equals", dsn: "host localhost password=topsecret", ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateDSN(tc.dsn)
			if tc.ok {
				if err != nil {
					t.Fatalf("ValidateDSN(%q) error = %v", tc.dsn, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateDSN(%q) = nil, want error", tc.dsn)
			}
			if strings.Contains(err.Error(), "topsecret") {
				t.Fatalf("ValidateDSN error leaked password: %q", err.Error())
			}
		})
	}
}

func TestRedactDSN(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		input   string
		want    string
		secrets []string
	}{
		{
			name:    "url userinfo",
			input:   "postgres://u:topsecret@h/db",
			want:    "postgres://u:REDACTED@h/db",
			secrets: []string{"topsecret"},
		},
		{
			name:    "postgresql userinfo",
			input:   "postgresql://user:s3cr3t@db.example:5432/app?sslmode=require",
			want:    "postgresql://user:REDACTED@db.example:5432/app?sslmode=require",
			secrets: []string{"s3cr3t"},
		},
		{
			name:    "query password",
			input:   "postgres://u@h/db?password=topsecret&sslmode=disable",
			want:    "postgres://u@h/db?password=REDACTED&sslmode=disable",
			secrets: []string{"topsecret"},
		},
		{
			name:    "query password case insensitive",
			input:   "postgres://u@h/db?PASSWORD=topsecret&Password=othersecret&sslmode=require",
			want:    "postgres://u@h/db?PASSWORD=REDACTED&Password=REDACTED&sslmode=require",
			secrets: []string{"topsecret", "othersecret"},
		},
		{
			name:    "userinfo and query",
			input:   "postgres://u:topsecret@h/db?password=querysecret",
			want:    "postgres://u:REDACTED@h/db?password=REDACTED",
			secrets: []string{"topsecret", "querysecret"},
		},
		{
			name:    "empty password",
			input:   "postgres://u:@h/db",
			want:    "postgres://u:REDACTED@h/db",
			secrets: []string{"u:@"},
		},
		{
			name:    "percent encoded password",
			input:   "postgres://u:top%40secret@h/db",
			want:    "postgres://u:REDACTED@h/db",
			secrets: []string{"top%40secret", "top@secret"},
		},
		{
			name:    "kv quoted password with space and quote",
			input:   `host=localhost user=u password='a b\'c' dbname=db`,
			want:    `host=localhost user=u password='REDACTED' dbname=db`,
			secrets: []string{`a b'c`, `a b\'c`},
		},
		{
			name:    "kv unquoted password",
			input:   "host=h password=topsecret dbname=d",
			want:    "host=h password=REDACTED dbname=d",
			secrets: []string{"topsecret"},
		},
		{
			name:    "kv empty quoted password",
			input:   "host=h password='' dbname=d",
			want:    "host=h password='REDACTED' dbname=d",
			secrets: nil,
		},
		{
			name:    "kv unquoted value consumes next token",
			input:   "host=h password= dbname=d",
			want:    "host=h password= REDACTED",
			secrets: []string{"dbname=d"},
		},
		{
			name:    "kv unquoted escaped space",
			input:   `host=h password=a\ b dbname=d`,
			want:    "host=h password=REDACTED dbname=d",
			secrets: []string{`a\ b`, "a b"},
		},
		{
			name:    "kv spaces around equals",
			input:   "host=h password = topsecret dbname=d",
			want:    "host=h password = REDACTED dbname=d",
			secrets: []string{"topsecret"},
		},
		{
			name:    "kv escaped backslash",
			input:   `host=h password='a\\b' dbname=d`,
			want:    `host=h password='REDACTED' dbname=d`,
			secrets: []string{`a\b`, `a\\b`},
		},
		{
			name:    "kv no password",
			input:   "host=h user=u dbname=d",
			want:    "host=h user=u dbname=d",
			secrets: nil,
		},
		{
			name:    "malformed url hash in password",
			input:   "postgres://u:topsecret#part@host/db",
			want:    "postgres://REDACTED@host/db",
			secrets: []string{"topsecret#part", "#part"},
		},
		{
			name:    "malformed url percent escape",
			input:   "postgres://u:top%zzsecret@host/db?password=querysecret%zz",
			want:    "postgres://REDACTED@host/db?password=REDACTED",
			secrets: []string{"top%zzsecret", "querysecret"},
		},
		{
			name:    "malformed url percent escape before query password key",
			input:   "postgres://u:topsecret@host/db?%zzpassword=querysecret",
			want:    invalidDSNMask,
			secrets: []string{"topsecret", "querysecret"},
		},
		{
			name:    "unterminated quoted query password",
			input:   "postgres://u@host/db?sslmode=require;password='querysecret",
			want:    invalidDSNMask,
			secrets: []string{"querysecret"},
		},
		{
			name:    "malformed url without secret",
			input:   "postgres://host/db?sslmode=require%zz",
			want:    invalidDSNMask,
			secrets: []string{"require%zz"},
		},
		{
			name:    "malformed kv unterminated quote",
			input:   "host=h password='unterminated topsecret",
			want:    invalidDSNMask,
			secrets: []string{"unterminated", "topsecret"},
		},
		{
			name:    "arbitrary malformed string",
			input:   "not a dsn containing topsecret",
			want:    invalidDSNMask,
			secrets: []string{"topsecret"},
		},
		{
			name:    "malformed kv trailing escape",
			input:   `host=h password=topsecret\`,
			want:    "host=h password=REDACTED",
			secrets: []string{"topsecret"},
		},
		{
			name:    "semicolon query separator",
			input:   "postgres://u@h/db?sslmode=require;password=topsecret",
			want:    "postgres://u@h/db?sslmode=require;password=REDACTED",
			secrets: []string{"topsecret"},
		},
		{
			name:  "empty",
			input: "",
			want:  "",
		},
		{
			name:  "whitespace",
			input: "   ",
			want:  "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := RedactDSN(tc.input)
			if got != tc.want {
				t.Fatalf("RedactDSN(%q) = %q, want %q", tc.input, got, tc.want)
			}
			for _, secret := range tc.secrets {
				if strings.Contains(got, secret) {
					t.Fatalf("RedactDSN(%q) leaked %q in %q", tc.input, secret, got)
				}
			}
		})
	}
}

func TestRedactedError(t *testing.T) {
	t.Parallel()
	dsn := "postgres://u:topsecret@h/db?password=querysecret"
	err := redactedError(fmt.Errorf("dial failed for %s with topsecret and querysecret", dsn), dsn)
	if err == nil {
		t.Fatal("redactedError returned nil")
	}
	for _, secret := range []string{"topsecret", "querysecret"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("redactedError leaked %q in %q", secret, err.Error())
		}
	}
	if redactedError(nil, dsn) != nil {
		t.Fatal("redactedError(nil) must be nil")
	}
	other := redactedError(
		fmt.Errorf("embed url postgres://other:othersecret@host/db and password=inline"),
		"",
	)
	for _, secret := range []string{"othersecret", "inline"} {
		if strings.Contains(other.Error(), secret) {
			t.Fatalf("redactedError leaked %q in %q", secret, other.Error())
		}
	}
}

func TestValidateSchemaName(t *testing.T) {
	t.Parallel()
	valid := []string{"public", "_private", "nib_123", strings.Repeat("a", 63)}
	for _, name := range valid {
		if err := ValidateSchemaName(name); err != nil {
			t.Errorf("ValidateSchemaName(%q) error = %v", name, err)
		}
	}
	invalid := []string{"", "Public", "1abc", "a-b", "a.b", "a;drop", strings.Repeat("a", 64), "a b", `a"b`}
	for _, name := range invalid {
		if err := ValidateSchemaName(name); err == nil {
			t.Errorf("ValidateSchemaName(%q) = nil, want error", name)
		}
	}
}

func TestQualifyTable(t *testing.T) {
	t.Parallel()
	got, err := QualifyTable("public", "nib_decisions")
	if err != nil {
		t.Fatalf("QualifyTable error = %v", err)
	}
	if got != `"public"."nib_decisions"` {
		t.Fatalf("QualifyTable = %q", got)
	}
	if _, err := QualifyTable(`public"; DROP TABLE x; --`, "nib_decisions"); err == nil {
		t.Fatal("QualifyTable accepted injected schema")
	}
	if _, err := QualifyTable("public", "nib-decisions"); err == nil {
		t.Fatal("QualifyTable accepted invalid table")
	}
}

func TestConfigWithDefaults(t *testing.T) {
	t.Parallel()
	got := (Config{}).withDefaults()
	if got.Schema != "public" || got.MaxConns != 16 || got.MinConns != 1 || got.ConnectTimeout != 10*time.Second {
		t.Fatalf("withDefaults = %+v", got)
	}
	explicit := Config{DSN: "postgres://u@h/db", Schema: "nib_app", MaxConns: 4, MinConns: 2, ConnectTimeout: 3 * time.Second}
	if got := explicit.withDefaults(); got != explicit {
		t.Fatalf("withDefaults changed explicit config: %+v", got)
	}
}

func TestBuildPoolConfigLocksSearchPath(t *testing.T) {
	t.Parallel()
	poolCfg, err := buildPoolConfig(Config{
		DSN:            "postgres://u:topsecret@127.0.0.1:5432/db?sslmode=disable",
		Schema:         "nib_app",
		MaxConns:       4,
		MinConns:       2,
		ConnectTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("buildPoolConfig error = %v", err)
	}
	if got := poolCfg.ConnConfig.RuntimeParams["search_path"]; got != `"nib_app"` {
		t.Fatalf("search_path = %q, want %q", got, `"nib_app"`)
	}
	if strings.Contains(poolCfg.ConnConfig.RuntimeParams["search_path"], "public") {
		t.Fatalf("search_path must not append public fallback: %q", poolCfg.ConnConfig.RuntimeParams["search_path"])
	}
	if poolCfg.MaxConns != 4 || poolCfg.MinConns != 2 || poolCfg.ConnConfig.ConnectTimeout != 2*time.Second {
		t.Fatalf("pool config mismatch: max=%d min=%d timeout=%s", poolCfg.MaxConns, poolCfg.MinConns, poolCfg.ConnConfig.ConnectTimeout)
	}
}

func TestOpenPoolRejectsInvalidConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{name: "empty dsn", cfg: Config{}},
		{name: "invalid dsn", cfg: Config{DSN: "postgres://u:topsecret@127.0.0.1:notaport/db"}},
		{name: "invalid schema", cfg: Config{DSN: "postgres://u:topsecret@127.0.0.1:5432/db", Schema: "Bad-Schema"}},
		{name: "min greater than max", cfg: Config{DSN: "postgres://u:topsecret@127.0.0.1:5432/db", MinConns: 20, MaxConns: 10}},
		{name: "negative timeout", cfg: Config{DSN: "postgres://u:topsecret@127.0.0.1:5432/db", ConnectTimeout: -time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool, err := OpenPool(ctx, tc.cfg)
			if pool != nil {
				pool.Close()
			}
			if err == nil {
				t.Fatal("OpenPool = nil error, want error")
			}
			if strings.Contains(err.Error(), "topsecret") {
				t.Fatalf("OpenPool error leaked password: %q", err.Error())
			}
		})
	}
}

func TestOpenPoolPingErrorIsRedacted(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool, err := OpenPool(ctx, Config{
		DSN:            "postgres://u:topsecret@127.0.0.1:1/db?sslmode=disable",
		Schema:         "public",
		ConnectTimeout: 300 * time.Millisecond,
	})
	if pool != nil {
		pool.Close()
	}
	if err == nil {
		t.Fatal("OpenPool = nil error for unreachable database")
	}
	if strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("OpenPool error leaked password: %q", err.Error())
	}
}
