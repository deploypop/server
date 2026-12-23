ALTER TABLE services ADD COLUMN site_url text;
ALTER TABLE deployments
    ADD COLUMN backend_ip inet,
    ADD COLUMN probe_key text,
    ADD COLUMN trial_until timestamptz,
    ADD COLUMN retired_at timestamptz;
CREATE UNIQUE INDEX deployment_operation ON deployments(operation_id);
CREATE INDEX deployment_cleanup ON deployments(service_id)
    WHERE retired_at IS NULL AND backend_ip IS NOT NULL;
