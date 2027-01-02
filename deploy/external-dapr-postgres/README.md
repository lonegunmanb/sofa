# External Dapr + PostgreSQL Deployment Guide

This directory contains a production reference for running `sofa` / `nib` against an external
Dapr sidecar whose actor state store is PostgreSQL (`state.postgresql` v2), with all auxiliary
state in the same PostgreSQL database.

Local and managed modes are unchanged: `sofa server --dev` and `nib server` without an external
Dapr sidecar keep using the embedded `daprhost`, SQLite (`actor-state.db`, `nameresolution.db`),
and local files. External Dapr mode adds PostgreSQL support for every persistence surface and
never silently falls back to local state files.

## Persistence Matrix

| Surface | External Dapr + PostgreSQL location | Owner |
| :--- | :--- | :--- |
| Dapr actor state (`sofa-statestore`) | `dapr_actor_state` + `dapr_actor_metadata` (optionally `<schema>.` prefixed) | external `daprd` (`state.postgresql` v2) |
| Dapr name resolution | Native Dapr service discovery (Kubernetes DNS / Consul / mDNS); no `nameresolution.db` and no `dapr-config.yaml` | platform |
| Decisions | `nib_decisions` | `nib server` (`PostgresDecisionStore`) |
| Artifact pins | `nib_artifact_pins` + `nib_artifact_pin_keys` | `nib server` / `sofa server` (`PostgresPinStore`) |
| Runs | `nib_runs` | `nib server` (`PostgresRunStore`) |
| Executor schemas | `nib_executor_schemas` | `nib server` (`PostgresSchemaStore`) |
| Event journal | `nib_event_journal` + `nib_event_journal_meta` | `nib server` (`PostgresEventJournalStore`) |
| Schema version history | `nib_schema_migrations` | one-shot `nib db migrate` / `sofa db migrate` |

All `nib`/`sofa` tables use the `nib_` prefix. Dapr actor tables use `dapr_actor_`, so the two
namespaces never collide even when both are placed in the same PostgreSQL schema. Production
deployments may still place Dapr tables in a dedicated `dapr_state` schema and keep `nib_*` tables
in a separate schema (for example `nib`); when doing so, render `tablePrefix` and
`metadataTableName` with the explicit `<schema>.` prefix, such as
`tablePrefix: "dapr_state.dapr_actor_"`.

## Three-Role Least-Privilege Model

Runtimes never run DDL. PostgreSQL access is split into three roles with disjoint responsibilities:

| Role | Used by | Privileges |
| :--- | :--- | :--- |
| `nib_migrator` | One-shot InitContainer or pre-upgrade Job running `nib db migrate` / `sofa db migrate` | `CREATE` on the target schema plus DDL and DML on `nib_*` tables (and `CREATE SCHEMA` when `--create-schema` is used) |
| `nib_runtime` | `nib server` and distributed `sofa server` pods | `USAGE` on the target schema; `SELECT, INSERT, UPDATE, DELETE` on `nib_*` tables; `SELECT` on `nib_schema_migrations`. **No DDL privileges.** |
| `dapr_state` | External `daprd` sidecars loading `statestore.yaml` | Restricted DDL and DML on the isolated Dapr schema or on `dapr_actor_state` / `dapr_actor_metadata` only. Never granted access to `nib_*` tables. |

`nib server` and distributed `sofa server` only execute read-only schema verification
(`VerifySchema`) at startup. If the schema is uninitialized, outdated, newer than the binary,
corrupted, or has a mismatched migration checksum, the process fails fast before binding public
listeners and instructs the operator to run `nib db migrate` or `sofa db migrate`.

### Example Role Bootstrap

