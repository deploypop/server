-- One bounded snapshot per logical service. Replaced on the next verified release.
CREATE TABLE runtime_snapshots (
    service_id uuid PRIMARY KEY REFERENCES services,
    release_id uuid NOT NULL,
    task_ref text NOT NULL,
    gateway_started text NOT NULL,
    reason text NOT NULL DEFAULT '',
    incident_at timestamptz,
    recovered_at timestamptz,
    logs_at timestamptz,
    lines jsonb CHECK (jsonb_typeof(lines) = 'array' AND jsonb_array_length(lines) <= 50 AND octet_length(lines::text) <= 262144),
    FOREIGN KEY (service_id,release_id) REFERENCES releases(service_id,verified_id)
);
