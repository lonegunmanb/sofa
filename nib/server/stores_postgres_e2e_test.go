//go:build postgres_e2e

package server_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
	"github.com/lonegunmanb/sofa/nib/server"
)

const (
	serverE2EDSNEnv           = "NIB_TEST_POSTGRES_DSN"
	serverE2ERequireEnv       = "NIB_REQUIRE_POSTGRES_E2E"
	serverE2ESchemaPrefix     = "nib_e2e_"
	serverE2ECleanupTimeout   = 15 * time.Second
	serverE2EConnectTimeout   = 10 * time.Second
	serverE2EMigrationTarget  = 1
	serverE2EMigrationAction  = pgmigrate.ActionInitialized
	serverE2EWakeupTimeout    = 5 * time.Second
	serverE2EListenerDeadline = 10 * time.Second
	serverE2EPoolDSNHelperEnv = "NIB_SERVER_E2E_POOL_DSN_HELPER"
	serverE2EMalformedURIDSN  = "postgres://postgres:qc-round2-synth-secret@127.0.0.1:notaport/test?sslmode=disable"

	serverE2EMalformedDSN = "host=127.0.0.1 user=postgres dbname=test password='firstword nib-fixture-test-secret"
)

type serverE2EEnv struct {
	dsn    string
	schema string
	admin  *pgx.Conn
	pool   *pgxpool.Pool
}

func requireServerPostgresDSN(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(serverE2EDSNEnv))
	if dsn == "" {
		if os.Getenv(serverE2ERequireEnv) == "1" {
			t.Fatalf("%s is required when %s=1", serverE2EDSNEnv, serverE2ERequireEnv)
		}
		t.Skipf("%s is not set; skipping PostgreSQL server store Tier 2 E2E", serverE2EDSNEnv)
	}
	return dsn
}

func uniqueServerE2ESchema(t *testing.T) string {
	t.Helper()
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate random schema suffix: %v", err)
	}
	schema := serverE2ESchemaPrefix + hex.EncodeToString(raw[:])
	if err := pgstore.ValidateSchemaName(schema); err != nil {
		t.Fatalf("generated invalid schema %q: %v", schema, err)
	}
	return schema
}

func newServerE2EEnv(t *testing.T, maxConns int32) *serverE2EEnv {
	t.Helper()
	dsn := requireServerPostgresDSN(t)
	schema := uniqueServerE2ESchema(t)
	env, err := startServerE2EEnv(t, dsn, schema, maxConns)
	if err != nil {
		t.Fatalf("%v", err)
	}
	runner, err := pgmigrate.NewRunner(env.pool, env.schema)
	if err != nil {
		t.Fatalf("create migration runner: %v", err)
	}
	result, err := runner.Migrate(t.Context(), pgmigrate.MigrateOptions{CreateSchema: true})
	if err != nil {
		t.Fatalf("migrate schema %s: %v", env.schema, err)
	}
	if result.Action != serverE2EMigrationAction || result.CurrentVersion != serverE2EMigrationTarget || result.TargetVersion != serverE2EMigrationTarget {
		t.Fatalf("unexpected initial migration result: %+v", result)
	}
	return env
}

func startServerE2EEnv(t *testing.T, dsn, schema string, maxConns int32) (*serverE2EEnv, error) {
	t.Helper()
	ctx := t.Context()
	pool, err := pgstore.OpenPool(ctx, pgstore.Config{
		DSN:            dsn,
		Schema:         schema,
		MaxConns:       maxConns,
		MinConns:       1,
		ConnectTimeout: serverE2EConnectTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("open postgres pool for schema %s: %s", schema, redactServerDSNError(err, dsn))
	}
	adminCfg := pool.Config().ConnConfig.Copy()
	adminCfg.RuntimeParams = maps.Clone(adminCfg.RuntimeParams)
	delete(adminCfg.RuntimeParams, "search_path")
	admin, err := pgx.ConnectConfig(ctx, adminCfg)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect admin postgres for schema %s: %s", schema, redactServerDSNError(err, dsn, adminCfg.Password))
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), serverE2ECleanupTimeout)
		defer cancel()
		if _, dropErr := admin.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); dropErr != nil {
			t.Errorf("drop temporary schema %s: %v", schema, dropErr)
		}
		if closeErr := admin.Close(cleanupCtx); closeErr != nil {
			t.Errorf("close admin postgres connection for schema %s: %v", schema, closeErr)
		}
	})
	t.Cleanup(pool.Close)
	return &serverE2EEnv{dsn: dsn, schema: schema, admin: admin, pool: pool}, nil
}

func redactServerDSNError(err error, dsn string, extraSecrets ...string) string {
	msg := err.Error()
	if dsn != "" {
		msg = strings.ReplaceAll(msg, dsn, pgstore.RedactDSN(dsn))
		for _, secret := range fixtureServerDSNSecrets(dsn) {
			msg = scrubServerFixtureSecret(msg, secret)
		}
	}
	for _, secret := range extraSecrets {
		msg = scrubServerFixtureSecret(msg, secret)
	}
	return msg
}

func scrubServerFixtureSecret(msg, secret string) string {
	if secret == "" {
		return msg
	}
	msg = strings.ReplaceAll(msg, secret, "REDACTED")
	if encoded := url.QueryEscape(secret); encoded != secret {
		msg = strings.ReplaceAll(msg, encoded, "REDACTED")
	}
	if encoded := strings.TrimPrefix(url.UserPassword("", secret).String(), ":"); encoded != secret {
		msg = strings.ReplaceAll(msg, encoded, "REDACTED")
	}
	return msg
}

