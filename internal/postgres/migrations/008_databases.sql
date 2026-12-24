-- One dedicated instance per logical service. No connection strings or
-- passwords in platform rows. Keep identities after failed startups.
CREATE TABLE service_databases (
    service_id uuid PRIMARY KEY REFERENCES services,
    id uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    engine text NOT NULL CHECK (engine IN ('mysql','postgresql')),
    cluster_id text NOT NULL CHECK (cluster_id <> ''),
    node_id text NOT NULL CHECK (node_id <> ''),
    network_id text NOT NULL CHECK (network_id <> ''),
    instance_id text,
    secret_id text,
    backend_ip inet,
    initialized_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (service_id, id, engine),
    UNIQUE (cluster_id, instance_id),
    CHECK (initialized_at IS NULL OR (instance_id IS NOT NULL AND secret_id IS NOT NULL AND backend_ip IS NOT NULL))
);

ALTER TABLE releases
    ADD COLUMN database_engine text,
    ADD COLUMN database_id uuid,
    ADD CHECK (database_engine IS NULL OR
        (runtime = 'node' AND sqlite_file IS NULL AND database_engine IN ('mysql','postgresql'))),
    ADD CHECK (database_id IS NULL OR database_engine IS NOT NULL),
    ADD CHECK (status <> 'verified' OR database_engine IS NULL OR database_id IS NOT NULL),
    ADD FOREIGN KEY (service_id, database_id, database_engine)
        REFERENCES service_databases(service_id, id, engine);
