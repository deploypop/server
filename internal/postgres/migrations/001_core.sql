-- All objects live in the platform's deploypop schema.
CREATE TABLE users (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email text NOT NULL CHECK (email <> '' AND email = btrim(email)),
    email_key text NOT NULL UNIQUE CHECK (email_key <> ''),
    verified_at timestamptz NOT NULL,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE workspaces (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind text NOT NULL DEFAULT 'personal' CHECK (kind = 'personal'),
    personal_owner_id uuid NOT NULL UNIQUE REFERENCES users,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
    plan text NOT NULL DEFAULT 'free',
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (id, personal_owner_id)
);

CREATE TABLE workspace_members (
    workspace_id uuid NOT NULL,
    user_id uuid NOT NULL REFERENCES users,
    role text NOT NULL DEFAULT 'owner' CHECK (role = 'owner'),
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, user_id),
    FOREIGN KEY (workspace_id, user_id) REFERENCES workspaces (id, personal_owner_id)
);
-- The first sign-in transaction must insert both rows before committing.
ALTER TABLE workspaces ADD FOREIGN KEY (id, personal_owner_id)
    REFERENCES workspace_members (workspace_id, user_id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE login_challenges (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email text NOT NULL,
    email_key text NOT NULL,
    request_hash bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    code_verifier bytea NOT NULL CHECK (octet_length(code_verifier) = 32),
    generation integer NOT NULL DEFAULT 1 CHECK (generation > 0),
    attempts smallint NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 5),
    created_at timestamptz NOT NULL DEFAULT now(),
    sent_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL CHECK (expires_at > sent_at),
    consumed_at timestamptz CHECK (consumed_at >= sent_at AND consumed_at < expires_at)
);
CREATE INDEX login_challenges_expiry ON login_challenges (expires_at);
CREATE INDEX login_challenges_email ON login_challenges (email_key, sent_at DESC);

CREATE TABLE cli_sessions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES users,
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    device_name varchar(128) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL CHECK (expires_at > created_at),
    revoked_at timestamptz CHECK (revoked_at >= created_at)
);
CREATE INDEX cli_sessions_user ON cli_sessions (user_id) WHERE revoked_at IS NULL;

CREATE TABLE apps (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL REFERENCES workspaces,
    created_by uuid NOT NULL,
    name varchar(128) NOT NULL CHECK (btrim(name) <> ''),
    create_key varchar(128) NOT NULL CHECK (create_key <> ''),
    request_hash bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled','deleting','deleted')),
    created_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (workspace_id, created_by) REFERENCES workspace_members,
    UNIQUE (workspace_id, created_by, create_key),
    UNIQUE (workspace_id, id)
);

