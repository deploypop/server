ALTER TABLE releases
    ADD COLUMN migration_sha256 text CHECK (migration_sha256 IS NULL OR
        (migration_sha256 ~ '^[0-9a-f]{64}$' AND (sqlite_file IS NOT NULL OR database_engine IS NOT NULL))),
    ADD COLUMN migration_received boolean NOT NULL DEFAULT false,
    ADD CHECK (NOT migration_received OR migration_sha256 IS NOT NULL),
    ADD CHECK (migration_sha256 IS NULL OR status IN ('uploading','failed','cancelled') OR migration_received);

-- A failed restore may have left a partial MySQL schema. Never admit another
-- writer until import completion, even if the publisher loses its lease.
CREATE TABLE service_imports (
    service_id uuid PRIMARY KEY REFERENCES services,
    release_id uuid NOT NULL UNIQUE,
    FOREIGN KEY (service_id,release_id) REFERENCES releases(service_id,id),
    id uuid UNIQUE NOT NULL DEFAULT gen_random_uuid(),
    attachment_dir text NOT NULL CHECK (attachment_dir IN ('','uploads','attachments','media')),
    started_at timestamptz,
    ready_at timestamptz,
    CHECK (ready_at IS NULL OR started_at IS NOT NULL)
);