Run the following as a DBA with a privileged connection. Replace the database name, schema names
and role passwords (or use your platform's secret manager). Passwords must never be committed to
plain-text manifests.

```sql
-- Target schema for nib/sofa business tables. The default is "public"; a dedicated schema is
-- recommended so the migrator role can be scoped without granting DDL on public.
CREATE SCHEMA IF NOT EXISTS nib AUTHORIZATION nib_migrator;

-- Isolated schema for Dapr actor tables (optional but recommended).
CREATE SCHEMA IF NOT EXISTS dapr_state AUTHORIZATION dapr_state;

GRANT USAGE ON SCHEMA nib TO nib_migrator, nib_runtime;
GRANT CREATE ON SCHEMA nib TO nib_migrator;
REVOKE CREATE ON SCHEMA nib FROM nib_runtime;

-- Dapr owns its isolated schema. daprd's state.postgresql v2 component creates
-- dapr_actor_state and dapr_actor_metadata with CREATE TABLE IF NOT EXISTS on first start.
GRANT USAGE, CREATE ON SCHEMA dapr_state TO dapr_state;
REVOKE ALL ON SCHEMA dapr_state FROM nib_runtime, nib_migrator;

-- After `nib db migrate --create-schema` (or `sofa db migrate --create-schema`) has created the
-- nib_* tables, grant runtime DML and revoke DDL from the runtime login role.
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA nib TO nib_runtime;
GRANT SELECT ON TABLE nib.nib_schema_migrations TO nib_runtime;
REVOKE CREATE ON SCHEMA nib FROM nib_runtime;
```

For migrations that create future tables, either re-run the `GRANT ... ON ALL TABLES IN SCHEMA`
statement as part of the upgrade Job or configure `ALTER DEFAULT PRIVILEGES FOR ROLE nib_migrator
IN SCHEMA nib GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO nib_runtime` ahead of time.

## Dapr Component with Secret Reference (No Plaintext Password)

[`statestore.yaml`](./statestore.yaml) is the reference `state.postgresql` v2 component. It uses
`secretKeyRef` for `connectionString` and `auth.secretStore: kubernetes`, so no password is rendered
in the manifest. The Kubernetes Secret (or the platform's secret-store CSI driver) must provide the
`connectionString` key. The template keeps `tablePrefix: "dapr_actor_"` and
`metadataTableName: "dapr_actor_metadata"` for the default schema; prefix both with `<schema>.`
when Dapr tables live in the dedicated `dapr_state` schema.

The runtime must not generate `dapr-config.yaml`: external Dapr uses native service discovery and
must not create `nameresolution.db`.

## Container Image

The release pipeline publishes `sofa` binary archives (with bundled `daprd` and `scheduler`), not a
container image that includes the standalone `nib` executable. The Kubernetes examples below use a
combined image built from [`Dockerfile`](./Dockerfile), which installs both `/usr/local/bin/sofa`
and `/usr/local/bin/nib` on a non-root Debian runtime:

```bash
# Build from the repository root. The resulting tag is used verbatim in the manifests below.
docker build -f deploy/external-dapr-postgres/Dockerfile -t sofa-external-dapr:latest .
# Podman works with the same Dockerfile:
# podman build -f deploy/external-dapr-postgres/Dockerfile -t sofa-external-dapr:latest .

# For multi-node clusters, push the image to a registry and replace the image reference in the
# manifests with the registry-qualified tag (for example registry.example.com/sofa-external-dapr:latest).
```

Both executables are required: `nib` serves the work plane (`nib server`, `nib db ...`) and `sofa`
serves the distributed control plane (`sofa server`, `sofa db ...`). Do not substitute a
`sofa`-only release artifact or `docker/sofa-dev.Dockerfile` for this image; neither installs the
standalone `nib` executable.

## Kubernetes Integration

The migration Job or InitContainer is the only workload that runs with `nib_migrator`. Server pods
run with `nib_runtime` and are started only after the migration completes successfully. All
containers below use the combined `sofa-external-dapr:latest` image built above.

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: nib-db-migrate
spec:
  backoffLimit: 2
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: migrate
          image: sofa-external-dapr:latest
          command: ["nib", "db", "migrate", "--create-schema", "--json"]
          env:
            - name: NIB_POSTGRES_DSN
              valueFrom:
                secretKeyRef:
                  name: sofa-postgres-migrator
                  key: dsn
            - name: NIB_POSTGRES_SCHEMA
              value: "nib"
---
apiVersion: v1
kind: Pod
metadata:
  name: nib-server
spec:
  initContainers:
    - name: wait-for-schema-migration
      image: sofa-external-dapr:latest
      command: ["nib", "db", "status", "--json"]
      env:
        - name: NIB_POSTGRES_DSN
          valueFrom:
            secretKeyRef:
              name: sofa-postgres-runtime
              key: dsn
        - name: NIB_POSTGRES_SCHEMA
          value: "nib"
  containers:
    - name: nib-server
      image: sofa-external-dapr:latest
      command: ["nib", "server", "--store-backend=postgres", "--dapr-grpc-port=50001"]
      env:
        - name: NIB_POSTGRES_DSN
          valueFrom:
            secretKeyRef:
              name: sofa-postgres-runtime
              key: dsn
        - name: NIB_POSTGRES_SCHEMA
          value: "nib"
---
apiVersion: batch/v1
kind: Job
metadata:
  name: sofa-db-migrate
spec:
  backoffLimit: 2
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: migrate
          image: sofa-external-dapr:latest
          command: ["sofa", "db", "migrate", "--create-schema", "--json"]
          env:
            - name: SOFA_POSTGRES_DSN
              valueFrom:
                secretKeyRef:
                  name: sofa-postgres-migrator
                  key: dsn
            - name: SOFA_POSTGRES_SCHEMA
              value: "nib"
---
apiVersion: v1
kind: Pod
metadata:
  name: sofa-server
spec:
  initContainers:
    - name: wait-for-schema-migration
      image: sofa-external-dapr:latest
      command: ["sofa", "db", "status", "--json"]
      env:
        - name: SOFA_POSTGRES_DSN
          valueFrom:
            secretKeyRef:
              name: sofa-postgres-runtime
              key: dsn
        - name: SOFA_POSTGRES_SCHEMA
          value: "nib"
  containers:
    - name: sofa-server
      image: sofa-external-dapr:latest
      command: ["sofa", "server", "--store-backend=postgres", "--dapr-grpc-port=50001"]
      env:
        - name: SOFA_POSTGRES_DSN
          valueFrom:
            secretKeyRef:
              name: sofa-postgres-runtime
              key: dsn
        - name: SOFA_POSTGRES_SCHEMA
          value: "nib"
```

The `sofa` control-plane Job and Pod use the same `nib_runtime` database role; `sofa db migrate`
accepts `SOFA_POSTGRES_DSN` (or `--postgres-dsn`). Distributed `sofa server` persists its artifact
pin store in PostgreSQL, while the `nib` work-plane server manages the remaining `nib_*` stores.

## Migration Commands and Upgrade Notes

1. Run the one-shot migration before rolling out a new server binary:
   `nib db migrate --create-schema --json` (or `sofa db migrate --create-schema --json`).
   Migrations acquire a per-schema PostgreSQL advisory lock, so concurrent attempts serialize
   safely and a second run returns `action: "up_to_date"` idempotently.
2. Verify state without mutating the database: `nib db status --json` / `sofa db status --json`.
3. Never run migrations inside the server pod at startup. Servers call the read-only
   `VerifySchema` gate; an uninitialized, outdated, too-new, corrupted, or checksum-mismatched
   schema fails closed before serving traffic.
4. Run `nib db migrate --dry-run --json` to inspect pending versions before an upgrade.
5. During a rolling upgrade, migrate first, then roll out servers. An older binary facing a newer
   schema refuses to start (`ErrSchemaTooNew`) rather than downgrading.
6. Migration scripts are checksummed in `nib_schema_migrations`. Tampering with applied migration
   history fails closed with `ErrChecksumMismatch`; restore from backup and investigate before
   retrying.
7. Use `--connect-timeout` and `--lock-timeout` to fit your platform's Job deadlines. Pass DSNs
   through secret-backed environment variables rather than command-line flags so passwords do not
   appear in process listings. Error messages and CLI diagnostics redact passwords.

## DBA Pre-Created Tables Alternative

If the platform forbids DDL privileges for Dapr (`dapr_state`) even on its isolated schema, a DBA
can pre-create the Dapr v2 tables (`dapr_actor_state` and `dapr_actor_metadata`) in the dedicated
schema, owned by `dapr_state`, with the exact DDL expected by the pinned Dapr version. Grant only
`USAGE` on the schema and `SELECT, INSERT, UPDATE, DELETE` (and `TRUNCATE` only if your operational
procedures require it) on those two tables. Because `daprd` may still execute
`CREATE TABLE IF NOT EXISTS` at startup depending on its build, either keep a narrowly scoped
`CREATE` grant on the isolated `dapr_state` schema or confirm the compiled Dapr version skips DDL
when both tables already exist. The `dapr_state` role must never receive privileges on the `nib`
schema or `nib_*` tables. Upgrade notes: re-check Dapr release notes before upgrading `daprd`, since
its `state.postgresql` v2 schema may evolve and require a one-time DBA migration Job with the same
isolated privileges.

## Required Environment and Startup Checks

- `NIB_POSTGRES_DSN` / `NIB_POSTGRES_SCHEMA` for `nib` commands and `nib server`.
- `SOFA_POSTGRES_DSN` / `SOFA_POSTGRES_SCHEMA` (falling back to the `NIB_*` names) for `sofa`
  commands and distributed `sofa server`.
- `--store-backend=postgres` enables PostgreSQL for `nib server` (all five stores) and distributed
  `sofa server` (Postgres artifact pin store). `--dev` cannot be combined with
  `--store-backend=postgres`.
- External `daprd` and `scheduler` must be reachable; `nib server` and `sofa server` accept the
  external sidecar gRPC port through `--dapr-grpc-port` / `DAPR_GRPC_PORT`.
- In external Dapr + PostgreSQL mode, no local `actor-state.db`, `nameresolution.db`,
  `nib-decisions.json`, `artifact-pins.json`, `nib-runs.json`, `nib-schemas.json`, or
  `nib-events.jsonl` is created.
