-- Keep the canonical UUID route. Named labels remain bound even when an app is disabled.
ALTER TABLE apps ADD COLUMN subdomain varchar(32)
    CHECK (subdomain ~ '^[a-z][a-z0-9-]{1,30}[a-z0-9]$' AND position('--' in subdomain) = 0);
CREATE UNIQUE INDEX apps_subdomain_unique ON apps(subdomain) WHERE subdomain IS NOT NULL;
