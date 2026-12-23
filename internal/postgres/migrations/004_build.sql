ALTER TABLE releases DROP CONSTRAINT releases_status_check;
ALTER TABLE releases ADD CHECK (status IN ('uploading','queued','building','built','deploying','verifying','verified','failed','cancelled')),
    ADD CHECK (status <> 'built' OR image_digest IS NOT NULL),
    ADD COLUMN build_ms bigint,
    ADD COLUMN cache_hits integer,
    ADD COLUMN downloads integer;
DROP INDEX releases_one_active;
CREATE UNIQUE INDEX releases_one_active ON releases(service_id)
    WHERE status IN ('uploading','queued','building','built','deploying','verifying');