func fixtureServerDSNSecrets(dsn string) []string {
	var secrets []string
	add := func(value string) {
		if value == "" {
			return
		}
		secrets = append(secrets, value)
		if strings.ContainsAny(value, " \t") {
			for _, field := range strings.Fields(value) {
				if field != "" {
					secrets = append(secrets, field)
				}
			}
		}
	}
	if strings.Contains(dsn, "://") {
		authority := dsn[strings.Index(dsn, "://")+3:]
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			userinfo := authority[:at]
			if colon := strings.Index(userinfo, ":"); colon >= 0 {
				rawPassword := userinfo[colon+1:]
				add(rawPassword)
				if decoded, err := url.PathUnescape(rawPassword); err == nil {
					add(decoded)
				}
			}
		}
		parsed, err := url.Parse(dsn)
		if err != nil {
			return secrets
		}
		if parsed.User != nil {
			if password, ok := parsed.User.Password(); ok {
				add(password)
			}
		}
		for key, values := range parsed.Query() {
			if strings.EqualFold(key, "password") {
				for _, value := range values {
					add(value)
				}
			}
		}
		return secrets
	}
	lower := strings.ToLower(dsn)
	for search := 0; search < len(dsn); {
		index := strings.Index(lower[search:], "password")
		if index < 0 {
			break
		}
		start := search + index
		pos := start + len("password")
		for pos < len(dsn) && (dsn[pos] == ' ' || dsn[pos] == '\t') {
			pos++
		}
		if pos >= len(dsn) || dsn[pos] != '=' {
			search = start + len("password")
			continue
		}
		pos++
		for pos < len(dsn) && (dsn[pos] == ' ' || dsn[pos] == '\t') {
			pos++
		}
		if pos >= len(dsn) {
			break
		}
		if dsn[pos] == '\'' {
			pos++
			valueStart := pos
			escaped := false
			closed := false
			for pos < len(dsn) {
				ch := dsn[pos]
				if escaped {
					escaped = false
					pos++
					continue
				}
				if ch == '\\' {
					escaped = true
					pos++
					continue
				}
				if ch == '\'' {
					closed = true
					break
				}
				pos++
			}
			if closed {
				add(dsn[valueStart:pos])
				pos++
			} else {
				add(dsn[valueStart:])
				pos = len(dsn)
			}
		} else {
			valueStart := pos
			for pos < len(dsn) && dsn[pos] != ' ' && dsn[pos] != '\t' {
				pos++
			}
			add(dsn[valueStart:pos])
		}
		search = pos
		if search >= len(dsn) {
			break
		}
	}
	return secrets
}

func appendServerPoolMaxConns(t *testing.T, base string) string {
	t.Helper()
	if !strings.Contains(base, "://") {
		t.Skipf("%s must be a URI DSN to append pool_max_conns", serverE2EDSNEnv)
	}
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse %s: invalid URI", serverE2EDSNEnv)
	}
	query := parsed.Query()
	query.Set("pool_max_conns", "8")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func checkServerSchemaDropped(t *testing.T, dsn, schema string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), serverE2ECleanupTimeout)
	defer cancel()
	pool, err := pgstore.OpenPool(ctx, pgstore.Config{
		DSN:            dsn,
		Schema:         "public",
		MaxConns:       2,
		MinConns:       1,
		ConnectTimeout: serverE2EConnectTimeout,
	})
	if err != nil {
		t.Errorf("open postgres pool to verify cleanup for schema %s: %v", schema, err)
		return
	}
	defer pool.Close()
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)", schema).Scan(&exists); err != nil {
		t.Errorf("check schema %s cleanup: %v", schema, err)
		return
	}
	if exists {
		t.Errorf("temporary schema %s still exists after fixture cleanup", schema)
	}
}

