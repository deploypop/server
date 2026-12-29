-- Pending challenges cannot reserve a hostname. Only one live owner.
CREATE TABLE custom_domains (
    app_id uuid PRIMARY KEY REFERENCES apps,
    hostname varchar(242) NOT NULL CHECK (hostname=lower(hostname) AND position('.' in hostname)>0),
    challenge text NOT NULL UNIQUE,
    revision bigint NOT NULL DEFAULT 0,
    problem text NOT NULL DEFAULT '',
    valid_until timestamptz,
    next_check timestamptz
);
CREATE UNIQUE INDEX custom_domain_owner ON custom_domains(hostname) WHERE valid_until IS NOT NULL;
CREATE INDEX custom_domain_due ON custom_domains(next_check) WHERE next_check IS NOT NULL;
