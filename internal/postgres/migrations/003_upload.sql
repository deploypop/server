ALTER TABLE releases
    ADD COLUMN runtime text CHECK (runtime IN ('static','vite','node')),
    ADD COLUMN session_id uuid REFERENCES cli_sessions,
    ADD COLUMN upload_expires_at timestamptz,
    ADD COLUMN candidate_ref text,
    ADD COLUMN upload_lease_until timestamptz,
    ADD COLUMN upload_attempt integer NOT NULL DEFAULT 0,
    ADD COLUMN upload_generation bigint,
    ADD COLUMN source_expires_at timestamptz,
    ADD CONSTRAINT upload_pair CHECK ((candidate_ref IS NULL) = (upload_lease_until IS NULL));
CREATE INDEX upload_leases ON releases (workspace_id,upload_lease_until) WHERE candidate_ref IS NOT NULL;
CREATE UNIQUE INDEX unique_source ON releases(source_ref) WHERE source_ref IS NOT NULL;
CREATE INDEX source_expiry ON releases(source_expires_at) WHERE source_ref IS NOT NULL;
