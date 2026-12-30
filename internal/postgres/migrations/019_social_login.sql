-- An application registration defines a namespace, particularly for WeChat OpenID.
CREATE TABLE login_identities (
    provider text NOT NULL CHECK (provider IN ('google','github','wechat')),
    client_id text NOT NULL,
    subject text NOT NULL,
    user_id uuid NOT NULL REFERENCES users,
    linked_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (provider,client_id,subject),
    UNIQUE (user_id,provider)
);

CREATE TABLE login_links (
    ticket_hash bytea PRIMARY KEY CHECK (octet_length(ticket_hash)=32),
    provider text NOT NULL,
    client_id text NOT NULL,
    subject text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX login_links_expiry ON login_links(expires_at);