CREATE TABLE services (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL,
    app_id uuid NOT NULL,
    environment text NOT NULL DEFAULT 'production' CHECK (environment = 'production'),
    kind text NOT NULL DEFAULT 'web' CHECK (kind = 'web'),
    hostname varchar(253) NOT NULL UNIQUE CHECK (hostname = lower(hostname) AND hostname <> ''),
    cluster_id text,
    swarm_service_id text,
    network_ref text,
    desired_state text NOT NULL DEFAULT 'stopped' CHECK (desired_state IN ('running','sleeping','stopped')),
    observed_state text NOT NULL DEFAULT 'unknown' CHECK (observed_state IN ('unknown','running','sleeping','stopped','unhealthy')),
    observed_at timestamptz,
    observed_digest text CHECK (observed_digest ~ '^sha256:[0-9a-f]{64}$'),
    verified_release_id uuid,
    generation bigint NOT NULL DEFAULT 0 CHECK (generation >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (swarm_service_id IS NULL OR (cluster_id IS NOT NULL AND swarm_service_id <> '')),
    FOREIGN KEY (workspace_id, app_id) REFERENCES apps (workspace_id, id),
    UNIQUE (app_id, environment, kind),
    UNIQUE (cluster_id, swarm_service_id),
    UNIQUE (workspace_id, id),
    UNIQUE (app_id, id)
);

CREATE TABLE releases (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid NOT NULL,
    service_id uuid NOT NULL,
    actor_id uuid NOT NULL,
    ordinal bigint NOT NULL CHECK (ordinal > 0),
    request_key varchar(128) NOT NULL CHECK (request_key <> ''),
    request_hash bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    kind text NOT NULL DEFAULT 'publish' CHECK (kind IN ('publish','restore')),
    source_ref text,
    source_digest text CHECK (source_digest ~ '^sha256:[0-9a-f]{64}$'),
    source_bytes bigint CHECK (source_bytes >= 0),
    image_digest text CHECK (image_digest ~ '^sha256:[0-9a-f]{64}$'),
    config_version bigint NOT NULL DEFAULT 1 CHECK (config_version > 0),
    policy_version bigint NOT NULL CHECK (policy_version > 0),
    restore_from uuid,
    status text NOT NULL CHECK (status IN ('uploading','queued','building','deploying','verifying','verified','failed','cancelled')),
    error_code varchar(64),
    created_at timestamptz NOT NULL DEFAULT now(),
    verified_id uuid GENERATED ALWAYS AS (CASE WHEN status = 'verified' THEN id END) STORED,
    CHECK ((kind = 'restore') = (restore_from IS NOT NULL)),
    CHECK (restore_from IS NULL OR (restore_from <> id AND image_digest IS NOT NULL)),
    CHECK (kind <> 'publish' OR source_digest IS NOT NULL),
    CHECK (status <> 'verified' OR image_digest IS NOT NULL),
    FOREIGN KEY (workspace_id, service_id) REFERENCES services (workspace_id, id),
    FOREIGN KEY (workspace_id, actor_id) REFERENCES workspace_members,
    UNIQUE (service_id, ordinal),
    UNIQUE (service_id, actor_id, request_key),
    UNIQUE (service_id, id),
    UNIQUE (service_id, verified_id),
    UNIQUE (service_id, verified_id, image_digest),
    FOREIGN KEY (service_id, restore_from, image_digest)
        REFERENCES releases (service_id, verified_id, image_digest)
);
CREATE UNIQUE INDEX releases_one_active ON releases (service_id)
    WHERE status IN ('uploading','queued','building','deploying','verifying');
ALTER TABLE services ADD FOREIGN KEY (id, verified_release_id)
    REFERENCES releases (service_id, verified_id);

CREATE TABLE deployments (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    service_id uuid NOT NULL,
    release_id uuid NOT NULL UNIQUE,
    operation_id uuid NOT NULL UNIQUE,
    cluster_id text NOT NULL,
    swarm_service_id text NOT NULL,
    spec_version bigint NOT NULL CHECK (spec_version > 0),
    desired_digest text NOT NULL CHECK (desired_digest ~ '^sha256:[0-9a-f]{64}$'),
    state text NOT NULL CHECK (state IN ('accepted','verifying','verified','failed')),
    verified_at timestamptz,
    evidence jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    verified_id uuid GENERATED ALWAYS AS (CASE WHEN state = 'verified' THEN release_id END) STORED,
    CHECK ((state = 'verified') = (verified_at IS NOT NULL)),
    CHECK (state <> 'verified' OR (evidence IS NOT NULL AND jsonb_typeof(evidence) = 'object' AND evidence <> '{}'::jsonb)),
    FOREIGN KEY (service_id, release_id) REFERENCES releases (service_id, id),
    UNIQUE (verified_id, desired_digest)
);
-- An HTTP 200 alone cannot move the verified pointer. Record deployment evidence first.
ALTER TABLE releases ADD FOREIGN KEY (verified_id, image_digest)
    REFERENCES deployments (verified_id, desired_digest);

CREATE TABLE jobs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    service_id uuid NOT NULL REFERENCES services,
    release_id uuid,
    kind text NOT NULL CHECK (kind IN ('build','deploy','verify','wake','sleep','cleanup')),
    dedupe_key varchar(200) NOT NULL CHECK (dedupe_key <> ''),
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','leased','succeeded','failed','cancelled')),
    attempt integer NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    lease_owner text,
    lease_until timestamptz,
    not_before timestamptz NOT NULL DEFAULT now(),
    expected_generation bigint NOT NULL CHECK (expected_generation >= 0),
    operation_id uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (release_id IS NOT NULL OR kind IN ('wake','sleep','cleanup')),
    CHECK ((state = 'leased' AND lease_owner IS NOT NULL AND lease_until IS NOT NULL AND attempt > 0)
        OR (state <> 'leased' AND lease_owner IS NULL AND lease_until IS NULL)),
    FOREIGN KEY (service_id, release_id) REFERENCES releases (service_id, id),
    UNIQUE (service_id, dedupe_key),
    UNIQUE (service_id, id),
    UNIQUE (id, release_id)
);
CREATE INDEX jobs_claim ON jobs (kind, not_before, id) WHERE state = 'queued';
CREATE INDEX jobs_expired ON jobs (lease_until) WHERE state = 'leased';

CREATE TABLE events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    app_id uuid NOT NULL REFERENCES apps,
    service_id uuid,
    release_id uuid,
    job_id uuid,
    actor_id uuid REFERENCES users,
    type varchar(64) NOT NULL,
    redacted_detail varchar(1024) NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (service_id IS NOT NULL OR (release_id IS NULL AND job_id IS NULL)),
    FOREIGN KEY (app_id, service_id) REFERENCES services (app_id, id),
    FOREIGN KEY (service_id, release_id) REFERENCES releases (service_id, id),
    FOREIGN KEY (service_id, job_id) REFERENCES jobs (service_id, id),
    FOREIGN KEY (job_id, release_id) REFERENCES jobs (id, release_id)
);
CREATE INDEX events_app_cursor ON events (app_id, id);
CREATE INDEX events_release_cursor ON events (release_id, id) WHERE release_id IS NOT NULL;

CREATE TABLE usage_buckets (
    subject_type text NOT NULL CHECK (subject_type IN ('user','workspace','app','service','email','source','global')),
    subject_id varchar(128) NOT NULL,
    metric varchar(64) NOT NULL,
    window_start timestamptz NOT NULL,
    reserved bigint NOT NULL DEFAULT 0 CHECK (reserved >= 0),
    used bigint NOT NULL DEFAULT 0 CHECK (used >= 0),
    quota bigint NOT NULL CHECK (quota >= 0),
    PRIMARY KEY (subject_type, subject_id, metric, window_start),
    CHECK (reserved <= quota - used)
);
