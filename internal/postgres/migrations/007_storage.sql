-- Only a logical filename crosses the public API. The publisher resolves the
-- physical volume once, under the service lock and a live deployment lease.
ALTER TABLE releases ADD COLUMN sqlite_file text
    CHECK (sqlite_file IS NULL OR (runtime = 'node' AND sqlite_file ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,62}[.](db|sqlite|sqlite3)$'));

CREATE TABLE service_storage (
    service_id uuid PRIMARY KEY REFERENCES services,
    id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    cluster_id text NOT NULL CHECK (cluster_id <> ''),
    node_id text NOT NULL CHECK (node_id <> ''),
    sqlite_file text NOT NULL CHECK (sqlite_file ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,62}[.](db|sqlite|sqlite3)$'),
    initialized_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Retain the identity even when the first startup fails. An older publisher
-- that has no storage support cannot verify a stateful release.
ALTER TABLE service_storage ADD UNIQUE (service_id, id, sqlite_file);
ALTER TABLE releases
    ADD COLUMN storage_id uuid,
    ADD FOREIGN KEY (service_id, storage_id, sqlite_file)
        REFERENCES service_storage(service_id, id, sqlite_file),
    ADD CHECK (storage_id IS NULL OR sqlite_file IS NOT NULL),
    ADD CHECK (status <> 'verified' OR sqlite_file IS NULL OR storage_id IS NOT NULL);