func TestServerE2EFixtureDSNErrorsNeverLeakPassword(t *testing.T) {
	t.Setenv(serverE2EDSNEnv, serverE2EMalformedDSN)
	dsn := requireServerPostgresDSN(t)
	schema := uniqueServerE2ESchema(t)
	_, err := startServerE2EEnv(t, dsn, schema, 6)
	if err == nil {
		t.Fatal("fixture startup with malformed quoted password returned nil error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "invalid postgres dsn") {
		t.Fatalf("fixture startup error = %q, want redacted DSN validation failure", msg)
	}
	for _, fragment := range []string{"firstword", "nib-fixture-test-secret"} {
		if strings.Contains(msg, fragment) {
			t.Fatalf("fixture startup diagnostic leaked %q: %q", fragment, msg)
		}
	}
}

func TestServerE2EPoolDSNHelperRejectsMalformedURIWithoutLeakingPassword(t *testing.T) {
	if os.Getenv(serverE2EPoolDSNHelperEnv) == "1" {
		appendServerPoolMaxConns(t, serverE2EMalformedURIDSN)
		t.Fatal("appendServerPoolMaxConns accepted malformed URI")
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServerE2EPoolDSNHelperRejectsMalformedURIWithoutLeakingPassword$")
	cmd.Env = append(os.Environ(), serverE2EPoolDSNHelperEnv+"=1")
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("malformed URI helper subprocess error = %v, want exit status 1", err)
	}
	diagnostic := string(output)
	if strings.Contains(diagnostic, "qc-round2-synth-secret") || strings.Contains(diagnostic, serverE2EMalformedURIDSN) {
		t.Fatal("malformed URI helper diagnostic leaked the synthetic password or raw URI")
	}
	if !strings.Contains(diagnostic, serverE2EDSNEnv) || !strings.Contains(diagnostic, "invalid URI") {
		t.Fatal("malformed URI helper diagnostic did not report the fixed NIB_TEST_POSTGRES_DSN parse failure")
	}
}

func TestServerE2EFixtureAcceptsPoolDSNParameters(t *testing.T) {
	dsn := appendServerPoolMaxConns(t, requireServerPostgresDSN(t))
	t.Setenv(serverE2EDSNEnv, dsn)
	var schema string
	t.Cleanup(func() {
		if schema != "" {
			checkServerSchemaDropped(t, dsn, schema)
		}
	})

	env := newServerE2EEnv(t, 6)
	schema = env.schema
	store, err := server.NewPostgresDecisionStore(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewPostgresDecisionStore() with pool_max_conns DSN error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.Save(t.Context(), client.Decision{
		ID:       "dec-pool-dsn",
		OwnerRef: model.OwnerRef{Namespace: "team-a", Kind: "run", ID: "run-pool-dsn"},
		Status:   server.DecisionStatusPending,
		Prompt:   "Pool DSN?",
	}); err != nil {
		t.Fatalf("Save() with pool_max_conns DSN error = %v", err)
	}
	if _, found, err := store.Get(t.Context(), "dec-pool-dsn"); err != nil || !found {
		t.Fatalf("Get() with pool_max_conns DSN = found %v, err %v", found, err)
	}
}

func newServerE2EPool(t *testing.T, dsn, schema string, maxConns int32) *pgxpool.Pool {
	t.Helper()
	pool, err := pgstore.OpenPool(t.Context(), pgstore.Config{
		DSN:            dsn,
		Schema:         schema,
		MaxConns:       maxConns,
		MinConns:       1,
		ConnectTimeout: serverE2EConnectTimeout,
	})
	if err != nil {
		t.Fatalf("open postgres pool for schema %s: %v", schema, err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func qualifiedServerE2ETable(t *testing.T, schema, table string) string {
	t.Helper()
	qualified, err := pgstore.QualifyTable(schema, table)
	if err != nil {
		t.Fatalf("qualify table %s.%s: %v", schema, table, err)
	}
	return qualified
}

func serverE2ESchemaFixture(service, executor string) client.ExecutorSchema {
	return client.ExecutorSchema{
		Service:     service,
		Executor:    executor,
		DisplayName: "E2E executor",
		Version:     "1.0",
		TaskKinds: []client.TaskKindSchema{{
			Kind:          "batch:job/v1",
			DisplayName:   "Batch job",
			Description:   "Run a job",
			Icon:          "job-icon_v1.0",
			PayloadSchema: json.RawMessage(`{"type":"object"}`),
			Stages:        []client.StageDefinition{{ID: "job:start", Label: "Starting", Color: "#0088ff"}},
			Capabilities:  client.TaskCapabilities{Checkpoint: true, LiveQuery: true},
		}},
	}
}

func TestPostgresDecisionStoreE2EContract(t *testing.T) {
	env := newServerE2EEnv(t, 6)
	ctx := t.Context()
	store, err := server.NewPostgresDecisionStore(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewPostgresDecisionStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	decisionsTable := qualifiedServerE2ETable(t, env.schema, "nib_decisions")
	verifyDecisionPayloadTextColumnContract(t, env)

	base := time.Date(2026, 5, 1, 9, 0, 0, 123456789, time.UTC)
	pendingMetadata := json.RawMessage("{ \"zeta\": 2, \"alpha\": [ 1, 2 ] }")
	pending := client.Decision{
		ID: "dec-e2e-pending",
		OwnerRef: model.OwnerRef{
			Namespace:     "team-a",
			Kind:          "run",
			ID:            "run-1",
			SubID:         "sub-1",
			CorrelationID: "corr-1",
		},
		TaskID:     "task-1",
		Generation: 3,
		Status:     server.DecisionStatusPending,
		Prompt:     "Approve?",
		Metadata:   pendingMetadata,
		CreatedAt:  base,
	}
	if err := store.Save(ctx, pending); err != nil {
		t.Fatalf("Save(pending) error = %v", err)
	}

	answeredMetadata := json.RawMessage("{ \"second\": true, \"first\": false }")
	answerV1 := json.RawMessage("{ \"z\": true, \"a\": \"yes\" }")
	answeredAt := base.Add(5 * time.Minute)
	answered := client.Decision{
		ID:         "dec-e2e-answered",
		OwnerRef:   model.OwnerRef{Namespace: "team-a", Kind: "run", ID: "run-2"},
		TaskID:     "task-2",
		Generation: 4,
		Status:     server.DecisionStatusAnswered,
		Prompt:     "Ship?",
		Metadata:   answeredMetadata,
		Answer:     answerV1,
		CreatedAt:  base.Add(time.Minute),
		AnsweredAt: answeredAt,
	}
	if err := store.Save(ctx, answered); err != nil {
		t.Fatalf("Save(answered) error = %v", err)
	}

	gotPending, found, err := store.Get(ctx, pending.ID)
	if err != nil || !found {
		t.Fatalf("Get(pending) = found %v, err %v", found, err)
	}
	if !bytes.Equal(gotPending.Metadata, pendingMetadata) {
		t.Fatalf("pending Metadata bytes = %q, want %q", gotPending.Metadata, pendingMetadata)
	}
	if !gotPending.CreatedAt.Equal(base) || gotPending.CreatedAt.Location() != time.UTC {
		t.Fatalf("pending CreatedAt = %v, want %v UTC", gotPending.CreatedAt, base)
	}
	if !gotPending.AnsweredAt.IsZero() {
		t.Fatalf("pending AnsweredAt = %v, want zero", gotPending.AnsweredAt)
	}
	if gotPending.OwnerRef != pending.OwnerRef || gotPending.Generation != pending.Generation {
		t.Fatalf("pending metadata roundtrip = %+v, want %+v", gotPending, pending)
	}
	var answeredAtNull bool
	if err := env.pool.QueryRow(ctx, "SELECT answered_at IS NULL FROM "+decisionsTable+" WHERE id = $1", pending.ID).Scan(&answeredAtNull); err != nil {
		t.Fatalf("read pending answered_at nullability: %v", err)
	}
	if !answeredAtNull {
		t.Fatal("pending decision answered_at is not SQL NULL")
	}

	gotAnswered, found, err := store.Get(ctx, answered.ID)
	if err != nil || !found {
		t.Fatalf("Get(answered) = found %v, err %v", found, err)
	}
	if !bytes.Equal(gotAnswered.Metadata, answeredMetadata) {
		t.Fatalf("answered Metadata bytes = %q, want %q", gotAnswered.Metadata, answeredMetadata)
	}
	if !bytes.Equal(gotAnswered.Answer, answerV1) {
		t.Fatalf("answered Answer bytes = %q, want %q", gotAnswered.Answer, answerV1)
	}
	if !gotAnswered.AnsweredAt.Equal(answeredAt) || gotAnswered.AnsweredAt.Location() != time.UTC {
		t.Fatalf("answered AnsweredAt = %v, want %v UTC", gotAnswered.AnsweredAt, answeredAt)
	}
	if err := env.pool.QueryRow(ctx, "SELECT answered_at IS NULL FROM "+decisionsTable+" WHERE id = $1", answered.ID).Scan(&answeredAtNull); err != nil {
		t.Fatalf("read answered answered_at nullability: %v", err)
	}
	if answeredAtNull {
		t.Fatal("answered decision answered_at is SQL NULL")
	}

	if err := store.Save(ctx, gotAnswered); err != nil {
		t.Fatalf("idempotent Save(answered) error = %v", err)
	}
	idempotent, found, err := store.Get(ctx, answered.ID)
	if err != nil || !found {
		t.Fatalf("Get after idempotent save = found %v, err %v", found, err)
	}
	if !bytes.Equal(idempotent.Answer, gotAnswered.Answer) {
		t.Fatalf("idempotent Save changed raw Answer bytes: %q -> %q", gotAnswered.Answer, idempotent.Answer)
	}
	answerReordered := json.RawMessage("{ \"a\": \"yes\", \"z\": true }")
	reordered := answered
	reordered.Answer = answerReordered
	if err := store.Save(ctx, reordered); err != nil {
		t.Fatalf("Save(reordered answer) error = %v", err)
	}
	gotReordered, found, err := store.Get(ctx, answered.ID)
	if err != nil || !found {
		t.Fatalf("Get after reordered save = found %v, err %v", found, err)
	}
	if !bytes.Equal(gotReordered.Answer, answerReordered) || bytes.Equal(gotReordered.Answer, answerV1) {
		t.Fatalf("reordered Answer bytes = %q, want exact %q distinct from %q", gotReordered.Answer, answerReordered, answerV1)
	}

	listed, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(listed) != 2 || listed[0].ID != pending.ID || listed[1].ID != answered.ID {
		t.Fatalf("List() order = %+v, want [%s %s]", listed, pending.ID, answered.ID)
	}
	if !bytes.Equal(listed[0].Metadata, pendingMetadata) || !bytes.Equal(listed[1].Answer, answerReordered) {
		t.Fatalf("List() raw JSON bytes were not preserved: %+v", listed)
	}
}

func validateDecisionPayloadColumnType(ctx context.Context, pool *pgxpool.Pool, schema, table string) error {
	var dataType string
	err := pool.QueryRow(ctx, `
		SELECT data_type
		FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = $2 AND column_name = 'payload_json'`,
		schema, table).Scan(&dataType)
	if err != nil {
		return fmt.Errorf("check %s.%s payload_json column type: %w", schema, table, err)
	}
	if dataType != "text" {
		return fmt.Errorf("%s.%s payload_json column type = %q, want text", schema, table, dataType)
	}
	return nil
}

func verifyDecisionPayloadTextColumnContract(t *testing.T, env *serverE2EEnv) {
	t.Helper()
	ctx := t.Context()
	if err := validateDecisionPayloadColumnType(ctx, env.pool, env.schema, "nib_decisions"); err != nil {
		t.Fatal(err)
	}

	jsonbTable := qualifiedServerE2ETable(t, env.schema, "nib_decisions_jsonb_control")
	if _, err := env.pool.Exec(ctx, "CREATE TABLE "+jsonbTable+" (payload_json JSONB NOT NULL)"); err != nil {
		t.Fatalf("create JSONB negative-control table: %v", err)
	}
	controlMetadata := `{ "zeta": 2, "alpha": [ 1, 2 ] }`
	controlAnswer := `{ "z": true, "a": "yes" }`
	controlPayload, err := json.Marshal(map[string]string{
		"metadata": controlMetadata,
		"answer":   controlAnswer,
	})
	if err != nil {
		t.Fatalf("encode JSONB negative-control payload: %v", err)
	}
	if _, err := env.pool.Exec(ctx, "INSERT INTO "+jsonbTable+" (payload_json) VALUES ($1::jsonb)", string(controlPayload)); err != nil {
		t.Fatalf("insert JSONB negative-control row: %v", err)
	}
	var roundTripMetadata, roundTripAnswer string
	if err := env.pool.QueryRow(ctx, "SELECT payload_json->>'metadata', payload_json->>'answer' FROM "+jsonbTable).Scan(&roundTripMetadata, &roundTripAnswer); err != nil {
		t.Fatalf("read JSONB negative-control inner raw JSON strings: %v", err)
	}
	if roundTripMetadata != controlMetadata || roundTripAnswer != controlAnswer {
		t.Fatalf("JSONB negative-control inner strings = (%q, %q), want (%q, %q)", roundTripMetadata, roundTripAnswer, controlMetadata, controlAnswer)
	}
	if err := validateDecisionPayloadColumnType(ctx, env.pool, env.schema, "nib_decisions_jsonb_control"); err == nil {
		t.Fatal("JSONB payload_json negative control was accepted, want type assertion failure")
	}
}

func doServerE2ELiteralJSONRequest(t *testing.T, handler http.Handler, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testAPIToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func compactServerE2EJSON(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, raw); err != nil {
		t.Fatalf("compact JSON %q: %v", raw, err)
	}
	return compacted.Bytes()
}

func TestPostgresDecisionStoreE2EAnswerEndpointReplayContract(t *testing.T) {
	env := newServerE2EEnv(t, 6)
	ctx := t.Context()
	store, err := server.NewPostgresDecisionStore(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewPostgresDecisionStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	createdAt := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	answeredAt := createdAt.Add(5 * time.Minute)
	originalAnswer := json.RawMessage(`{ "z": true, "a": "yes" }`)
	answered := client.Decision{
		ID:         "dec-e2e-http-replay",
		OwnerRef:   model.OwnerRef{Namespace: "team-a", Kind: "run", ID: "run-http"},
		Generation: 4,
		Status:     server.DecisionStatusAnswered,
		Prompt:     "Ship?",
		Metadata:   json.RawMessage(`{ "second": true, "first": false }`),
		Answer:     originalAnswer,
		CreatedAt:  createdAt,
		AnsweredAt: answeredAt,
	}
	if err := store.Save(ctx, answered); err != nil {
		t.Fatalf("Save(answered) error = %v", err)
	}
	srv := newTestServer(t, server.Config{
		Decisions: store,
		Clock:     fixedClock(answeredAt.Add(time.Hour)),
	})
	handler := srv.PublicHandler()
	answerPath := "/api/v1/decisions/" + answered.ID + "/answer"

	exactBody := []byte(`{"answer":{ "z": true, "a": "yes" }}`)
	exactRec := doServerE2ELiteralJSONRequest(t, handler, http.MethodPost, answerPath, exactBody)
	if exactRec.Code != http.StatusOK {
		t.Fatalf("exact replay status = %d body=%s, want 200", exactRec.Code, exactRec.Body.String())
	}
	exactResp := decodeResponse[client.AnswerDecisionResponse](t, exactRec)
	if !exactResp.Accepted || exactResp.Decision.ID != answered.ID ||
		exactResp.Decision.Status != server.DecisionStatusAnswered || !exactResp.Decision.AnsweredAt.Equal(answeredAt) {
		t.Fatalf("exact replay response = %+v, want accepted answered decision %s with AnsweredAt %v", exactResp, answered.ID, answeredAt)
	}
	if !bytes.Equal(compactServerE2EJSON(t, exactResp.Decision.Answer), compactServerE2EJSON(t, originalAnswer)) {
		t.Fatalf("exact replay response Answer = %q, want semantic match to %q", exactResp.Decision.Answer, originalAnswer)
	}

	reorderedBody := []byte(`{"answer":{ "a": "yes", "z": true }}`)
	reorderedRec := doServerE2ELiteralJSONRequest(t, handler, http.MethodPost, answerPath, reorderedBody)
	if reorderedRec.Code != http.StatusConflict {
		t.Fatalf("reordered replay status = %d body=%s, want 409", reorderedRec.Code, reorderedRec.Body.String())
	}
	errResp := decodeResponse[map[string]string](t, reorderedRec)
	if errResp["code"] != "DECISION_ALREADY_ANSWERED" {
		t.Fatalf("reordered replay error code = %q, want DECISION_ALREADY_ANSWERED", errResp["code"])
	}

	stored, found, err := store.Get(ctx, answered.ID)
	if err != nil || !found {
		t.Fatalf("Get(answered) after replay = found %v, err %v", found, err)
	}
	if !bytes.Equal(stored.Answer, originalAnswer) {
		t.Fatalf("stored Answer after replay = %q, want unchanged %q", stored.Answer, originalAnswer)
	}
	if !stored.AnsweredAt.Equal(answeredAt) || stored.AnsweredAt.Location() != time.UTC {
		t.Fatalf("stored AnsweredAt after replay = %v, want unchanged %v UTC", stored.AnsweredAt, answeredAt)
	}
}

func TestPostgresRunStoreE2EConcurrentUpsertNamespaceConflictAndAttach(t *testing.T) {
	env := newServerE2EEnv(t, 12)
	ctx := t.Context()
	store, err := server.NewPostgresRunStore(env.pool, env.schema, server.RunStoreConfig{})
	if err != nil {
		t.Fatalf("NewPostgresRunStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const raceWorkers = 8
	const raceRunID = "run-e2e-race"
	type upsertOutcome struct {
		namespace string
		record    client.RunRecord
		err       error
	}
	outcomes := make([]upsertOutcome, raceWorkers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < raceWorkers; i++ {
		namespace := "ns-a"
		if i%2 == 1 {
			namespace = "ns-b"
		}
		wg.Add(1)
		go func(index int, ns string) {
			defer wg.Done()
			<-start
			record, err := store.Upsert(ctx, client.UpsertRunRequest{
				RunID:       raceRunID,
				Namespace:   ns,
				DisplayName: "Racing Run",
			}, false)
			outcomes[index] = upsertOutcome{namespace: ns, record: record, err: err}
		}(i, namespace)
	}
	close(start)
	wg.Wait()

	winner := ""
	successes := 0
	for i, outcome := range outcomes {
		if outcome.err != nil {
			if !errors.Is(outcome.err, server.ErrRunNamespaceConflict) {
				t.Fatalf("upsert worker %d (%s) unexpected error: %v", i, outcome.namespace, outcome.err)
			}
			continue
		}
		successes++
		if outcome.record.RunID != raceRunID || outcome.record.Namespace != outcome.namespace {
			t.Fatalf("upsert worker %d record = %+v", i, outcome.record)
		}
		if winner == "" {
			winner = outcome.namespace
		} else if winner != outcome.namespace {
			t.Fatalf("concurrent upserts produced multiple winning namespaces: %q and %q", winner, outcome.namespace)
		}
	}
	if successes == 0 || winner == "" {
		t.Fatal("no concurrent Upsert succeeded")
	}
	for i, outcome := range outcomes {
		if outcome.err == nil && outcome.namespace != winner {
			t.Fatalf("upsert worker %d (%s) succeeded against winner %s", i, outcome.namespace, winner)
		}
		if outcome.err != nil && outcome.namespace == winner {
			t.Fatalf("upsert worker %d in winning namespace %s unexpectedly conflicted", i, winner)
		}
	}
	storedRace, found, err := store.Get(ctx, raceRunID)
	if err != nil || !found {
		t.Fatalf("Get(%s) = found %v, err %v", raceRunID, found, err)
	}
	if storedRace.Namespace != winner {
		t.Fatalf("stored race namespace = %q, want %q", storedRace.Namespace, winner)
	}

	const attachRunID = "run-e2e-attach"
	if _, err := store.Upsert(ctx, client.UpsertRunRequest{
		RunID:       attachRunID,
		Namespace:   "team-a",
		Service:     "svc",
		RunKind:     "replay",
		DisplayName: "Attach Run",
	}, false); err != nil {
		t.Fatalf("Upsert(attach run) error = %v", err)
	}
	const attachWorkers = 8
	attachErrs := make([]error, attachWorkers)
	attachStart := make(chan struct{})
	var attachWG sync.WaitGroup
	for i := 0; i < attachWorkers; i++ {
		attachWG.Add(1)
		go func(index int) {
			defer attachWG.Done()
			<-attachStart
			_, err := store.AttachTasks(ctx, model.RunRef{RunID: attachRunID, Service: "svc"}, "team-a", []string{fmt.Sprintf("task-%d", index)})
			attachErrs[index] = err
		}(i)
	}
	close(attachStart)
	attachWG.Wait()
	for i, err := range attachErrs {
		if err != nil {
			t.Fatalf("AttachTasks worker %d error = %v", i, err)
		}
	}
	attached, found, err := store.Get(ctx, attachRunID)
	if err != nil || !found {
		t.Fatalf("Get(%s) = found %v, err %v", attachRunID, found, err)
	}
	wantTasks := make([]string, 0, attachWorkers)
	for i := 0; i < attachWorkers; i++ {
		wantTasks = append(wantTasks, fmt.Sprintf("task-%d", i))
	}
	gotTasks := append([]string(nil), attached.TaskIDs...)
	sort.Strings(gotTasks)
	sort.Strings(wantTasks)
	if !slices.Equal(gotTasks, wantTasks) {
		t.Fatalf("attached TaskIDs = %v, want %v", gotTasks, wantTasks)
	}
	if attached.Service != "svc" || attached.DisplayName != "Attach Run" {
		t.Fatalf("attached run metadata = %+v", attached)
	}
	runsTable := qualifiedServerE2ETable(t, env.schema, "nib_runs")
	var runRows int
	if err := env.pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+runsTable).Scan(&runRows); err != nil {
		t.Fatalf("count nib_runs rows: %v", err)
	}
	if runRows != 2 {
		t.Fatalf("nib_runs row count = %d, want 2", runRows)
	}
}

func TestPostgresSchemaStoreE2EConcurrentEvictionPreservesBuiltin(t *testing.T) {
	env := newServerE2EEnv(t, 12)
	ctx := t.Context()
	base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	var tick atomic.Int64
	clock := func() time.Time {
		return base.Add(time.Duration(tick.Add(1)) * time.Second)
	}
	const maxSchemas = 6
	store, err := server.NewPostgresSchemaStore(env.pool, env.schema, server.SchemaStoreConfig{
		MaxSchemas: maxSchemas,
		Clock:      clock,
	})
	if err != nil {
		t.Fatalf("NewPostgresSchemaStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for _, executor := range []string{"core-a", "core-b"} {
		if _, err := store.Put(ctx, serverE2ESchemaFixture(client.BuiltinSchemaService, executor)); err != nil {
			t.Fatalf("Put(builtin %s) error = %v", executor, err)
		}
	}
	const nonBuiltinCount = 10
	putErrs := make([]error, nonBuiltinCount)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < nonBuiltinCount; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			_, err := store.Put(ctx, serverE2ESchemaFixture(fmt.Sprintf("svc-%d", index), fmt.Sprintf("exec-%d", index)))
			putErrs[index] = err
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range putErrs {
		if err != nil {
			t.Fatalf("concurrent Put worker %d error = %v", i, err)
		}
	}

	listed, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(listed) != maxSchemas {
		t.Fatalf("List() length = %d, want %d", len(listed), maxSchemas)
	}
	builtinCount := 0
	nonBuiltinCountStored := 0
	for _, item := range listed {
		if item.Service == client.BuiltinSchemaService {
			builtinCount++
		} else {
			nonBuiltinCountStored++
		}
	}
	if builtinCount != 2 || nonBuiltinCountStored != maxSchemas-2 {
		t.Fatalf("stored builtin=%d non-builtin=%d, want 2/%d", builtinCount, nonBuiltinCountStored, maxSchemas-2)
	}
	for _, executor := range []string{"core-a", "core-b"} {
		if _, found, err := store.Get(ctx, client.BuiltinSchemaService, executor); err != nil || !found {
			t.Fatalf("builtin schema %s/%s = found %v, err %v; must never be evicted", client.BuiltinSchemaService, executor, found, err)
		}
	}
}

func newEventJournalE2EStore(t *testing.T, pool *pgxpool.Pool, schema string, cfg server.EventJournalConfig) *server.PostgresEventJournalStore {
	t.Helper()
	store, err := server.NewPostgresEventJournalStore(pool, schema, cfg)
	if err != nil {
		t.Fatalf("NewPostgresEventJournalStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func waitForJournalWakeup(t *testing.T, wakeup <-chan struct{}, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case _, ok := <-wakeup:
		if !ok {
			t.Fatal("journal subscriber channel closed while waiting for wakeup")
		}
	case <-timer.C:
		t.Fatalf("timed out after %s waiting for LISTEN/NOTIFY wakeup", timeout)
	}
}

func serverE2EEventJournalChannel(schema string) string {
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(schema))
	return fmt.Sprintf("nib_ej_%016x", hasher.Sum64())
}

func waitForEventJournalListeners(t *testing.T, admin *pgx.Conn, channel string, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), serverE2EListenerDeadline)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	query := "LISTEN " + channel
	lastCount := 0
	for {
		var count int
		err := admin.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_stat_activity
			WHERE datname = current_database()
			  AND state = 'idle'
			  AND query = $1`, query).Scan(&count)
		if err != nil {
			if ctx.Err() != nil {
				t.Fatalf("timed out after %s waiting for %d LISTEN sessions on %s (saw %d)", serverE2EListenerDeadline, want, channel, lastCount)
			}
			t.Fatalf("check LISTEN readiness for %s: %v", channel, err)
		}
		if count >= want {
			return
		}
		lastCount = count
		select {
		case <-ctx.Done():
			t.Fatalf("timed out after %s waiting for %d LISTEN sessions on %s (saw %d)", serverE2EListenerDeadline, want, channel, count)
		case <-ticker.C:
		}
	}
}

func assertJournalPayloadStage(t *testing.T, payload json.RawMessage, want string) {
	t.Helper()
	var decoded struct {
		Stage string `json:"stage"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("decode journal payload %q: %v", payload, err)
	}
	if decoded.Stage != want {
		t.Fatalf("journal payload stage = %q from %q, want %q", decoded.Stage, payload, want)
	}
}

func TestPostgresEventJournalStoreE2EListenNotifyAndIdempotency(t *testing.T) {
	env := newServerE2EEnv(t, 6)
	ctx := t.Context()
	poolB := newServerE2EPool(t, env.dsn, env.schema, 6)
	storeA := newEventJournalE2EStore(t, env.pool, env.schema, server.EventJournalConfig{})
	storeB := newEventJournalE2EStore(t, poolB, env.schema, server.EventJournalConfig{})

	wakeup, unsubscribe := storeB.Subscribe()
	defer unsubscribe()
	waitForEventJournalListeners(t, env.admin, serverE2EEventJournalChannel(env.schema), 2)
	select {
	case <-wakeup:
		t.Fatal("unexpected journal wakeup before live event append")
	default:
	}

	live, inserted, err := storeA.Append(ctx, client.JournalEvent{
		EventID:   "live-notify-1",
		Type:      "nib.task.stage",
		Namespace: "team-a",
		Payload:   json.RawMessage(`{"stage":"started"}`),
	})
	if err != nil {
		t.Fatalf("append live notify event: %v", err)
	}
	if !inserted || live.Cursor == 0 {
		t.Fatalf("live notify insert = cursor %d, inserted %v", live.Cursor, inserted)
	}
	waitForJournalWakeup(t, wakeup, serverE2EWakeupTimeout)

	page, err := storeA.ListAfter(ctx, server.EventJournalQuery{Filter: client.EventFilter{
		AfterCursor: live.Cursor - 1,
		Limit:       10,
	}})
	if err != nil {
		t.Fatalf("storeA ListAfter() error = %v", err)
	}
	if len(page.Events) != 1 {
		t.Fatalf("storeA ListAfter(after=%d) events = %+v, want exactly the live event", live.Cursor-1, page.Events)
	}
	readLive := page.Events[0]
	if readLive.Cursor != live.Cursor || readLive.EventID != "live-notify-1" ||
		readLive.Type != live.Type || readLive.Namespace != live.Namespace {
		t.Fatalf("storeA read live event = %+v, want cursor %d event live-notify-1", readLive, live.Cursor)
	}
	assertJournalPayloadStage(t, readLive.Payload, "started")

	duplicate, dupInserted, err := storeB.Append(ctx, client.JournalEvent{
		EventID:   "live-notify-1",
		Type:      "nib.task.stage",
		Namespace: "team-a",
		Payload:   json.RawMessage(`{"stage":"duplicate"}`),
	})
	if err != nil {
		t.Fatalf("duplicate Append() error = %v", err)
	}
	if dupInserted {
		t.Fatal("duplicate EventID was reported as inserted")
	}
	if duplicate.Cursor != live.Cursor || duplicate.EventID != live.EventID ||
		duplicate.Type != live.Type || duplicate.Namespace != live.Namespace {
		t.Fatalf("duplicate event = %+v, want original cursor %d event %q", duplicate, live.Cursor, live.EventID)
	}
	assertJournalPayloadStage(t, duplicate.Payload, "started")
	journalTable := qualifiedServerE2ETable(t, env.schema, "nib_event_journal")
	var duplicateRows int
	if err := env.pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+journalTable+" WHERE event_id = $1", live.EventID).Scan(&duplicateRows); err != nil {
		t.Fatalf("count duplicate event rows: %v", err)
	}
	if duplicateRows != 1 {
		t.Fatalf("event_id %q row count = %d, want 1", live.EventID, duplicateRows)
	}
	afterDuplicate, err := storeA.ListAfter(ctx, server.EventJournalQuery{Filter: client.EventFilter{
		AfterCursor: live.Cursor - 1,
		Limit:       10,
	}})
	if err != nil {
		t.Fatalf("storeA ListAfter() after duplicate error = %v", err)
	}
	if len(afterDuplicate.Events) != 1 {
		t.Fatalf("storeA ListAfter(after=%d) after duplicate events = %+v, want exactly one", live.Cursor-1, afterDuplicate.Events)
	}
	preserved := afterDuplicate.Events[0]
	if preserved.Cursor != live.Cursor || preserved.EventID != live.EventID ||
		preserved.Type != live.Type || preserved.Namespace != live.Namespace {
		t.Fatalf("preserved event after duplicate = %+v, want original cursor %d event %q", preserved, live.Cursor, live.EventID)
	}
	assertJournalPayloadStage(t, preserved.Payload, "started")

	next, inserted, err := storeB.Append(ctx, client.JournalEvent{
		EventID:   "live-notify-2",
		Type:      "nib.task.stage",
		Namespace: "team-a",
	})
	if err != nil {
		t.Fatalf("append second live event: %v", err)
	}
	if !inserted || next.Cursor != live.Cursor+1 {
		t.Fatalf("second live event = cursor %d inserted %v, want cursor %d", next.Cursor, inserted, live.Cursor+1)
	}
}

func listJournalPage(t *testing.T, store *server.PostgresEventJournalStore, after uint64, limit int) client.EventPage {
	t.Helper()
	page, err := store.ListAfter(t.Context(), server.EventJournalQuery{Filter: client.EventFilter{
		AfterCursor: after,
		Limit:       limit,
	}})
	if err != nil {
		t.Fatalf("ListAfter(after=%d) error = %v", after, err)
	}
	return page
}

func journalCursors(events []client.JournalEvent) []uint64 {
	cursors := make([]uint64, 0, len(events))
	for _, event := range events {
		cursors = append(cursors, event.Cursor)
	}
	return cursors
}

func TestPostgresEventJournalStoreE2ERetentionAndGap(t *testing.T) {
	env := newServerE2EEnv(t, 6)
	ctx := t.Context()
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var clockNanos atomic.Int64
	clockNanos.Store(base.UnixNano())
	setNow := func(now time.Time) { clockNanos.Store(now.UnixNano()) }
	clock := func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() }
	store := newEventJournalE2EStore(t, env.pool, env.schema, server.EventJournalConfig{
		MaxEvents: 3,
		MaxAge:    time.Hour,
		Clock:     clock,
	})

	for i := 1; i <= 5; i++ {
		event, inserted, err := store.Append(ctx, client.JournalEvent{
			EventID:   fmt.Sprintf("retention-%d", i),
			Type:      "nib.task.stage",
			Namespace: "team-a",
			Payload:   json.RawMessage(fmt.Sprintf(`{"seq":%d}`, i)),
		})
		if err != nil {
			t.Fatalf("append retention-%d error = %v", i, err)
		}
		if !inserted || event.Cursor != uint64(i) {
			t.Fatalf("append retention-%d = cursor %d inserted %v, want cursor %d", i, event.Cursor, inserted, i)
		}
	}
	page := listJournalPage(t, store, 0, 10)
	if !slices.Equal(journalCursors(page.Events), []uint64{3, 4, 5}) {
		t.Fatalf("MaxEvents retained cursors = %v, want [3 4 5]", journalCursors(page.Events))
	}
	if page.EarliestCursor != 3 || page.NextCursor != 5 || page.Gap {
		t.Fatalf("MaxEvents page = earliest %d next %d gap %v, want 3/5/false", page.EarliestCursor, page.NextCursor, page.Gap)
	}
	gapPage := listJournalPage(t, store, 1, 10)
	if !gapPage.Gap || gapPage.EarliestCursor != 3 || !slices.Equal(journalCursors(gapPage.Events), []uint64{3, 4, 5}) {
		t.Fatalf("Gap page after=1 = %+v cursors %v, want gap true earliest 3", gapPage, journalCursors(gapPage.Events))
	}
	boundaryPage := listJournalPage(t, store, 2, 10)
	if boundaryPage.Gap || boundaryPage.EarliestCursor != 3 {
		t.Fatalf("Gap boundary page after=2 = earliest %d gap %v, want 3/false", boundaryPage.EarliestCursor, boundaryPage.Gap)
	}

	setNow(base.Add(2 * time.Hour))
	pruned, inserted, err := store.Append(ctx, client.JournalEvent{
		EventID:   "retention-6",
		Type:      "nib.task.stage",
		Namespace: "team-a",
		Payload:   json.RawMessage(`{"seq":6}`),
	})
	if err != nil {
		t.Fatalf("append retention-6 error = %v", err)
	}
	if !inserted || pruned.Cursor != 6 {
		t.Fatalf("append retention-6 = cursor %d inserted %v, want 6/true", pruned.Cursor, inserted)
	}
	afterAge := listJournalPage(t, store, 0, 10)
	if !slices.Equal(journalCursors(afterAge.Events), []uint64{6}) || afterAge.EarliestCursor != 6 || afterAge.NextCursor != 6 || afterAge.Gap {
		t.Fatalf("MaxAge append-pruned page = cursors %v earliest %d next %d gap %v", journalCursors(afterAge.Events), afterAge.EarliestCursor, afterAge.NextCursor, afterAge.Gap)
	}
	ageGapPage := listJournalPage(t, store, 3, 10)
	if !ageGapPage.Gap || ageGapPage.EarliestCursor != 6 || !slices.Equal(journalCursors(ageGapPage.Events), []uint64{6}) {
		t.Fatalf("MaxAge gap page after=3 = %+v cursors %v", ageGapPage, journalCursors(ageGapPage.Events))
	}

	setNow(base.Add(4 * time.Hour))
	journalTable := qualifiedServerE2ETable(t, env.schema, "nib_event_journal")
	var storedRows int
	if err := env.pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+journalTable).Scan(&storedRows); err != nil {
		t.Fatalf("count journal rows before read-time prune check: %v", err)
	}
	if storedRows != 1 {
		t.Fatalf("journal row count before read-time MaxAge = %d, want 1", storedRows)
	}
	expired := listJournalPage(t, store, 0, 10)
	if len(expired.Events) != 0 || expired.EarliestCursor != 7 || expired.NextCursor != 6 || expired.Gap {
		t.Fatalf("read-time MaxAge page = cursors %v earliest %d next %d gap %v, want empty/7/6/false", journalCursors(expired.Events), expired.EarliestCursor, expired.NextCursor, expired.Gap)
	}
	expiredGap := listJournalPage(t, store, 5, 10)
	if len(expiredGap.Events) != 0 || !expiredGap.Gap || expiredGap.EarliestCursor != 7 || expiredGap.NextCursor != 6 {
		t.Fatalf("read-time MaxAge gap page after=5 = cursors %v earliest %d next %d gap %v, want empty/7/6/true", journalCursors(expiredGap.Events), expiredGap.EarliestCursor, expiredGap.NextCursor, expiredGap.Gap)
	}
	expiredBoundary := listJournalPage(t, store, 6, 10)
	if expiredBoundary.Gap {
		t.Fatalf("read-time MaxAge boundary page after=6 gap = true, want false")
	}
	if err := env.pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+journalTable).Scan(&storedRows); err != nil {
		t.Fatalf("count journal rows after read-time MaxAge check: %v", err)
	}
	if storedRows != 1 {
		t.Fatalf("read-time MaxAge deleted rows: count = %d, want 1", storedRows)
	}
}
