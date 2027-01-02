CREATE TABLE nib_decisions (
    id TEXT PRIMARY KEY,
    owner_namespace TEXT NOT NULL,
    owner_kind TEXT NOT NULL,
    owner_id TEXT NOT NULL,
    owner_sub_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    status TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    answered_at TIMESTAMPTZ,
    payload_json TEXT NOT NULL
);

CREATE TABLE nib_artifact_pins (
    holder TEXT PRIMARY KEY,
    scope TEXT NOT NULL,
    task_id TEXT NOT NULL DEFAULT '',
    generation BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE nib_artifact_pin_keys (
    holder TEXT NOT NULL REFERENCES nib_artifact_pins(holder) ON DELETE CASCADE,
    blob_key TEXT NOT NULL,
    PRIMARY KEY (holder, blob_key)
);

CREATE INDEX idx_nib_artifact_pin_keys_blob_key ON nib_artifact_pin_keys (blob_key);

CREATE TABLE nib_runs (
    run_id TEXT PRIMARY KEY,
    namespace TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    record_json JSONB NOT NULL
);

CREATE INDEX idx_nib_runs_namespace_updated_at ON nib_runs (namespace, updated_at DESC);

CREATE TABLE nib_executor_schemas (
    service TEXT NOT NULL,
    executor TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    schema_json JSONB NOT NULL,
    PRIMARY KEY (service, executor)
);

CREATE INDEX idx_nib_executor_schemas_updated_at ON nib_executor_schemas (updated_at ASC);

CREATE TABLE nib_event_journal_meta (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    earliest_cursor BIGINT NOT NULL DEFAULT 0,
    last_cursor BIGINT NOT NULL DEFAULT 0
);

INSERT INTO nib_event_journal_meta (id, earliest_cursor, last_cursor)
VALUES (1, 0, 0)
ON CONFLICT DO NOTHING;

CREATE TABLE nib_event_journal (
    cursor BIGINT PRIMARY KEY,
    event_id TEXT NOT NULL DEFAULT '',
    namespace TEXT NOT NULL,
    event_type TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    event_json JSONB NOT NULL
);

CREATE UNIQUE INDEX idx_nib_event_journal_event_id
    ON nib_event_journal (event_id)
    WHERE event_id <> '';

CREATE INDEX idx_nib_event_journal_namespace_cursor
    ON nib_event_journal (namespace, cursor);

CREATE INDEX idx_nib_event_journal_created_at
    ON nib_event_journal (created_at);
